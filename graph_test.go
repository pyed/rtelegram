package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// counted makes days, the last of them today, with the given amounts in GiB: up,
// down, and free. nil is a day that was not counted.
func counted(now time.Time, amounts ...[]uint64) []dayTraffic {
	var days []dayTraffic
	for i, amount := range amounts {
		if amount != nil {
			days = append(days, dayTraffic{Day: now.AddDate(0, 0, i+1-len(amounts)).Format(time.DateOnly),
				Up: amount[0] << 30, Down: amount[1] << 30, Free: amount[2] << 30})
		}
	}
	return days
}

func TestGraphColumns(t *testing.T) {
	now := day(10, 12, 0)
	show := func(days []dayTraffic, count int) string {
		columns, title := graphColumns(days, now, count)
		text := title + ":"
		for _, column := range columns {
			text += fmt.Sprintf(" %s %d/%d/%d", column.from.Format("2Jan"), column.up>>30, column.down>>30, column.free>>30)
		}
		return text
	}
	days := counted(now, []uint64{1, 2, 90}, []uint64{3, 4, 80}, nil, []uint64{5, 6, 0}, []uint64{7, 8, 70})
	for count, want := range map[int]string{
		1: "Traffic in the last 1 day: 10Oct 7/8/70",
		3: "Traffic in the last 3 days: 8Oct 0/0/0 9Oct 5/6/0 10Oct 7/8/70",
		5: "Traffic in the last 5 days: 6Oct 1/2/90 7Oct 3/4/80 8Oct 0/0/0 9Oct 5/6/0 10Oct 7/8/70",
		// They begin with the first day counted.
		6:   "Traffic since 6 Oct 2026: 6Oct 1/2/90 7Oct 3/4/80 8Oct 0/0/0 9Oct 5/6/0 10Oct 7/8/70",
		92:  "Traffic since 6 Oct 2026: 6Oct 1/2/90 7Oct 3/4/80 8Oct 0/0/0 9Oct 5/6/0 10Oct 7/8/70",
		365: "Traffic since 6 Oct 2026, by week: 6Oct 16/20/70",
	} {
		if got := show(days, count); got != want {
			t.Errorf("%d days = %q\nwant %q", count, got, want)
		}
	}

	// Weeks end today, with what was free last in each.
	amounts := make([][]uint64, 400)
	for i := range amounts {
		amounts[i] = []uint64{1, 2, uint64(i)}
	}
	amounts[399][2] = 0 // not known
	days = counted(now, amounts...)
	columns, title := graphColumns(days, now, 365)
	if title != "Traffic in the last 52 weeks" || len(columns) != 52 {
		t.Fatalf("%s: %d columns", title, len(columns))
	}
	last := columns[51]
	if last.up != 7<<30 || last.down != 14<<30 || last.free != 398<<30 || last.from.Format("2Jan") != "4Oct" || columns[50].free != 392<<30 {
		t.Fatalf("the last weeks = %+v", columns[50:])
	}
	if columns, title := graphColumns(days, now, 93); title != "Traffic in the last 13 weeks" || len(columns) != 13 {
		t.Fatalf("%s: %d columns", title, len(columns))
	}
	if columns, title := graphColumns(days, now, 95); title != "Traffic in the last 14 weeks" || len(columns) != 14 {
		t.Fatalf("%s: %d columns", title, len(columns))
	}
	if columns, title := graphColumns(days, now, 92); title != "Traffic in the last 92 days" || len(columns) != 92 {
		t.Fatalf("%s: %d columns", title, len(columns))
	}
}

func TestGraphStep(t *testing.T) {
	for _, test := range []struct {
		span float64
		most int
		want string
	}{
		{1, 4, "1 B"}, {4, 4, "1 B"}, {5, 4, "2 B"}, {900, 4, "200 B"}, {2600, 4, "1 KiB"}, {100 << 30, 4, "50 GiB"}, {1000 << 30, 4, "512 GiB"}, {999 << 30, 4, "200 GiB"},
		{99 << 30, 4, "20 GiB"}, {150 << 30, 4, "50 GiB"}, {3 << 40, 2, "2 TiB"}, {2 << 40, 2, "1 TiB"},
		{math.MaxUint64, 4, "5 EiB"},
	} {
		if got := graphAmount(graphStep(test.span, test.most)); got != test.want {
			t.Errorf("a step for %v, at most %d = %s, want %s", test.span, test.most, got, test.want)
		}
	}
	for amount, want := range map[float64]string{5000 * (1 << 60): "5000 EiB", -3 << 30: "3 GiB", 0: "0"} {
		if got := axisLabel(amount); got != want {
			t.Errorf("%v = %s, want %s", amount, got, want)
		}
	}
}

// bars returns the parts of an ink that stand side by side in some rows of a
// picture, from the left: each part's rectangle, by pixels of just that color.
func bars(picture image.Image, ink color.RGBA, rows image.Rectangle) (found []image.Rectangle) {
	last := -2
	for x := rows.Min.X; x < rows.Max.X; x++ {
		column := image.Rectangle{}
		for y := rows.Min.Y; y < rows.Max.Y; y++ {
			if color.RGBAModel.Convert(picture.At(x, y)) == ink {
				column = column.Union(image.Rect(x, y, x+1, y+1))
			}
		}
		if column.Empty() {
			continue
		}
		if x > last+1 {
			found = append(found, column)
		} else {
			found[len(found)-1] = found[len(found)-1].Union(column)
		}
		last = x
	}
	return found
}

// The rows of a graph with the columns, and those with the free space.
var (
	trafficRows = image.Rect(0, 80*graphScale, graphWidth*graphScale, 345*graphScale)
	spaceRows   = image.Rect(0, 385*graphScale, graphWidth*graphScale, 600*graphScale)
)

func drawn(t *testing.T, columns []graphColumn) image.Image {
	t.Helper()
	encoded, err := drawGraph(columns, "Traffic")
	if err != nil {
		t.Fatal(err)
	}
	picture, err := png.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	return picture
}

func TestDrawGraph(t *testing.T) {
	now := day(10, 12, 0)
	columns, _ := graphColumns(counted(now, []uint64{10, 5, 0}, []uint64{40, 0, 0}, nil, []uint64{20, 20, 0}, []uint64{0, 10, 0}), now, 5)
	picture := drawn(t, columns)
	if size := picture.Bounds().Size(); size != image.Pt(1280, 752) {
		t.Errorf("a graph without free space is %v", size)
	}
	ups, downs := bars(picture, graphUpload, trafficRows), bars(picture, graphDownload, trafficRows)
	if len(ups) != 3 || len(downs) != 3 {
		t.Fatalf("%d uploads and %d downloads", len(ups), len(downs))
	}
	// Each is as high as its amount, on the same scale.
	perGiB := float64(ups[1].Dy()) / 40
	for i, want := range []float64{10, 40, 20} {
		if got := float64(ups[i].Dy()) / perGiB; math.Abs(got-want) > 0.5 {
			t.Errorf("upload %d is %.1f high, not %v", i, got, want)
		}
	}
	for i, want := range []float64{5, 20, 10} {
		if got := float64(downs[i].Dy()) / perGiB; math.Abs(got-want) > 0.5 {
			t.Errorf("download %d is %.1f high, not %v", i, got, want)
		}
	}
	// Uploads stand on a line, and downloads hang from it, with a gap between
	// them. They are a day apart, also where one was not counted.
	line := ups[0].Max.Y
	for _, up := range ups {
		if up.Max.Y != line {
			t.Errorf("an upload ends at %d, not %d", up.Max.Y, line)
		}
	}
	for _, down := range downs {
		if down.Min.Y != downs[0].Min.Y || down.Min.Y < line+2 || down.Min.Y > line+5 {
			t.Errorf("a download begins at %d, below %d", down.Min.Y, line)
		}
	}
	if ups[0].Min.X != downs[0].Min.X || ups[0].Max.X != downs[0].Max.X || ups[0].Dx() < 24*graphScale-2 || ups[0].Dx() > 24*graphScale {
		t.Errorf("the first day is drawn at %v and %v", ups[0], downs[0])
	}
	if apart, twice := ups[1].Min.X-ups[0].Min.X, ups[2].Min.X-ups[1].Min.X; twice < 2*apart-2 || twice > 2*apart+2 {
		t.Errorf("a day is %d wide, and two are %d", apart, twice)
	}
	// The largest amounts are written at their columns.
	for _, label := range []image.Rectangle{
		image.Rect(ups[1].Min.X, ups[1].Min.Y-30, ups[1].Max.X, ups[1].Min.Y-4), image.Rect(downs[1].Min.X, downs[1].Max.Y+4, downs[1].Max.X, downs[1].Max.Y+30),
	} {
		if len(bars(picture, graphInk, label)) == 0 {
			t.Errorf("nothing is written in %v", label)
		}
	}
	for _, other := range []image.Rectangle{
		image.Rect(ups[2].Min.X, trafficRows.Min.Y, ups[2].Max.X, line), image.Rect(downs[0].Min.X, line, downs[0].Max.X, trafficRows.Max.Y),
	} {
		if len(bars(picture, graphInk, other)) > 0 {
			t.Errorf("an amount is written in %v that is not the largest", other)
		}
	}
}

// A graph of many days keeps its margins, and its columns apart.
func TestGraphFits(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.Local)
	amounts := make([][]uint64, 400)
	for i := range amounts {
		amounts[i] = []uint64{uint64(20 + i%30), uint64(i % 7), uint64(2000 - i)}
	}
	// Amounts written at the edges.
	amounts[395], amounts[308] = []uint64{1000, 0, 1605}, []uint64{1, 900, 1692}
	days := counted(now, amounts...)
	for count, labels := range map[int]int{1: 1, 7: 7, 30: 8, 92: 9, 365: 9} {
		columns, _ := graphColumns(days, now, count)
		picture := drawn(t, columns)
		size := picture.Bounds().Size()
		if want := map[bool]int{true: 1044, false: 752}[count > 1]; size != image.Pt(1280, want) {
			t.Errorf("%d days: the picture is %v", count, size)
		}
		var content image.Rectangle
		for y := range size.Y {
			for x := range size.X {
				if color.RGBAModel.Convert(picture.At(x, y)) != graphSurface {
					content = content.Union(image.Rect(x, y, x+1, y+1))
				}
			}
		}
		if margin := graphMargin*graphScale - 4; content.Min.X < margin || content.Max.X > size.X-margin || content.Max.Y > size.Y-20 {
			t.Errorf("%d days: %v is drawn on, of %v", count, content, size)
		}
		ups := bars(picture, graphUpload, trafficRows)
		if len(ups) != len(columns) {
			t.Errorf("%d days: %d uploads stand apart, of %d", count, len(ups), len(columns))
		}
		for i := range ups[1:] {
			if gap := ups[i+1].Min.X - ups[i].Max.X; gap < 3 {
				t.Errorf("%d days: %d pixels between columns", count, gap)
				break
			}
		}
		// Dates do not run into each other.
		letters := bars(picture, graphFaint, image.Rect(0, 345*graphScale, size.X, 360*graphScale))
		dates := 1
		for i := range letters[1:] {
			if letters[i+1].Min.X-letters[i].Max.X > 18 {
				dates++
			}
		}
		if dates != labels {
			t.Errorf("%d days: %d dates stand apart, not %d", count, dates, labels)
		}
		// Amounts are not written over those of the lines.
		if amounts := bars(picture, graphInk, trafficRows); count == 92 && amounts[0].Min.X < 60*graphScale {
			t.Errorf("an amount is written at %v", amounts[0])
		}
	}
}

// The free space is a line on a scale of its own, from 0, with gaps where it
// is not known.
func TestGraphShowsFreeSpace(t *testing.T) {
	now := day(10, 12, 0)
	columns, _ := graphColumns(counted(now, []uint64{1, 1, 0}, []uint64{1, 1, 400}, []uint64{1, 1, 200}, nil, []uint64{1, 1, 100}, []uint64{1, 1, 300}), now, 6)
	picture := drawn(t, columns)
	lines := bars(picture, graphSpace, spaceRows)
	// The dot at the end is parted from its line.
	if len(lines) != 3 {
		t.Fatalf("lines = %v", lines)
	}
	const bottom, height = 498 * graphScale, 90 * graphScale
	heights := []int{bottom - lines[0].Min.Y, bottom - lines[0].Max.Y, bottom - lines[1].Max.Y, bottom - (lines[2].Min.Y+lines[2].Max.Y)/2}
	for i, want := range []int{height, height / 2, height / 4, height * 3 / 4} {
		if got := heights[i]; got < want-3 || got > want+3 {
			t.Errorf("height %d is %d, not %d", i, got, want)
		}
	}
	if lines[2].Dx() < 14 || lines[2].Dx() > 16 {
		t.Errorf("the dot is %d wide", lines[2].Dx())
	}
	// The heading says how much is free now.
	heading := func(picture image.Image, want string) {
		t.Helper()
		words := bars(picture, graphFaint, image.Rect(0, 380*graphScale, 1280, 392*graphScale))
		if end, want := words[len(words)-1].Max.X, int(graphScale*(graphMargin+textWidth(8, want))); end < want-3 || end > want+3 {
			t.Errorf("the heading ends at %d, not %d", end, want)
		}
	}
	heading(picture, "Free space 300.0 GiB")

	// When the last days are not known, it ends before them, without a dot.
	columns, _ = graphColumns(counted(now, []uint64{1, 1, 400}, []uint64{1, 1, 200}, []uint64{1, 1, 0}), now, 3)
	picture = drawn(t, columns)
	if lines := bars(picture, graphSpace, spaceRows); len(lines) != 1 {
		t.Errorf("lines = %v", lines)
	}
	heading(picture, "Free space")

	// A day that is known between two that are not is a dot.
	columns, _ = graphColumns(counted(now, []uint64{1, 1, 400}, []uint64{1, 1, 0}, []uint64{1, 1, 200}, []uint64{1, 1, 0}, []uint64{1, 1, 100}), now, 5)
	picture = drawn(t, columns)
	if dots := bars(picture, graphSpace, spaceRows); len(dots) != 3 || dots[0].Dx() > 4 || dots[1].Dx() > 4 || dots[2].Dx() < 14 {
		t.Errorf("days known alone = %v", dots)
	}
}

// The amounts next to the lines keep the margin, also where a later one is
// longer than the first.
func TestGraphLines(t *testing.T) {
	if got := graphLines(5, 20); !slices.Equal(got, []float64{5, 10, 15, 20}) {
		t.Errorf("lines = %v", got)
	}
	now := day(10, 12, 0)
	columns, _ := graphColumns(counted(now, []uint64{2, 2, 11}, []uint64{2, 2, 11}), now, 2)
	picture := drawn(t, columns)
	labels := bars(picture, graphFaint, image.Rect(0, 400*graphScale, 1280, 500*graphScale))
	if first := labels[0].Min.X; first < graphMargin*graphScale-2 || first > graphMargin*graphScale+4 {
		t.Errorf("the widest label begins at %d", first)
	}
}

// Amounts that make no sense, as from a damaged state file, still make a
// graph.
func TestGraphOfNonsense(t *testing.T) {
	now := day(10, 12, 0)
	for name, days := range map[string][]dayTraffic{
		"nothing": {{Day: "2026-10-10"}},
		// Together they are more than a uint64 holds, by 1.
		"huge": {{Day: "2026-10-09", Up: math.MaxUint64, Down: 2, Free: math.MaxUint64},
			{Day: "2026-10-10", Up: math.MaxUint64, Down: 1, Free: 1}},
		"the future": {{Day: "2026-10-10", Up: 1}, {Day: "2030-10-10", Up: 1}},
		"no dates":   {{Day: "2026-10-1", Up: 1}, {Day: "x", Up: 1}},
	} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			columns, title := graphColumns(days, now, 30)
			if _, err := drawGraph(columns, title); err != nil {
				t.Errorf("%s: %s", name, err)
			}
		}()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: it does not end", name)
		}
	}
	// A graph of nothing has its line, and no amounts.
	picture := drawn(t, []graphColumn{{from: now}})
	if lines := bars(picture, graphBase, trafficRows); len(lines) != 1 || lines[0].Dy() != 1 || len(bars(picture, graphInk, trafficRows)) > 0 {
		t.Errorf("a graph of nothing has lines at %v, or an amount", lines)
	}
}

// Every text a graph can hold has letters to be written with, and there are no
// others.
func TestGraphHasItsLetters(t *testing.T) {
	var texts []string
	for month := range 12 {
		texts = append(texts, time.Date(2026, time.Month(month+1), 13, 0, 0, 0, 0, time.UTC).Format("2 Jan 2006"))
	}
	now := day(10, 12, 0)
	for _, count := range []int{1, 30, 365} {
		for _, days := range [][]dayTraffic{counted(now, []uint64{1, 1, 1}), counted(now, make([][]uint64, 399)...), {{Day: "2025-01-01"}}} {
			_, title := graphColumns(days, now, count)
			texts = append(texts, title)
		}
	}
	for power := range 64 {
		texts = append(texts, "Uploaded "+formatBytes(1<<power), "Downloaded "+formatBytes(1<<power-1), axisLabel(-math.Pow(2, float64(power))))
	}
	texts = append(texts, axisLabel(0), "Free space", "0123456789")
	unused := maps.Clone(glyphs)
	for _, text := range texts {
		for _, letter := range text {
			if _, ok := glyphs[letter]; !ok {
				t.Errorf("%q has no letter %q", text, letter)
			}
			delete(unused, letter)
		}
	}
	if len(unused) > 0 {
		t.Errorf("letters no graph has: %q", slices.Collect(maps.Keys(unused)))
	}
}

// graphApp is a bot that counted 100 days, with the free space of a data root.
func graphApp(t *testing.T) (*application, *fakeTelegram, *fakeRtorrent) {
	t.Helper()
	app, telegramFake, rtorrentFake := buttonApp(t, seedingTorrents(1))
	now := day(10, 12, 0)
	app.now = func() time.Time { return now }
	app.dataRoot = filepath.Join(t.TempDir(), "data")
	app.diskSpace = func(string) (uint64, uint64, error) { return 100 << 30, 1 << 40, nil }
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = 100 << 30 })
	amounts := make([][]uint64, 100)
	for i := range amounts {
		amounts[i] = []uint64{2, 1, uint64(100 + 5*(99-i))}
	}
	app.state.change(func(data *stateData) { data.Days = counted(now, amounts...) })
	return app, telegramFake, rtorrentFake
}

// pressPhoto presses a button under a photo.
func pressPhoto(app *application, messageID int, data string) {
	app.handle(context.Background(), &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "query", From: models.User{ID: master}, Data: data,
		Message: models.MaybeInaccessibleMessage{Type: models.MaybeInaccessibleMessageTypeMessage, Message: &models.Message{
			ID: messageID, Chat: models.Chat{ID: 111, Type: models.ChatTypePrivate}, Photo: []models.PhotoSize{{FileID: "photo"}},
		}},
	}})
}

// takeDown has rTorrent not answer any more.
func takeDown(t *testing.T, app *application) {
	t.Helper()
	client, err := rtapi.NewClient("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	app.rtorrent = client
}

func TestGraphCommand(t *testing.T) {
	app, telegramFake, _ := graphApp(t)
	lastPhoto := func(count int) sentPhoto {
		t.Helper()
		if len(telegramFake.photos) != count {
			t.Fatalf("%d photos were sent, not %d; %q", len(telegramFake.photos), count, drain(telegramFake))
		}
		return telegramFake.photos[count-1]
	}
	columnsOf := func(photo sentPhoto) int {
		t.Helper()
		picture, err := png.Decode(bytes.NewReader(photo.content))
		if err != nil {
			t.Fatal(err)
		}
		return len(bars(picture, graphUpload, trafficRows))
	}

	groupCommand(app, -100, 42, "/graph")
	photo := lastPhoto(1)
	if photo.chatID != -100 || photo.threadID != 42 || photo.messageID < firstPhoto || columnsOf(photo) != 30 {
		t.Fatalf("a graph of %d days went to chat %d, topic %d", columnsOf(photo), photo.chatID, photo.threadID)
	}
	if want := "Traffic in the last 30 days: ↑ 60.0 GiB ↓ 30.0 GiB\n\nFree space: 100.0 GiB. At the pace of the last 14 days, the disk is full in about 19 days."; photo.caption != want {
		t.Errorf("caption = %q\nwant %q", photo.caption, want)
	}
	if got, want := buttonTexts(photo.buttons), []string{"7 days=gh:7", "· 30 days ·=gh:30", "90 days=gh:90", "1 year=gh:365"}; !slices.Equal(got, want) {
		t.Errorf("buttons = %q", got)
	}

	// A button under a graph shows another in its place, and one under text
	// sends one.
	pressPhoto(app, 9, "gh:7")
	if photo := lastPhoto(2); photo.chatID != 111 || photo.messageID != 9 || columnsOf(photo) != 7 || !hasButton(photo.buttons, "· 7 days ·") ||
		!strings.HasPrefix(photo.caption, "Traffic in the last 7 days: ") {
		t.Errorf("after 7 days was pressed: message %d, %q, %q", photo.messageID, photo.caption, buttonTexts(photo.buttons))
	}
	command(app, "traffic")
	text := nextSent(t, telegramFake)
	if !strings.HasSuffix(text.text, "\n\nFree space: 100.0 GiB. At the pace of the last 14 days, the disk is full in about 19 days.") ||
		!slices.Equal(buttonTexts(text.buttons), []string{"📊 Graph=gh:30"}) {
		t.Errorf("traffic = %q %q", text.text, buttonTexts(text.buttons))
	}
	press(app, master, text.messageID, "gh:30")
	if photo := lastPhoto(3); photo.messageID < firstPhoto || photo.chatID != 111 || columnsOf(photo) != 30 || lastAnswer(t, telegramFake).text != "" {
		t.Errorf("after the button under traffic: message %d", photo.messageID)
	}
	command(app, "graph 365")
	if photo := lastPhoto(4); columnsOf(photo) != 15 || !strings.HasPrefix(photo.caption, "Traffic since 3 Jul 2026, by week: ↑ 200.0 GiB ") {
		t.Errorf("graph 365 = %d columns, %q", columnsOf(photo), photo.caption)
	}
	command(app, "graph 5000")
	if photo := lastPhoto(5); columnsOf(photo) != 15 {
		t.Errorf("graph 5000 = %d columns", columnsOf(photo))
	}
	for _, text := range []string{"graph 0", "graph week", "graph 3 days"} {
		if got := lastSentText(t, telegramFake, app, text); got != "graph: use graph, or graph DAYS, up to 400" {
			t.Errorf("%s = %q", text, got)
		}
	}
	press(app, master, 5, "gh:none")
	if answer := lastAnswer(t, telegramFake); answer.text != "This button no longer applies." || !answer.alert {
		t.Errorf("a button without days = %+v", answer)
	}

	// While rTorrent does not answer, the graph has what is known.
	takeDown(t, app)
	command(app, "graph")
	photo = lastPhoto(6)
	if !strings.HasPrefix(photo.caption, "Traffic in the last 30 days: ↑ 60.0 GiB ↓ 30.0 GiB\n\nThis does not include the last few minutes: ") {
		t.Errorf("caption = %q", photo.caption)
	}
	if picture, _ := png.Decode(bytes.NewReader(photo.content)); picture.Bounds().Dy() != 752 {
		t.Error("it shows a free space that may be another disk's")
	}
}

// Telegram may refuse a picture, as where the bot may send only text.
func TestRefusedGraph(t *testing.T) {
	app, telegramFake, _ := graphApp(t)
	telegramFake.editRefused = map[int]string{0: "Bad Request: not enough rights to send photos to the chat", 9: "Bad Request: message is not modified", 10: "Bad Request: message can't be edited"}
	if got := lastSentText(t, telegramFake, app, "graph"); !strings.HasPrefix(got, "graph: ") || !strings.Contains(got, "not enough rights to send photos") {
		t.Errorf("a refused graph = %q", got)
	}
	pressPhoto(app, 9, "gh:7")
	if answer := lastAnswer(t, telegramFake); answer.text != "" {
		t.Errorf("a graph that stays as it is = %+v", answer)
	}
	pressPhoto(app, 10, "gh:7")
	if answer := lastAnswer(t, telegramFake); !strings.Contains(answer.text, "can't be edited") || !answer.alert {
		t.Errorf("a graph that cannot be changed = %+v", answer)
	}
}

func TestGraphBeforeAnythingIsCounted(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, seedingTorrents(1))
	takeDown(t, app)
	if got := lastSentText(t, telegramFake, app, "graph"); !strings.HasPrefix(got, "graph: nothing is counted yet\n\nThis does not include the last few minutes: ") {
		t.Errorf("graph = %q", got)
	}
}

func TestRangeButtons(t *testing.T) {
	for _, test := range []struct {
		counted, count int
		want           string
	}{
		{1, 30, ""}, {7, 30, ""}, {8, 30, "7 days, · 30 days ·"}, {30, 12, "7 days, 30 days"},
		{31, 90, "7 days, 30 days, · 90 days ·"}, {91, 365, "7 days, 30 days, 90 days, · 1 year ·"}, {400, 7, "· 7 days ·, 30 days, 90 days, 1 year"},
	} {
		var names []string
		if keyboard := rangeButtons(test.counted, test.count); keyboard != nil {
			for _, button := range keyboard.InlineKeyboard[0] {
				names = append(names, button.Text)
			}
		}
		if got := strings.Join(names, ", "); got != test.want {
			t.Errorf("%d days of %d = %q, want %q", test.count, test.counted, got, test.want)
		}
	}
}

func TestSpaceForecast(t *testing.T) {
	now := day(20, 12, 0)
	free := func(amounts ...uint64) (days []dayTraffic) {
		for i, amount := range amounts {
			days = append(days, dayTraffic{Day: now.AddDate(0, 0, i+1-len(amounts)).Format(time.DateOnly), Free: amount << 30})
		}
		return days
	}
	for _, test := range []struct {
		name string
		days []dayTraffic
		want string
	}{
		{"nothing counted", nil, ""},
		{"one day", free(100), ""},
		{"filling up", free(100, 90, 80, 70, 60), "At the pace of the last 4 days, the disk is full in about 5 days."},
		{"too short a time", free(100, 90, 80, 70), ""}, // since the first day's end, two and a half
		{"nearly full", free(100, 80, 60, 40, 5), "At the pace of the last 4 days, the disk is full in about 1 day."},
		{"full", free(100, 80, 60, 40, 0), ""},
		{"no change", free(100, 100, 100, 100, 100), ""},
		{"more space", free(100, 110, 120, 130, 140), ""},
		{"slowly", free(1000, 1000, 1000, 1000, 960), "At the pace of the last 4 days, the disk is full in about 84 days."},
		{"more slowly", free(1000, 1000, 1000, 1000, 965), ""},
		{"space made since", free(60, 50, 40, 140, 120, 100, 80, 70), "At the pace of the last 4 days, the disk is full in about 4 days."},
		{"space made lately", free(60, 50, 40, 30, 20, 100, 80), ""},
		{"longer ago", free(900, 900, 900, 900, 900, 154, 152, 150, 148, 146, 144, 142, 140, 138, 136, 134, 132, 130, 128, 126), "At the pace of the last 14 days, the disk is full in about 61 days."},
		{"a day unknown", free(100, 0, 0, 0, 60), "At the pace of the last 4 days, the disk is full in about 5 days."},
		{"not known now", free(100, 90, 80, 70, 60, 0), ""},
		{"not counted today", free(100, 90, 80, 70, 60, 50)[:5], ""},
	} {
		if got := spaceForecast(test.days, now); got != test.want {
			t.Errorf("%s = %q, want %q", test.name, got, test.want)
		}
	}
}

// The free space of days counts only when it is that of the disk rTorrent
// saves to, and no rule keeps space free there.
func TestSpaceOfAnotherDisk(t *testing.T) {
	const forecast = "At the pace of the last 14 days, the disk is full in about 19 days."
	app, telegramFake, rtorrentFake := graphApp(t)
	show := func() string {
		t.Helper()
		text := lastSentText(t, telegramFake, app, "traffic")
		return text[strings.Index(text, "Free space: "):]
	}
	if got := show(); got != "Free space: 100.0 GiB. "+forecast {
		t.Fatalf("the same disk = %q", got)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = 101<<30 - 1 }) // as after a moment
	if got := show(); !strings.HasSuffix(got, forecast) {
		t.Fatalf("the same disk, a moment later = %q", got)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = 98 << 30 })
	if got := show(); got != "Free space: 98.0 GiB" {
		t.Fatalf("another disk = %q", got)
	}
	command(app, "graph")
	picture, _ := png.Decode(bytes.NewReader(telegramFake.photos[0].content))
	if picture.Bounds().Dy() != 752 {
		t.Fatal("the graph shows another disk's space")
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = 100 << 30 })
	rule := torrentRule{Name: "space", Action: bulkDelData, Filter: "is:seeding", Keep: 50 << 30}
	app.state.change(func(data *stateData) { data.Rules = []torrentRule{rule} })
	if got := show(); got != "Free space: 100.0 GiB" {
		t.Fatalf("with a rule that keeps space free = %q", got)
	}
	app.state.change(func(data *stateData) { data.Rules[0].Paused = true })
	if got := show(); !strings.HasSuffix(got, forecast) {
		t.Fatalf("with that rule paused = %q", got)
	}
	app.state.change(func(data *stateData) { data.Rules = []torrentRule{{Name: "halt", Action: bulkStop, Filter: "ratio>2"}} })
	if got := show(); !strings.HasSuffix(got, forecast) {
		t.Fatalf("with another rule = %q", got)
	}
	// Without a data root, what was noted with one says nothing.
	app.dataRoot = ""
	for _, day := range app.trafficDays(0) {
		if day.Free != 0 {
			t.Fatalf("without a data root = %+v", day)
		}
	}
}

// Each count notes how much space is free, and a digest says when it is used
// up.
func TestFreeSpaceIsCounted(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, seedingTorrents(1))
	free := uint64(90 << 30)
	app.diskSpace = func(dir string) (uint64, uint64, error) {
		if dir != app.dataRoot || free == 0 {
			return 0, 0, fmt.Errorf("no disk at %s", dir)
		}
		return free, 1 << 40, nil
	}
	count := func(at time.Time, left uint64) {
		free = left
		rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = max(left, 1) })
		app.checkDigest(context.Background(), at)
	}
	count(day(1, 12, 0), 90<<30) // without a data root
	app.dataRoot = filepath.Join(t.TempDir(), "data")
	for i := 1; i <= 5; i++ {
		count(day(i, 13, 0), 1<<40)
		count(day(i, 23, 59), uint64(100-10*i)<<30)
	}
	count(day(5, 23, 59).Add(10*time.Minute), 0) // the disk says nothing, so the day has none
	count(day(5, 23, 59).Add(20*time.Minute), 40<<30)
	count(day(5, 23, 59).Add(30*time.Minute), 0) // and keeps the one it had
	var got []uint64
	app.state.read(func(data *stateData) {
		for _, day := range data.Days {
			got = append(got, day.Free>>30)
		}
	})
	if want := []uint64{90, 80, 70, 60, 50, 40}; !slices.Equal(got, want) {
		t.Fatalf("free = %v, want %v", got, want)
	}

	app.now = func() time.Time { return day(6, 12, 0) }
	free = 40 << 30
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = 40 << 30 })
	command(app, "digest now")
	digest := nextSent(t, telegramFake)
	if want := "\n\nFree space: 40.0 GiB. At the pace of the last 5 days, the disk is full in about 4 days."; !strings.HasSuffix(digest.text, want) || !hasButton(digest.buttons, "📊 Graph") {
		t.Fatalf("digest = %q %q", digest.text, buttonTexts(digest.buttons))
	}
}

// Free space that changes is no reason to save, which would keep a NAS's disks
// awake.
func TestFreeSpaceAloneIsNotSaved(t *testing.T) {
	app, _, _ := graphApp(t)
	ctx := context.Background()
	now := day(10, 12, 0)
	if _, err := app.countTraffic(ctx, now); err != nil {
		t.Fatal(err)
	}
	app.state.path = filepath.Join(t.TempDir(), "state.json")
	app.diskSpace = func(string) (uint64, uint64, error) { return 50 << 30, 1 << 40, nil }
	if _, err := app.countTraffic(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if exists(t, app.state.path) {
		t.Fatal("the state was saved")
	}
	app.state.read(func(data *stateData) {
		if free := data.Days[len(data.Days)-1].Free; free != 50<<30 {
			t.Fatalf("free = %d", free)
		}
	})
}

// A torrent whose folder was deleted by hand reports no free space, which is
// not a full disk. One that downloads on a full disk does, too.
func TestFreeSpaceOfDeletedFolders(t *testing.T) {
	torrents := seedingTorrents(3)
	app, _, rtorrentFake := buttonApp(t, torrents)
	ctx := context.Background()
	ask := func(downloads rtapi.Torrents, spaces ...uint64) uint64 {
		t.Helper()
		rtorrentFake.set(func(f *fakeRtorrent) {
			f.spaceOf = make(map[string]uint64)
			for i, space := range spaces {
				f.spaceOf[torrents[i].Hash] = space
			}
		})
		free, err := app.freeSpace(ctx, downloads)
		if err != nil {
			t.Fatal(err)
		}
		return free
	}
	if got := ask(nil, 7, 0, 5); got != 5 {
		t.Errorf("with one that says nothing = %d", got)
	}
	if got := ask(nil, 0, 0, 0); got != 0 {
		t.Errorf("a full disk = %d", got)
	}
	if got := ask(torrents, 7, 0, 5); got != 0 {
		t.Errorf("a full disk with a download = %d", got)
	}
}
