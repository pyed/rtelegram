package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// groupCommand sends text to the bot from the master, in a group's topic.
func groupCommand(app *application, chatID int64, thread int, text string) {
	app.handle(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: master}, Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup},
		MessageThreadID: thread, Text: text,
	}})
}

// A group that becomes a supergroup gets a new ID. Telegram answers sends to
// the old one with the new one, and what the bot keeps for the chat moves
// there.
func TestAGroupThatBecameASupergroupKeepsItsSettings(t *testing.T) {
	const group, supergroup = -100, -1001234567890
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	app.now = func() time.Time { return day(1, 10, 0) }
	ctx := context.Background()
	for _, text := range []string{"/digest 08:00", "/notify on", "/sort rev name"} {
		groupCommand(app, group, 0, text)
	}
	// The supergroup's own sort order is kept.
	if err := app.state.update(func(data *stateData) {
		data.Watch = []watchRule{{Name: "news", Query: "news", ChatID: group}}
		data.Sorts[supergroup] = rtapi.ByUpTotal
		// A status message stays behind: it cannot be edited in the new chat.
		data.Status = map[int64]statusMessage{group: {Message: 7}}
	}); err != nil {
		t.Fatal(err)
	}
	drain(telegramFake)
	telegramFake.migrated = map[int64]int64{group: supergroup}

	w := &watcher{}
	app.checkEvents(ctx, w, time.Now())
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[1].Finished = 9000 })
	app.checkEvents(ctx, w, time.Now())
	if message := nextSent(t, telegramFake); message.chatID != supergroup || !hasButton(message.buttons, "ℹ Details") {
		t.Fatalf("notification = %+v", message)
	}
	app.state.read(func(data *stateData) {
		_, notifyOld := data.Notify[group]
		_, digestOld := data.Digest[group]
		_, sortOld := data.Sorts[group]
		_, digestNew := data.Digest[supergroup]
		if notifyOld || digestOld || sortOld || len(data.Notify[supergroup].Events) == 0 || !digestNew || len(data.Status) != 0 ||
			data.Sorts[supergroup] != rtapi.ByUpTotal || data.Watch[0].ChatID != supergroup {
			t.Fatalf("state after the move = %+v", *data)
		}
	})

	app.checkDigest(ctx, day(2, 8, 0))
	app.checkDigest(ctx, day(2, 8, 1))
	if message := nextSent(t, telegramFake); message.chatID != supergroup || !strings.HasPrefix(message.text, "📰") {
		t.Fatalf("digest = %+v", message)
	}
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("the digest came again: %q", sent)
	}
}

// A digest that finds its group has become a supergroup goes there, once.
func TestADigestFollowsAGroupThatBecameASupergroup(t *testing.T) {
	const group, supergroup = -200, -1009876543210
	app, telegramFake, _ := buttonApp(t, nil)
	app.now = func() time.Time { return day(1, 10, 0) }
	groupCommand(app, group, 0, "/digest 08:00")
	drain(telegramFake)
	telegramFake.migrated = map[int64]int64{group: supergroup}
	for _, at := range []time.Time{day(2, 8, 0), day(2, 8, 1)} {
		app.checkDigest(context.Background(), at)
	}
	if message := nextSent(t, telegramFake); message.chatID != supergroup || !strings.HasPrefix(message.text, "📰") {
		t.Fatalf("digest = %+v", message)
	}
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("the digest came again: %q", sent)
	}
}

// When a forum topic is deleted, what went to it goes to the chat itself.
func TestATopicThatIsGoneIsForgotten(t *testing.T) {
	const forum = -100
	app, telegramFake, _ := buttonApp(t, nil)
	app.now = func() time.Time { return day(1, 10, 0) }
	groupCommand(app, forum, 42, "/digest 08:00")
	groupCommand(app, forum, 42, "/notify on")
	drain(telegramFake)
	if err := app.state.update(func(data *stateData) {
		for _, at := range []struct {
			chat   int64
			thread int
		}{{forum, 42}, {forum, 7}, {-200, 42}} {
			data.Watch = append(data.Watch, watchRule{ChatID: at.chat, Thread: at.thread})
			data.Rules = append(data.Rules, torrentRule{ChatID: at.chat, Thread: at.thread})
		}
	}); err != nil {
		t.Fatal(err)
	}
	telegramFake.goneTopics = map[int]bool{42: true}

	app.checkDigest(context.Background(), day(2, 8, 0))
	if message := nextSent(t, telegramFake); message.chatID != forum || message.threadID != 0 || !strings.HasPrefix(message.text, "📰") {
		t.Fatalf("digest = %+v", message)
	}
	app.state.read(func(data *stateData) {
		if data.Digest[forum].Thread != 0 || data.Notify[forum].Thread != 0 {
			t.Fatalf("the topic was kept: %+v, %+v", data.Digest[forum], data.Notify[forum])
		}
		// Other topics, and other chats' topics of the same number, are kept.
		for i, want := range []int{0, 7, 42} {
			if data.Watch[i].Thread != want || data.Rules[i].Thread != want {
				t.Errorf("rules %d post in the topics %d and %d, want %d", i, data.Watch[i].Thread, data.Rules[i].Thread, want)
			}
		}
	})
}

// A digest Telegram refuses is not retried every minute; the next one covers
// its time too.
func TestARefusedDigestWaitsForItsNextTime(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	app.now = func() time.Time { return day(1, 10, 0) }
	ctx := context.Background()
	lastSentText(t, telegramFake, app, "digest 08:00")
	telegramFake.refused = map[int64]string{111: "Bad Request: not enough rights to send text messages to the chat"}
	attempts := telegramFake.sendAttempts
	for _, at := range []time.Time{day(2, 8, 0), day(2, 8, 1), day(2, 20, 0)} {
		app.checkDigest(ctx, at)
	}
	if tries := telegramFake.sendAttempts - attempts; tries != 1 {
		t.Fatalf("tried to send the digest %d times, want once", tries)
	}
	telegramFake.refused = nil
	app.checkDigest(ctx, day(3, 8, 0))
	if sent := drain(telegramFake); len(sent) != 1 || !strings.Contains(sent[0], "\nSince Thu 1 Oct 10:00\n") {
		t.Fatalf("the next digest = %q", sent)
	}
}

// A chat that no longer exists loses its notifications and digest.
func TestAChatThatIsGoneLosesItsSubscriptions(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	app.now = func() time.Time { return day(1, 10, 0) }
	ctx := context.Background()
	lastSentText(t, telegramFake, app, "digest 08:00")
	subscribe(t, app, 111, eventCompleted)
	telegramFake.refused = map[int64]string{111: "Bad Request: chat not found"}

	w := &watcher{}
	app.checkEvents(ctx, w, time.Now())
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[1].Finished = 9000 })
	app.checkEvents(ctx, w, time.Now())
	app.checkDigest(ctx, day(2, 8, 0))
	app.state.read(func(data *stateData) {
		if len(data.Notify) != 0 || len(data.Digest) != 0 {
			t.Fatalf("subscriptions of a chat that is gone: %+v, %+v", data.Notify, data.Digest)
		}
	})
}

func TestMigratedToReadsTheNewChat(t *testing.T) {
	if got := migratedTo(&telegram.MigrateError{Message: "bad request", MigrateToChatID: -100123}); got != -100123 {
		t.Errorf("from the library's error: %d", got)
	}
	// Where int has 32 bits, the library cannot decode the ID and quotes
	// Telegram's answer.
	decodeFailure := errors.New(`error decode response body for method sendMessage, {"ok":false,"error_code":400,` +
		`"parameters":{"migrate_to_chat_id":-1001234567890}}, json: cannot unmarshal number -1001234567890 into Go struct field of type int`)
	if got := migratedTo(decodeFailure); got != -1001234567890 {
		t.Errorf("from a decoding failure: %d", got)
	}
	if got := migratedTo(errors.New("bad request, Bad Request: chat not found")); got != 0 {
		t.Errorf("from another error: %d", got)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// Each request to Telegram has its own deadline, a long one for sending a
// file, which holds while the answer is read and ends when it is closed.
func TestTelegramClientGivesUploadsLongerDeadlines(t *testing.T) {
	left := make(map[string]time.Duration)
	var last context.Context
	client := boundedClient{clock: new(serverClock), client: &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		deadline, ok := request.Context().Deadline()
		if !ok {
			t.Errorf("%s has no deadline", request.URL.Path)
		}
		left[path.Base(request.URL.Path)], last = time.Until(deadline), request.Context()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: make(http.Header)}, nil
	})}, request: time.Minute, upload: 15 * time.Minute}

	for _, method := range []string{"sendMessage", "sendDocument", "sendPhoto", "editMessageMedia"} {
		request, err := http.NewRequest(http.MethodPost, "https://api.telegram.org/bot123:SECRET/"+method, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if body, err := io.ReadAll(response.Body); err != nil || string(body) != `{"ok":true}` || last.Err() != nil {
			t.Fatalf("%s: read %q, %v; deadline %v", method, body, err, last.Err())
		}
		response.Body.Close()
		if last.Err() == nil {
			t.Fatalf("%s: the deadline outlived the answer", method)
		}
	}
	if d := left["sendMessage"]; d <= 50*time.Second || d > time.Minute {
		t.Errorf("sendMessage had %s", d)
	}
	for _, method := range []string{"sendDocument", "sendPhoto", "editMessageMedia"} {
		if d := left[method]; d <= 14*time.Minute || d > 15*time.Minute {
			t.Errorf("%s had %s", method, d)
		}
	}
}

// A file goes to Telegram straight from disk: however large it is, it takes
// next to no memory. The first try gets no answer, so it goes twice.
func TestFilesAreSentFromDisk(t *testing.T) {
	const size = 40 << 20
	content := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	want := sha256.Sum256(content)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "film.mkv"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	content = nil
	tries := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		tries++
		form, err := request.MultipartReader()
		if err != nil {
			t.Error(err)
			return
		}
		fields := make(map[string]string)
		for {
			part, err := form.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Error(err)
				return
			}
			sum := sha256.New()
			if part.FileName() == "" {
				value, _ := io.ReadAll(part)
				fields[part.FormName()] = string(value)
			} else if n, err := io.Copy(sum, part); err != nil || n != size || [32]byte(sum.Sum(nil)) != want || request.ContentLength < size {
				t.Errorf("got %d bytes of %d, %v", n, request.ContentLength, err)
			} else {
				fields[part.FormName()] = part.FileName()
			}
		}
		if fields["chat_id"] != "111" || fields["document"] != "film.mkv" {
			t.Errorf("the form has %v", fields)
		}
		if tries == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		io.WriteString(w, `{"ok":true,"result":{"message_id":7,"chat":{"id":111,"type":"private"},"date":1}}`)
	}))
	defer server.Close()
	app, _, _ := buttonApp(t, nil)
	app.dataRoot, app.retryDelay = root, time.Millisecond
	client := fileSender{boundedClient{client: &http.Client{}, clock: new(serverClock), request: time.Minute, upload: time.Minute}}
	bot, err := telegram.New("123:SECRET", telegram.WithSkipGetMe(), telegram.WithServerURL(server.URL), telegram.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	app.bot = bot
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = app.upload(context.Background(), 111, fileTorrent("a", filepath.Join(root, "film.mkv")), rtapi.File{Path: "film.mkv", Size: size, Chunks: 1, CompletedChunks: 1})
	runtime.ReadMemStats(&after)
	if err != nil || tries != 2 {
		t.Fatalf("after %d tries: %v", tries, err)
	}
	if used := after.TotalAlloc - before.TotalAlloc; used > size/8 {
		t.Errorf("sending %d bytes twice took %d bytes of memory", size, used)
	}

	// Without the file's place in it, the request is not sent.
	ctx, _ := withFile(context.Background(), strings.NewReader("data"), 4)
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("something else"))
	if response, err := client.Do(request); err == nil || tries != 2 {
		t.Errorf("a request without the file got %+v", response)
	}
}

// What Telegram did not take, or did not answer, is told in plain words, and in
// the library's only in the log.
func TestTelegramErrorsReadPlainly(t *testing.T) {
	const token = "123:SECRET"
	refuse := func(code int, description string) *http.Response {
		return response(code, fmt.Sprintf(`{"ok":false,"error_code":%d,"description":%q}`, code, description))
	}
	at := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 443}
	for _, test := range []struct {
		answer *http.Response
		err    error
		want   string
	}{
		{refuse(400, "Bad Request: message to edit not found"), nil, "Telegram refused: message to edit not found"},
		{refuse(403, "Forbidden: bot was blocked by the user"), nil, "Telegram refused: bot was blocked by the user"},
		{refuse(400, "PEER_ID_INVALID"), nil, "Telegram refused: PEER_ID_INVALID"},
		{refuse(502, "Bad Gateway"), nil, "Telegram refused: Bad Gateway"},
		{response(502, "<html>"+token+"</html>"), nil, "Telegram is not answering: something else does, which makes no sense"},
		{nil, &net.OpError{Op: "dial", Net: "tcp", Addr: at, Err: errors.New("connection refused")}, "Telegram is not answering: connection refused"},
		{nil, &net.OpError{Op: "proxyconnect", Net: "tcp", Err: &net.OpError{Op: "dial", Net: "tcp", Addr: at, Err: errors.New("no route")}}, "Telegram is not answering: no route"},
		{nil, context.DeadlineExceeded, "Telegram is not answering: it took too long"},
		{nil, errors.New("bad https://api.telegram.org/bot" + token), "Telegram is not answering: bad https://api.telegram.org/bot[REDACTED]"},
	} {
		var logs bytes.Buffer
		client := httpDoerFunc(func(*http.Request) (*http.Response, error) {
			if test.err != nil {
				return nil, &url.Error{Op: "Post", URL: "https://api.telegram.org/bot" + token, Err: test.err}
			}
			return test.answer, nil
		})
		app := &application{bot: newTestBot(t, client, token), logger: log.New(&logs, "", 0), token: token}
		err := app.edit(context.Background(), 111, 1, "text")
		if err == nil || plainError(err) != test.want || plainError(fmt.Errorf("edit: %w", err)) != test.want {
			t.Errorf("%v = %q, want %q", err, plainError(err), test.want)
		}
		if strings.Contains(logs.String(), token) || !strings.Contains(logs.String(), "[ERROR] Edit: "+err.Error()+"\n") {
			t.Errorf("log = %q, of %q", logs.String(), err)
		}
	}
}
