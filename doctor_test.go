package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// healthy returns a bot with nothing wrong, its fakes, and its data root, where
// two of its three torrents have data.
func healthy(t *testing.T) (*application, *fakeTelegram, *fakeRtorrent, string) {
	t.Helper()
	root := t.TempDir()
	writeFiles(t, root, map[string]int{"Film.mkv": 3, "Show/1.mkv": 2})
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{
		{Name: "Film.mkv", Hash: hashOf("film"), State: rtapi.Seeding, Size: 3, Completed: 3, Path: filepath.Join(root, "Film.mkv"), Directory: root},
		{Name: "Show", Hash: hashOf("show"), State: rtapi.Leeching, Size: 4, Completed: 2, Path: filepath.Join(root, "Show"), Directory: filepath.Join(root, "Show"), MultiFile: true},
		{Name: "New", Hash: hashOf("new"), State: rtapi.Leeching, Size: 4, Path: filepath.Join(root, "New"), Directory: root},
	})
	rtorrentFake.freeSpace = 80 << 30
	rtorrentFake.peers = map[string][]bool{hashOf("film"): {false, true, false}}
	app.setDataRoot(root, finding{fine, "for the log"})
	app.lowDisk = 5 << 30
	app.state = &state{path: filepath.Join(t.TempDir(), "state.json")}
	app.telegramClock = new(serverClock)
	app.telegramClock.read(dated(time.Now().Add(-5*time.Second)), time.Now())
	return app, telegramFake, rtorrentFake, root
}

// dated is an answer from a server whose clock says at.
func dated(at time.Time) *http.Response {
	return &http.Response{Header: http.Header{"Date": {at.UTC().Format(http.TimeFormat)}}}
}

// problems are what was found that is wrong or doubtful, a line each.
func problems(found checkup) []string {
	var lines []string
	for _, one := range found {
		if one.rating == wrong || one.rating == doubtful {
			lines = append(lines, one.rating+" "+one.text)
		}
	}
	return lines
}

type httpDoerFunc func(*http.Request) (*http.Response, error)

func (f httpDoerFunc) Do(request *http.Request) (*http.Response, error) { return f(request) }

// /doctor tells of a newer release, and nothing when there is none, or when
// GitHub cannot be asked.
func TestDoctorTellsOfANewerRelease(t *testing.T) {
	app, _, _, _ := healthy(t)
	defer func(before string) { version = before }(version)
	asked := 0
	for _, test := range []struct{ version, answer, newer string }{
		{"3.3.0", `{"tag_name": "v3.4.0", "name": "x"}`, "3.4.0"},
		{"3.3.0", `{"tag_name": "v3.10.0"}`, "3.10.0"},
		{"v3.9.9", `{"tag_name": "v4.0.0"}`, "4.0.0"},
		{"3.3.0", `{"tag_name": "v3.3.0"}`, ""},
		{"3.10.0", `{"tag_name": "v3.9.0"}`, ""},
		{"3.3.0", `{"tag_name": "nightly"}`, ""},
		{"3.3.0", `{"message": "API rate limit exceeded"}`, ""},
		{"3.3.0", `<html>`, ""},
		{"3.3.0", "", ""},
		{"dev", "not asked for", ""},
		{"3.3.0-SNAPSHOT-abc", "not asked for", ""},
	} {
		version = test.version
		app.httpClient = httpDoerFunc(func(request *http.Request) (*http.Response, error) {
			asked++
			if deadline, ok := request.Context().Deadline(); !ok || time.Until(deadline) > examineTimeout {
				t.Error("GitHub has all the time in the world")
			}
			if request.URL.String() != latestRelease || test.answer == "not asked for" {
				t.Errorf("%s: it asked %s", test.version, request.URL)
			}
			if test.answer == "" {
				return nil, errors.New("no route to host")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(test.answer))}, nil
		})
		var found checkup
		app.examineSelf(t.Context(), &found)
		want := ""
		if test.newer != "" {
			want = "rtelegram " + test.newer + " is out: https://github.com/pyed/rtelegram/releases"
		}
		var got string
		for _, one := range found {
			if strings.Contains(one.text, " is out") {
				got = one.text
			}
		}
		if got != want || len(problems(found)) > 0 {
			t.Errorf("%s, with %q: %q, want %q, and the problems %q", test.version, test.answer, got, want, problems(found))
		}
	}
	if asked != 9 {
		t.Errorf("it asked GitHub %d times", asked)
	}
}

func TestDoctorFindsNothingWrong(t *testing.T) {
	app, telegramFake, rtorrentFake, root := healthy(t)
	indexerFake := newFakeIndexer(t)
	app.indexer = newIndexer(indexerFake.server.URL+"/api", indexerKey)
	at := time.Date(2026, time.March, 1, 9, 5, 0, 0, time.FixedZone("CET", 3600))
	app.now = func() time.Time { return at }
	rtorrentFake.clock = app.now
	app.startedAt = at.Add(-50 * time.Hour)

	command(app, "/doctor")
	got := nextSent(t, telegramFake)
	want := []string{
		"🩺 Everything looks fine.", "",
		"✅ rTorrent 0.9.8/0.13.8, with 3 torrents loaded, answers in * ms",
		"✅ It keeps its torrents across restarts, in /session",
		"✅ Peers can reach rTorrent on port 6890: 1 of 3 connected to it themselves",
		"✅ 80.0 GiB is free where rTorrent saves data",
		"✅ No torrent has an error",
		"✅ The data of the 2 torrents looked at is there, beneath " + root,
		"✅ The indexer answers in * ms",
		"✅ The bot keeps its settings in " + app.state.path,
		"ℹ️ rtelegram " + version + " for " + runtime.GOOS + "/" + runtime.GOARCH + ", running for 2d2h",
		"ℹ️ It is 09:05 on Sun 1 Mar here (CET, UTC+01:00), which digests and quiet hours go by",
	}
	lines := strings.Split(got.text, "\n")
	if len(lines) != len(want) {
		t.Fatalf("/doctor said %d lines, want %d:\n%s", len(lines), len(want), got.text)
	}
	for i, line := range lines {
		before, after, timed := strings.Cut(want[i], "*") // a time that differs
		if line != want[i] && !(timed && strings.HasPrefix(line, before) && strings.HasSuffix(line, after)) {
			t.Errorf("line %d is %q, want %q", i+1, line, want[i])
		}
	}
	if !slices.Equal(buttonTexts(got.buttons), []string{"🔄 Check again=dr"}) {
		t.Errorf("the buttons are %q", buttonTexts(got.buttons))
	}
	if entries, err := os.ReadDir(filepath.Dir(app.state.path)); err != nil || len(entries) > 0 {
		t.Errorf("looking left %v, %v where the state goes", entries, err)
	}

	// The button looks again, also once the bot has restarted.
	app.screens = screenStore{}
	rtorrentFake.set(func(f *fakeRtorrent) { f.session = "" })
	press(app, master, got.messageID, "dr")
	if edit := lastEdit(t, telegramFake); edit.messageID != got.messageID || len(edit.buttons) != 1 ||
		!strings.HasPrefix(edit.text, "🩺 1 thing to look at:\n\n❌ rTorrent has no session directory, so it forgets its torrents when it stops.") ||
		!strings.Contains(edit.text, "\n\n✅ rTorrent 0.9.8/0.13.8, with 3 torrents loaded") {
		t.Errorf("checking again showed %+v", edit)
	}
	if answer := lastAnswer(t, telegramFake); answer.text != "Checked" || answer.alert {
		t.Errorf("the button answered %+v", answer)
	}
}

func TestDoctorSaysWhatIsWrongFirst(t *testing.T) {
	found := checkup{{fine, "a"}, {doubtful, "b"}, {neutral, "c"}, {wrong, "d"}, {doubtful, "e"}}
	if got, want := found.report(), "🩺 3 things to look at:\n\n❌ d\n\n⚠️ b\n\n⚠️ e\n\n✅ a\nℹ️ c"; got != want {
		t.Errorf("the report is %q, want %q", got, want)
	}
	if !found.failed() || found[:3].failed() {
		t.Error("only what is wrong fails, and not what is doubtful")
	}
}

func TestVersionsWithFaults(t *testing.T) {
	const freezes, crashes = "This version of rTorrent can freeze ", "This version of rTorrent can crash "
	for version, want := range map[string]string{
		"0.16.0/0.16.0": freezes, "0.16.12/0.16.12": freezes, "0.16.13/0.16.13": crashes, "0.16.18/0.16.18": crashes, "0.16.19/0.16.19": "", "0.16.33/0.16.33": "",
		"0.9.8/0.13.8": "", "0.15.7/0.15.7": "", "0.17.1/0.17.1": "", "1.0.16/1.0.16": "", "0.16.5": "", "": "",
	} {
		if got := knownFaults(version); (got == "") != (want == "") || !strings.HasPrefix(got, want) || canFreeze(version) != (want == freezes) {
			t.Errorf("knownFaults(%q) = %q", version, got)
		}
	}
}

func TestDoctorFindsWhatIsWrong(t *testing.T) {
	failing := func(name, message string) *rtapi.Torrent {
		return &rtapi.Torrent{Name: name, Hash: hashOf(name), State: rtapi.Error, Size: 4, Completed: 4, Message: message}
	}
	tests := []struct {
		name  string
		spoil func(app *application, rtorrentFake *fakeRtorrent, root string)
		want  []string // how each line begins
	}{
		{"nothing", func(*application, *fakeRtorrent, string) {}, nil},
		{"rTorrent refuses", func(_ *application, f *fakeRtorrent, _ string) { f.faults = map[string]bool{"session.path": true} },
			[]string{"❌ rTorrent refused: refused."}},
		{"rTorrent's clock is ahead", func(_ *application, f *fakeRtorrent, _ string) {
			f.clock = func() time.Time { return time.Now().Add(2*time.Hour + 30*time.Second) }
		}, []string{"⚠️ rTorrent's clock is 2h ahead of this machine's, and the ages of torrents are off by as much"}},
		{"rTorrent's clock is behind", func(_ *application, f *fakeRtorrent, _ string) {
			f.clock = func() time.Time { return time.Now().Add(-90 * time.Second) }
		}, []string{"⚠️ rTorrent's clock is 1m30s behind this machine's"}},
		{"rTorrent's clock is off by little", func(_ *application, f *fakeRtorrent, _ string) {
			f.clock = func() time.Time { return time.Now().Add(-50 * time.Second) }
		}, nil},
		{"an rTorrent that can crash", func(_ *application, f *fakeRtorrent, _ string) { f.library = "0.16.18" },
			[]string{"⚠️ This version of rTorrent can crash when a torrent is removed"}},
		{"one that can freeze as well", func(_ *application, f *fakeRtorrent, _ string) { f.library = "0.16.12" },
			[]string{"⚠️ This version of rTorrent can freeze when a tracker answers"}},
		{"one that no longer does", func(_ *application, f *fakeRtorrent, _ string) { f.library = "0.16.19" }, nil},
		{"a closed port", func(_ *application, f *fakeRtorrent, _ string) {
			f.peers = map[string][]bool{hashOf("film"): make([]bool, 6), hashOf("show"): make([]bool, 4)}
		}, []string{"⚠️ Port 6890 seems closed to peers: rTorrent connected to 10, and none to it. Forward it in the router"}},
		{"too few peers to tell", func(_ *application, f *fakeRtorrent, _ string) {
			f.peers = map[string][]bool{hashOf("film"): make([]bool, 9)}
		}, nil},
		{"a full disk", func(_ *application, f *fakeRtorrent, _ string) { f.freeSpace = 1 << 30 },
			[]string{"⚠️ Only 1.0 GiB is free where rTorrent saves data"}},
		{"torrents with errors", func(_ *application, f *fakeRtorrent, _ string) {
			deleted := failing("deleted", `Tracker: [Failure reason "Unregistered torrent"]`)
			deleted.Private, deleted.TrackerCount = true, 1
			f.torrents = append(f.torrents, failing("missing", missingData+", but hash check returned unfinished chunks."), failing("missing too", missingData),
				failing("halted", "Low diskspace."), deleted, failing("timed out", "Tracker: [Timeout was reached]"))
			for _, torrent := range f.torrents[3:6] {
				f.runOf(torrent).idle = true
			}
		}, []string{
			"❌ The data of 2 torrents is missing: is its disk mounted? See /errors",
			"❌ rTorrent has trouble with 1 torrent: see /errors",
			"⚠️ Trackers deleted 1 torrent: see /unregistered",
			"⚠️ Trackers have errors for 1 torrent: see /errors",
		}},
		{"damaged data", func(app *application, f *fakeRtorrent, _ string) {
			app.state.data.Damaged = map[string]damage{hashOf("film"): {}, hashOf("show"): {}}
			f.torrents = append(f.torrents, failing("halted", "Low diskspace."))
			f.runOf(f.torrents[3]).idle = true
		}, []string{"❌ The data of 2 torrents is damaged: see /scrub", "❌ rTorrent has trouble with 1 torrent"}},
		{"no data root that works", func(app *application, _ *fakeRtorrent, _ string) {
			app.setDataRoot("", finding{doubtful, "/get, /scrub, and deldata are off: why"})
		}, []string{"⚠️ /get, /scrub, and deldata are off: why"}},
		{"no data root on purpose", func(app *application, _ *fakeRtorrent, _ string) {
			app.setDataRoot("", finding{neutral, "/get, /scrub, and deldata are off (-data-root off)"})
		}, nil},
		{"a data root that is not there", func(app *application, _ *fakeRtorrent, root string) {
			app.setDataRoot(filepath.Join(root, "gone"), finding{})
		}, []string{"❌ /get, /scrub, and deldata work beneath */gone, which cannot be opened: "}},
		{"some data elsewhere", func(_ *application, f *fakeRtorrent, root string) {
			f.torrents[0].Directory = filepath.Join(filepath.Dir(root), "elsewhere")
		}, []string{"⚠️ /get, /scrub, and deldata work beneath *, and the data of 1 of the 2 torrents looked at is elsewhere, such as */elsewhere/Film.mkv. Set -data-root"}},
		{"all data elsewhere", func(app *application, _ *fakeRtorrent, _ string) {
			app.paths = mapped(t, "/downloads", filepath.ToSlash(app.dataRoot))
		},
			[]string{"❌ /get, /scrub, and deldata work beneath *, and the data of 2 of the 2 torrents looked at is elsewhere, such as */Film.mkv. Set -data-root"}},
		{"some data gone", func(_ *application, _ *fakeRtorrent, root string) { os.Remove(filepath.Join(root, "Film.mkv")) },
			[]string{"⚠️ The data of 1 of the 2 torrents looked at is not there, such as */Film.mkv. Is its disk mounted?"}},
		{"all data gone", func(_ *application, _ *fakeRtorrent, root string) {
			os.Remove(filepath.Join(root, "Film.mkv"))
			os.RemoveAll(filepath.Join(root, "Show"))
		}, []string{"❌ The data of 2 of the 2 torrents looked at is not there, such as */Film.mkv."}},
		{"data gone and elsewhere", func(_ *application, f *fakeRtorrent, root string) {
			f.torrents[0].Directory = filepath.Dir(root)
			os.RemoveAll(filepath.Join(root, "Show"))
		}, []string{"❌ /get, /scrub, and deldata work beneath *, and the data of 1 of", "❌ The data of 1 of the 2 torrents looked at is not there"}},
		{"no way to save", func(app *application, _ *fakeRtorrent, root string) {
			app.state.path = filepath.Join(root, "Film.mkv", "state.json")
		}, []string{"❌ The bot cannot save its settings, so a restart loses what changes: "}},
		{"messages that wait", func(app *application, _ *fakeRtorrent, _ string) { app.state.data.Outbox = make([]notice, 2) },
			[]string{"⚠️ 2 messages wait for Telegram to take them"}},
		{"a message that waits", func(app *application, _ *fakeRtorrent, _ string) { app.state.data.Outbox = make([]notice, 1) },
			[]string{"⚠️ 1 message waits for Telegram to take it"}},
		{"a clock that is behind", func(app *application, _ *fakeRtorrent, _ string) {
			app.telegramClock.read(dated(time.Now().Add(3*time.Hour+5*time.Second)), time.Now())
		}, []string{"❌ This machine's clock is 3h behind Telegram's, and digests and quiet hours are off by as much."}},
		{"a clock that is ahead", func(app *application, _ *fakeRtorrent, _ string) {
			app.telegramClock.read(dated(time.Now().Add(-49*time.Hour)), time.Now())
			app.telegramClock.read(&http.Response{}, time.Now()) // which says nothing new
		}, []string{"❌ This machine's clock is 2d1h ahead of Telegram's"}},
		{"unsafe settings", func(app *application, _ *fakeRtorrent, _ string) {
			app.warnings = []string{"rTorrent's port is open", "the indexer's key is not safe"}
		}, []string{"⚠️ rTorrent's port is open", "⚠️ The indexer's key is not safe"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app, _, rtorrentFake, root := healthy(t)
			test.spoil(app, rtorrentFake, root)
			found := app.examine(t.Context())
			got := problems(found)
			if len(got) != len(test.want) {
				t.Fatalf("found %d problems, want %d:\n%s", len(got), len(test.want), strings.Join(got, "\n"))
			}
			allThere := slices.ContainsFunc(found, func(one finding) bool { return strings.Contains(one.text, "looked at is there, beneath") })
			if allThere && strings.Contains(strings.Join(got, "\n"), "looked at is ") {
				t.Error("says that all of the data is there, too")
			}
			for i, line := range got {
				rest, ok := filepath.ToSlash(line), true
				for part := range strings.SplitSeq(test.want[i], "*") { // a path that differs
					at := strings.Index(rest, part)
					if ok = ok && at >= 0 && (at == 0 || rest != filepath.ToSlash(line)); ok {
						rest = rest[at+len(part):]
					}
				}
				if !ok {
					t.Errorf("problem %d is %q, want %q", i+1, line, test.want[i])
				}
			}
		})
	}
}

// Nothing shows whether peers can connect before some have, nor whether the
// data is where rTorrent says before there is any.
func TestDoctorSaysWhatItCannotTell(t *testing.T) {
	app, _, rtorrentFake, root := healthy(t)
	rtorrentFake.peers, rtorrentFake.torrents = nil, rtorrentFake.torrents[2:]
	report := app.examine(t.Context()).report()
	for _, line := range []string{
		"\nℹ️ Whether peers can reach rTorrent on port 6890 shows once more are connected\n",
		"\nℹ️ /get, /scrub, and deldata work beneath " + root + ". Whether the data is there shows once a torrent has some\n",
	} {
		if !strings.Contains(report, line) {
			t.Errorf("%q is not in %s", line, report)
		}
	}
	if found := reachable("0", rtapi.Connections{Incoming: 3}); found.rating != doubtful || !strings.HasPrefix(found.text, "rTorrent does not listen for peers") {
		t.Errorf("without a port it found %+v", found)
	}
	for _, test := range []struct {
		took time.Duration
		want finding
	}{
		{0, finding{fine, "rTorrent 0.9.8, with 1 torrent loaded, answers in 1 ms"}},
		{999 * time.Millisecond, finding{fine, "rTorrent 0.9.8, with 1 torrent loaded, answers in 999 ms"}},
		{1540 * time.Millisecond, finding{doubtful, "rTorrent 0.9.8, with 1 torrent loaded, took 1.5 s to answer. It is busy, as while it checks data, or waits for a slow disk"}},
	} {
		if found := answering("0.9.8", 1, test.took); found != test.want {
			t.Errorf("answering after %s it found %+v, want %+v", test.took, found, test.want)
		}
	}
	if got := reason(&fs.PathError{Op: "open", Path: "/data", Err: syscall.ENOENT}); got != syscall.ENOENT.Error() {
		t.Errorf("the reason is %q", got)
	}
	if name, hint := zoneName(time.Unix(0, 0).UTC()); name != "UTC" || hint != ". Set -timezone to go by yours" {
		t.Errorf("UTC is %q, %q", name, hint)
	}
	if name, hint := zoneName(time.Unix(0, 0).In(time.FixedZone("+03", 3*3600))); name != "UTC+03:00" || hint != "" {
		t.Errorf("a zone without a name is %q, %q", name, hint)
	}
	if name, _ := zoneName(time.Unix(0, 0).In(time.FixedZone("GMT", 0))); name != "GMT, UTC+00:00" {
		t.Errorf("GMT is %q", name)
	}
}

// It looks at the data of a sample of a large library, from all over it, and
// leaves out what is being checked, is missing already, or has no data yet.
func TestDoctorSamplesALargeLibrary(t *testing.T) {
	app, _, rtorrentFake, _ := healthy(t)
	torrents := seedingTorrents(1000)
	asked := make(map[string]bool) // every 34th
	for i, torrent := range torrents {
		torrent.Completed, torrent.Directory = 1, "/downloads"
		asked[torrent.Hash] = i%34 == 0
	}
	torrents[34].State, torrents[68].Completed = rtapi.Hashing, 0
	torrents[102].State, torrents[102].Message = rtapi.Error, missingData+"."
	torrents[136].Name, torrents[136].Path = "a/b", "" // whose file could have any name
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = torrents
		f.runOf(torrents[102]).idle = true
	})
	some, err := app.someWithData(t.Context())
	if err != nil || len(some) != 26 {
		t.Fatalf("picked %d torrents, %v; want 26 of the 30 asked about", len(some), err)
	}
	for _, torrent := range some {
		if !asked[torrent.Hash] || slices.Contains(hashesOf(rtapi.Torrents{torrents[34], torrents[68], torrents[102], torrents[136]}), torrent.Hash) {
			t.Errorf("picked %s", torrent.Name)
		}
	}
	if last := some[len(some)-1].Hash; last != torrents[986].Hash {
		t.Errorf("the last one picked is %s", last)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = torrents[200 : 200+dataSample] })
	if some, err := app.someWithData(t.Context()); err != nil || len(some) != dataSample {
		t.Errorf("picked %d of %d torrents, %v", len(some), dataSample, err)
	}
}

func TestDoctorTellsWhyRTorrentDoesNotAnswer(t *testing.T) {
	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "unix", Err: err} }
	web := func(status int) error {
		return &rtapi.HTTPError{Address: "http://nas.example/RPC2", Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), StatusCode: status}
	}
	for _, test := range []struct {
		err  error
		want string // what the hint contains
	}{
		{dial(os.NewSyscallError("connect", syscall.ENOENT)), "Its socket is not there"},
		{dial(os.NewSyscallError("connect", fs.ErrPermission)), "run it as the user rTorrent runs as"},
		{dial(os.NewSyscallError("connect", syscall.ECONNREFUSED)), "Nothing listens there"},
		{dial(os.NewSyscallError("connectex", windowsRefused)), "Nothing listens there"},
		{dial(&net.DNSError{Err: "no such host", Name: "rtorrent", IsNotFound: true}), "Is that the right name?"},
		{fmt.Errorf("rtapi: %w", context.DeadlineExceeded), "It may be busy"},
		{web(http.StatusUnauthorized), "Check the user name and password in -url."},
		{web(http.StatusForbidden), "Check the user name and password in -url."},
		{web(http.StatusNotFound), "often is /RPC2"},
		{web(http.StatusBadGateway), "rTorrent behind it is not"},
		{web(http.StatusTeapot), ""},
		{errors.New("something else"), ""},
	} {
		if hint := outageHint(test.err); !strings.Contains(hint, test.want) || (hint == "") != (test.want == "") {
			t.Errorf("the hint for %v is %q, want %q", test.err, hint, test.want)
		}
	}

	// What the chat reads, with nothing else about rTorrent, whose address is
	// nobody's business there.
	app, _, _, _ := healthy(t)
	for _, test := range []struct {
		status int
		body   string
		want   string
	}{
		{http.StatusBadGateway, "", "❌ rTorrent is not answering: its web server says 502 Bad Gateway. The web server is there, and rTorrent behind it is not: is it running?"},
		{http.StatusOK, "<html>", "❌ rTorrent does not answer as it should: "},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			w.Write([]byte(test.body))
		}))
		client, err := rtapi.NewClient(server.URL + "/RPC2")
		if err != nil {
			t.Fatal(err)
		}
		app.rtorrent = client
		found := app.examine(t.Context())
		server.Close()
		if got := problems(found); len(got) != 1 || !strings.HasPrefix(got[0], test.want) || strings.Contains(got[0], "127.0.0.1") {
			t.Errorf("%d %q: found %q, want %q", test.status, test.body, got, test.want)
		}
		if len(found) != 4 { // with what is known of the bot itself
			t.Errorf("found %+v", found)
		}
	}
}

func TestDoctorAsksTheIndexer(t *testing.T) {
	app, _, _, _ := healthy(t)
	indexerFake := newFakeIndexer(t)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html><body>Welcome</body></html>")
	}))
	t.Cleanup(page.Close)
	prowlarr := newFakeProwlarr(t)
	sonarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"appName": "Sonarr"}`)
	}))
	t.Cleanup(sonarr.Close)
	for _, test := range []struct{ endpoint, key, want string }{
		{indexerFake.server.URL + "/api", indexerKey, ""},
		{indexerFake.server.URL + "/api", "wrong", "❌ /find and /watch do not work: the indexer says Invalid API Key [REDACTED]"},
		{indexerFake.server.URL + "/elsewhere", indexerKey, "❌ /find and /watch do not work: indexer: HTTP 404 Not Found"},
		{page.URL + "/1/api", indexerKey, "❌ /find and /watch do not work: what answers at " + indexerName(page.URL) + "1/api is not a Torznab indexer"},
		{page.URL, indexerKey, "❌ /find and /watch do not work: " + noProwlarr(page.URL)},
		{prowlarr.server.URL, indexerKey, ""},
		{prowlarr.server.URL, "wrong", "❌ /find and /watch do not work: indexer: HTTP 401 Unauthorized"},
		{sonarr.URL, indexerKey, "❌ /find and /watch do not work: " + noProwlarr(sonarr.URL)},
	} {
		app.indexer = newIndexer(test.endpoint, test.key)
		if got := strings.Join(problems(app.examine(t.Context())), "\n"); got != test.want {
			t.Errorf("%s with %s: found %q, want %q", test.endpoint, test.key, got, test.want)
		}
	}
	if searched := append(indexerFake.queries, prowlarr.queries...); len(searched) > 0 {
		t.Errorf("searched for %q", searched)
	}
}

// What a file's permissions keep the bot from, on systems that have them.
func TestDoctorChecksPermissions(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs file permissions that hold for the user who runs the test")
	}
	app, _, _, root := healthy(t)
	t.Cleanup(func() { os.Chmod(root, 0o700); os.Chmod(filepath.Join(root, "Film.mkv"), 0o600) })
	for path, mode := range map[string]os.FileMode{root: 0o500, filepath.Join(root, "Film.mkv"): 0} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	got := problems(app.examine(t.Context()))
	want := []string{
		"⚠️ The bot may not read the data of 1 of the 2 torrents looked at, such as " + root + "/Film.mkv. Run it as the user rTorrent runs as",
		"⚠️ deldata cannot delete in " + root + " (permission denied). Run the bot as the user rTorrent runs as, and if it runs in a container, mount the data writable",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
}

func TestStateCheckLeavesNothingBehind(t *testing.T) {
	dir := t.TempDir()
	s := &state{path: filepath.Join(dir, "new", "folder", "state.json")}
	if err := s.check(); err != nil {
		t.Errorf("a state whose folder is still to be made: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		t.Errorf("checking left %v, %v", entries, err)
	}
	if err := (&state{}).check(); err != nil {
		t.Errorf("a state that is not saved: %v", err)
	}
	writeFiles(t, dir, map[string]int{"file": 1})
	if err := (&state{path: filepath.Join(dir, "file", "state.json")}).check(); err == nil {
		t.Error("a state in a file is fine")
	}
}

// -doctor prints what it finds, with whether Telegram takes the token, and
// ends. It keeps off what belongs to a bot that runs at the same time.
func TestTheDoctorFlag(t *testing.T) {
	root := t.TempDir()
	rtorrentFake, _ := newFakeRtorrent(t, &rtapi.Torrent{Name: "New", Hash: hashOf("new"), State: rtapi.Leeching, Size: 4, Directory: root})
	rtorrentFake.freeSpace = 80 << 30
	telegrams := map[string]*fakeTelegram{
		"123:SECRET":  {clockAhead: 2 * time.Hour},
		"123:REFUSED": {getMe: []telegramReply{{http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`}}},
		"123:AWAY":    {getMe: []telegramReply{{}}},
	}
	for _, test := range []struct {
		name  string
		env   map[string]string
		fails bool
		want  []string
	}{
		{"all is well", map[string]string{"RT_TOKEN": "123:FINE"}, false, []string{"🩺 Everything looks fine.\n\n✅ Telegram knows the bot as @rtelegram_bot\n✅ rTorrent 0.9.8/0.13.8, with "}},
		{"a wrong clock", map[string]string{"RT_TOKEN": "123:SECRET"}, true, []string{"\n❌ This machine's clock is 1h59m behind Telegram's"}},
		{"a refused token", map[string]string{"RT_TOKEN": "123:REFUSED"}, true, []string{"\n❌ Telegram refuses the token: ", "@BotFather has the right one", "✅ rTorrent 0.9.8/0.13.8, with 1 torrent loaded, answers in "}},
		{"no Telegram", map[string]string{"RT_TOKEN": "123:AWAY"}, true, []string{"\n❌ Telegram is not answering: "}},
		{"the first run", map[string]string{"RT_TOKEN": "123:FINE", "RT_MASTERS": "1"}, false, []string{"🩺 1 thing to look at:\n\n⚠️ The only master is 1, a placeholder."}},
		{"an indexer that is not there", map[string]string{"RT_TOKEN": "123:FINE", "RT_INDEXER_URL": "http://indexer.test/api", "RT_INDEXER_KEY": indexerKey}, true, []string{
			"\n❌ /find and /watch do not work: indexer: ", "\n⚠️ The indexer's API key crosses the network readably"}},
		{"a data root", map[string]string{"RT_TOKEN": "123:FINE", "RT_DATA_ROOT": root}, false, []string{"\nℹ️ /get, /scrub, and deldata work beneath " + root + ". "}},
	} {
		t.Run(test.name, func(t *testing.T) {
			telegrams["123:FINE"] = &fakeTelegram{}
			dir := t.TempDir()
			env := map[string]string{"RT_MASTERS": "7", "RT_URL": "http://rtorrent.test/RPC2", "RT_STATE": filepath.Join(dir, "state", "state.json"), "RT_LOGFILE": filepath.Join(dir, "rtelegram.log")}
			for name, value := range test.env {
				env[name] = value
			}
			var stdout, stderr strings.Builder
			err := runIn(t.Context(), world{network: fakeNet{rtorrentFake, telegrams}}, []string{"-doctor"}, testEnv(env), &stdout, &stderr)
			if (err != nil) != test.fails || stderr.Len() > 0 {
				t.Errorf("ended with %v, and wrote %q", err, stderr.String())
			}
			for _, want := range test.want {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("%q is not in %s", want, stdout.String())
				}
			}
			if strings.Contains(stdout.String(), "running for") {
				t.Errorf("a bot that does not run says for how long it does: %s", stdout.String())
			}
			if strings.Contains(stdout.String(), "REFUSED") || strings.Contains(stdout.String(), "AWAY") || strings.Contains(stdout.String(), indexerKey) {
				t.Errorf("a secret is in %s", stdout.String())
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
				t.Errorf("it left %v, %v", entries, err)
			}
		})
	}
}
