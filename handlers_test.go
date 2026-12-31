package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// handlerTorrents is a library with one torrent in each state rTorrent
// reports. Their hash prefixes are aaaaaaa through eeeeeee.
func handlerTorrents() rtapi.Torrents {
	example, _ := url.Parse("udp://tracker.example.org:6969/announce")
	other, _ := url.Parse("https://tracker.other.net/announce")
	hash := func(c string) string { return strings.Repeat(c, 40) }
	return rtapi.Torrents{
		{Name: "Debian", Hash: hash("A"), State: rtapi.Leeching, DownRate: 2048, Size: 4096, Completed: 1024, UpTotal: 512, Age: 1000, Tracker: example},
		{Name: "Ubuntu", Hash: hash("B"), State: rtapi.Seeding, UpRate: 1024, Size: 2048, Completed: 2048, UpTotal: 3072, Ratio: 1.5, Age: 3000, Tracker: other},
		{Name: "Arch", Hash: hash("C"), State: rtapi.Stopped, Size: 1024, Completed: 512, Age: 2000, Tracker: example},
		{Name: "Fedora", Hash: hash("D"), State: rtapi.Hashing, Size: 100, Age: 500},
		{Name: "Gentoo", Hash: hash("E"), State: rtapi.Error, Message: "Tracker: [Timeout was reached]", Age: 400},
	}
}

// reply describes an expected bot message: exactly is, or containing every
// string in has and none in lacks.
type reply struct {
	is    string
	has   []string
	lacks []string
}

func TestCommandHandlers(t *testing.T) {
	calledWith := func(method string, hashes ...string) func(*testing.T, *fakeRtorrent) {
		return func(t *testing.T, f *fakeRtorrent) {
			t.Helper()
			calls := f.called(method)
			if len(calls) != len(hashes) {
				t.Fatalf("%s called %d times, want %d", method, len(calls), len(hashes))
			}
			for i, hash := range hashes {
				if calls[i][0] != strings.Repeat(hash, 40) {
					t.Fatalf("%s call %d targeted %s", method, i, calls[i][0])
				}
			}
		}
	}
	tests := []struct {
		name     string
		commands []string
		replies  []reply
		check    func(*testing.T, *fakeRtorrent)
	}{
		{"list", []string{"list"}, []reply{{is: "<aaa> Debian\n<bbb> Ubuntu\n<ccc> Arch\n<ddd> Fedora\n<eee> Gentoo\n"}}, nil},
		{"list by tracker", []string{"li other"}, []reply{{is: "<bbb> Ubuntu\n"}}, nil},
		{"list without matches", []string{"list nowhere"}, []reply{{is: "list: No torrents"}}, nil},
		{"down", []string{"dl"}, []reply{{is: "<aaa> Debian\n▓▓░░░░░░░░ 25.0% of 4.0 KiB · ↓ 2.0 KiB/s · 2s left\n\n"}}, nil},
		{"seeding", []string{"seeding"}, []reply{{is: "<bbb> Ubuntu\n"}}, nil},
		{"paused", []string{"pa"}, []reply{{has: []string{"<ccc> Arch\nStopped 512 B (50.0%)"}, lacks: []string{"Debian"}}}, nil},
		{"checking", []string{"checking"}, []reply{{is: "<ddd> Fedora\n"}}, nil},
		{"errors", []string{"er"}, []reply{{is: "<eee> Gentoo\nTracker: [Timeout was reached]\n\n"}}, nil},
		{"search", []string{"se ub"}, []reply{{is: "<bbb> Ubuntu\n"}}, nil},
		{"search usage", []string{"search"}, []reply{{has: []string{"search: give " + filterUsage}}}, nil},
		{"search by a filter", []string{"search is:seeding ratio>1 -arch"}, []reply{{is: "<bbb> Ubuntu\n"}}, nil},
		{"search refuses unknown terms", []string{"search size>big"}, []reply{{is: "search: size>big: sizes look like 500K, 5M, or 1.5G"}}, nil},
		{"search without matches", []string{"search zz"}, []reply{{is: "No matches"}}, nil},
		{"latest", []string{"la 2"}, []reply{{is: "<bbb> Ubuntu\n<ccc> Arch\n"}}, nil},
		{"latest rejects words", []string{"latest two"}, []reply{{is: "latest: argument must be a positive number"}}, nil},
		{"head rejects zero", []string{"head 0"}, []reply{{is: "head: argument must be a positive number"}}, nil},
		{"trackers", []string{"tr"}, []reply{{is: "Trackers\ntracker.example.org: 2 torrents, 1.5 KiB, ↑ 512 B\nunknown: 2 torrents, 0 B, ↑ 0 B, 1 with errors\ntracker.other.net: 1 torrent, 2.0 KiB, ↑ 3.0 KiB\n\nTap a tracker to list its torrents. When one has moved: /retrack"}}, nil},
		{"count", []string{"co"}, []reply{{is: "Leeching: 1\nSeeding: 1\nComplete: 0\nStopped: 1\nHashing: 1\nError: 1\n\nTotal: 5"}}, nil},
		{"head", []string{"he 2"}, []reply{{has: []string{"<aaa> Debian\nLeeching", "<bbb> Ubuntu\nSeeding"}, lacks: []string{"Arch"}}}, nil},
		{"tail", []string{"ta 1"}, []reply{{has: []string{"<eee> Gentoo\nError"}, lacks: []string{"Fedora"}}}, nil},
		{"active", []string{"ac"}, []reply{{has: []string{"Debian", "Ubuntu"}, lacks: []string{"Arch", "Fedora", "Gentoo"}}}, nil},
		{"sort then list", []string{"so rev name", "list"}, []reply{
			{is: "sort: by reversed name"},
			{is: "<bbb> Ubuntu\n<eee> Gentoo\n<ddd> Fedora\n<aaa> Debian\n<ccc> Arch\n"},
		}, nil},
		{"sort usage", []string{"sort", "sort bogus"}, []reply{
			{is: "sort: [rev] name|downrate|uprate|size|ratio|age|upload"},
			{is: "sort: unknown sorting method"},
		}, nil},
		{"info", []string{"in bbbbbbb"}, []reply{{has: []string{"Ubuntu\nSeeding 2.0 KiB (100%)", "R: 1.50 UP: 3.0 KiB", "Tracker: tracker.other.net"}}}, nil},
		{"info takes one character", []string{"info b"}, []reply{{has: []string{"Ubuntu\nSeeding"}}}, nil},
		{"info takes a bracketed prefix", []string{"info <bbb>"}, []reply{{has: []string{"Ubuntu\nSeeding"}}}, nil},
		{"stop takes short prefixes", []string{"sp a cc"}, []reply{{is: "Stopped: Debian, Arch"}}, calledWith("d.stop", "A", "C")},
		{"stop", []string{"sp aaaaaaa"}, []reply{{is: "Stopped: Debian"}}, calledWith("d.stop", "A")},
		{"stop all and more", []string{"stop all a"}, []reply{{is: `stop: no torrent matches hash prefix "all"`}}, calledWith("d.stop")},
		// Those that run already are left alone.
		{"start all", []string{"st all"}, []reply{{is: "Started: Arch, Fedora"}}, calledWith("d.start", "C", "D")},
		{"check", []string{"ck ccccccc"}, []reply{{is: "Checking: Arch"}}, calledWith("d.check_hash", "C")},
		{"announce", []string{"announce a b"}, []reply{{is: "Announced: Debian, Ubuntu"}}, calledWith("d.tracker_announce", "A", "B")},
		{"announce all", []string{"announce all"}, []reply{{is: "Announced: Debian, Ubuntu, Arch, Fedora, Gentoo"}},
			calledWith("d.tracker_announce", "A", "B", "C", "D", "E")},
		{"check unknown", []string{"check fffffff"}, []reply{{is: `check: no torrent matches hash prefix "fffffff"`}}, calledWith("d.check_hash")},
		{"del", []string{"del eeeeeee", "list"}, []reply{
			{is: "Deleted: Gentoo"},
			{has: []string{"Debian"}, lacks: []string{"Gentoo"}},
		}, calledWith("d.erase", "E")},
		{"del refuses all", []string{"del all"}, []reply{{is: `del: no torrent matches hash prefix "all"`}}, calledWith("d.erase")},
		// A prefix shorter than lists show could name another torrent later.
		{"del refuses short prefixes", []string{"del eee e"}, []reply{
			{is: `del: give at least 3 characters of a hash to remove its torrent, as lists show them; "e" is too short`},
		}, calledWith("d.erase")},
		{"deldata refuses short prefixes", []string{"deldata <ee> confirm", "deldata ee"}, []reply{
			{is: `deldata: give at least 3 characters of a hash to remove its torrent, as lists show them; "<ee>" is too short`},
			{is: `deldata: give at least 3 characters of a hash to remove its torrent, as lists show them; "ee" is too short`},
		}, calledWith("d.erase")},
		{"del takes a bracketed prefix", []string{"del <eee>"}, []reply{{is: "Deleted: Gentoo"}}, calledWith("d.erase", "E")},
		{"stats", []string{"sa"}, []reply{{is: "Throttle: off / off\nPort: 6890\nDirectory: /downloads\n" +
			"Session uploaded: 3.0 GiB\nSession downloaded: 5.0 GiB\n" +
			"Loaded torrents uploaded: 3.5 KiB\nLoaded torrents downloaded: 3.5 KiB\nLoaded torrents ratio: 1.00"}}, nil},
		{"speed", []string{"ss"}, []reply{{is: "↓ 2.0 KiB ↑ 1.0 KiB"}}, nil},
		{"version", []string{"version"}, []reply{{is: "rTorrent/libtorrent: 0.9.8/0.13.8\nrtelegram: " + version}}, nil},
		{"version asks rTorrent each time", []string{"version", "version"}, []reply{{has: []string{"0.9.8"}}, {has: []string{"0.9.8"}}}, func(t *testing.T, rtorrentFake *fakeRtorrent) {
			if asked := rtorrentFake.countCalls("system.client_version"); asked != 2 {
				t.Errorf("asked rTorrent's version %d times, want 2", asked)
			}
		}},
		{"help", []string{"help"}, []reply{{is: helpText}}, nil},
		{"start alone, as Telegram sends it when a chat opens", []string{"/start"}, []reply{{is: helpText}}, calledWith("d.start")},
		{"unknown", []string{"bogus"}, []reply{{is: "no such command, try /help"}}, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rtorrentFake, client := newFakeRtorrent(t, handlerTorrents()...)
			rtorrentFake.set(func(f *fakeRtorrent) { f.downRate, f.upRate = 2048, 1024 })
			telegramFake := &fakeTelegram{sent: make(chan sentMessage, 8)}
			app := &application{
				bot: newTestBot(t, telegramFake, "123:SECRET"), rtorrent: client,
				logger: log.New(io.Discard, "", 0), token: "123:SECRET",
				masters: principals{ids: map[int64]struct{}{7: {}}}, botUsername: "ThisBot",
				noLive: true, state: &state{},
			}
			for _, command := range test.commands {
				app.handle(context.Background(), &models.Update{Message: &models.Message{
					From: &models.User{ID: 7}, Chat: models.Chat{ID: 111, Type: models.ChatTypePrivate}, Text: command,
				}})
			}
			app.wg.Wait()
			for i, want := range test.replies {
				var got sentMessage
				select {
				case got = <-telegramFake.sent:
				case <-time.After(2 * time.Second):
					t.Fatalf("reply %d never arrived", i)
				}
				if got.chatID != 111 {
					t.Fatalf("reply %d went to chat %d", i, got.chatID)
				}
				if want.is != "" && got.text != want.is {
					t.Fatalf("reply %d = %q, want %q", i, got.text, want.is)
				}
				for _, part := range want.has {
					if !strings.Contains(got.text, part) {
						t.Fatalf("reply %d = %q, want it to contain %q", i, got.text, part)
					}
				}
				for _, part := range want.lacks {
					if strings.Contains(got.text, part) {
						t.Fatalf("reply %d = %q, want it without %q", i, got.text, part)
					}
				}
			}
			select {
			case extra := <-telegramFake.sent:
				t.Fatalf("unexpected extra reply %q", extra.text)
			default:
			}
			if test.check != nil {
				test.check(t, rtorrentFake)
			}
		})
	}
}

func TestCountReportsEachState(t *testing.T) {
	// A different number of torrents in each state, so swapped counts show.
	var torrents rtapi.Torrents
	for n, state := range []string{rtapi.Leeching, rtapi.Seeding, rtapi.Complete, rtapi.Stopped, rtapi.Hashing, rtapi.Error} {
		for range n + 1 {
			torrent := &rtapi.Torrent{Name: state, Hash: fmt.Sprintf("%040X", len(torrents)), State: state}
			if state == rtapi.Error {
				torrent.Message = "failed"
			}
			torrents = append(torrents, torrent)
		}
	}
	_, client := newFakeRtorrent(t, torrents...)
	telegramFake := &fakeTelegram{sent: make(chan sentMessage, 1)}
	app := &application{
		bot: newTestBot(t, telegramFake, "123:SECRET"), rtorrent: client,
		logger: log.New(io.Discard, "", 0), token: "123:SECRET",
	}
	app.count(context.Background(), 111)
	expectSent(t, telegramFake.sent, 111, "Leeching: 1\nSeeding: 2\nComplete: 3\nStopped: 4\nHashing: 5\nError: 6\n\nTotal: 21")
}

func TestLiveUpdatesEditTheReply(t *testing.T) {
	rtorrentFake, client := newFakeRtorrent(t, handlerTorrents()...)
	rtorrentFake.set(func(f *fakeRtorrent) { f.downRate, f.upRate = 2048, 1024 })
	telegramFake := &fakeTelegram{sent: make(chan sentMessage, 8)}
	app := &application{
		bot: newTestBot(t, telegramFake, "123:SECRET"), rtorrent: client,
		logger: log.New(io.Discard, "", 0), token: "123:SECRET",
		interval: 50 * time.Millisecond, duration: 2, state: &state{},
	}
	app.speed(context.Background(), 111)
	expectSent(t, telegramFake.sent, 111, "↓ 2.0 KiB ↑ 1.0 KiB")
	rtorrentFake.set(func(f *fakeRtorrent) { f.downRate = 4096 })
	app.wg.Wait()
	edits := 0
	for _, method := range telegramFake.methods {
		if method == "editMessageText" {
			edits++
		}
	}
	// One edit for the new speed, and a final one that marks the reply stale.
	if edits != 2 {
		t.Fatalf("got %d edits, want 2: %v", edits, telegramFake.methods)
	}
}

// A live list learns the hashes again, to cut them, only when a torrent comes
// that it does not know.
func TestLiveListsKnowNewTorrents(t *testing.T) {
	old := &rtapi.Torrent{Name: "old", Hash: "ABCDE1" + strings.Repeat("0", 34), State: rtapi.Seeding, UpRate: 1}
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{old})
	app.noLive, app.interval, app.duration = false, time.Millisecond, 6
	looks, hashLists := 0, 0
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			switch method {
			case "d.multicall.filtered":
				if looks++; looks == 4 {
					f.torrents = append(f.torrents, &rtapi.Torrent{Name: "new", Hash: "ABCDE2" + strings.Repeat("0", 34), State: rtapi.Seeding, UpRate: 2})
				}
			case "d.multicall2":
				hashLists++
			}
		}
	})
	command(app, "active")
	if first := nextSent(t, telegramFake); !strings.HasPrefix(first.text, "<abc> old\n") {
		t.Fatalf("first = %q", first.text)
	}
	app.wg.Wait()
	if edit := lastEdit(t, telegramFake); !strings.Contains(edit.text, "<abcde1> old\n") || !strings.Contains(edit.text, "<abcde2> new\n") {
		t.Errorf("once another came = %q", edit.text)
	}
	if looks != 7 || hashLists != 2 {
		t.Errorf("listed the active torrents %d times, and every hash %d times, want 7 and 2", looks, hashLists)
	}
}

// rTorrent loads every torrent again when it restarts, so when it loaded them
// says little: latest, sort age, and cards go by when torrents first started,
// and by when they were loaded only for those never started.
func TestAddedTimesSurviveAnRTorrentRestart(t *testing.T) {
	restart := uint64(5000)
	hash := func(c string) string { return strings.Repeat(c, 40) }
	app, telegramFake, _ := buttonApp(t, rtapi.Torrents{
		{Name: "oldest", Hash: hash("A"), State: rtapi.Seeding, Started: 1000, Age: restart + 2},
		{Name: "newest", Hash: hash("B"), State: rtapi.Seeding, Started: 3000, Age: restart},
		{Name: "middle", Hash: hash("C"), State: rtapi.Seeding, Started: 2000, Age: restart + 1},
		{Name: "never started", Hash: hash("D"), State: rtapi.Stopped, Age: restart + 3},
	})
	newestFirst := "<ddd> never started\n<bbb> newest\n<ccc> middle\n<aaa> oldest\n"
	if got := lastSentText(t, telegramFake, app, "latest 4"); got != newestFirst {
		t.Errorf("latest = %q, want %q", got, newestFirst)
	}
	lastSentText(t, telegramFake, app, "sort age")
	if got := lastSentText(t, telegramFake, app, "list"); got != "<aaa> oldest\n<ccc> middle\n<bbb> newest\n<ddd> never started\n" {
		t.Errorf("list sorted by age = %q", got)
	}
	lastSentText(t, telegramFake, app, "sort rev age")
	if got := lastSentText(t, telegramFake, app, "list"); got != newestFirst {
		t.Errorf("list sorted by reversed age = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "info a"); !strings.Contains(got, "\nAdded: "+timeFromUnix(1000)+"\n") {
		t.Errorf("card = %q, want it added at %s", got, timeFromUnix(1000))
	}
}

// The other tests' rTorrent answers without a connection; this one is reached
// over SCGI, as a real one is.
func TestCommandsOverSCGI(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	app.rtorrent = rtorrentFake.listen()
	loadByName(rtorrentFake, "release")
	for text, want := range map[string]string{
		"list":                        "<aaa> Debian\n",
		"info ccc":                    "Arch\nStopped",
		"stop aaa bbb":                "Stopped: Debian, Ubuntu",
		"check zzz":                   `check: no torrent matches hash prefix "zzz"`,
		"add " + magnetFor("release"): "Added: <",
	} {
		command(app, text)
		app.wg.Wait()
		if got := nextSent(t, telegramFake).text; !strings.HasPrefix(got, want) {
			t.Errorf("%s = %q, want %q", text, got, want)
		}
	}
	if got := strings.Join(hashesCalled(rtorrentFake, "d.stop"), ""); got != "AB" {
		t.Errorf("stopped %q", got)
	}
}
