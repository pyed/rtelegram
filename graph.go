package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"image/color"
	"image/png"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// The colors of graphs. Phones show a chat dark or light; a dark picture is
// easy on the eyes in either.
var (
	graphSurface  = color.RGBA{0x19, 0x19, 0x19, 255}
	graphInk      = color.RGBA{0xef, 0xef, 0xef, 255}
	graphFaint    = color.RGBA{0x9c, 0x9c, 0x9c, 255}
	graphGrid     = color.RGBA{0x30, 0x30, 0x30, 255}
	graphBase     = color.RGBA{0x5c, 0x5c, 0x5c, 255}
	graphUpload   = color.RGBA{0x33, 0x8c, 0xed, 255}
	graphDownload = color.RGBA{0xe7, 0x66, 0x24, 255}
	graphSpace    = color.RGBA{0x00, 0xa8, 0x88, 255}
)

const (
	// A graph is graphWidth points wide, of graphScale pixels each, which is
	// as wide as Telegram shows a photo.
	graphWidth  = 640
	graphScale  = 2
	graphMargin = 24
	// maxGraphColumns is how many days have a column each. Of a longer time,
	// each week has one.
	maxGraphColumns = 92
	// defaultGraphDays is how many days /graph shows unless told.
	defaultGraphDays = 30
)

// graphRanges are the times that the buttons under a graph offer.
var graphRanges = []struct {
	days int
	name string
}{{7, "7 days"}, {30, "30 days"}, {90, "90 days"}, {365, "1 year"}}

// A graphColumn is what was transferred on a day, or in a week, and how much
// space was free at its end, or 0 when that is not known.
type graphColumn struct {
	from           time.Time
	up, down, free uint64
}

// graphColumns are the last count days of days, which are in order, or the
// weeks they make, and what they are. They begin with the first day counted.
func graphColumns(days []dayTraffic, now time.Time, count int) (columns []graphColumn, title string) {
	each, title := 1, "Traffic in the last "+plural(count, "day")
	if count > maxGraphColumns {
		weeks := (count + 3) / 7
		each, count, title = 7, 7*weeks, "Traffic in the last "+plural(weeks, "week")
	}
	byDay := make(map[string]dayTraffic, len(days))
	for _, day := range days {
		byDay[day.Day] = day
	}
	// Noon, because a day may not have a midnight where clocks change.
	noon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	for i := range count {
		date := noon.AddDate(0, 0, -i)
		key := date.Format(time.DateOnly)
		if len(days) == 0 || key < days[0].Day {
			title = "Traffic since " + date.AddDate(0, 0, 1).Format("2 Jan 2006")
			if each > 1 {
				title += ", by week"
			}
			break
		}
		if i%each == 0 {
			columns = append(columns, graphColumn{})
		}
		column, day := &columns[len(columns)-1], byDay[key]
		column.from = date
		column.up, column.down = column.up+day.Up, column.down+day.Down
		column.free = cmp.Or(column.free, day.Free)
	}
	slices.Reverse(columns)
	return columns, title
}

// graphStep is the smallest round amount of which no more than most fit in
// span. After 200 GiB comes 512, half of a TiB.
func graphStep(span float64, most int) float64 {
	for unit := 1.0; ; unit *= 1024 {
		for _, count := range []float64{1, 2, 5, 10, 20, 50, 100, 200, 512} {
			if step := count * unit; span < step*float64(most+1) {
				return step
			}
		}
	}
}

// graphAmount writes an amount that graphStep made: 50 GiB.
func graphAmount(amount float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	for amount >= 1024 && len(units) > 1 {
		amount, units = amount/1024, units[1:]
	}
	return strconv.FormatFloat(amount, 'f', -1, 64) + " " + units[0]
}

// graphLines are the round amounts up to an amount, step apart, without 0.
func graphLines(step, upTo float64) (lines []float64) {
	for amount := step; amount <= upTo; amount += step {
		lines = append(lines, amount)
	}
	return lines
}

// A panel is a part of a graph with a scale of its own, from left to right.
type panel struct {
	canvas
	left, right, zero, perByte float64
}

// at is the height of an amount.
func (p panel) at(amount float64) float64 { return p.zero - amount*p.perByte }

// gridline draws the line of an amount, and writes the amount next to it.
func (p panel) gridline(amount float64) {
	ink := graphGrid
	if amount == 0 {
		ink = graphBase
	}
	// It fills one row of pixels.
	y := math.Floor(p.at(amount)*p.scale) / p.scale
	p.rectangle(point{p.left, y}, point{p.right, y + 1/p.scale}, ink)
	p.text(p.left-10, y+3.5, 7, 1, graphFaint, axisLabel(amount))
}

// axisLabel is what is written next to an amount's line. Amounts below 0 are
// those of downloads, which are drawn downwards.
func axisLabel(amount float64) string {
	if amount == 0 {
		return "0"
	}
	return graphAmount(math.Abs(amount))
}

// write writes text around x, but between left and right, over what is there.
func (p panel) write(x, y float64, ink color.RGBA, text string) {
	half := textWidth(7, text) / 2
	x = min(max(x, p.left+half), p.right-half)
	p.rectangle(point{x - half - 3, y - 9}, point{x + half + 3, y + 2}, graphSurface)
	p.text(x, y, 7, 0.5, ink, text)
}

// drawGraph draws what was transferred, uploads up and downloads down from one
// line, and below it how much space was free, where that is known.
func drawGraph(columns []graphColumn, title string) ([]byte, error) {
	const (
		top, bottom           = 86.0, 336.0
		spaceTop, spaceBottom = 408.0, 498.0
		// room is left for the largest amounts to be written.
		room = 16.0
	)
	var most graphColumn
	var up, down uint64
	spaces := 0
	for _, column := range columns {
		most.up, most.down, most.free = max(most.up, column.up), max(most.down, column.down), max(most.free, column.free)
		up, down = up+column.up, down+column.down
		if column.free > 0 {
			spaces++
		}
	}
	height := bottom + 40
	if spaces > 1 {
		height = spaceBottom + 24
	}
	c := newCanvas(graphWidth, height, graphScale, graphSurface)
	c.text(graphMargin, 38, 11, 0, graphInk, title)
	legend := float64(graphMargin)
	for _, series := range []struct {
		ink  color.RGBA
		name string
	}{{graphUpload, "Uploaded " + formatBytes(up)}, {graphDownload, "Downloaded " + formatBytes(down)}} {
		c.column(legend, legend+9, 62, 53, 2, series.ink)
		c.text(legend+16, 61.5, 8, 0, graphFaint, series.name)
		legend += 16 + textWidth(8, series.name) + 28
	}

	// Sums of large amounts, as a damaged state file may hold, fit a float64.
	span := max(float64(most.up)+float64(most.down), 1)
	step := graphStep(span, 4)
	upLines, downLines := graphLines(step, float64(most.up)), graphLines(step, float64(most.down))
	freeLines := graphLines(graphStep(max(float64(most.free), 1), 2), float64(most.free))
	left := 0.0
	for _, amount := range slices.Concat(upLines, downLines, freeLines) {
		left = max(left, textWidth(7, axisLabel(amount)))
	}
	left += graphMargin + 10
	traffic := panel{canvas: c, left: left, right: graphWidth - graphMargin, perByte: (bottom - top - 2*room) / span}
	traffic.zero = top + room + float64(most.up)*traffic.perByte
	traffic.gridline(0)
	for _, amount := range upLines {
		traffic.gridline(amount)
	}
	for _, amount := range downLines {
		traffic.gridline(-amount)
	}

	slot := (traffic.right - traffic.left) / float64(len(columns))
	width := min(slot-min(2, slot/3), 24)
	middle := func(i int) float64 { return traffic.left + (float64(i)+0.5)*slot }
	// The columns stand a little off the line, which so parts the colors, and
	// however little an amount is, it shows.
	const off, least = 0.75, 1
	bar := func(i int, amount float64, ink color.RGBA) {
		if amount != 0 {
			base, height := traffic.zero-math.Copysign(off, amount), max(math.Abs(amount)*traffic.perByte, least)
			traffic.column(middle(i)-width/2, middle(i)+width/2, base, base-math.Copysign(height, amount), 4, ink)
		}
	}
	highest, lowest := -1, -1
	for i, column := range columns {
		bar(i, float64(column.up), graphUpload)
		bar(i, -float64(column.down), graphDownload)
		if highest < 0 && column.up == most.up && most.up > 0 {
			highest = i
		}
		if lowest < 0 && column.down == most.down && most.down > 0 {
			lowest = i
		}
	}
	if highest >= 0 {
		traffic.write(middle(highest), traffic.at(float64(most.up))-off-5, graphInk, formatBytes(most.up))
	}
	if lowest >= 0 {
		traffic.write(middle(lowest), traffic.at(-float64(most.down))+off+12, graphInk, formatBytes(most.down))
	}
	// Dates from the last one back, as many as fit.
	for i := len(columns) - 1; i >= 0; i -= int(math.Ceil(60 / slot)) {
		traffic.write(middle(i), bottom+18, graphFaint, columns[i].from.Format("2 Jan"))
	}

	if spaces > 1 {
		heading := "Free space"
		if now := columns[len(columns)-1].free; now > 0 {
			heading += " " + formatBytes(now)
		}
		c.text(graphMargin, spaceTop-18, 8, 0, graphFaint, heading)
		space := panel{canvas: c, left: traffic.left, right: traffic.right, zero: spaceBottom, perByte: (spaceBottom - spaceTop) / float64(most.free)}
		space.gridline(0)
		for _, amount := range freeLines {
			space.gridline(amount)
		}
		var line []point
		for i, column := range columns {
			if column.free > 0 {
				line = append(line, point{middle(i), space.at(float64(column.free))})
			}
			// The line has gaps where the space is not known.
			if len(line) > 0 && (column.free == 0 || i == len(columns)-1) {
				space.area(line, spaceBottom, graphSpace, 0.12)
				space.lines(graphSpace, 2, line)
				if column.free > 0 {
					end := line[len(line)-1:]
					space.lines(graphSurface, 12, end)
					space.lines(graphSpace, 8, end)
				}
				line = nil
			}
		}
	}
	var picture bytes.Buffer
	if err := png.Encode(&picture, c); err != nil {
		return nil, err
	}
	return picture.Bytes(), nil
}

// daysArgument reads the number of days a command is given, or returns usual
// for none, and 0 for what is no such number.
func daysArgument(arguments []string, usual int) int {
	if len(arguments) == 0 {
		return usual
	}
	count, err := strconv.Atoi(arguments[0])
	if err != nil || count < 1 || len(arguments) > 1 {
		return 0
	}
	return count
}

// graph answers /graph [DAYS] with a picture of what /traffic counts, and of
// the free space.
func (a *application) graph(ctx context.Context, chatID int64, arguments []string) {
	count := daysArgument(arguments, defaultGraphDays)
	if count == 0 {
		a.send(ctx, chatID, fmt.Sprintf("graph: use graph, or graph DAYS, up to %d", maxTrafficDays))
		return
	}
	if err := a.postGraph(ctx, screenKey{chatID: chatID}, count); err != nil {
		a.send(ctx, chatID, "graph: "+plainError(err))
	}
}

// pressGraph sends a graph of as many days as arg says, or shows it in place
// of the one in the message whose button was pressed.
func (a *application) pressGraph(ctx context.Context, key screenKey, inPlace bool, arg string) (string, bool) {
	count := daysArgument([]string{arg}, 0)
	if count == 0 {
		return "This button no longer applies.", true
	}
	if !inPlace {
		key.messageID = 0
	}
	if err := a.postGraph(ctx, key, count); err != nil {
		return "graph: " + plainError(err), true
	}
	return "", false
}

// graphButton is a button that sends a graph.
func graphButton() []models.InlineKeyboardButton {
	return []models.InlineKeyboardButton{button("📊 Graph", "gh:"+strconv.Itoa(defaultGraphDays))}
}

// rangeButtons offer graphs of other times than count days, as far as days
// were counted.
func rangeButtons(counted, count int) *models.InlineKeyboardMarkup {
	var row []models.InlineKeyboardButton
	for i, period := range graphRanges {
		if i > 0 && graphRanges[i-1].days >= counted {
			break // the one before it shows them all
		}
		name := period.name
		if period.days == count {
			name = "· " + name + " ·"
		}
		row = append(row, button(name, "gh:"+strconv.Itoa(period.days)))
	}
	if len(row) < 2 {
		return nil
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{row}}
}

// postGraph draws the last count days, and sends the picture to key's chat, or
// puts it into key's message, when it has one.
func (a *application) postGraph(ctx context.Context, key screenKey, count int) error {
	now := a.clock()
	days, space, note := a.trafficNow(ctx, now)
	if len(days) == 0 {
		return errors.New("nothing is counted yet" + note)
	}
	columns, title := graphColumns(days, now, count)
	picture, err := drawGraph(columns, title)
	if err != nil {
		return err
	}
	var up, down uint64
	for _, column := range columns {
		up, down = up+column.up, down+column.down
	}
	caption := strings.TrimSpace(title + ": " + formatTraffic(up, down) + space + note)
	first, _ := time.ParseInLocation(time.DateOnly, days[0].Day, now.Location())
	keyboard := rangeButtons(int(now.Sub(first).Hours()/24)+1, count)
	const name = "traffic.png"
	if key.messageID != 0 {
		return a.editPhoto(ctx, key, name, picture, caption, keyboard)
	}
	return a.sendPhoto(ctx, key.chatID, name, picture, caption, keyboard)
}

func (a *application) sendPhoto(ctx context.Context, chatID int64, name string, picture []byte, caption string, keyboard *models.InlineKeyboardMarkup) error {
	ctx = toSay(ctx)
	_, err := a.post(ctx, chatID, func(chatID int64, thread int) error {
		params := &telegram.SendPhotoParams{
			ChatID:          chatID,
			MessageThreadID: thread,
			Photo:           &models.InputFileUpload{Filename: name, Data: bytes.NewReader(picture)},
			Caption:         caption,
		}
		if keyboard != nil {
			params.ReplyMarkup = keyboard
		}
		_, err := a.bot.SendPhoto(ctx, params)
		return err
	})
	if err != nil {
		a.logger.Printf("[ERROR] Send photo: %s", err)
	}
	return err
}

// editPhoto puts another picture into a message that has one.
func (a *application) editPhoto(ctx context.Context, key screenKey, name string, picture []byte, caption string, keyboard *models.InlineKeyboardMarkup) error {
	ctx = toSay(ctx)
	err := a.retryTelegram(ctx, func() error {
		params := &telegram.EditMessageMediaParams{
			ChatID:    key.chatID,
			MessageID: key.messageID,
			Media:     &models.InputMediaPhoto{Media: "attach://" + name, MediaAttachment: bytes.NewReader(picture), Caption: caption},
		}
		if keyboard != nil {
			params.ReplyMarkup = keyboard
		}
		_, err := a.bot.EditMessageMedia(ctx, params)
		return err
	})
	if err == nil || strings.Contains(err.Error(), "message is not modified") {
		return nil
	}
	err = a.redactError(err)
	a.logger.Printf("[ERROR] Edit photo: %s", err)
	return err
}
