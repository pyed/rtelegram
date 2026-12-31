package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// /traffic shows what each of the last days transferred, whether or not a
// chat has a digest: what came before counting began is left out, and a day
// rtelegram did not run is not called an idle one.
func TestTrafficShowsEachDay(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, seedingTorrents(1))
	ctx := context.Background()
	look := func(at time.Time, up, down uint64) {
		transferred(rtorrentFake, 0, up<<30, down<<30)
		app.checkDigest(ctx, at)
	}
	look(day(1, 10, 0), 5, 1)
	look(day(1, 23, 50), 6, 1)
	look(day(2, 12, 0), 10, 3)
	look(day(4, 9, 0), 12, 3)
	app.now = func() time.Time { return day(4, 12, 0) }
	transferred(rtorrentFake, 0, 13<<30, 3<<30) // since the last check

	want := "📈 Traffic, counted since 1 Oct 2026\n" +
		"Sun 4 Oct ▓▓▓▓▓░░░░░ ↑ 3.0 GiB ↓ 0 B\n" +
		"Sat 3 Oct: not counted\n" +
		"Fri 2 Oct ▓▓▓▓▓▓▓▓▓▓ ↑ 4.0 GiB ↓ 2.0 GiB\n" +
		"Thu 1 Oct ▓▓░░░░░░░░ ↑ 1.0 GiB ↓ 0 B\n\n" +
		"In these 3 days: ↑ 8.0 GiB ↓ 2.0 GiB\nA day: ↑ 2.7 GiB ↓ 682.7 MiB\n\n" +
		"October 2026: ↑ 8.0 GiB ↓ 2.0 GiB"
	if got := lastSentText(t, telegramFake, app, "traffic"); got != want {
		t.Errorf("traffic = %q\nwant %q", got, want)
	}
	if got := lastSentText(t, telegramFake, app, "traffic 1"); strings.Contains(got, "3 Oct") || strings.Contains(got, "A day") ||
		!strings.Contains(got, "\nSun 4 Oct ▓▓▓▓▓▓▓▓▓▓ ↑ 3.0 GiB ↓ 0 B\n\nOctober 2026: ") {
		t.Errorf("traffic 1 = %q", got)
	}
	for _, text := range []string{"traffic 0", "traffic -3", "traffic week", "traffic 3 days"} {
		if got := lastSentText(t, telegramFake, app, text); got != "traffic: use traffic, or traffic DAYS, up to 400" {
			t.Errorf("%s = %q", text, got)
		}
	}
}

func TestTrafficAddsUpMonths(t *testing.T) {
	var days []dayTraffic
	// Out of order, as when the clock is set back.
	for _, day := range []string{"2026-10-02", "2025-12-31", "2026-09-30", "2026-10-01", "2026-10-02", "2024-01-05"} {
		days = addTraffic(days, day, 1<<20, 2<<20)
	}
	got := renderTraffic(days, day(2, 9, 0), 2)
	for _, want := range []string{
		"counted since 5 Jan 2024\n",
		"\nFri 2 Oct ▓▓▓▓▓▓▓▓▓▓ ↑ 2.0 MiB ↓ 4.0 MiB\nThu 1 Oct ▓▓▓▓▓░░░░░ ↑ 1.0 MiB ↓ 2.0 MiB\n",
		"\n\nOctober 2026: ↑ 3.0 MiB ↓ 6.0 MiB\nSeptember 2026: ↑ 1.0 MiB ↓ 2.0 MiB\nDecember 2025: ↑ 1.0 MiB ↓ 2.0 MiB\nJanuary 2024: ↑ 1.0 MiB ↓ 2.0 MiB",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("traffic = %q, lacks %q", got, want)
		}
	}

	first := day(1, 0, 0)
	days = nil
	for i := range maxTrafficDays + 30 {
		days = addTraffic(days, first.AddDate(0, 0, i).Format(time.DateOnly), uint64(i), 0)
	}
	if len(days) != maxTrafficDays || days[0].Up != 30 || days[len(days)-1].Up != maxTrafficDays+29 {
		t.Fatalf("kept %d days, %+v to %+v, want the last %d", len(days), days[0], days[len(days)-1], maxTrafficDays)
	}
	if got := renderTraffic(days, first.AddDate(0, 0, maxTrafficDays+29), 1); strings.Count(got, ": ↑ ") != maxTrafficMonths {
		t.Errorf("traffic of %d days = %q, want its last %d months", len(days), got, maxTrafficMonths)
	}
}

// Where clocks go forward at midnight, a day has no midnight, and is neither
// skipped nor shown twice.
func TestTrafficAcrossClockChanges(t *testing.T) {
	cairo, err := time.LoadLocation("Africa/Cairo")
	if err != nil {
		t.Fatal(err)
	}
	var days []dayTraffic
	for _, day := range []string{"2026-04-23", "2026-04-24", "2026-04-25"} {
		days = addTraffic(days, day, 1<<20, 0)
	}
	got := renderTraffic(days, time.Date(2026, 4, 25, 0, 30, 0, 0, cairo), 3)
	for _, day := range []string{"Sat 25 Apr", "Fri 24 Apr", "Thu 23 Apr"} {
		if strings.Count(got, "\n"+day+" ") != 1 {
			t.Errorf("traffic = %q, want %s once", got, day)
		}
	}
}

// Without a digest, counting costs rTorrent a request every ten minutes at
// most, and none while the watcher fetches lists.
func TestTrafficIsCountedSparinglyWithoutDigests(t *testing.T) {
	app, _, rtorrentFake := buttonApp(t, seedingTorrents(2))
	ctx := context.Background()
	lists := func() int { return rtorrentFake.countCalls("d.multicall2") }
	for minute := range 31 {
		app.checkDigest(ctx, day(1, 10, minute))
	}
	if asked := lists(); asked != 4 {
		t.Errorf("half an hour without digests took %d lists, want one every ten minutes", asked)
	}

	transferred(rtorrentFake, 0, 1<<30, 0)
	time.Sleep(20 * time.Millisecond) // the clock moves in steps on Windows
	if _, err := app.relist(ctx); err != nil {
		t.Fatal(err)
	}
	before := lists()
	app.checkDigest(ctx, day(1, 10, 31))
	app.state.read(func(data *stateData) {
		if len(data.Days) != 1 || data.Days[0].Up != 1<<30 {
			t.Errorf("days = %+v, want what the watcher's list shows", data.Days)
		}
	})
	if asked := lists() - before; asked != 0 {
		t.Errorf("counting from the watcher's list took %d lists of its own", asked)
	}
}

// The state is saved only when there was traffic, so that an idle night does
// not keep a NAS's disks awake.
func TestTrafficIsSavedOnlyWhenItGrows(t *testing.T) {
	app, _, rtorrentFake := buttonApp(t, seedingTorrents(1))
	path := filepath.Join(t.TempDir(), "state.json")
	app.state = &state{path: path}
	ctx := context.Background()
	saved := func(at time.Time) bool {
		t.Helper()
		os.Remove(path)
		app.checkDigest(ctx, at)
		_, err := os.Stat(path)
		return err == nil
	}
	if !saved(day(1, 1, 0)) {
		t.Error("the first look was not saved")
	}
	if saved(day(1, 1, 10)) || saved(day(1, 5, 0)) {
		t.Error("an idle night was saved")
	}
	transferred(rtorrentFake, 0, 1<<20, 0)
	if !saved(day(1, 5, 10)) {
		t.Error("traffic was not saved")
	}
	// What cannot be saved now is saved later, even if nothing more comes.
	var logs strings.Builder
	app.logger = log.New(&logs, "", 0)
	app.state.path = filepath.Join(path, "state.json") // under a file
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	transferred(rtorrentFake, 0, 2<<20, 0)
	app.checkDigest(ctx, day(1, 5, 20))
	if !strings.Contains(logs.String(), "save the traffic count") {
		t.Fatalf("log = %q, want the failure to save", logs.String())
	}
	app.state.path, app.logger = path, log.New(io.Discard, "", 0)
	if !saved(day(1, 5, 30)) {
		t.Error("traffic that could not be saved was forgotten")
	}
}

// While rTorrent is down, /traffic shows what it has, and the log says so
// once, not every minute.
func TestTrafficWhileRtorrentIsDown(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, seedingTorrents(1))
	var logs strings.Builder
	app.logger = log.New(&logs, "", 0)
	ctx := context.Background()
	app.now = func() time.Time { return day(1, 10, 20) }
	if got := lastSentText(t, telegramFake, app, "traffic"); !strings.HasPrefix(got, "📈 Traffic, counted since 1 Oct 2026\nThu 1 Oct ░░░░░░░░░░ ↑ 0 B ↓ 0 B\n") {
		t.Errorf("before any traffic = %q", got)
	}
	down, err := rtapi.NewClient("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	app.rtorrent = down
	for minute := range 20 {
		app.checkDigest(ctx, day(1, 10, 31+minute))
	}
	if strings.Count(logs.String(), "[ERROR] count traffic: ") != 1 {
		t.Errorf("log = %q, want one line", logs.String())
	}
	if got := lastSentText(t, telegramFake, app, "traffic"); !strings.Contains(got, "↑ 0 B") ||
		!strings.Contains(got, "\n\nThis does not include the last few minutes: rTorrent is not answering: ") {
		t.Errorf("while rTorrent is down = %q", got)
	}
	app.state.change(func(data *stateData) { data.Days = nil })
	if got := lastSentText(t, telegramFake, app, "traffic"); !strings.HasPrefix(got, "traffic: nothing is counted yet\n\n") {
		t.Errorf("without a count = %q", got)
	}
}

func TestTrafficBar(t *testing.T) {
	for _, test := range []struct {
		amount, most uint64
		filled       int
	}{{0, 0, 0}, {0, 10, 0}, {1, 100, 0}, {5, 100, 1}, {50, 100, 5}, {100, 100, 10}, {1 << 62, 1 << 62, 10}} {
		want := strings.Repeat("▓", test.filled) + strings.Repeat("░", 10-test.filled)
		if got := trafficBar(test.amount, test.most); got != want {
			t.Errorf("trafficBar(%d, %d) = %s, want %s", test.amount, test.most, got, want)
		}
	}
}

// Counting for the history alone goes through the digest's check, so a clock
// that jumps back does not stop it for long.
func TestTrafficIsDueAfterTheClockJumpsBack(t *testing.T) {
	app, _, _ := buttonApp(t, seedingTorrents(1))
	app.checkDigest(context.Background(), day(20, 10, 0))
	for _, test := range []struct {
		at  time.Time
		due bool
	}{{day(20, 10, 5), false}, {day(20, 10, 10), true}, {day(1, 10, 0), true}} {
		if got := app.trafficDue(test.at); got != test.due {
			t.Errorf("due at %s = %v, want %v", fmt.Sprint(test.at), got, test.due)
		}
	}
}
