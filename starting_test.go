package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// rTorrent makes only the last part of a torrent's folder, and says nothing
// when it cannot start the torrent for want of the rest. The bot has the folder
// made, and the torrent started again.
func TestAddingToAFolderThatIsNotThere(t *testing.T) {
	const said = "Added: <%s> big"
	const notStarted = said + "\n\n⚠️ It did not start: "
	for name, test := range map[string]struct {
		torrent rtapi.Torrent // as rTorrent loads it
		missing string
		change  func(*application, *fakeRtorrent)
		want    string
		made    string // the folder made, as rTorrent was asked for it
		starts  int
	}{
		"a file": {rtapi.Torrent{Directory: "/downloads/movies/new"}, "/downloads/movies/new", nil, said, "/downloads movies/new", 1},
		"a folder of files": {rtapi.Torrent{Directory: "/downloads/movies/new/big", MultiFile: true}, "/downloads/movies/new",
			nil, said, "/downloads movies/new", 1},
		"with a download root": {rtapi.Torrent{Directory: "/data/a/b"}, "/data/a/b",
			func(a *application, _ *fakeRtorrent) { a.downloadRoot = "/data/" }, said, "/data a/b", 1},
		"with the whole disk to download to": {rtapi.Torrent{Directory: "/data/a/b"}, "/data/a/b",
			func(a *application, _ *fakeRtorrent) { a.downloadRoot = "/" }, said, "/ data/a/b", 1},
		// Only inside the download root, which must be there itself.
		"elsewhere": {rtapi.Torrent{Directory: "/other/movies"}, "/other/movies", nil,
			notStarted + "rTorrent does not say why. Does /other/movies exist, and may rTorrent write to it?", "", 0},
		"the download root": {rtapi.Torrent{Directory: "/downloads"}, "/downloads", nil,
			notStarted + "rTorrent does not say why. Does /downloads exist, and may rTorrent write to it?", "", 0},
		"where rTorrent may not make folders": {rtapi.Torrent{Directory: "/downloads/a/b"}, "/downloads/a/b",
			func(_ *application, f *fakeRtorrent) { f.faults = map[string]bool{"execute.raw": true} },
			notStarted + "rTorrent does not say why. Does /downloads/a/b exist, and may rTorrent write to it?", "/downloads a/b", 0},
		// Newer versions say why.
		"where rTorrent says so": {rtapi.Torrent{Directory: "/other/a", Message: "Could not resume download: Permission denied"}, "/other/a", nil,
			notStarted + "Could not resume download: Permission denied", "", 0},
		"with a full disk": {rtapi.Torrent{Directory: "/other/a", Message: "Low diskspace."}, "/other/a", nil,
			notStarted + "Low diskspace. Start again once the disk has room.", "", 0},
		"without a folder": {rtapi.Torrent{}, "", nil,
			notStarted + "rTorrent does not say why. Does its folder exist, and may rTorrent write to it?", "", 0},
		"without starting it": {rtapi.Torrent{Directory: "/downloads/a/b"}, "/downloads/a/b",
			func(a *application, _ *fakeRtorrent) { a.addStopped = true }, said, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			app, telegramFake, rtorrentFake, logs := uploadApp(t, 100)
			_, hash := torrentFile("big", 100)
			rtorrentFake.onLoad(func(string) *rtapi.Torrent {
				torrent := test.torrent
				torrent.Name, torrent.Hash = "big", hash
				return &torrent
			})
			rtorrentFake.set(func(f *fakeRtorrent) { f.missing = map[string]bool{test.missing: true} })
			if test.change != nil {
				rtorrentFake.set(func(f *fakeRtorrent) { test.change(app, f) })
			}
			want := fmt.Sprintf(test.want, strings.ToLower(hash[:minPrefixLength]))
			if got := upload(t, app, telegramFake, ""); got != want {
				t.Errorf("reply = %q, want %q", got, want)
			}
			made := ""
			for _, args := range rtorrentFake.called("execute.raw") {
				made += strings.Join(args[len(args)-2:], " ")
			}
			if starts := rtorrentFake.countCalls("d.start"); made != test.made || starts != test.starts {
				t.Errorf("made %q and started it %d times, want %q and %d", made, starts, test.made, test.starts)
			}
			if refused := strings.Contains(logs.String(), "[ERROR] have rTorrent make the folder a/b in /downloads: "); refused != (test.made != "" && test.starts == 0) {
				t.Errorf("log = %q", logs)
			}
		})
	}
}

// stuckTorrents are three stopped torrents: one that a start starts, one whose
// folder is gone, and one that never ran and has none.
func stuckTorrents(t *testing.T) (*application, *fakeTelegram, *fakeRtorrent) {
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{
		{Name: "fine", Hash: strings.Repeat("A", 40), State: rtapi.Complete, Started: 5, Directory: "/downloads"},
		{Name: "unmounted", Hash: strings.Repeat("B", 40), State: rtapi.Stopped, Started: 5, Directory: "/downloads/disk"},
		{Name: "new", Hash: strings.Repeat("C", 40), State: rtapi.Stopped, Directory: "/downloads/a/b"},
	})
	rtorrentFake.set(func(f *fakeRtorrent) { f.missing = map[string]bool{"/downloads/disk": true, "/downloads/a/b": true} })
	return app, telegramFake, rtorrentFake
}

const unmounted = "rTorrent does not say why. Does /downloads/disk exist, and may rTorrent write to it?"

// Starting torrents says which of them do not run, wherever they are started.
// A folder is not made for one that ran before, whose disk may not be mounted.
func TestStartingSaysWhatDoesNotRun(t *testing.T) {
	some := "Started 2 torrents.\n• fine\n• new\n\n1 torrent did not start:\n• unmounted: " + unmounted
	folders := func(t *testing.T, rtorrentFake *fakeRtorrent) {
		t.Helper()
		if made := rtorrentFake.called("execute.raw"); len(made) != 1 || made[0][6] != "a/b" {
			t.Errorf("made %q, want the folder of the one that never ran", made)
		}
	}

	app, telegramFake, rtorrentFake := stuckTorrents(t)
	if got := lastSentText(t, telegramFake, app, "start aaa bbb ccc"); got != some {
		t.Errorf("/start = %q", got)
	}
	folders(t, rtorrentFake)
	if got := lastSentText(t, telegramFake, app, "start bbb"); got != "1 torrent did not start:\n• unmounted: "+unmounted {
		t.Errorf("/start again = %q", got)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.missing = nil })
	if got := lastSentText(t, telegramFake, app, "start bbb"); got != "Started: unmounted" {
		t.Errorf("/start with the folder back = %q", got)
	}

	app, telegramFake, rtorrentFake = stuckTorrents(t)
	if got := lastSentText(t, telegramFake, app, "start all"); got != some {
		t.Errorf("/start all = %q", got)
	}
	folders(t, rtorrentFake)

	app, telegramFake, rtorrentFake = stuckTorrents(t)
	command(app, "search is:stopped")
	list := nextSent(t, telegramFake)
	for _, button := range []string{"bk", "ba:start", "bc"} {
		press(app, master, list.messageID, button)
	}
	app.wg.Wait()
	if got := lastEdit(t, telegramFake).text; got != some {
		t.Errorf("☰ Start = %q", got)
	}
	folders(t, rtorrentFake)

	// On a card, an alert says it, and the button stays.
	command(app, "info bbb")
	card := nextSent(t, telegramFake)
	press(app, master, card.messageID, "a:start")
	if answer := lastAnswer(t, telegramFake); !answer.alert || answer.text != "It did not start: "+unmounted {
		t.Errorf("▶ Start on a card = %+v", answer)
	}
	if edit := lastEdit(t, telegramFake); edit.messageID == card.messageID || !hasButton(card.buttons, "▶ Start") || hasButton(card.buttons, "📣 Announce") {
		t.Errorf("its buttons = %v, and then %v", buttonTexts(card.buttons), buttonTexts(edit.buttons))
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.missing = nil })
	press(app, master, card.messageID, "a:start")
	if answer := lastAnswer(t, telegramFake); answer.alert || answer.text != "Started" {
		t.Errorf("▶ Start with the folder back = %+v", answer)
	}
	if edit := lastEdit(t, telegramFake); !hasButton(edit.buttons, "⏸ Stop") || !hasButton(edit.buttons, "📣 Announce") {
		t.Errorf("its buttons = %v", buttonTexts(edit.buttons))
	}
}

// What rTorrent says when it refuses a start is still told.
func TestStartRefused(t *testing.T) {
	app, telegramFake, rtorrentFake := stuckTorrents(t)
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.start " + strings.Repeat("A", 40): true} })
	if got := lastSentText(t, telegramFake, app, "start aaa ccc"); got != "start: done for 1 of 2 torrents.\n\nrTorrent refused 1:\n• fine: refused" {
		t.Errorf("one refused = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "start fff"); got != `start: no torrent matches hash prefix "fff"` {
		t.Errorf("unknown = %q", got)
	}
	// When the torrents cannot be looked at, that they were started is what there
	// is to say.
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.faults = nil
		f.onCall = func(method string) {
			if method == "d.start" {
				f.faults = map[string]bool{"d.is_active " + strings.Repeat("A", 40): true}
			}
		}
	})
	logs := new(bytes.Buffer)
	app.logger = log.New(logs, "", 0)
	if got := lastSentText(t, telegramFake, app, "start aaa"); got != "Started: fine" || !strings.Contains(logs.String(), "[ERROR] look at the torrents that were started: ") {
		t.Errorf("without a look = %q, log %q", got, logs)
	}
}

// Torrents whose data was complete and is missing are not among all, since
// rTorrent would download it again, and elsewhere the question says so.
func TestStartAllLeavesMissingData(t *testing.T) {
	missing := &rtapi.Torrent{Name: "gone", Hash: strings.Repeat("D", 40), State: rtapi.Error, Started: 5, Finished: 6, Directory: "/downloads",
		Message: "Download registered as completed, but hash check returned unfinished chunks."}
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{
		missing,
		{Name: "runs", Hash: strings.Repeat("A", 40), State: rtapi.Seeding, Started: 5},
		{Name: "waits", Hash: strings.Repeat("B", 40), State: rtapi.Stopped, Started: 5},
	})
	rtorrentFake.set(func(f *fakeRtorrent) { f.runOf(missing).idle = true })
	const left = "Left 1 torrent whose data is missing, since rTorrent would download it again:\n• gone\n" +
		"If the data is back, or to download it again, start them with ☰ in /errors."
	if got := lastSentText(t, telegramFake, app, "start all"); got != "Started: waits\n\n"+left {
		t.Errorf("/start all = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "start ALL"); got != left {
		t.Errorf("/start all again = %q", got)
	}
	if started := hashesCalled(rtorrentFake, "d.start"); strings.Join(started, "") != "B" {
		t.Errorf("started %q", started)
	}

	command(app, "search is:stopped")
	card := nextSent(t, telegramFake)
	if !strings.Contains(card.text, "gone") {
		t.Fatalf("is:stopped = %q", card.text)
	}
	command(app, "info ddd")
	if card := nextSent(t, telegramFake); !strings.HasSuffix(card.text, "\n"+missing.Message+" "+errorHints[0].hint) ||
		!hasButton(card.buttons, "▶ Start") || hasButton(card.buttons, "📣 Announce") {
		t.Errorf("its card = %q %v", card.text, buttonTexts(card.buttons))
	}

	// A list whose lines show nothing of it asks too.
	command(app, "search gone|waits")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "bk")
	press(app, master, list.messageID, "ba:start")
	if ask := lastEdit(t, telegramFake).text; !strings.Contains(ask, "?\n\n⚠️ The data of 1 was missing. ") || !strings.HasSuffix(ask, "\n• gone\n• waits") {
		t.Errorf("the question = %q", ask)
	}
	press(app, master, list.messageID, "bc")
	app.wg.Wait()
	if got := lastEdit(t, telegramFake).text; got != "Started 2 torrents.\n• gone\n• waits" {
		t.Errorf("☰ Start = %q", got)
	}

	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = f.torrents[:2] })
	if got := lastSentText(t, telegramFake, app, "start all"); got != "start: no torrent is stopped" {
		t.Errorf("/start all with all running = %q", got)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.multicall.filtered": true, "d.multicall2": true} })
	if got := lastSentText(t, telegramFake, app, "start all"); got != "start: rTorrent refused: refused" {
		t.Errorf("/start all without a list = %q", got)
	}
}

// rTorrent checks a torrent's data before it runs it, so the bot looks again
// for a moment, but no longer.
func TestStartingWaitsForQuickChecks(t *testing.T) {
	for looks, want := range map[int]string{
		0: "1 torrent did not start:\n• waits: " + unmounted,
		1: "1 torrent did not start:\n• waits: " + unmounted,
		3: "1 torrent did not start:\n• waits: " + unmounted,
		// It is still being checked at the last look, and starts after that.
		9: "Started: waits",
	} {
		torrent := &rtapi.Torrent{Name: "waits", Hash: strings.Repeat("A", 40), State: rtapi.Stopped, Started: 5, Directory: "/downloads/disk"}
		app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{torrent})
		started, looked := false, 0
		rtorrentFake.set(func(f *fakeRtorrent) {
			f.missing = map[string]bool{"/downloads/disk": true}
			f.onCall = func(method string) {
				switch {
				case method == "d.start":
					started, torrent.State = true, rtapi.Hashing
				case method == "d.is_active" && started:
					if looked++; looked > looks {
						torrent.State = rtapi.Stopped
					}
				}
			}
		})
		if got := lastSentText(t, telegramFake, app, "start aaa"); got != want {
			t.Errorf("checked for %d looks: %q", looks, got)
		}
		if most := min(looks+1, startLooks); looked != most {
			t.Errorf("checked for %d looks: looked %d times, want %d", looks, looked, most)
		}
	}
}

// Folders are made only for torrents that are new, and only where they belong.
func TestFoldersAreMadeForNewTorrentsOnly(t *testing.T) {
	app, _, rtorrentFake := buttonApp(t, nil)
	logs := new(bytes.Buffer)
	app.logger = log.New(logs, "", 0)
	ready := app.makeFolders(context.Background(), rtapi.Torrents{
		{Name: "started", Started: 5, Directory: "/downloads/a"},
		{Name: "finished", Finished: 5, Directory: "/downloads/b"},
		{Name: "elsewhere", Directory: "/other/c"},
		{Name: "beside", Directory: "/downloads2/d"},
		{Name: "above", Directory: "/"},
		{Name: "nowhere"},
		{Name: "new", Directory: "/downloads/e/f"},
	})
	if len(ready) != 1 || ready[0].Name != "new" || rtorrentFake.countCalls("execute.raw") != 1 || logs.Len() != 0 {
		t.Errorf("ready: %s; made %q; log %q", pluralNames(ready), rtorrentFake.called("execute.raw"), logs)
	}
	// Without the download directory, none is made.
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"directory.default": true} })
	if ready := app.makeFolders(context.Background(), rtapi.Torrents{{Name: "new", Directory: "/downloads/e/f"}}); len(ready) != 0 ||
		!strings.HasPrefix(logs.String(), "[ERROR] ask for the download directory: ") {
		t.Errorf("without the download directory: %s; log %q", pluralNames(ready), logs)
	}
}

// Many torrents are looked at in one list of those that do not run, and a
// folder that many share is made once.
func TestStartingManyTorrents(t *testing.T) {
	var torrents rtapi.Torrents
	for i := range maxAskedOneByOne + 20 {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprintf("t%02d", i), Hash: hashOf(fmt.Sprint(i)), State: rtapi.Stopped, Directory: "/downloads/a/b"})
	}
	torrents = append(torrents, &rtapi.Torrent{Name: "not asked for", Hash: hashOf("other"), State: rtapi.Stopped, Label: "x", Started: 1, Directory: "/downloads/disk"})
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	rtorrentFake.set(func(f *fakeRtorrent) { f.missing = map[string]bool{"/downloads/a/b": true, "/downloads/disk": true} })
	idle, err := app.startTorrents(context.Background(), torrents[:len(torrents)-1])
	if err != nil || len(idle) != 0 {
		t.Errorf("idle = %v, %v", idle, err)
	}
	if made := rtorrentFake.countCalls("execute.raw"); made != 1 {
		t.Errorf("made the folder %d times", made)
	}
	if asked := rtorrentFake.countCalls("d.name"); asked != 0 {
		t.Errorf("asked for %d torrents one by one", asked)
	}
	if got := lastSentText(t, telegramFake, app, "start all"); got != "1 torrent did not start:\n• not asked for: "+unmounted {
		t.Errorf("start all = %q", got)
	}
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.missing = nil
		for _, torrent := range f.torrents {
			f.stop(torrent)
		}
	})
	if got := lastSentText(t, telegramFake, app, "start all"); !strings.HasPrefix(got, "Started 71 torrents.\n• t00\n• t01\n") || !strings.HasSuffix(got, "\n• and 61 more") {
		t.Errorf("start all of many = %q", got)
	}
	// A folder that cannot be made is not tried for each.
	for _, torrent := range torrents {
		torrent.State, torrent.Started = rtapi.Stopped, 0
	}
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.runs, f.calls, f.missing = nil, nil, map[string]bool{"/downloads/a/b": true}
		f.faults = map[string]bool{"execute.raw": true}
	})
	idle, err = app.startTorrents(context.Background(), torrents[:len(torrents)-1])
	if err != nil || len(idle) != len(torrents)-1 || rtorrentFake.countCalls("execute.raw") != 1 {
		t.Errorf("%d idle, %v; tried to make the folder %d times", len(idle), err, rtorrentFake.countCalls("execute.raw"))
	}
}

// A rule that starts torrents tells once that one does not start, and again
// once it ran. It leaves those that an error stopped.
func TestRulesThatStartTorrents(t *testing.T) {
	torrents := rtapi.Torrents{
		{Name: "fine", Hash: strings.Repeat("A", 40), State: rtapi.Complete, Started: 5, Directory: "/downloads"},
		{Name: "unmounted", Hash: strings.Repeat("B", 40), State: rtapi.Stopped, Started: 5, Directory: "/downloads/disk"},
		{Name: "full", Hash: strings.Repeat("C", 40), State: rtapi.Error, Started: 5, Directory: "/downloads", Message: "Low diskspace."},
	}
	bench := newRuleBench(t, torrents, torrentRule{Name: "on", Action: bulkStart, Filter: "is:stopped"})
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.missing = map[string]bool{"/downloads/disk": true}
		*f.runOf(torrents[2]) = fakeRun{started: true, idle: true, hashingFailed: true}
	})
	const stays = "1 torrent did not start:\n• unmounted: " + unmounted
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule on\nStarted 1 torrent.\n• fine\n\n"+stays {
		t.Fatalf("first check = %q", sent)
	}
	if sent := bench.check(); len(sent) != 0 || bench.called("d.start") != "ABB" {
		t.Fatalf("second check = %q", sent)
	}
	// What else it starts is told without what is old news.
	bench.rtorrent.set(func(f *fakeRtorrent) { f.stop(torrents[0]) })
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule on\nStarted 1 torrent.\n• fine" {
		t.Fatalf("with another = %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.missing = nil })
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule on\nStarted 1 torrent.\n• unmounted" {
		t.Fatalf("with the disk = %q", sent)
	}
	bench.check()
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.missing = map[string]bool{"/downloads/disk": true}
		f.stop(torrents[1])
	})
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule on\n"+stays {
		t.Fatalf("without the disk again = %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.start": true} })
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule on\nstart: rTorrent refused: refused" {
		t.Fatalf("refused = %q", sent)
	}

	// Problems are told even by a rule that is muted.
	bench = newRuleBench(t, torrents[1:2], torrentRule{Name: "quiet", Action: bulkStart, Filter: "is:stopped", Muted: true})
	bench.rtorrent.set(func(f *fakeRtorrent) { f.missing = map[string]bool{"/downloads/disk": true} })
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule quiet\n"+stays {
		t.Errorf("muted = %q", sent)
	}

	// Nor does one that stops torrents stop those again.
	bench = newRuleBench(t, torrents[2:], torrentRule{Name: "off", Action: bulkStop, Filter: "is:error"})
	bench.rtorrent.set(func(f *fakeRtorrent) { f.runOf(torrents[2]).idle = true })
	if sent := bench.check(); len(sent) != 0 || bench.called("d.stop") != "" {
		t.Errorf("stopped a stopped one: %q", sent)
	}
}

// The data of a torrent that runs again is not missing, though the message
// stays until a tracker answers.
func TestMissingData(t *testing.T) {
	const lost = "Download registered as completed, but hash check returned unfinished chunks."
	for torrent, want := range map[*rtapi.Torrent]bool{
		{State: rtapi.Error, Message: lost}:                               true,
		{State: rtapi.Error, Message: lost, Active: true}:                 false,
		{State: rtapi.Hashing, Message: lost}:                             false,
		{State: rtapi.Error, Message: "Low diskspace."}:                   false,
		{State: rtapi.Error}:                                              false,
		{State: rtapi.Error, Message: "Tracker: [" + lost + "]"}:          false,
		{State: rtapi.Stopped, Message: "Tracker: [Failure reason \"\"]"}: false,
	} {
		if got := dataMissing(torrent); got != want {
			t.Errorf("%s, active %t, %q: missing = %t", torrent.State, torrent.Active, torrent.Message, got)
		}
	}
}

// Errors of rTorrent's own are told as such, with what they mean, also when it
// left no message.
func TestErrorsOfRTorrentsOwn(t *testing.T) {
	const closed = "Closed by rTorrent: the disk is nearly full, or the data cannot be read. Start again once that is solved."
	const lost = "Download registered as completed, but hash check returned unfinished chunks."
	torrents := rtapi.Torrents{
		{Name: "a", Hash: strings.Repeat("A", 40), State: rtapi.Error, Message: lost},
		{Name: "b", Hash: strings.Repeat("B", 40), State: rtapi.Error, Message: lost},
		{Name: "c", Hash: strings.Repeat("C", 40), State: rtapi.Error, Message: "Low diskspace."},
		{Name: "d", Hash: strings.Repeat("D", 40), State: rtapi.Error},
		{Name: "e", Hash: strings.Repeat("E", 40), State: rtapi.Error, Message: "Tracker: [Timeout was reached]"}, // of a stop it was told of
		{Name: "f", Hash: strings.Repeat("F", 40), State: rtapi.Error, Message: "Tracker: [Timeout was reached]"},
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	rtorrentFake.set(func(f *fakeRtorrent) {
		for _, torrent := range torrents[:5] {
			*f.runOf(torrent) = fakeRun{started: true, idle: true, hashingFailed: true}
		}
	})
	want := "<aaa> a\n" + lost + "\n\n<bbb> b\n" + lost + "\n\n<ccc> c\nLow diskspace.\n\n<ddd> d\n" + closed + "\n\n<eee> e\n" + closed +
		"\n\n<fff> f\nTracker: [Timeout was reached]\n\n💡 " + errorHints[0].message + ": " + errorHints[0].hint + "\n\n💡 Low diskspace: Start again once the disk has room.\n\n"
	command(app, "errors")
	if list := nextSent(t, telegramFake); list.text != want {
		t.Errorf("/errors = %q\nwant %q", list.text, want)
	}
	command(app, "info ddd")
	if card := nextSent(t, telegramFake); !strings.HasSuffix(card.text, "\n"+closed) {
		t.Errorf("card = %q", card.text)
	}
	if got := lastSentText(t, telegramFake, app, "digest now"); !strings.Contains(got, "\nErrors:\n• 2 torrents: "+closed+
		"\n• 2 torrents: "+lost+" "+errorHints[0].hint+"\n• c: Low diskspace. Start again once the disk has room.\n• unknown: Tracker: [Timeout was reached] (f)") {
		t.Errorf("digest = %q", got)
	}

	// The watcher sees them too.
	subscribe(t, app, 111, eventErrors)
	w := &watcher{}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = nil })
	now := time.Now()
	app.checkEvents(context.Background(), w, now)
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = slices.Clone(torrents[2:4]) })
	app.checkEvents(context.Background(), w, now.Add(time.Minute))
	if sent := drain(telegramFake); !slices.Equal(sent, []string{"⚠️ Error: c\nLow diskspace. Start again once the disk has room.", "⚠️ Error: d\n" + closed}) {
		t.Errorf("notices = %q", sent)
	}
}
