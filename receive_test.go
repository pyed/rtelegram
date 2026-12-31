package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// torrentFile is a .torrent file with an info dictionary padded to size
// bytes, and its info-hash.
func torrentFile(name string, size int) ([]byte, string) {
	info := fmt.Sprintf("d4:name%d:%s6:pieces%d:%se", len(name), name, size, strings.Repeat("x", size))
	sum := sha1.Sum([]byte(info))
	return []byte("d4:info" + info + "e"), strings.ToUpper(hex.EncodeToString(sum[:]))
}

// upload sends the bot a .torrent file, and returns its reply.
func upload(t *testing.T, app *application, telegramFake *fakeTelegram, caption string) string {
	t.Helper()
	app.handle(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: master}, Chat: models.Chat{ID: 111, Type: models.ChatTypePrivate}, Caption: caption,
		Document: &models.Document{FileID: "file", FileName: "big.torrent", FileSize: 4},
	}})
	app.wg.Wait()
	return nextSent(t, telegramFake).text
}

// uploadApp has an rTorrent that loads the .torrent file sent to it, if it
// takes the request.
func uploadApp(t *testing.T, size int) (*application, *fakeTelegram, *fakeRtorrent, *bytes.Buffer) {
	t.Helper()
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	logs := new(bytes.Buffer)
	app.logger, app.httpClient, app.retryDelay = log.New(logs, "", 0), telegramFake, time.Millisecond
	file, hash := torrentFile("big", size)
	telegramFake.file = file
	rtorrentFake.onLoad(func(string) *rtapi.Torrent { return &rtapi.Torrent{Name: "big", Hash: hash, State: rtapi.Leeching} })
	return app, telegramFake, rtorrentFake, logs
}

// By default rTorrent refuses requests over 512 KiB, which some .torrent
// files exceed: it is asked to take more, and then given the file again.
func TestLargeTorrentFilesRaiseTheRequestLimit(t *testing.T) {
	app, telegramFake, rtorrentFake, logs := uploadApp(t, 500<<10)
	rtorrentFake.set(func(f *fakeRtorrent) { f.requestLimit = 512 << 10 })
	if got := upload(t, app, telegramFake, "tv"); !strings.HasPrefix(got, "Added: <") || !strings.HasSuffix(got, "> big") {
		t.Fatalf("reply = %q", got)
	}
	raised := rtorrentFake.called("network.xmlrpc.size_limit.set")
	if len(raised) != 1 || raised[0][1] != fmt.Sprint(requestLimit) || !strings.Contains(logs.String(), "[INFO] A .torrent file of 500.0 KiB is more than rTorrent takes") {
		t.Errorf("raised the limit with %q, log %q", raised, logs)
	}
	if loads := rtorrentFake.loadCalls(); len(loads) != 1 || !strings.Contains(strings.Join(loads[0], " "), `d.custom1.set="tv"`) {
		t.Errorf("%d loads, want one with the label", len(loads))
	}

	// One it takes does not touch the limit.
	app, telegramFake, rtorrentFake, _ = uploadApp(t, 100<<10)
	rtorrentFake.set(func(f *fakeRtorrent) { f.requestLimit = 512 << 10 })
	if got := upload(t, app, telegramFake, ""); !strings.HasPrefix(got, "Added: <") || rtorrentFake.countCalls("network.xmlrpc.size_limit.set") != 0 {
		t.Errorf("a small file: %q, %d changes of the limit", got, rtorrentFake.countCalls("network.xmlrpc.size_limit.set"))
	}
}

// When rTorrent takes no more, or will not have its limit raised, the reply
// says what to do instead.
func TestTorrentFilesRTorrentCannotTake(t *testing.T) {
	want := "receiver: the file, 500.0 KiB, is larger than this rTorrent accepts; before version 0.10 it takes some 1.5 MB. " +
		"Add the torrent's link instead, or put the file in rTorrent's watch directory"
	for name, change := range map[string]func(*fakeRtorrent){
		"takes no more": func(f *fakeRtorrent) { f.requestLimit, f.maxRequestLimit = 512<<10, 600<<10 },
		"will not have it raise": func(f *fakeRtorrent) {
			f.requestLimit, f.faults = 512<<10, map[string]bool{"network.xmlrpc.size_limit.set": true}
		},
	} {
		app, telegramFake, rtorrentFake, _ := uploadApp(t, 500<<10)
		rtorrentFake.set(change)
		if got := upload(t, app, telegramFake, ""); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
		if loads := len(rtorrentFake.loadCalls()); loads != 0 {
			t.Errorf("%s: %d loads", name, loads)
		}
	}
}

// A file Telegram fails to hand over is asked for again.
func TestUploadsAreFetchedAgain(t *testing.T) {
	app, telegramFake, _, _ := uploadApp(t, 10)
	telegramFake.downloadErrors = maxTelegramAttempts - 1
	if got := upload(t, app, telegramFake, ""); !strings.HasPrefix(got, "Added: <") || telegramFake.downloads != maxTelegramAttempts {
		t.Errorf("after %d downloads: %q", telegramFake.downloads, got)
	}
	// So is one that Telegram fails to name, or whose download breaks off.
	app, telegramFake, _, _ = uploadApp(t, 10)
	telegramFake.getFileErrors, telegramFake.downloadsCut = 1, 1
	if got := upload(t, app, telegramFake, ""); !strings.HasPrefix(got, "Added: <") || telegramFake.getFileCalls != 2 || telegramFake.downloads != 2 {
		t.Errorf("after %d getFile requests and %d downloads: %q", telegramFake.getFileCalls, telegramFake.downloads, got)
	}
	app, telegramFake, _, _ = uploadApp(t, 10)
	telegramFake.downloadErrors = 100
	if got := upload(t, app, telegramFake, ""); !strings.HasPrefix(got, "receiver: the file did not come: the server answered ") || telegramFake.downloads != maxTelegramAttempts {
		t.Errorf("after %d failed downloads: %q", telegramFake.downloads, got)
	}
}

// A magnet link, a web link, or a torrent's hash on its own is all it takes
// to add a torrent, in a private chat.
func TestLinksSentAloneAreAdded(t *testing.T) {
	hash := hashOf("release")
	inBase32 := base32Of(hash)
	loads := func(t *testing.T, text string) (string, [][]string) {
		t.Helper()
		app, telegramFake, rtorrentFake := buttonApp(t, nil)
		app.downloadRoot = "/downloads"
		loadByName(rtorrentFake, "release")
		command(app, text)
		app.wg.Wait()
		return strings.Join(drain(telegramFake), "|"), rtorrentFake.loadCalls()
	}
	for text, want := range map[string]string{
		magnetFor("release"):                         magnetFor("release"),
		magnetFor("release") + ` l="tv shows" d=tv`:  magnetFor("release") + ` d.directory.set="/downloads/tv" d.custom1.set="tv%20shows"`,
		"l=tv " + magnetFor("release"):               "", // begins with something else, so it is a command
		"/add l=tv " + magnetFor("release"):          magnetFor("release") + ` d.custom1.set="tv"`,
		"add " + hash:                                "magnet:?xt=urn:btih:" + hash,
		"add " + strings.ToLower(hash) + " l=tv":     "magnet:?xt=urn:btih:" + strings.ToLower(hash) + ` d.custom1.set="tv"`,
		magnetFor("release") + " look what I found":  magnetFor("release"),
		"look what I found: " + magnetFor("release"): "",
		hash:              "", // on its own it is no command, and could be anything
		"add " + inBase32: "magnet:?xt=urn:btih:" + inBase32,
		// rTorrent knows no scheme in capitals.
		"M" + magnetFor("release")[1:]:          magnetFor("release"),
		"add MAGNET" + magnetFor("release")[6:]: magnetFor("release"),
	} {
		reply, got := loads(t, text)
		switch {
		case want == "" && (len(got) != 0 || !strings.HasPrefix(reply, "no such command")):
			t.Errorf("%s loaded %q: %q", text, got, reply)
		case want != "" && (len(got) != 1 || strings.TrimSpace(strings.Join(got[0], " ")) != want):
			t.Errorf("%s loaded %q, want %q", text, got, want)
		case want != "" && !strings.HasPrefix(reply, "Added: <"):
			t.Errorf("%s: %q", text, reply)
		}
	}

	// A directory outside the download root is refused, not left out.
	for _, text := range []string{"add " + magnetFor("release") + " d=/elsewhere", magnetFor("release") + " d=../elsewhere"} {
		if reply, got := loads(t, text); len(got) != 0 || !strings.HasPrefix(reply, "add: ") || !strings.Contains(reply, "is outside the download root") {
			t.Errorf("%s loaded %q: %q", text, got, reply)
		}
	}

	// In a group, only commands are for the bot.
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	groupCommand(app, -100, 0, magnetFor("release"))
	app.wg.Wait()
	if sent := drain(telegramFake); len(sent) != 0 || len(rtorrentFake.loadCalls()) != 0 {
		t.Errorf("a link in a group: %q, %d loads", sent, len(rtorrentFake.loadCalls()))
	}
}

// Several links add several torrents, and one that fails does not keep the
// rest from being added.
func TestEveryLinkIsAdded(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{{Name: "two", Hash: hashOf("two")}})
	loadByName(rtorrentFake, "one", "three")
	command(app, magnetFor("one")+"\n"+magnetFor("two")+"\n"+magnetFor("three"))
	app.wg.Wait()
	sent := drain(telegramFake)
	if len(sent) != 3 || !strings.HasSuffix(sent[0], "> one") || sent[1] != "add: two is already loaded" || !strings.HasSuffix(sent[2], "> three") {
		t.Fatalf("replies = %q", sent)
	}
}

// Until a magnet link's metadata arrives, rTorrent names its torrent by its
// hash; the reply goes by the link's name.
func TestAddedMagnetsKeepTheirNames(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	hash := hashOf("release")
	rtorrentFake.onLoad(func(string) *rtapi.Torrent {
		return &rtapi.Torrent{Name: hash + ".meta", Hash: hash, State: rtapi.Leeching}
	})
	command(app, magnetFor("release"))
	app.wg.Wait()
	added := nextSent(t, telegramFake)
	if want := "Added: <" + strings.ToLower(hash[:3]) + "> release (fetching its details from peers)"; added.text != want {
		t.Fatalf("reply = %q, want %q", added.text, want)
	}
	// Its button opens its card, though the bot remembers nothing of it.
	if got := buttonTexts(added.buttons); len(got) != 1 || got[0] != "ℹ Details=t:"+hash {
		t.Fatalf("buttons = %q", got)
	}
	press(app, master, added.messageID, "t:"+hash)
	if card := lastEdit(t, telegramFake); !strings.HasPrefix(card.text, hash+".meta\nLeeching") {
		t.Fatalf("card = %q", card.text)
	}
}

// Cards offer to announce torrents that do.
func TestCardsAnnounce(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	for _, reference := range []string{"ccc"} {
		command(app, "info "+reference)
		if card := nextSent(t, telegramFake); hasButton(card.buttons, "📣 Announce") {
			t.Errorf("the card of a stopped torrent offers to announce it: %q", buttonTexts(card.buttons))
		}
	}
	command(app, "info aaa")
	card := nextSent(t, telegramFake)
	if !hasButton(card.buttons, "📣 Announce") {
		t.Fatalf("buttons = %q", buttonTexts(card.buttons))
	}
	press(app, master, card.messageID, "a:announce")
	if answer := lastAnswer(t, telegramFake); answer.text != "Announced" || answer.alert {
		t.Errorf("answer = %+v", answer)
	}
	if got := strings.Join(hashesCalled(rtorrentFake, "d.tracker_announce"), ""); got != "A" {
		t.Errorf("announced %q", got)
	}
}

// What went wrong with rTorrent is said in plain words, without its address.
func TestOutagesReadPlainly(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, handlerTorrents())
	client, err := rtapi.NewClient("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	app.rtorrent = client
	for _, text := range []string{"list", "stop aaa", "stats", "labels", "status", "add " + magnetFor("x"), "speed", "limit"} {
		command(app, text)
		app.wg.Wait()
		got := nextSent(t, telegramFake).text
		if !strings.Contains(got, "rTorrent is not answering: ") || strings.Contains(got, "rtapi") || strings.Contains(got, "127.0.0.1") || strings.Count(got, "not answering") != 1 {
			t.Errorf("%s while rTorrent is down = %q", text, got)
		}
		drain(telegramFake)
	}
}

// Whatever kept rTorrent from answering is told without where it is.
func TestOutagesHaveNoAddress(t *testing.T) {
	nas := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 77), Port: 5000}
	app, telegramFake, _ := buttonApp(t, handlerTorrents())
	for _, test := range []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "dial", Net: "tcp", Addr: nas, Err: os.NewSyscallError("connect", errors.New("connection refused"))}, "connect: connection refused"},
		{&net.OpError{Op: "read", Net: "tcp", Source: nas, Addr: nas, Err: os.NewSyscallError("read", errors.New("connection reset by peer"))}, "read: connection reset by peer"},
		{&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "nas.example", Server: "192.0.2.77:53", IsNotFound: true}}, "looking up its name: no such host"},
		{io.EOF, "it closed the connection"},
		{io.ErrUnexpectedEOF, "it closed the connection"},
		{errors.New("tls: handshake failure"), "tls: handshake failure"},
		{context.DeadlineExceeded, "it took too long"},
	} {
		app.rtorrent.HTTPClient = &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) { return nil, test.err })}
		if got := lastSentText(t, telegramFake, app, "stop aaa"); got != "stop: rTorrent is not answering: "+test.want {
			t.Errorf("%v = %q", test.err, got)
		}
	}
	// A command that is cut short says nothing of rTorrent.
	if unanswered(fmt.Errorf("%w (%w)", rtapi.ErrNoAnswer, context.Canceled)) {
		t.Error("a request that was cancelled was not answered")
	}
}

// A torrent that rTorrent loads without an answer was added all the same, and
// one it never heard of was not.
func TestLoadsWithoutAnAnswer(t *testing.T) {
	for _, arrives := range []bool{true, false} {
		app, telegramFake, rtorrentFake, _ := uploadApp(t, 10)
		_, hash := torrentFile("big", 10)
		rtorrentFake.onLoad(func(body string) *rtapi.Torrent {
			if strings.Contains(body, "magnet:") {
				return &rtapi.Torrent{Name: "x", Hash: hashOf("x"), State: rtapi.Leeching}
			}
			return &rtapi.Torrent{Name: "big", Hash: hash, State: rtapi.Leeching}
		})
		healthy := app.rtorrent.HTTPClient.Transport
		app.rtorrent.HTTPClient = &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
			if !bytes.Contains(body, []byte("load.")) {
				return healthy.RoundTrip(request)
			}
			if arrives {
				answer, err := healthy.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				answer.Body.Close()
			}
			return nil, io.EOF
		})}
		want := "receiver: rTorrent is not answering: it closed the connection"
		if arrives {
			want = "Added: <"
		}
		if got := upload(t, app, telegramFake, ""); !strings.HasPrefix(got, want) || len(rtorrentFake.loadCalls()) != map[bool]int{true: 1}[arrives] {
			t.Errorf("a file that arrives (%t) = %q", arrives, got)
		}
		want = "add: rTorrent is not answering: it closed the connection"
		if arrives {
			want = "Added: <"
		}
		if got := lastSentText(t, telegramFake, app, "add "+magnetFor("x")); !strings.HasPrefix(got, want) {
			t.Errorf("a magnet link that arrives (%t) = %q", arrives, got)
		}
		// Of a link to a file, only the torrent tells. The fake names it as before.
		rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = nil })
		rtorrentFake.onLoad(func(string) *rtapi.Torrent {
			return &rtapi.Torrent{Name: "from a link", Hash: hashOf("y"), State: rtapi.Leeching}
		})
		app.addTimeout = 200 * time.Millisecond
		if want = "add: rTorrent did not load file.torrent within 200ms"; arrives {
			want = "Added: <"
		}
		if got := lastSentText(t, telegramFake, app, "add https://example.org/file.torrent"); !strings.HasPrefix(got, want) {
			t.Errorf("a link that arrives (%t) = %q", arrives, got)
		}
	}

	// What it refuses to load is not looked for.
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	app.addTimeout = time.Minute
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"load.start_verbose": true} })
	if got := lastSentText(t, telegramFake, app, "add https://example.org/file.torrent"); got != "add: rTorrent refused: refused" {
		t.Errorf("a link that it refuses = %q", got)
	}
}

// Whether something was added is not known when the bot is told to stop before
// it could see that, and it says so.
func TestAddingWhenTheBotStops(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	ctx, stop := context.WithCancel(context.Background())
	alive, end := withLifetimes(ctx)
	defer end()
	stop()
	app.confirmAdded(alive, 111, "add", "x", hashOf("x"), nil)
	if got := nextSent(t, telegramFake).text; got != "add: rtelegram was told to stop before it saw whether rTorrent loaded x" {
		t.Errorf("it says %q", got)
	}
}

// A refusal of rTorrent's own is passed on as it is worded.
func TestRefusalsReadPlainly(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.stop": true} })
	if got := lastSentText(t, telegramFake, app, "stop aaa"); got != "stop: rTorrent refused: refused" {
		t.Errorf("one torrent = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "stop aaa bbb"); got != "stop: done for 0 of 2 torrents.\n\nrTorrent refused 2:\n• Debian: refused\n• Ubuntu: refused" {
		t.Errorf("two torrents = %q", got)
	}
}

// A file that cannot be a torrent is refused, with no more of it fetched than
// it takes to tell, and what Telegram refuses is not asked for again.
func TestUploadsThatAreRefused(t *testing.T) {
	for name, test := range map[string]struct {
		change    func(*fakeTelegram)
		want      string
		downloads int
	}{
		"too large":               {func(f *fakeTelegram) { f.fileSize = maxTorrentFileSize + 1 }, "receiver: torrent file exceeds the 16.0 MiB limit", 0},
		"larger than it said":     {func(f *fakeTelegram) { f.file = make([]byte, maxTorrentFileSize+1) }, "receiver: torrent file exceeds the 16.0 MiB limit", 1},
		"empty":                   {func(f *fakeTelegram) { f.file = nil }, "receiver: telegram returned an empty torrent file", 1},
		"no longer at Telegram's": {func(f *fakeTelegram) { f.downloadStatus = http.StatusNotFound }, "receiver: the file did not come: the server answered Not Found", 1},
	} {
		app, telegramFake, rtorrentFake, _ := uploadApp(t, 10)
		test.change(telegramFake)
		if got := upload(t, app, telegramFake, ""); got != test.want || telegramFake.downloads != test.downloads || len(rtorrentFake.loadCalls()) != 0 {
			t.Errorf("%s: %q after %d downloads, want %q after %d", name, got, telegramFake.downloads, test.want, test.downloads)
		}
	}
}

// Only a file that is too large for a request changes rTorrent's limit, and a
// torrent rTorrent has is not given to it again.
func TestUploadsRTorrentDoesNotLoad(t *testing.T) {
	app, telegramFake, rtorrentFake, logs := uploadApp(t, 10)
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"load.raw_start": true} })
	if got := upload(t, app, telegramFake, ""); got != "receiver: rTorrent refused: refused" || rtorrentFake.countCalls("network.xmlrpc.size_limit.set") != 0 {
		t.Errorf("a file rTorrent refuses: %q, %d changes of the limit", got, rtorrentFake.countCalls("network.xmlrpc.size_limit.set"))
	}
	if !strings.Contains(logs.String(), "receiver: rTorrent refused: refused") {
		t.Errorf("log = %q", logs)
	}

	app, telegramFake, rtorrentFake, logs = uploadApp(t, 10)
	_, hash := torrentFile("big", 10)
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = rtapi.Torrents{{Name: "big", Hash: hash, State: rtapi.Seeding}} })
	if got := upload(t, app, telegramFake, ""); got != "receiver: big.torrent is already loaded" || len(rtorrentFake.loadCalls()) != 0 || logs.Len() != 0 {
		t.Errorf("a file rTorrent has: %q, %d loads, log %q", got, len(rtorrentFake.loadCalls()), logs)
	}
}

// The address a file is downloaded from holds the bot's token.
func TestDownloadErrorsHideTheToken(t *testing.T) {
	app, _, _, _ := uploadApp(t, 10)
	app.httpClient = errorHTTPClient{&url.Error{Op: "Get", URL: "https://api.telegram.org/file/bot123:SECRET/files/a.torrent", Err: errors.New("no such host")}}
	if _, err := app.downloadTelegramFile(context.Background(), "file"); err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "no such host") {
		t.Errorf("download error = %v", err)
	}
}

// An rTorrent that takes too long is not answering either.
func TestTimeoutsReadPlainly(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	rtorrentFake.set(func(f *fakeRtorrent) { f.stall = stall })
	app.rtorrent.Timeout = 50 * time.Millisecond
	if got := lastSentText(t, telegramFake, app, "stop aaa"); got != "stop: rTorrent is not answering: it took too long" {
		t.Errorf("stop while rTorrent is stuck = %q", got)
	}
}

// An error can repeat the link it is about, and that can be one of Telegram's,
// with the token in it.
func TestFailedAddsHideTheToken(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	var logs bytes.Buffer
	app.logger = log.New(&logs, "", 0)
	app.addFailed(context.Background(), 111, "add", errors.New("cannot open https://api.telegram.org/file/bot123:SECRET/a.torrent"))
	reply := nextSent(t, telegramFake).text
	for _, text := range []string{reply, logs.String()} {
		if !strings.HasPrefix(text, "add: cannot open https://api.telegram.org/file/bot") || strings.Contains(text, "SECRET") {
			t.Errorf("said %q", text)
		}
	}
}
