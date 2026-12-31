package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fakeNet is the network the whole bot runs on: requests to rtorrent.test go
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

// use has the whole process on the fake network until the test ends.
func (n fakeNet) use(t *testing.T) {
	transport := http.DefaultTransport
	http.DefaultTransport = n
	t.Cleanup(func() { http.DefaultTransport = transport })
}

// startBot runs the bot with settings from the environment. It ends with the
// test at the latest.
func startBot(t *testing.T, env map[string]string) *botRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	bot := &botRun{stop: cancel, done: make(chan error, 1)}
	finished := make(chan struct{})
	settings := map[string]string{"RT_MASTERS": "7", "RT_URL": "http://rtorrent.test/RPC2", "RT_STATE": filepath.Join(t.TempDir(), "state.json")}
	maps.Copy(settings, env)
	go func() {
		defer close(finished)
		bot.done <- run(ctx, nil, testEnv(settings), &bot.logs, &bot.logs)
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
	fakeNet{rtorrentFake, map[string]*fakeTelegram{"123:SECRET": telegramFake, "123:REVOKED": revokedFake}}.use(t)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	links := "http://" + free.Addr().String() + "/files"
	free.Close()
	bot := startBot(t, map[string]string{"RT_TOKEN": "123:SECRET", "RT_STATE": statePath, "RT_DATA_ROOT": t.TempDir(), "RT_LINK_URL": links})
	revoked := startBot(t, map[string]string{"RT_TOKEN": "123:REVOKED"})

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
	fakeNet{rtorrentFake, map[string]*fakeTelegram{"123:SECRET": telegramFake}}.use(t)
	bot := startBot(t, map[string]string{"RT_TOKEN": "123:SECRET", "RT_TIMEZONE": "Asia/Tokyo"})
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
