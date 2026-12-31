package main

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseLimits(t *testing.T) {
	value := func(rate uint64) *uint64 { return &rate }
	tests := []struct {
		text     string
		down, up *uint64
	}{
		{"down 5M up 1M", value(5 << 20), value(1 << 20)},
		{"up 512K", nil, value(512 << 10)},
		{"d 0 u off", value(0), value(0)},
		{"DOWN unlimited", value(0), nil},
	}
	for _, test := range tests {
		down, up, err := parseLimits(strings.Fields(test.text))
		if err != nil || !equalRates(down, test.down) || !equalRates(up, test.up) {
			t.Errorf("parseLimits(%q) = %v, %v, %v", test.text, down, up, err)
		}
	}
	for _, text := range []string{"", "down", "sideways 5M", "down fast", "down 5M up"} {
		if _, _, err := parseLimits(strings.Fields(text)); err == nil {
			t.Errorf("parseLimits(%q) succeeded", text)
		}
	}
}

func equalRates(x, y *uint64) bool {
	return (x == nil && y == nil) || (x != nil && y != nil && *x == *y)
}

func TestInWindow(t *testing.T) {
	at := func(clock string) time.Time {
		parsed, _ := time.Parse("15:04", clock)
		return time.Date(2026, 10, 1, parsed.Hour(), parsed.Minute(), 0, 0, time.Local)
	}
	for _, test := range []struct {
		start, end, now string
		inside          bool
	}{
		{"23:00", "07:00", "22:59", false},
		{"23:00", "07:00", "23:00", true},
		{"23:00", "07:00", "03:00", true},
		{"23:00", "07:00", "07:00", false},
		{"09:00", "17:00", "12:30", true},
		{"09:00", "17:00", "08:59", false},
		{"09:00", "17:00", "17:00", false},
	} {
		if got := inWindow(test.start, test.end, at(test.now)); got != test.inside {
			t.Errorf("inWindow(%s-%s, %s) = %v", test.start, test.end, test.now, got)
		}
	}
}

func limitsOf(rtorrentFake *fakeRtorrent) [2]uint64 {
	var limits [2]uint64
	rtorrentFake.set(func(f *fakeRtorrent) { limits = f.limits })
	return limits
}

func TestLimitCommandSetsAndShows(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, nil)

	command(app, "limit")
	screen := nextSent(t, telegramFake)
	if !strings.HasPrefix(screen.text, "Speed limits\n↓ unlimited ↑ unlimited") || !hasButton(screen.buttons, "↓ 5M") || !hasButton(screen.buttons, "↑ 256K") {
		t.Fatalf("limit screen = %q %v", screen.text, buttonTexts(screen.buttons))
	}

	command(app, "limit down 5M up 1M")
	if got := nextSent(t, telegramFake).text; limitsOf(rtorrentFake) != [2]uint64{5 << 20, 1 << 20} || !strings.Contains(got, "↓ 5.0 MiB/s ↑ 1.0 MiB/s") {
		t.Fatalf("limits = %v, reply %q", limitsOf(rtorrentFake), got)
	}
	lastSentText(t, telegramFake, app, "limit up 512K")
	if limitsOf(rtorrentFake) != [2]uint64{5 << 20, 512 << 10} {
		t.Fatalf("setting up changed down: %v", limitsOf(rtorrentFake))
	}
	if got := lastSentText(t, telegramFake, app, "limit sideways 5M"); got != "limit: sideways is not down or up" {
		t.Fatalf("bad direction = %q", got)
	}

	press(app, master, screen.messageID, "lm:d:1048576")
	if limitsOf(rtorrentFake) != [2]uint64{1 << 20, 512 << 10} || !strings.Contains(lastEdit(t, telegramFake).text, "↓ 1.0 MiB/s") {
		t.Fatalf("after preset: %v", limitsOf(rtorrentFake))
	}
	press(app, master, screen.messageID, "lm:off")
	command(app, "limit off")
	if limitsOf(rtorrentFake) != [2]uint64{0, 0} {
		t.Fatalf("after removing limits: %v", limitsOf(rtorrentFake))
	}
}

// quietApp is an app whose clock reads clock, with limits of 10M down, 2M up.
func quietApp(t *testing.T, clock *time.Time) (*application, *fakeTelegram, *fakeRtorrent) {
	t.Helper()
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	app.now = func() time.Time { return *clock }
	rtorrentFake.set(func(f *fakeRtorrent) { f.limits = [2]uint64{10 << 20, 2 << 20} })
	return app, telegramFake, rtorrentFake
}

func at(hour, minute int) time.Time {
	return time.Date(2026, 10, 1, hour, minute, 0, 0, time.Local)
}

// limitBench is a bot whose clock moves on with its checks of the limits.
type limitBench struct {
	*testing.T
	app          *application
	telegramFake *fakeTelegram
	rtorrentFake *fakeRtorrent
	clock        time.Time
}

func newLimitBench(t *testing.T, hour, minute int) *limitBench {
	b := &limitBench{T: t, clock: at(hour, minute)}
	b.app, b.telegramFake, b.rtorrentFake = quietApp(t, &b.clock)
	return b
}

// say sends a command, and returns the reply.
func (b *limitBench) say(text string) string {
	b.Helper()
	return lastSentText(b.T, b.telegramFake, b.app, text)
}

// checks looks at the limits at a time after the last one, and fails unless
// rTorrent has these then, in MiB/s.
func (b *limitBench) checks(hour, minute int, down, up float64) {
	b.Helper()
	next := time.Date(b.clock.Year(), b.clock.Month(), b.clock.Day(), hour, minute, 0, 0, time.Local)
	if next.Before(b.clock) {
		next = next.AddDate(0, 0, 1)
	}
	b.clock = next
	b.app.checkLimits(context.Background(), b.clock)
	b.has(down, up)
}

func (b *limitBench) has(down, up float64) {
	b.Helper()
	if got := limitsOf(b.rtorrentFake); got != [2]uint64{uint64(down * (1 << 20)), uint64(up * (1 << 20))} {
		b.Fatalf("at %s the limits are %v, not %v and %v MiB/s", b.clock.Format("15:04"), got, down, up)
	}
}

// set has another client change rTorrent's limits, in MiB/s.
func (b *limitBench) set(down, up uint64) {
	b.rtorrentFake.set(func(f *fakeRtorrent) { f.limits = [2]uint64{down << 20, up << 20} })
}

// restart has rTorrent restart, with the limits of its rtorrent.rc, in MiB/s.
func (b *limitBench) restart(down, up uint64) {
	b.rtorrentFake.set(func(f *fakeRtorrent) { f.pid, f.limits = f.pid+1, [2]uint64{down << 20, up << 20} })
}

// settled fails if the bot holds a limit to go back to, or one for a while.
func (b *limitBench) settled() {
	b.Helper()
	if layers := b.app.limitLayers(); layers.held != (heldLimits{}) || layers.brief != [2]*briefLimit{} {
		b.Fatalf("at %s the bot still holds %+v", b.clock.Format("15:04"), layers)
	}
}

func TestQuietHoursApplyAndRestore(t *testing.T) {
	b := newLimitBench(t, 22, 30)
	if got := b.say("quiet 23:00-07:00 down 2M"); !strings.HasPrefix(got, "Quiet hours 23:00–07:00: ↓ 2.0 MiB/s\n") {
		t.Fatalf("reply = %q", got)
	}
	b.has(10, 2)
	b.checks(22, 59, 10, 2)
	b.settled()
	b.checks(23, 0, 2, 2)
	b.checks(3, 0, 2, 2)
	if got := b.app.quietSummary(); !strings.HasSuffix(got, "(on now)") {
		t.Fatalf("summary during quiet hours = %q", got)
	}
	b.checks(7, 0, 10, 2)
	b.settled()
	if got := b.app.quietSummary(); got != "Quiet hours 23:00–07:00: ↓ 2.0 MiB/s" {
		t.Fatalf("summary after quiet hours = %q", got)
	}
	b.checks(23, 0, 2, 2)
}

// Quiet hours change only the directions they have a limit for: what happens to
// the other one meanwhile stays.
func TestQuietHoursLeaveTheOtherDirectionAlone(t *testing.T) {
	b := newLimitBench(t, 22, 30)
	b.say("quiet 23:00-07:00 up 1M")
	b.checks(23, 0, 10, 1)
	b.set(5, 1)
	b.checks(3, 0, 5, 1)
	b.checks(7, 0, 5, 2)
}

// A limit set for good during quiet hours stands in place of theirs until they
// end, and stays after them, but not in the next ones.
func TestLimitSetDuringQuietHours(t *testing.T) {
	b := newLimitBench(t, 1, 0)
	b.say("quiet 23:00-07:00 down 2M up 1M")
	b.has(2, 1)
	if got := b.say("limit down 3M"); !strings.HasPrefix(got, "Speed limits\n↓ 3.0 MiB/s ↑ 1.0 MiB/s\n\nQuiet hours 23:00–07:00: ↓ 2.0 MiB/s ↑ 1.0 MiB/s (on now)") {
		t.Fatalf("reply = %q", got)
	}
	b.checks(1, 1, 3, 1)
	b.checks(7, 0, 3, 2)
	b.settled()
	b.checks(23, 0, 2, 1)
	b.say("limit down 4M up 5M") // both
	b.checks(23, 1, 4, 5)
	if got := b.app.quietSummary(); !strings.HasSuffix(got, "(on now)") {
		t.Fatalf("summary during quiet hours = %q", got)
	}
	// What was set for good is gone with a restart of rTorrent, and unlimited is
	// not what quiet hours are for.
	b.restart(0, 0)
	b.checks(2, 0, 2, 1)
	b.checks(7, 0, 0, 0)
	b.settled()

	// Also when a command is the first to see that it restarted.
	b.checks(23, 0, 2, 1)
	b.say("limit down 4M")
	b.restart(0, 0)
	b.say("limit up 5M")
	b.has(2, 5)
	b.checks(7, 0, 0, 5)
}

func TestChangingOrEndingQuietHoursWhileOn(t *testing.T) {
	b := newLimitBench(t, 1, 0)
	b.say("quiet 23:00-07:00 down 2M")
	b.say("quiet 23:00-07:00 down 1M up 128K")
	b.has(1, 0.125)
	b.say("limit down 7M")
	b.has(7, 0.125)
	b.say("quiet 23:00-07:00 down 1M") // which now is what counts
	b.has(1, 2)
	b.say("quiet 02:00-07:00 down 1M")
	b.has(7, 2)
	b.settled()
	b.checks(2, 0, 1, 2)
	if got := b.say("quiet off"); got != "Quiet hours are off." {
		t.Fatalf("quiet off = %q", got)
	}
	b.has(7, 2)
	b.settled()
	if got := b.say("quiet"); !strings.HasPrefix(got, "No quiet hours.") {
		t.Fatalf("quiet = %q", got)
	}
}

func TestQuietRejectsBadSchedules(t *testing.T) {
	b := newLimitBench(t, 12, 0)
	for _, text := range []string{
		"quiet 25:00-07:00 down 1M", "quiet 23:00-23:00 down 1M", "quiet 23:00-07:00", "quiet 2300 down 1M",
	} {
		if got := b.say(text); !strings.HasPrefix(got, "quiet: ") {
			t.Errorf("%s = %q", text, got)
		}
	}
	if quiet := b.app.limitLayers().quiet; quiet != nil {
		t.Fatalf("a bad schedule was saved: %+v", quiet)
	}
}

func TestLimitsForAWhile(t *testing.T) {
	b := newLimitBench(t, 12, 30)
	if got := b.say("limit down 2M for 2h"); !strings.HasPrefix(got, "Speed limits\n↓ 2.0 MiB/s ↑ 2.0 MiB/s\n⏳ ↓ 2.0 MiB/s until 14:30, then 10.0 MiB/s") {
		t.Fatalf("reply = %q", got)
	}
	b.has(2, 2)
	b.checks(13, 0, 2, 2)
	b.set(2, 3) // which nothing has to do with
	if got := b.say("limit up 1M until 15:00"); !strings.Contains(got, "\n⏳ ↓ 2.0 MiB/s until 14:30, then 10.0 MiB/s\n⏳ ↑ 1.0 MiB/s until 15:00, then 3.0 MiB/s") {
		t.Fatalf("reply = %q", got)
	}
	b.checks(14, 29, 2, 1)
	b.clock = b.clock.Add(90 * time.Second) // over, and not seen to yet
	if got := b.say("limit"); strings.Contains(got, "⏳ ↓") || !strings.Contains(got, "⏳ ↑") {
		t.Fatalf("after the first ended, the limits are %q", got)
	}
	b.checks(14, 31, 10, 1)
	b.checks(15, 0, 10, 3)
	b.settled()

	// Another one in its place goes back to the same.
	b.say("limit down 2M up 2M for 2h")
	b.say("LIMIT DOWN 1M FOR 1H")
	b.has(1, 2)
	b.checks(16, 0, 10, 2)
	// One for good ends the one for a while in its direction.
	b.say("limit off for 3h")
	b.has(0, 0)
	b.say("limit down 4M")
	b.has(4, 0)
	if got := b.say("limit"); strings.Contains(got, "⏳ ↓") || !strings.Contains(got, "⏳ ↑ unlimited until 19:00, then 3.0 MiB/s") {
		t.Fatalf("limits = %q", got)
	}
	if got := b.say("limit back"); strings.Contains(got, "⏳") {
		t.Fatalf("limits = %q", got)
	}
	b.has(4, 3)
	b.settled()
	b.say("limit back") // with nothing to go back from
	b.has(4, 3)

	// A time that has passed today is tomorrow's.
	if got := b.say("limit down 1M until 09:00"); !strings.Contains(got, "⏳ ↓ 1.0 MiB/s until 09:00 on Fri 2 Oct, then 4.0 MiB/s") {
		t.Fatalf("reply = %q", got)
	}
	b.checks(8, 59, 1, 3)
	b.checks(9, 0, 4, 3)
}

func TestLimitsForAWhileAndQuietHours(t *testing.T) {
	b := newLimitBench(t, 22, 0)
	b.say("quiet 23:00-07:00 down 2M")
	// Quiet hours begin meanwhile, and are what comes after it.
	if got := b.say("limit off for 3h"); !strings.Contains(got, "\n⏳ ↓ unlimited until 01:00 on Fri 2 Oct, then 2.0 MiB/s\n⏳ ↑ unlimited until 01:00 on Fri 2 Oct, then 2.0 MiB/s\n") || strings.Contains(got, "(on now)") {
		t.Fatalf("reply = %q", got)
	}
	b.checks(23, 0, 0, 0)
	b.checks(1, 0, 2, 2)
	b.say("limit down 5M for 1h")
	b.checks(1, 59, 5, 2)
	b.checks(2, 0, 2, 2)
	// They end meanwhile, and it goes back to what was before them.
	if got := b.say("limit down 1M for 8h"); !strings.Contains(got, "⏳ ↓ 1.0 MiB/s until 10:00, then 10.0 MiB/s") {
		t.Fatalf("reply = %q", got)
	}
	b.checks(7, 0, 1, 2)
	b.checks(10, 0, 10, 2)
	b.settled()

	// One for good during quiet hours comes back after one for a while.
	b.checks(23, 0, 2, 2)
	b.say("limit down 6M")
	b.say("limit down 1M for 1h")
	b.checks(23, 59, 1, 2)
	b.checks(0, 0, 6, 2)
	b.checks(7, 0, 6, 2)
	b.settled()
}

// Limits for a while hold when the bot or rTorrent restarts, and end while the
// bot is not running.
func TestLimitsForAWhileSurviveRestarts(t *testing.T) {
	b := newLimitBench(t, 12, 0)
	path := filepath.Join(t.TempDir(), "state.json")
	restart := func() {
		t.Helper()
		saved, err := loadState(path)
		if err != nil {
			t.Fatal(err)
		}
		b.app.state = saved
	}
	restart()
	b.say("limit down 2M up 0 for 2h")
	restart()
	if got := b.say("limit"); !strings.Contains(got, "⏳ ↓ 2.0 MiB/s until 14:00, then 10.0 MiB/s\n⏳ ↑ unlimited until 14:00, then 2.0 MiB/s") {
		t.Fatalf("after a restart, the limits are %q", got)
	}
	b.checks(12, 1, 2, 0)
	b.restart(8, 8)
	b.checks(12, 2, 2, 0)
	b.set(7, 7) // while it runs, others may change them
	b.checks(12, 3, 7, 7)
	restart()
	b.checks(15, 0, 10, 2)
	b.settled()
	restart()
	b.settled()
	b.checks(15, 1, 10, 2)
}

// When the bot ends just before rTorrent takes a limit, it is applied once the
// bot is back, and what was before it comes back in the end.
func TestLimitsWhenTheBotEndsInBetween(t *testing.T) {
	for _, text := range []string{"quiet 12:00-14:00 down 2M", "limit down 2M for 2h"} {
		b := newLimitBench(t, 11, 59)
		path := filepath.Join(t.TempDir(), "state.json")
		var err error
		if b.app.state, err = loadState(path); err != nil {
			t.Fatal(err)
		}
		b.say("quiet 12:00-14:00 down 2M")
		var then []byte
		b.rtorrentFake.set(func(f *fakeRtorrent) {
			f.onCall = func(method string) {
				if method == "throttle.global_down.max_rate.set" {
					then, _ = os.ReadFile(path)
				}
			}
		})
		if strings.HasPrefix(text, "limit") {
			b.say(text)
		} else {
			b.checks(12, 0, 2, 2)
		}
		if err := os.WriteFile(path, then, 0o600); err != nil {
			t.Fatal(err)
		}
		b.rtorrentFake.set(func(f *fakeRtorrent) { f.onCall = nil })
		b.set(10, 2)
		if b.app.state, err = loadState(path); err != nil {
			t.Fatal(err)
		}
		b.checks(12, 1, 2, 2)
		b.checks(14, 1, 10, 2)
		b.settled()
	}
}

// What rTorrent does not take changes nothing, and what is due is tried again,
// and logged once.
func TestLimitsThatRTorrentRefuses(t *testing.T) {
	b := newLimitBench(t, 22, 30)
	logs := new(bytes.Buffer)
	b.app.logger = log.New(logs, "", 0)
	refuse := func(refuses bool) { b.rtorrentFake.set(func(f *fakeRtorrent) { f.refuseLimits = refuses }) }
	b.say("quiet 23:00-07:00 down 2M")
	refuse(true)
	for _, text := range []string{"limit down 1M", "limit down 1M for 1h", "limit off until 23:30"} {
		if got := b.say(text); !strings.HasPrefix(got, "limit: ") {
			t.Errorf("%s = %q", text, got)
		}
		b.settled()
	}
	b.checks(23, 0, 10, 2)
	b.checks(23, 1, 10, 2)
	b.settled()
	if got := b.app.quietSummary(); strings.Contains(got, "(on now)") {
		t.Errorf("quiet hours that rTorrent refused are %q", got)
	}
	if got := strings.Count(logs.String(), "[ERROR] speed limits: "); got != 1 {
		t.Errorf("logged %d times: %s", got, logs)
	}
	refuse(false)
	b.checks(23, 2, 2, 2)
	refuse(true)
	if got := b.say("quiet off"); !strings.HasPrefix(got, "quiet: quiet hours stay on, since the normal limits could not be restored") {
		t.Errorf("quiet off = %q", got)
	}
	if got := b.say("quiet 23:00-07:00 down 1M"); !strings.HasPrefix(got, "quiet: ") || !strings.Contains(b.app.quietSummary(), "↓ 2.0 MiB/s (on now)") {
		t.Errorf("other quiet hours = %q, and now %q", got, b.app.quietSummary())
	}
	b.checks(7, 0, 2, 2)
	if got := strings.Count(logs.String(), "[ERROR] speed limits: "); got != 2 {
		t.Errorf("logged %d times: %s", got, logs)
	}
	refuse(false)
	b.checks(7, 1, 10, 2)
	b.settled()

	// rTorrent does not answer at all.
	b.rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"system.pid": true} })
	if got := b.say("limit down 1M for 1h"); !strings.HasPrefix(got, "limit: rTorrent refused: ") {
		t.Errorf("without an answer: %q", got)
	}
	b.settled()
	// It is not needed for hours that are not now.
	if got := b.say("quiet 01:00-02:00 down 1M"); !strings.HasPrefix(got, "Quiet hours 01:00–02:00") {
		t.Errorf("other hours = %q", got)
	}
	if got := b.say("quiet off"); got != "Quiet hours are off." {
		t.Errorf("quiet off = %q", got)
	}
}

// The bot asks rTorrent nothing while there is nothing to change, and while
// limits hold it only asks whether rTorrent restarted, and saves nothing.
func TestLimitChecksAreFree(t *testing.T) {
	b := newLimitBench(t, 12, 0)
	path := filepath.Join(t.TempDir(), "state.json")
	b.app.state = &state{path: path}
	calls := func() [2]int {
		return [2]int{b.rtorrentFake.countCalls("system.pid"), b.rtorrentFake.countCalls("throttle.global_down.max_rate.set")}
	}
	b.say("quiet 23:00-07:00 down 2M")
	before := calls()
	b.checks(12, 1, 10, 2)
	b.checks(12, 2, 10, 2)
	if got := calls(); got != before {
		t.Errorf("outside quiet hours, rTorrent was called %v times, and before %v", got, before)
	}
	b.say("limit down 3M for 2h")
	before = calls()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	b.rtorrentFake.set(func(f *fakeRtorrent) { f.totals[0] += 1 << 30 })
	b.checks(12, 3, 3, 2)
	b.checks(12, 4, 3, 2)
	if got := calls(); got != [2]int{before[0] + 2, before[1]} {
		t.Errorf("while a limit holds, rTorrent was called %v times, and before %v", got, before)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("the state was saved while a limit holds")
	}
}

// A state that cannot be saved is said, since the limits then end with the bot.
func TestLimitsThatCannotBeSaved(t *testing.T) {
	b := newLimitBench(t, 12, 0)
	logs := new(bytes.Buffer)
	b.app.logger = log.New(logs, "", 0)
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.app.state = &state{path: filepath.Join(blocked, "state.json")}
	if got := b.say("limit down 2M for 1h"); !strings.HasPrefix(got, "limit: create state directory: ") {
		t.Errorf("reply = %q", got)
	}
	b.has(2, 2)
	if !strings.Contains(logs.String(), "[ERROR] speed limits: saving what to go back to: ") {
		t.Errorf("logged %q", logs)
	}
	b.checks(13, 0, 10, 2)
}

// In a container, a restarted rTorrent may get the process ID it had; its
// session totals, which only grow while it runs, are lower than they were.
func TestQuietLimitsReturnAfterRTorrentRestartsWithItsOldID(t *testing.T) {
	b := newLimitBench(t, 22, 30)
	totals := func(up, down uint64) {
		b.rtorrentFake.set(func(f *fakeRtorrent) { f.totals = [2]uint64{up << 30, down << 30} })
	}
	totals(5, 5)
	b.say("quiet 23:00-07:00 down 2M")
	b.checks(23, 0, 2, 2)
	b.set(0, 0) // it restarted before the next look
	totals(1, 1)
	b.checks(23, 1, 2, 0)
	totals(9, 9)
	b.checks(23, 30, 2, 0)
	// Restarted, with totals below those of the last look: either total going
	// down tells.
	b.set(0, 0)
	totals(10, 6)
	b.checks(1, 0, 2, 0)
	b.set(7, 0)
	totals(10, 7)
	b.checks(1, 1, 7, 0)
}

func TestBriefLimitReturnsAfterAnIdleRestart(t *testing.T) {
	b := newLimitBench(t, 12, 0)
	b.rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = handlerTorrents()[:1]
		f.torrents[0].Age = 10
	})
	b.app.state = &state{path: filepath.Join(t.TempDir(), "state.json")}
	b.say("limit down 3M for 2h")
	saved, err := loadState(b.app.state.path)
	if err != nil {
		t.Fatal(err)
	}
	b.app.state = saved
	b.set(0, 0)
	b.rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[0].Age = 20 })
	b.checks(12, 1, 3, 0)
	b.set(5, 1)
	b.checks(12, 2, 5, 1) // a manual change without another restart
}

// Versions before 3.3.0 kept the limits to restore with the quiet hours, and
// those before 3.2.0 did not note rTorrent's session totals, or its process.
func TestQuietHoursOfEarlierVersions(t *testing.T) {
	for _, test := range []struct {
		name, noted string
		restarted   bool
	}{
		{"3.2.0", `, "pid": 1234, "totals": [1, 1]`, false},
		{"3.2.0 and rTorrent restarted", `, "pid": 1233, "totals": [1, 1]`, true},
		{"3.2.0 and rTorrent restarted with its old ID", `, "pid": 1234, "totals": [1, 9000000000000000]`, true},
		{"3.1.0", `, "pid": 1234`, false},
		{"3.0.0", ``, false},
	} {
		b := newLimitBench(t, 1, 0)
		path := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(path, []byte(`{"version": 1, "quiet": {"start": "23:00", "end": "07:00", "down": 2097152, "saved": [10485760, 2097152]`+test.noted+`}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		saved, err := loadState(path)
		if err != nil {
			t.Fatal(err)
		}
		b.app.state = saved
		if got := b.app.quietSummary(); !strings.HasSuffix(got, "(on now)") {
			t.Errorf("%s: quiet hours are %q", test.name, got)
		}
		b.set(4, 3) // while they were on
		if test.restarted {
			b.checks(1, 0, 2, 3)
		} else {
			b.checks(1, 0, 4, 3)
		}
		if held := b.app.limitLayers().held; held.PID != 1234 {
			t.Errorf("%s: noted process %d", test.name, held.PID)
		}
		b.restart(0, 0)
		b.checks(1, 1, 2, 0)
		content, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(content), `"saved"`) {
			t.Errorf("%s: saved %s, %v", test.name, content, err)
		}
		b.checks(7, 0, 10, 0)
		b.settled()
	}
}

func TestLimitButtons(t *testing.T) {
	b := newLimitBench(t, 12, 0)
	command(b.app, "limit")
	screen := nextSent(t, b.telegramFake)
	if got, want := strings.Join(buttonTexts(screen.buttons), ","), "↓ 1M=lm:d:1048576,↓ 5M=lm:d:5242880,↓ 10M=lm:d:10485760,↓ ∞=lm:d:0,"+
		"↑ 256K=lm:u:262144,↑ 1M=lm:u:1048576,↑ 5M=lm:u:5242880,↑ ∞=lm:u:0,"+
		"• for good=lm:t:,for 1h=lm:t:1h,for 3h=lm:t:3h,for 8h=lm:t:8h,Remove limits=lm:off"; got != want {
		t.Fatalf("buttons = %s", got)
	}
	tap := func(data, toast string) sentMessage {
		t.Helper()
		press(b.app, master, screen.messageID, data)
		if got := lastAnswer(t, b.telegramFake); got.text != toast || got.alert {
			t.Errorf("%s says %+v, not %q", data, got, toast)
		}
		return lastEdit(t, b.telegramFake)
	}
	shown := tap("lm:t:3h", "")
	b.has(10, 2)
	if got, want := strings.Join(buttonTexts(shown.buttons), ","), "↓ 1M=lm:d:1048576:3h,↓ 5M=lm:d:5242880:3h,↓ 10M=lm:d:10485760:3h,↓ ∞=lm:d:0:3h,"+
		"↑ 256K=lm:u:262144:3h,↑ 1M=lm:u:1048576:3h,↑ 5M=lm:u:5242880:3h,↑ ∞=lm:u:0:3h,"+
		"for good=lm:t:,for 1h=lm:t:1h,• for 3h=lm:t:3h,for 8h=lm:t:8h,Remove limits=lm:off:3h"; got != want ||
		!strings.HasSuffix(shown.text, "\n\nTap a limit to set it for 3h; what is there now comes back then.") {
		t.Fatalf("for 3h: %q with %s", shown.text, got)
	}
	shown = tap("lm:d:1048576:3h", "Limits changed until 15:00")
	b.has(1, 2)
	if !strings.Contains(shown.text, "\n⏳ ↓ 1.0 MiB/s until 15:00, then 10.0 MiB/s\n") || !hasButton(shown.buttons, "• for 3h") || !hasButton(shown.buttons, "↩ Go back now") {
		t.Errorf("after a limit for 3h: %q %v", shown.text, buttonTexts(shown.buttons))
	}
	tap("lm:u:0:1h", "Limits changed until 13:00")
	b.has(1, 0)
	shown = tap("lm:back", "The limits from before are back")
	b.has(10, 2)
	if strings.Contains(shown.text, "⏳") || hasButton(shown.buttons, "↩ Go back now") || !hasButton(shown.buttons, "• for good") {
		t.Errorf("after going back: %q %v", shown.text, buttonTexts(shown.buttons))
	}
	tap("lm:off:8h", "Limits changed until 20:00")
	b.has(0, 0)
	tap("lm:u:1048576", "Limits changed")
	b.has(0, 1)
	b.checks(20, 0, 10, 1)
	tap("lm:off", "Limits changed")
	b.has(0, 0)
	b.settled()
	for _, data := range []string{"lm:t:2h", "lm:d", "lm:d:x", "lm:d:1:x", "lm:x:1", "lm:off:x", "lm:"} {
		press(b.app, master, screen.messageID, data)
		if got := lastAnswer(t, b.telegramFake); got.text != "This button no longer applies." || !got.alert {
			t.Errorf("%s says %+v", data, got)
		}
	}
	b.has(0, 0)
}

func TestParseWhile(t *testing.T) {
	now := time.Date(2026, 10, 31, 18, 0, 30, 0, time.Local)
	for text, want := range map[string]struct {
		rest, until, err string
	}{
		"":                       {"", "", ""},
		"off":                    {"off", "", ""},
		"down 5M up 1M":          {"down 5M up 1M", "", ""},
		"down 5M for 90m":        {"down 5M", "2026-10-31 19:30:30", ""},
		"off For 30d":            {"off", "2026-11-30 18:00:30", ""},
		"off until 18:01":        {"off", "2026-10-31 18:01:00", ""},
		"off until 18:00":        {"off", "2026-11-01 18:00:00", ""},
		"off until 7:30":         {"off", "2026-11-01 07:30:00", ""},
		"for 1h":                 {"", "2026-10-31 19:00:30", ""},
		"off for 31d":            {"", "", "for 31d: limits can be set for a minute up to 30 days"},
		"off for 0m":             {"", "", "for 0m: limits can be set for a minute up to 30 days"},
		"off for ever":           {"", "", "for ever: lengths of time look like 12h, 30d, 2w, or 1y"},
		"off until tomorrow":     {"", "", "until tomorrow: that is not a time such as 18:00"},
		"down 5M for 1h up 1M":   {"down 5M for 1h up 1M", "", ""},
		"down 5M until 25:00":    {"", "", "until 25:00: that is not a time such as 18:00"},
		"down 5M up 1M for 1.5h": {"down 5M up 1M", "2026-10-31 19:30:30", ""},
	} {
		rest, until, err := parseWhile(strings.Fields(text), now)
		shown := ""
		if !until.IsZero() {
			shown = until.Format("2006-01-02 15:04:05")
		}
		if strings.Join(rest, " ") != want.rest || shown != want.until || (err == nil) != (want.err == "") || err != nil && err.Error() != want.err {
			t.Errorf("parseWhile(%q) = %q, %s, %v", text, rest, shown, err)
		}
	}
}
