package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

func TestFormatSpan(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                                       "0s",
		-time.Minute:                            "0s", // a clock that was set back
		999 * time.Millisecond:                  "0s",
		42 * time.Second:                        "42s",
		90 * time.Second:                        "1m30s",
		time.Hour:                               "1h",
		time.Hour + 59*time.Second:              "1h",
		2*time.Hour + 5*time.Minute:             "2h5m",
		26 * time.Hour:                          "1d2h",
		9*oneDay + 23*time.Hour + 5*time.Minute: "9d23h",
		10*oneDay + 23*time.Hour:                "10d",
		400 * oneDay:                            "400d",
	} {
		if got := formatSpan(d); got != want {
			t.Errorf("formatSpan(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestFormatETA(t *testing.T) {
	for _, test := range []struct {
		torrent rtapi.Torrent
		want    string
	}{
		{rtapi.Torrent{Size: 10, Completed: 10}, "done"},
		{rtapi.Torrent{Size: 10, Completed: 5, Partial: true}, "done"},
		{rtapi.Torrent{Size: 10, Completed: 5}, "unknown"},
		{rtapi.Torrent{}, "unknown"},
		{rtapi.Torrent{Size: 10, Completed: 5, ETA: 3700}, "1h1m"},
		{rtapi.Torrent{Size: 10, Completed: 5, ETA: 365 * 86400}, "365d"},
		{rtapi.Torrent{Size: 10, Completed: 5, ETA: 365*86400 + 1}, "over a year"},
		// More seconds than a time.Duration holds.
		{rtapi.Torrent{Size: 10, Completed: 5, ETA: 1 << 62}, "over a year"},
	} {
		if got := formatETA(&test.torrent); got != test.want {
			t.Errorf("formatETA(%+v) = %q, want %q", test.torrent, got, test.want)
		}
	}
}

func TestFormatDownload(t *testing.T) {
	for _, test := range []struct {
		torrent rtapi.Torrent
		want    string
	}{
		{rtapi.Torrent{Name: "moving", Completed: 3 << 20, Left: 7 << 20, Size: 10 << 20, DownRate: 1 << 20, ETA: 7}, "▓▓▓░░░░░░░ 30.0% of 10.0 MiB · ↓ 1.0 MiB/s · 7s left"},
		{rtapi.Torrent{Name: "stalled", Completed: 0, Left: 10 << 20, Size: 10 << 20}, "░░░░░░░░░░ 0.0% of 10.0 MiB · ↓ 0 B/s · not moving"},
		// Almost there is not there.
		{rtapi.Torrent{Name: "last piece", Completed: 999, Left: 1, Size: 1000, DownRate: 1, ETA: 1}, "▓▓▓▓▓▓▓▓▓░ 99.9% of 1000 B · ↓ 1 B/s · 1s left"},
		// What it skips is left out.
		{rtapi.Torrent{Name: "some files", Completed: 1 << 20, Left: 1 << 20, Size: 10 << 20}, "▓▓▓▓▓░░░░░ 50.0% of 2.0 MiB · ↓ 0 B/s · not moving"},
		{rtapi.Torrent{Name: "unknown size"}, "░░░░░░░░░░ 0.0% of 0 B · ↓ 0 B/s · not moving"},
		// A magnet link's torrent, until peers send its metadata.
		{rtapi.Torrent{Name: strings.Repeat("A", 40) + ".meta", Left: 1, Size: 1}, "Fetching its details from peers"},
	} {
		if got := formatDownload(&test.torrent); got != test.want {
			t.Errorf("%s = %q, want %q", test.torrent.Name, got, test.want)
		}
	}
}

// rTorrent calls a torrent leeching for as long as it lacks files it was told
// to skip; it seeds what it has.
func TestATorrentWithSkippedFilesIsShownSeeding(t *testing.T) {
	torrents := rtapi.Torrents{
		{Name: "whole", Hash: strings.Repeat("A", 40), State: rtapi.Leeching, Size: 100, Completed: 40},
		{Name: "some files", Hash: strings.Repeat("B", 40), State: rtapi.Leeching, Partial: true, Size: 100, Completed: 40},
	}
	app, telegramFake, _ := buttonApp(t, torrents)
	for text, want := range map[string]string{
		"down":             "<aaa> whole\n▓▓▓▓░░░░░░ 40.0% of 100 B · ↓ 0 B/s · not moving\n\n",
		"seeding":          "<bbb> some files\n",
		"search is:seed":   "search: is:seed: a torrent is active, checking, complete, downloading, error, finished, private, seeding, stopped, unfinished, unregistered",
		"head":             "<aaa> whole\nLeeching 40 B (40.0%) ↓ 0 B ↑ 0 B R: 0.00\n\n<bbb> some files\nSeeding 40 B (40.0%) ↓ 0 B ↑ 0 B R: 0.00\n\n",
		"count":            "Leeching: 1\nSeeding: 1\nComplete: 0\nStopped: 0\nHashing: 0\nError: 0\n\nTotal: 2",
		"search is:active": "No matches",
	} {
		if got := lastSentText(t, telegramFake, app, text); got != want {
			t.Errorf("%s = %q, want %q", text, got, want)
		}
	}
	// Its card has no progress bar, and says what it leaves out.
	if got := lastSentText(t, telegramFake, app, "info b"); !strings.HasPrefix(got, "some files\nSeeding 40 B of 100 B (40.0%)") ||
		!strings.Contains(got, "\nSkipping 60 B of its files\n") || strings.Contains(got, "ETA") || strings.Contains(got, "░") {
		t.Errorf("card of a torrent with skipped files = %q", got)
	}
	if stateOf(&rtapi.Torrent{State: rtapi.Stopped, Partial: true}) != rtapi.Stopped {
		t.Error("a stopped torrent with skipped files is not shown stopped")
	}
}

func TestCardsSayAllThereIsToSay(t *testing.T) {
	finished := time.Now().Add(-(3*oneDay + 4*time.Hour + time.Minute))
	torrent := &rtapi.Torrent{
		Name: "show", Hash: "ABCDEF0123", State: rtapi.Leeching, Size: 100 << 20, Completed: 25 << 20, Left: 25 << 20, Percent: "25.0%",
		DownRate: 1 << 20, UpRate: 512, Ratio: 0.5, UpTotal: 12 << 20, ETA: 3700, Peers: 12, Seeds: 3,
		Started: uint64(unix(day(1, 10, 0))), Finished: uint64(finished.Unix()), TrackerCount: 3,
		Directory: "/downloads/tv/show", MultiFile: true, Label: "TV%20Shows", Message: "Tracker: [Timeout was reached]",
	}
	want := "show\nLeeching 25.0 MiB of 100.0 MiB (25.0%) ↓ 1.0 MiB ↑ 512 B R: 0.50 UP: 12.0 MiB\n" +
		"▓▓▓▓▓░░░░░ 25.0 MiB left, ETA: 1h1m\n" +
		"Skipping 50.0 MiB of its files\n" +
		"Peers: 12 connected, 3 of them seeds\n" +
		"Added: " + timeFromUnix(torrent.Started) + "\n" +
		"Finished: " + timeFromUnix(torrent.Finished) + ", 3d4h ago\n" +
		"Tracker: unknown, the first of 3\n" +
		"Folder: /downloads/tv\n" +
		"Label: TV Shows\n" +
		"Hash: abcdef0123\n" +
		"Tracker: [Timeout was reached]"
	if got := formatTorrentInfo(torrent); got != want {
		t.Errorf("card = %q\nwant   %q", got, want)
	}
	// A single file is in the folder itself.
	torrent.MultiFile = false
	if got := formatTorrentInfo(torrent); !strings.Contains(got, "\nFolder: /downloads/tv/show\n") {
		t.Errorf("card of a single file = %q", got)
	}
	// A message can be a whole web page.
	torrent.Message = strings.Repeat("x", 5000)
	if got := formatTorrentInfo(torrent); telegramLength(got) > 1500 || !strings.HasSuffix(got, "x…") {
		t.Errorf("card with a long message is %d long", telegramLength(got))
	}

	// What says nothing is left out.
	bare := &rtapi.Torrent{Name: "bare", Hash: "0A", State: rtapi.Stopped, Size: 5, Completed: 5, Percent: "100.0%", TrackerCount: 1, Age: torrent.Started}
	if got, want := formatTorrentInfo(bare), "bare\nStopped 5 B (100.0%) ↓ 0 B ↑ 0 B R: 0.00 UP: 0 B\nAdded: "+timeFromUnix(torrent.Started)+"\nTracker: unknown\nHash: 0a"; got != want {
		t.Errorf("card with little to say = %q\nwant %q", got, want)
	}

	private := &rtapi.Torrent{Name: "gone", State: rtapi.Error, Private: true, TrackerCount: 1, Message: `Tracker: [Failure reason "Unregistered torrent"]`}
	if got := formatTorrentInfo(private); !strings.HasSuffix(got, "\nIts tracker no longer has it.") {
		t.Errorf("card of an unregistered torrent = %q", got)
	}
}

// A card says how the tracker answers, as far as that is known.
func TestCardsSayHowTheTrackerAnswers(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	at := func(ago time.Duration) uint64 { return uint64(now.Add(-ago).Unix()) }
	for _, test := range []struct {
		tracker rtapi.Tracker
		stopped bool
		want    string
	}{
		{rtapi.Tracker{Enabled: true}, false, ""},
		{rtapi.Tracker{Answered: at(time.Hour), Scraped: 1}, false, ", which is disabled"},
		{rtapi.Tracker{Enabled: true, Answered: at(12 * time.Minute), Next: at(-18 * time.Minute), Scraped: 1, Seeders: 34, Leechers: 1}, false,
			"\nAnnounced: 12m ago, next in 18m\nSwarm: 34 seeds, 1 leecher"},
		{rtapi.Tracker{Enabled: true, Answered: at(3 * time.Hour), Failures: 4, Next: at(-5 * time.Minute)}, false, "\nAnnounced: 3h ago, 4 failures since, next in 5m"},
		{rtapi.Tracker{Enabled: true, Failures: 1, Busy: true, Next: at(-time.Minute)}, false, "\nAnnounced: 1 failure, again now"},
		// When it is next due says nothing about a torrent that does not run, nor
		// when that has passed.
		{rtapi.Tracker{Enabled: true, Answered: at(oneDay), Next: at(-time.Minute)}, true, "\nAnnounced: 1d ago"},
		{rtapi.Tracker{Enabled: true, Answered: at(oneDay), Next: at(time.Minute)}, false, "\nAnnounced: 1d ago"},
	} {
		if got := announcedText(&rtapi.Torrent{Active: !test.stopped, MainTracker: &test.tracker}, now); got != test.want {
			t.Errorf("with %+v: %q, want %q", test.tracker, got, test.want)
		}
	}
	card := formatTorrentInfo(&rtapi.Torrent{Active: true, MainTracker: &rtapi.Tracker{Enabled: true, Scraped: 1}, TrackerCount: 2})
	if !strings.Contains(card, "\nTracker: unknown, the first of 2\nSwarm: 0 seeds, 0 leechers\n") {
		t.Errorf("card = %q", card)
	}
}

// The lines of /head and the like say how long a download takes, also while
// its tracker reports an error.
func TestLinesSayHowLongIsLeft(t *testing.T) {
	for state, want := range map[string]string{
		rtapi.Leeching: "<abc> show\nLeeching 5 B (50.0%) ↓ 1 B ↑ 0 B R: 0.00 ETA: 5s",
		rtapi.Error:    "<abc> show\nError 5 B (50.0%) ↓ 1 B ↑ 0 B R: 0.00 ETA: 5s",
	} {
		torrent := &rtapi.Torrent{Name: "show", State: state, Size: 10, Completed: 5, Left: 5, DownRate: 1, ETA: 5, Percent: "50.0%"}
		if got := formatTorrent(torrent, "abc"); got != want {
			t.Errorf("%s: %q, want %q", state, got, want)
		}
		torrent.DownRate, torrent.ETA = 0, 0
		if got := formatTorrent(torrent, "abc"); strings.Contains(got, "ETA") {
			t.Errorf("%s, not moving: %q", state, got)
		}
	}
}

func TestCutting(t *testing.T) {
	for _, test := range []struct {
		text  string
		limit int
		cut   string
		start string
	}{
		{"short", 5, "short", "short"},
		{"longer", 5, "long…", "…ger"},
		{"😀😀😀", 6, "😀😀😀", "😀😀😀"},
		// An emoji is two units long, and is not cut in half.
		{"😀😀😀", 5, "😀😀…", "…😀😀"},
		{"😀😀😀", 4, "😀…", "…😀"},
		{"", 3, "", ""},
	} {
		if got := cutText(test.text, test.limit); got != test.cut || telegramLength(got) > test.limit {
			t.Errorf("cutText(%q, %d) = %q, want %q", test.text, test.limit, got, test.cut)
		}
		if got := cutStart(test.text, test.limit); got != test.start || telegramLength(got) > test.limit {
			t.Errorf("cutStart(%q, %d) = %q, want %q", test.text, test.limit, got, test.start)
		}
	}
}

func TestCuttingLeavesTheTorrents(t *testing.T) {
	torrent := &rtapi.Torrent{Name: strings.Repeat("x", 500), Message: strings.Repeat("y", 500), Size: 7}
	cut := cutLong(rtapi.Torrents{torrent})[0]
	if telegramLength(cut.Name) != maxCutName || telegramLength(cut.Message) != maxCutMessage || cut.Size != 7 {
		t.Errorf("cut to %d and %d units", telegramLength(cut.Name), telegramLength(cut.Message))
	}
	if len(torrent.Name) != 500 || len(torrent.Message) != 500 {
		t.Error("cutting for a page cut the torrent itself")
	}
}

// A page of a list keeps its buttons however long the names on it are: they
// are cut only when the page would not fit a message.
func TestPagesOfLongNamesFitAMessage(t *testing.T) {
	var torrents rtapi.Torrents
	for i := range listPageSize + 1 {
		torrents = append(torrents, &rtapi.Torrent{
			Name: fmt.Sprintf("%02d %s", i, strings.Repeat("😀", 250)), Hash: hashOf(fmt.Sprint(i)), State: rtapi.Error,
			Message: "Tracker: [" + strings.Repeat("no ", 300) + "]",
		})
	}
	app, telegramFake, _ := buttonApp(t, torrents)
	for _, text := range []string{"list", "errors", "search 0", "latest 20"} {
		command(app, text)
		page := nextSent(t, telegramFake)
		if telegramLength(page.text) > maxTelegramMessage || len(page.buttons) < listPageSize || !strings.Contains(page.text, "Page 1 of 2, 11 torrents") {
			t.Errorf("%s: a page of %d units with %d rows of buttons: %q", text, telegramLength(page.text), len(page.buttons), page.text[:60])
		}
		if !strings.Contains(page.text, "> 00 😀") || !strings.Contains(page.text, "> 09 😀") || !strings.Contains(page.text, "😀…") {
			t.Errorf("%s does not name every torrent of its page", text)
		}
	}

	// Names are whole while they fit.
	fits := rtapi.Torrents{{Name: strings.Repeat("x", 250), Hash: hashOf("x"), State: rtapi.Seeding}}
	app, telegramFake, _ = buttonApp(t, fits)
	if got := lastSentText(t, telegramFake, app, "list"); !strings.Contains(got, fits[0].Name) {
		t.Errorf("a name that fits was cut: %q", got)
	}
}

// The files screen cuts long paths at their start: the end tells them apart.
func TestLongFilePathsKeepTheirEnds(t *testing.T) {
	torrent := &rtapi.Torrent{Name: "deep" + strings.Repeat(" and long", 400), Hash: hashOf("deep"), State: rtapi.Seeding, Size: 10, Completed: 10}
	files := make([]rtapi.File, filesPageSize)
	for i := range files {
		files[i] = rtapi.File{Index: i, Path: strings.Repeat("folder/", 200) + fmt.Sprintf("episode %d.mkv", i), Size: 1, Chunks: 1, CompletedChunks: 1, Priority: rtapi.FileNormal}
	}
	app, telegramFake, _ := fileApp(t, "", torrent, files)
	command(app, "files "+torrent.Hash)
	page := nextSent(t, telegramFake)
	if telegramLength(page.text) > maxTelegramMessage || len(page.buttons) == 0 || !strings.Contains(page.text, "\n10. ✅ …") || !strings.Contains(page.text, "folder/episode 9.mkv\n") {
		t.Errorf("files page = %d units, %d rows of buttons, %q", telegramLength(page.text), len(page.buttons), page.text[:80])
	}
	press(app, master, page.messageID, "fo:3")
	if card := lastEdit(t, telegramFake); telegramLength(card.text) > maxTelegramMessage || !strings.HasPrefix(card.text, "…") || !strings.Contains(card.text, "folder/episode 3.mkv\nFile 4 of 10") {
		t.Errorf("file card = %q", card.text)
	}
}

// A torrent that has every file it was told to download is no download: it
// does not stall, and tells where data goes only when nothing downloads.
func TestATorrentWithSkippedFilesIsNoDownload(t *testing.T) {
	partial := &rtapi.Torrent{Name: "some files", Hash: hashOf("some"), State: rtapi.Leeching, Partial: true, Size: 100, Completed: 40}
	download := &rtapi.Torrent{Name: "whole", Hash: hashOf("whole"), State: rtapi.Leeching, Size: 100, Completed: 40}
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{partial, download})
	app.stallAfter, app.lowDisk = 30*time.Minute, 1<<30
	subscribe(t, app, 111, eventStalled, eventDisk)
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = 1 << 40 })
	w := &watcher{}
	var stalled []string
	for _, minutes := range []int{0, 31, 62} {
		app.checkEvents(context.Background(), w, day(1, 10, minutes))
		stalled = append(stalled, drain(telegramFake)...)
	}
	if len(stalled) != 1 || !strings.HasPrefix(stalled[0], "🐢 Stalled: whole\n") {
		t.Errorf("stalled = %q", stalled)
	}
	asked := rtorrentFake.called("d.free_diskspace")
	if len(asked) != 3 || asked[0][0] != download.Hash {
		t.Errorf("with a download, free space is asked through %v", asked)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = f.torrents[:1] })
	app.checkEvents(context.Background(), w, day(1, 12, 0))
	if asked := rtorrentFake.called("d.free_diskspace")[3:]; len(asked) != 1 || asked[0][0] != partial.Hash {
		t.Errorf("without one, free space is asked through %v", asked)
	}
}
