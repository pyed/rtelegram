package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// A fakeNet is a network for the whole bot: requests to rtorrent.test go
// to a fake rTorrent, those to this machine to what listens here, and others to
// the fake Telegram of the token they have.
type fakeNet struct {
	rtorrent *fakeRtorrent
	telegram map[string]*fakeTelegram
}

func (n fakeNet) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host == "rtorrent.test" {
		return n.rtorrent.RoundTrip(request)
	}
	if request.URL.Hostname() == "127.0.0.1" {
		return (&http.Transport{DisableKeepAlives: true}).RoundTrip(request)
	}
	token, _, _ := strings.Cut(strings.TrimPrefix(request.URL.Path, "/bot"), "/")
	telegramFake, ok := n.telegram[token]
	if request.URL.Host != "api.telegram.org" || !ok {
		return nil, errors.New("no such host")
	}
	response, err := telegramFake.Do(request)
	if err == nil {
		response.Header.Set("Date", time.Now().Add(telegramFake.clockAhead).UTC().Format(http.TimeFormat))
	}
	return response, err
}

// A botRun is rtelegram as main runs it.
type botRun struct {
	stop context.CancelFunc
	done chan error
	logs bytes.Buffer // to read once it is done
}

// startBot runs the bot on a network, with settings from the environment. It ends
// with the test at the latest.
func startBot(t *testing.T, network http.RoundTripper, env map[string]string) *botRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	bot := &botRun{stop: cancel, done: make(chan error, 1)}
	finished := make(chan struct{})
	settings := map[string]string{"RT_MASTERS": "7", "RT_URL": "http://rtorrent.test/RPC2", "RT_STATE": filepath.Join(t.TempDir(), "state.json")}
	maps.Copy(settings, env)
	go func() {
		defer close(finished)
		bot.done <- runIn(ctx, world{network: network}, nil, testEnv(settings), &bot.logs, &bot.logs)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	return bot
}

// end waits for the bot to end, and returns its error and its log.
func (b *botRun) end(t *testing.T) (error, string) {
	t.Helper()
	select {
	case err := <-b.done:
		return err, b.logs.String()
	case <-time.After(10 * time.Second):
		t.Fatal("the bot does not end")
		return nil, ""
	}
}

// privately is an update with a message from the user from, in their private
// chat.
func privately(id int, from int64, text string) string {
	quoted, _ := json.Marshal(text)
	return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":0,"text":%s,"from":{"id":%d,"first_name":"x"},"chat":{"id":%d,"type":"private"}}}`,
		id, id, quoted, from, from)
}

// The bot from its start to its end. It starts while Telegram cannot be
// reached, as when a NAS boots before its network is up, and goes on once it
// can; it sends what waited since before, answers its master, and saves what
// it has to remember as it ends.
func TestTheWholeBot(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	before, err := loadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := before.update(func(data *stateData) {
		data.Outbox = []notice{{ChatID: 7, Text: "from before", Since: time.Now()}}
	}); err != nil {
		t.Fatal(err)
	}
	rtorrentFake, _ := newFakeRtorrent(t, handlerTorrents()...)
	telegramFake := &fakeTelegram{sent: make(chan sentMessage, 10), incoming: make(chan string, 10), getMe: []telegramReply{{}}}
	// Another bot's token was revoked, which Telegram says once it is reached.
	revokedFake := &fakeTelegram{getMe: []telegramReply{{}, {http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`}}}
	network := fakeNet{rtorrentFake, map[string]*fakeTelegram{"123:SECRET": telegramFake, "123:REVOKED": revokedFake}}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	links := "http://" + free.Addr().String() + "/files"
	free.Close()
	bot := startBot(t, network, map[string]string{"RT_TOKEN": "123:SECRET", "RT_STATE": statePath, "RT_DATA_ROOT": t.TempDir(), "RT_LINK_URL": links})
	revoked := startBot(t, network, map[string]string{"RT_TOKEN": "123:REVOKED"})

	if got := nextSent(t, telegramFake); got.chatID != 7 || got.text != "from before" {
		t.Fatalf("first sent %+v", got)
	}
	// The menu is registered, and what came with starting is saved, before the
	// list comes, whose buttons are saved only as the bot ends. The state file
	// is not looked at meanwhile: Windows replaces no file that is open.
	registered := func() bool {
		telegramFake.mu.Lock()
		defer telegramFake.mu.Unlock()
		return telegramFake.commands != ""
	}
	for tries := 0; !registered(); tries++ {
		if tries == 500 {
			t.Fatal("the command menu was not registered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	telegramFake.incoming <- privately(1, 8, "/list")
	telegramFake.incoming <- privately(2, 7, "/list")
	if got := nextSent(t, telegramFake); got.chatID != 7 || !strings.HasPrefix(got.text, "<aaa> Debian\n") || len(got.buttons) == 0 {
		t.Fatalf("answered /list with %+v", got)
	}
	telegramFake.incoming <- `{"update_id":3,"inline_query":{"id":"typed","from":{"id":7,"first_name":"x"},"query":"ubu","offset":"","chat_type":"sender"}}`
	for tries := 0; ; tries++ {
		telegramFake.mu.Lock()
		answers := telegramFake.typed
		telegramFake.mu.Unlock()
		if len(answers) == 1 && answers[0].id == "typed" && strings.HasSuffix(answers[0].lines(), "|/info bbb") {
			break
		}
		if tries == 500 {
			t.Fatalf("typing ubu got %+v", answers)
		}
		time.Sleep(10 * time.Millisecond)
	}
	telegramFake.incoming <- privately(4, 7, "/doctor")
	if got := nextSent(t, telegramFake); !strings.Contains(got.text, ", running for ") || strings.Contains(got.text, "clock") || !strings.Contains(got.text, "Links to files work, at "+links) {
		t.Fatalf("answered /doctor with %+v", got)
	}
	bot.stop()
	if telegramFake.mu.Lock(); telegramFake.allowed != `["message","callback_query","inline_query"]` {
		t.Errorf("asked for updates of %s", telegramFake.allowed)
	}
	telegramFake.mu.Unlock()
	if err, logs := bot.end(t); err != nil || !strings.Contains(logs, "[WARN] Telegram is not answering (") || !strings.Contains(logs, "[INFO] Authorized as @rtelegram_bot\n") ||
		!strings.Contains(logs, "Telegram user ID 8 is not a master") || strings.Contains(logs, "[ERROR]") || strings.Contains(logs, "SECRET") {
		t.Errorf("the bot ended with %v, and logged %s", err, logs)
	}
	after, err := loadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.data.Screens) != 1 || after.data.Screens[0].Chat != 7 {
		t.Errorf("saved the screens %+v", after.data.Screens)
	}

	if err, logs := revoked.end(t); err == nil || !strings.HasPrefix(err.Error(), "telegram authorization: ") || strings.Contains(err.Error()+logs, "REVOKED") {
		t.Errorf("the bot with a revoked token ended with %v, and logged %s", err, logs)
	}
}

// What was asked for before the bot is told to stop gets done, when that takes
// no longer than a few seconds, and whoever asked hears what came of it.
func TestStoppingTheBot(t *testing.T) {
	for _, test := range []struct {
		name     string
		slow     time.Duration // how long rTorrent takes to answer
		messages []string
		want     []string // how the answers begin
		took     time.Duration
	}{
		{"soon done", time.Second, []string{"/stop bbb", "/count"}, []string{"Stopped: Ubuntu", "Leeching: "}, 3500 * time.Millisecond},
		{"never done", 4 * time.Second, []string{"/stop bbb", "/count"}, []string{"stop: rtelegram was told to stop", "count: rtelegram was told to stop"}, 5 * time.Second},
		{"unanswered", time.Hour, []string{"/add magnet:?xt=urn:btih:" + hashOf("x")}, []string{"add: rtelegram was told to stop"}, 5 * time.Second},
		{"live", 0, []string{"/speed"}, []string{"↓ "}, 0},
		{"idle", 0, nil, nil, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rtorrentFake, _ := newFakeRtorrent(t, handlerTorrents()...)
				telegramFake := &fakeTelegram{sent: make(chan sentMessage, 10), incoming: make(chan string, 10)}
				network := fakeNet{rtorrentFake, map[string]*fakeTelegram{"123:SECRET": telegramFake}}
				var slow atomic.Int64
				bot := startBot(t, roundTripper(func(request *http.Request) (*http.Response, error) {
					if request.URL.Host == "rtorrent.test" && !waitFor(request.Context(), time.Duration(slow.Load())) {
						return nil, request.Context().Err()
					}
					return network.RoundTrip(request)
				}), map[string]string{"RT_TOKEN": "123:SECRET", "RT_WATCH_INTERVAL": "24h", "RT_DATA_ROOT": "off"})
				time.Sleep(90 * time.Second) // its own checks are over
				slow.Store(int64(test.slow))
				for i, text := range test.messages {
					telegramFake.incoming <- privately(i+1, master, text)
				}
				time.Sleep(500 * time.Millisecond)
				bot.stop()
				told := time.Now()
				err, logs := bot.end(t)
				if took := time.Since(told); took < test.took || took > test.took+time.Second/2 {
					t.Errorf("it took %s to end, want %s", took, test.took)
				}
				for _, want := range test.want {
					select {
					case got := <-telegramFake.sent:
						if !strings.HasPrefix(got.text, want) {
							t.Errorf("it says %q, want %q", got.text, want)
						}
					default:
						t.Errorf("it does not say %q", want)
					}
				}
				if _, after, found := strings.Cut(logs, "[INFO] Told to stop\n"); err != nil || len(telegramFake.sent) > 0 || !found || strings.Contains(after, "[ERROR]") {
					t.Errorf("it ended with %v, and logged %s", err, logs)
				}
			})
		})
	}
}

// When rTorrent disappears after a stop, rtapi tries to resume the torrent
// even though the removal was cancelled. This must fit before Docker kills us.
func TestStoppingDuringAnUnansweredRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, _ := newFakeRtorrent(t, handlerTorrents()...)
		tg := &fakeTelegram{sent: make(chan sentMessage, 10), incoming: make(chan string, 1)}
		network := fakeNet{rt, map[string]*fakeTelegram{"123:SECRET": tg}}
		var stopped, resumed atomic.Bool
		rt.set(func(f *fakeRtorrent) {
			f.onCall = func(method string) {
				if method == "d.stop" {
					stopped.Store(true)
				}
			}
		})
		bot := startBot(t, roundTripper(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "rtorrent.test" && stopped.Load() {
				body, _ := io.ReadAll(req.Body)
				req.Body.Close()
				if bytes.Contains(body, []byte("d.start")) {
					resumed.Store(true)
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return network.RoundTrip(req)
		}), map[string]string{"RT_TOKEN": "123:SECRET", "RT_DATA_ROOT": "off"})
		time.Sleep(time.Minute)
		tg.incoming <- privately(1, master, "/del bbb")
		synctest.Wait()
		if !stopped.Load() {
			t.Fatal("the torrent did not stop")
		}
		bot.stop()
		start := time.Now()
		err, logs := bot.end(t)
		if err != nil || !resumed.Load() || time.Since(start) > askedGrace+sayGrace {
			t.Fatalf("ended after %s, resume attempted %t, %v: %s", time.Since(start), resumed.Load(), err, logs)
		}
	})
}

// What goes on by itself, such as a message that stays up to date, ends at once
// when the bot is told to stop, however long rTorrent takes; what people asked for
// is given up in the end. Either way they hear of it. What the bot must not
// forget is saved before it waits for any of that.
func TestStoppingWhatIsUnderWay(t *testing.T) {
	edited := func(f *fakeTelegram) string {
		if len(f.edits) == 0 {
			return ""
		}
		return f.edits[len(f.edits)-1].text
	}
	said := func(f *fakeTelegram) (last string) {
		for len(f.sent) > 0 {
			last = (<-f.sent).text
		}
		return last
	}
	tapped := func(f *fakeTelegram) string {
		if len(f.answers) == 0 {
			return ""
		}
		return f.answers[len(f.answers)-1].text
	}
	typed := func(f *fakeTelegram) string {
		if len(f.typed) == 0 {
			return ""
		}
		return f.typed[len(f.typed)-1].lines()
	}
	for _, test := range []struct {
		name, update string
		round        bool   // whether the data of all torrents is read once in a while
		stuck        string // what, once it was asked for times before, gets no answer, or a late one
		times        int
		late         time.Duration
		what         func(*fakeTelegram) string
		want         string
		took         time.Duration
	}{
		{name: "typing", update: `{"update_id":9,"inline_query":{"id":"typed","from":{"id":7,"first_name":"x"},"query":"film","offset":"","chat_type":"sender"}}`,
			stuck: "d.name", late: 2 * time.Second, what: typed, want: "Film.mkv|", took: 1500 * time.Millisecond},
		{name: "a tap", update: `{"update_id":9,"callback_query":{"id":"tap","from":{"id":7,"first_name":"x"},"message":{"message_id":1,"date":1,"chat":{"id":7,"type":"private"}},"data":"lm:u:1024"}}`,
			stuck: "throttle.global_up", what: tapped, want: "rtelegram was told to stop", took: askedGrace},
		{name: "speeds", update: privately(9, master, "/speed"), stuck: "throttle.global_down.rate", times: 1, what: edited, want: "speed: rtelegram was told to stop"},
		{name: "active torrents", update: privately(9, master, "/active"), stuck: "d.multicall.filtered", times: 1, what: said, want: "No active torrents"},
		{name: "data", update: privately(9, master, "/scrub HASH"), stuck: "f.multicall", what: edited, want: "Stopped reading Film.mkv"},
		{name: "a round of data", update: privately(9, master, "/scrub every 30d"), stuck: "f.multicall", times: 1, what: said, want: "🧽 "},
		{name: "the rest of a round", update: privately(9, master, "/scrub now"), round: true, stuck: "f.multicall", what: said, want: "🧽 "},
		{name: "a file", update: privately(9, master, "/get HASH"), stuck: "sendDocument", what: said, want: "get: rtelegram was told to stop", took: askedGrace},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newDataBench(t)
				film := b.add("", "Film.mkv", testFile{"", 25})
				statePath := filepath.Join(t.TempDir(), "state.json")
				before, err := loadState(statePath)
				if err != nil {
					t.Fatal(err)
				}
				if test.round {
					if err := before.update(func(data *stateData) {
						data.Scrub = &scrubbing{Days: 30, Start: time.Now(), Round: scrubRound{From: time.Now()}, ChatID: master}
					}); err != nil {
						t.Fatal(err)
					}
				}
				telegramFake := &fakeTelegram{sent: make(chan sentMessage, 10), incoming: make(chan string, 1)}
				network := fakeNet{b.rtorrent, map[string]*fakeTelegram{"123:SECRET": telegramFake}}
				var asked, times atomic.Int64
				bot := startBot(t, roundTripper(func(request *http.Request) (*http.Response, error) {
					about := request.URL.Path
					if request.URL.Host == "rtorrent.test" {
						body, err := io.ReadAll(request.Body)
						if err != nil {
							return nil, err
						}
						about, request.Body = string(body), io.NopCloser(bytes.NewReader(body))
					}
					if times.Load() > 0 && test.stuck != "" && strings.Contains(about, test.stuck) && asked.Add(1) >= times.Load() {
						if !waitFor(request.Context(), cmp.Or(test.late, time.Hour)) {
							return nil, request.Context().Err()
						}
					}
					return network.RoundTrip(request)
				}), map[string]string{"RT_TOKEN": "123:SECRET", "RT_WATCH_INTERVAL": "24h", "RT_DATA_ROOT": b.root, "RT_STATE": statePath})
				time.Sleep(90 * time.Second) // its own checks are over
				times.Store(int64(test.times + 1))
				telegramFake.incoming <- strings.Replace(test.update, "HASH", film.Hash, 1)
				began := time.Now()
				for time.Sleep(500 * time.Millisecond); test.stuck != "" && asked.Load() < times.Load(); time.Sleep(500 * time.Millisecond) {
					if time.Since(began) > time.Minute {
						t.Fatalf("it asked %d times for %s", asked.Load(), test.stuck)
					}
				}
				bot.stop()
				told := time.Now()
				synctest.Wait()
				if saved, err := loadState(statePath); err != nil || saved.data.Taken.ID != 9 {
					t.Errorf("when it is told to stop, it saves %+v, %v", saved.data.Taken, err)
				}
				err, logs := bot.end(t)
				if took := time.Since(told); took < test.took || took > test.took+time.Second/2 {
					t.Errorf("it took %s to end, want %s", took, test.took)
				}
				if got := test.what(telegramFake); !strings.HasPrefix(got, test.want) {
					t.Errorf("it says %q, want %q", got, test.want)
				}
				if err != nil || strings.Contains(logs, "[ERROR]") || strings.Contains(logs, "canceled") {
					t.Errorf("it ended with %v, and logged %s", err, logs)
				}
			})
		})
	}
}

// What the bot does on its own is cut off when it is told to stop. That is no
// error, and does not look like one in the log.
func TestTheEndOfTheBotIsNoError(t *testing.T) {
	logs := new(bytes.Buffer)
	// run has a check run whose context ends once rTorrent is asked for something.
	run := func(app *application, f *fakeRtorrent, asked string, check func(context.Context)) {
		t.Helper()
		ctx, stop := context.WithCancel(context.Background())
		alive, end := withLifetimes(ctx)
		defer end()
		f.set(func(f *fakeRtorrent) {
			f.onCall = func(method string) {
				if method == asked {
					stop()
				}
			}
		})
		app.logger = log.New(logs, "", 0)
		check(alive)
		app.wg.Wait()
		if ctx.Err() == nil {
			t.Errorf("rTorrent was not asked for %s", asked)
		}
	}
	failing := func() rtapi.Torrents {
		return rtapi.Torrents{{Name: "x", Hash: hashOf("x"), State: rtapi.Error, Message: `Tracker: [Failure reason "no"]`, Tracker: &url.URL{Scheme: "https", Host: "tracker.example"}}}
	}

	b := newLimitBench(t, 22, 30)
	b.say("quiet 23:00-07:00 down 2M")
	run(b.app, b.rtorrentFake, "system.pid", func(ctx context.Context) { b.app.checkLimits(ctx, at(23, 0)) })
	b.checks(23, 1, 2, 2)

	app, _, rtorrentFake := buttonApp(t, failing())
	command(app, "digest 08:00")
	run(app, rtorrentFake, "t.multicall", func(ctx context.Context) { app.checkDigest(ctx, time.Now().Add(oneDay)) })

	app, _, rtorrentFake = buttonApp(t, nil)
	command(app, "notify on")
	w := new(watcher)
	app.checkEvents(context.Background(), w, time.Now())
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = failing() })
	run(app, rtorrentFake, "t.multicall", func(ctx context.Context) { app.checkEvents(ctx, w, time.Now()) })

	app, _, rtorrentFake, ix, _ := watchApp(t, "Show.S01E01")
	command(app, "watch add tv show")
	app.checkWatches(context.Background())
	ix.setItems("show", torznabItem("Show.S01E01", magnetFor("Show.S01E01"), 1, 5))
	run(app, rtorrentFake, "system.client_version", app.checkWatches)

	// Repairs, one that starts a torrent, and one that stops it in the end.
	d := newDataBench(t)
	message, film := d.damaged()
	d.rtorrent.set(func(*fakeRtorrent) { film.State = rtapi.Complete })
	press(d.app, master, message.messageID, "sf:"+film.Hash)
	d.checked("film0.mkv", 10)
	run(d.app, d.rtorrent, "d.start", d.app.checkRepairs)
	d.repairs()
	d.finished("film0.mkv")
	run(d.app, d.rtorrent, "d.stop", d.app.checkRepairs)

	// A torrent that does not start until its folder is made.
	app, _, rtorrentFake = buttonApp(t, rtapi.Torrents{{Name: "x", Hash: hashOf("x"), State: rtapi.Stopped, Directory: "/downloads/a/b"}})
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.directory, f.missing = "/downloads", map[string]bool{"/downloads/a": true, "/downloads/a/b": true}
	})
	for _, asked := range []string{"d.timestamp.started", "directory.default", "execute.raw"} {
		run(app, rtorrentFake, asked, func(ctx context.Context) {
			if _, err := app.startTorrents(ctx, rtapi.Torrents{{Hash: hashOf("x")}}); err != nil {
				t.Error(err)
			}
		})
	}

	if strings.Contains(logs.String(), "[ERROR]") {
		t.Errorf("logged %s", logs)
	}
}

// What the bot has to say about what was asked for reaches the chat even when
// that took as long as it may once the bot is told to stop.
func TestAnswersOutlastWhatWasAskedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, telegramFake, _ := buttonApp(t, handlerTorrents())
		var logs bytes.Buffer
		app.logger = log.New(&logs, "", 0)
		app.state.change(func(data *stateData) { data.Status = map[int64]statusMessage{111: {Message: 2}} })
		ctx, stop := context.WithCancel(context.Background())
		ctx, end := withLifetimes(ctx)
		defer end()
		asked := asAsked(ctx)
		stop()
		time.Sleep(askedGrace + sayGrace/2)
		if asked.Err() == nil {
			t.Fatal("there is time left")
		}
		for name, say := range map[string]func(){
			"a text":             func() { app.send(asked, 111, "x") },
			"a text as a file":   func() { app.send(asked, 111, strings.Repeat("x", maxTelegramMessage*maxMessageChunks+1)) },
			"another text":       func() { app.edit(asked, 111, 1, "y") },
			"a status":           func() { app.updateStatus(asked, 111, "status", nil) },
			"a screen":           func() { app.sendScreen(asked, 111, "x", nil, nil) },
			"another screen":     func() { app.editScreen(asked, screenKey{111, 1}, "z", nil) },
			"a picture":          func() { app.sendPhoto(asked, 111, "x.png", []byte("x"), "x", nil) },
			"another picture":    func() { app.editPhoto(asked, screenKey{111, firstPhoto}, "x.png", []byte("y"), "y", nil) },
			"an answer to a tap": func() { app.answer(asked, &models.CallbackQuery{ID: "x"}, "x", false) },
			"an answer to typing": func() {
				app.answerTyped(asked, &models.InlineQuery{ID: "x", From: &models.User{ID: master}, ChatType: "sender"})
			},
		} {
			heard := func() int {
				return len(telegramFake.sent) + len(telegramFake.documents) + len(telegramFake.edits) + len(telegramFake.photos) + len(telegramFake.answers) + len(telegramFake.typed)
			}
			before := heard()
			if say(); heard() != before+1 {
				t.Errorf("%s does not come", name)
			}
		}
		if logs.Len() > 0 {
			t.Errorf("logged %s", &logs)
		}
	})
}

// Telegram hears that the bot took an update when it asks for more. A bot that
// is told to stop before that does not take it again when it starts.
func TestUpdatesAreTakenOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rtorrentFake, _ := newFakeRtorrent(t)
		network := fakeNet{rtorrentFake, make(map[string]*fakeTelegram)}
		statePath := filepath.Join(t.TempDir(), "state.json")
		// run has the bot of a token take updates, and returns after which it asked
		// for new ones first.
		run := func(token string, updates ...string) (offset string) {
			telegramFake := &fakeTelegram{sent: make(chan sentMessage, 10), incoming: make(chan string, 10)}
			network.telegram = map[string]*fakeTelegram{token: telegramFake}
			for _, update := range updates {
				telegramFake.incoming <- update
			}
			bot := startBot(t, roundTripper(func(request *http.Request) (*http.Response, error) {
				if strings.HasSuffix(request.URL.Path, "/getUpdates") && offset == "" {
					if err := request.ParseMultipartForm(1 << 20); err != nil {
						return nil, err
					}
					offset = request.FormValue("offset")
				}
				return network.RoundTrip(request)
			}), map[string]string{"RT_TOKEN": token, "RT_STATE": statePath, "RT_WATCH_INTERVAL": "24h", "RT_DATA_ROOT": "off"})
			synctest.Wait()
			bot.stop()
			if err, logs := bot.end(t); err != nil || strings.Contains(logs, "[ERROR]") {
				t.Errorf("it ended with %v, and logged %s", err, logs)
			}
			return offset
		}
		tap := func(id int) string {
			return fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"tap","from":{"id":7,"first_name":"x"},"chat_instance":"x","data":"x","message":{"message_id":5,"date":0,"chat":{"id":7,"type":"private"}}}}`, id)
		}
		typed := func(id int) string {
			return fmt.Sprintf(`{"update_id":%d,"inline_query":{"id":"typed","from":{"id":7,"first_name":"x"},"query":"ubu","offset":"","chat_type":"sender"}}`, id)
		}
		for _, test := range []struct {
			token   string
			updates []string
			want    string
			after   time.Duration
		}{
			{"123:SECRET", []string{privately(41, 7, "/count"), tap(42)}, "1", 0},
			{"123:SECRET", []string{typed(43)}, "43", 0},
			{"123:OTHER", []string{privately(44, 8, "/count")}, "44", oneDay}, // a stranger's, after the token was changed
			{"123:OTHER", nil, "45", time.Second},
			{"123:OTHER", nil, "1", 0},  // a day later
			{"1234:OTHER", nil, "1", 0}, // another bot
		} {
			if got := run(test.token, test.updates...); got != test.want {
				t.Errorf("with %s, and %q, it begins at %s, want %s", test.token, test.updates, got, test.want)
			}
			time.Sleep(test.after)
		}
	})
}

// Chats are handled side by side, so that updates are not done in order.
func TestTheLastUpdateTaken(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var taken takenUpdate
	for _, step := range []struct {
		next takenUpdate
		want int64
	}{
		{takenUpdate{"123", 41, now}, 41},
		{takenUpdate{"123", 43, now}, 43},
		{takenUpdate{"123", 42, now}, 43},
		{takenUpdate{"456", 7, now}, 7}, // another bot's
		{takenUpdate{"456", 8, now.Add(oneDay)}, 8},
		{takenUpdate{"456", 3, now.Add(9 * oneDay)}, 3}, // numbered anew
		{takenUpdate{"456", 2, now}, 2},                 // the clock was wrong
	} {
		if taken.follow(step.next); taken.ID != step.want || taken.last(step.next.Bot, step.next.At) != step.want {
			t.Errorf("after %+v, the last is %+v, want %d", step.next, taken, step.want)
		}
	}

	// Once the bot is told to stop, updates are left for its next life.
	app, telegramFake, _ := buttonApp(t, nil)
	ctx, stop := context.WithCancel(context.Background())
	stop()
	for id, chat := range map[int64]int64{5: master, 6: 666} {
		app.dispatch(ctx, &models.Update{ID: id, Message: &models.Message{From: &models.User{ID: chat}, Chat: models.Chat{ID: chat, Type: models.ChatTypePrivate}, Text: "help"}})
	}
	app.wg.Wait()
	app.state.read(func(data *stateData) { taken = data.Taken })
	if said := drain(telegramFake); taken.ID != 0 || len(said) != 0 {
		t.Errorf("at its end, it took update %d, and said %q", taken.ID, said)
	}
}

// A token Telegram refuses ends the bot at once, before it does anything.
func TestARefusedTokenEndsTheBot(t *testing.T) {
	// It sets the time zone of the whole process, which servers of other tests may
	// be reading still, so it runs in a process of its own.
	const alone = "RTELEGRAM_TEST_ALONE"
	if os.Getenv(alone) == "" {
		program, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(t.Context(), program, "-test.run=^"+t.Name()+"$", "-test.v")
		command.Env = append(os.Environ(), alone+"=1")
		if output, err := command.CombinedOutput(); err != nil || !bytes.Contains(output, []byte("--- PASS: "+t.Name())) {
			t.Errorf("%v:\n%s", err, output)
		}
		return
	}
	rtorrentFake, _ := newFakeRtorrent(t)
	telegramFake := &fakeTelegram{getMe: []telegramReply{{http.StatusNotFound, `{"ok":false,"error_code":404,"description":"Not Found"}`}}}
	bot := startBot(t, fakeNet{rtorrentFake, map[string]*fakeTelegram{"123:SECRET": telegramFake}}, map[string]string{"RT_TOKEN": "123:SECRET", "RT_TIMEZONE": "Asia/Tokyo"})
	if err, logs := bot.end(t); err == nil || !strings.HasPrefix(err.Error(), "telegram authorization: ") || strings.Contains(err.Error(), "SECRET") || logs != "" {
		t.Errorf("the bot ended with %v, and logged %s", err, logs)
	}
	if asked := rtorrentFake.called("system.client_version"); len(asked) > 0 {
		t.Errorf("asked rTorrent %q", asked)
	}
	if time.Local.String() != "Asia/Tokyo" {
		t.Errorf("times are those of %s", time.Local)
	}
}
