package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

func TestParsePrincipalsAndAuthorization(t *testing.T) {
	masters, err := parsePrincipals("123, 456")
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []*models.User{{ID: 123}, {ID: 456, Username: "bob"}} {
		if !masters.authorized(user) {
			t.Fatalf("expected %+v to be authorized", user)
		}
	}
	for _, user := range []*models.User{nil, {}, {ID: 999}, {ID: 999, Username: "123"}} {
		if masters.authorized(user) {
			t.Fatalf("expected %+v to be rejected", user)
		}
	}
	for _, input := range []string{"", "123,", ",,", "123,  ,456", "0", "-5"} {
		if _, err := parsePrincipals(input); err == nil {
			t.Fatalf("parsePrincipals(%q) unexpectedly succeeded", input)
		}
	}
	// Usernames can change hands, so they are refused with a way to find the ID.
	if _, err := parsePrincipals("123,@alice"); err == nil || !strings.Contains(err.Error(), `"@alice"`) || !strings.Contains(err.Error(), "RT_MASTERS=1") {
		t.Fatalf("parsePrincipals with a username = %v", err)
	}
}

func TestParseConfigAddressAndLimits(t *testing.T) {
	parse := func(rtURL string, args ...string) (config, error) {
		env := map[string]string{"RT_TOKEN": "123:SECRET", "RT_MASTERS": "7", "RT_URL": rtURL}
		return parseConfig(args, func(name string) string { return env[name] }, io.Discard)
	}
	tests := []struct {
		rtURL   string
		args    []string
		address string
		limit   int64
		stopped bool
	}{
		{"", nil, "localhost:5000", 64, false},
		{"https://user:pass@seedbox.example/RPC2", nil, "https://user:pass@seedbox.example/RPC2", 64, false},
		{"https://seedbox.example/RPC2", []string{"-url", "/run/rtorrent.sock"}, "/run/rtorrent.sock", 64, false},
		{"", []string{"-max-response-mib", "16", "-add-stopped"}, "localhost:5000", 16, true},
	}
	for _, test := range tests {
		cfg, err := parse(test.rtURL, test.args...)
		if err != nil || cfg.rtorrentAddress != test.address || cfg.maxResponseMiB != test.limit || cfg.addStopped != test.stopped {
			t.Errorf("parseConfig(%v, RT_URL=%q) = %q, %d, %v, %v", test.args, test.rtURL, cfg.rtorrentAddress, cfg.maxResponseMiB, cfg.addStopped, err)
		}
	}
	if cfg, err := parse(""); err != nil || !strings.HasSuffix(cfg.statePath, filepath.Join("rtelegram", "state.json")) {
		t.Errorf("default state path = %q, %v", cfg.statePath, err)
	}
	if cfg, err := parse("", "-state", "/var/lib/rtelegram/state.json"); err != nil || cfg.statePath != "/var/lib/rtelegram/state.json" {
		t.Errorf("-state = %q, %v", cfg.statePath, err)
	}
	for _, args := range [][]string{
		{"-max-response-mib", "0"}, {"-max-response-mib", "65537"}, {"-download-root", "relative"},
	} {
		if _, err := parse("", args...); err == nil {
			t.Errorf("parseConfig(%v) unexpectedly succeeded", args)
		}
	}
}

func TestRedactAddressHidesPasswords(t *testing.T) {
	if got := redactAddress("https://alice:s3cret@seedbox.example/RPC2"); strings.Contains(got, "s3cret") || !strings.Contains(got, "seedbox.example/RPC2") {
		t.Fatalf("redactAddress = %q", got)
	}
	for _, address := range []string{"localhost:5000", "/run/rtorrent.sock", "https://seedbox.example/RPC2"} {
		if got := redactAddress(address); got != address {
			t.Errorf("redactAddress(%q) = %q", address, got)
		}
	}
}

func TestAddStoppedLoadsWithoutStarting(t *testing.T) {
	file := []byte("d4:infod4:name4:testee")
	rtorrentFake, client := newFakeRtorrent(t)
	telegramFake := &fakeTelegram{file: file, sent: make(chan sentMessage, 4)}
	app := &application{
		bot: newTestBot(t, telegramFake, "123:SECRET"), httpClient: telegramFake, rtorrent: client,
		logger: log.New(io.Discard, "", 0), token: "123:SECRET", addStopped: true,
	}
	app.add(context.Background(), 111, []string{"https://tracker.example/linux.torrent"})
	app.wg.Wait()
	app.receiveTorrent(context.Background(), 111, &models.Message{
		Chat:     models.Chat{ID: 111, Type: models.ChatTypePrivate},
		Document: &models.Document{FileID: "file", FileName: "a.torrent", FileSize: int64(len(file))},
	}, "")
	app.wg.Wait()
	if stopped, started := len(rtorrentFake.called("load.verbose", "load.raw")), len(rtorrentFake.called("load.start_verbose", "load.raw_start")); stopped != 2 || started != 0 {
		t.Fatalf("stopped loads = %d, started loads = %d", stopped, started)
	}
}

func TestParseCommandRequiresSlashInGroupsAndSupportsSuffixes(t *testing.T) {
	tests := []struct {
		name    string
		kind    models.ChatType
		text    string
		command string
		args    []string
		ok      bool
	}{
		{"private bare", models.ChatTypePrivate, "  stop   all ", "stop", []string{"all"}, true},
		{"group bare rejected", models.ChatTypeGroup, "stop all", "", nil, false},
		{"group slash", models.ChatTypeGroup, "/stop all", "stop", []string{"all"}, true},
		{"bot suffix", models.ChatTypeSupergroup, "/list@ThisBot tracker", "list", []string{"tracker"}, true},
		{"other bot", models.ChatTypeGroup, "/list@OtherBot", "", nil, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			message := &models.Message{Chat: models.Chat{Type: test.kind}, Text: test.text}
			command, args, ok := parseCommand(message, "ThisBot")
			if command != test.command || ok != test.ok || !reflect.DeepEqual(args, test.args) {
				t.Fatalf("got command=%q args=%v ok=%v", command, args, ok)
			}
		})
	}
}

func TestGroupDocumentsRequireAnAddCaption(t *testing.T) {
	document := &models.Document{FileID: "file", FileName: "a.torrent", FileSize: 4}
	tests := []struct {
		name    string
		message *models.Message
		options string
		ok      bool
	}{
		{"private options", &models.Message{Chat: models.Chat{Type: models.ChatTypePrivate}, Document: document, Caption: "d=/remote linux"}, "d=/remote linux", true},
		{"group bare", &models.Message{Chat: models.Chat{Type: models.ChatTypeGroup}, Document: document, Caption: "d=/remote linux"}, "", false},
		{"group command", &models.Message{Chat: models.Chat{Type: models.ChatTypeGroup}, Document: document, Caption: "/add@ThisBot d=/remote linux"}, "d=/remote linux", true},
		{"other bot", &models.Message{Chat: models.Chat{Type: models.ChatTypeGroup}, Document: document, Caption: "/add@OtherBot"}, "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options, ok := documentOptions(test.message, "ThisBot")
			if options != test.options || ok != test.ok {
				t.Fatalf("options=%q ok=%v", options, ok)
			}
		})
	}

	fake := &fakeTelegram{}
	app := &application{
		bot:         newTestBot(t, fake, "123:SECRET"),
		httpClient:  fake,
		logger:      log.New(io.Discard, "", 0),
		token:       "123:SECRET",
		botUsername: "ThisBot",
		masters:     principals{ids: map[int64]struct{}{123: {}}},
	}
	message := tests[1].message
	message.From = &models.User{ID: 123}
	app.handle(context.Background(), &models.Update{Message: message})
	if fake.getFileCalls != 0 {
		t.Fatalf("bare group document made %d file requests", fake.getFileCalls)
	}
}

// Telegram measures messages in UTF-16 code units, so an emoji counts twice.
func TestChunkMessagePreservesUTF8AndBounds(t *testing.T) {
	for _, text := range []string{
		strings.Repeat("界", 5000) + "\n" + strings.Repeat("x", 5000),
		strings.Repeat("😀", 3000),
		strings.Repeat("a😀\n", 2000),
	} {
		chunks := chunkMessage(text)
		if strings.Join(chunks, "") != text {
			t.Fatal("chunks do not reconstruct the original text")
		}
		for i, chunk := range chunks {
			if !utf8.ValidString(chunk) || len(utf16.Encode([]rune(chunk))) > maxTelegramMessage {
				t.Fatalf("chunk %d is invalid or too large: %d UTF-16 units", i, len(utf16.Encode([]rune(chunk))))
			}
			if i < len(chunks)-1 && strings.Contains(chunk, "\n") && !strings.HasSuffix(chunk, "\n") {
				t.Fatalf("chunk %d is not cut at a line break", i)
			}
		}
	}
	if got := chunkMessage(strings.Repeat("a", maxTelegramMessage+1)); len(got) != 2 {
		t.Fatalf("long line produced %d chunks", len(got))
	}
	if got := chunkMessage(strings.Repeat("😀", maxTelegramMessage/2)); len(got) != 1 {
		t.Fatalf("a message of exactly the limit produced %d chunks", len(got))
	}
	if got := telegramLength("a界😀"); got != 4 {
		t.Fatalf("telegramLength = %d, want 4", got)
	}
}

// A long reply of emoji goes out in messages Telegram accepts.
func TestSendSplitsEmojiByTelegramsMeasure(t *testing.T) {
	fake := &fakeTelegram{}
	app := &application{bot: newTestBot(t, fake, "123:SECRET"), logger: log.New(io.Discard, "", 0), token: "123:SECRET"}
	if _, err := app.send(context.Background(), 111, strings.Repeat("😀", 3000)); err != nil {
		t.Fatal(err)
	}
	if fake.sendAttempts != 2 {
		t.Fatalf("sent %d messages", fake.sendAttempts)
	}
}

func TestStableHashPrefixesResolveAcrossReorder(t *testing.T) {
	first := &rtapi.Torrent{Name: "first", Hash: "abcdef0123456789"}
	second := &rtapi.Torrent{Name: "second", Hash: "abcdef0999999999"}
	torrents := rtapi.Torrents{first, second}
	prefixes := hashPrefixes(torrents)
	ref := torrentRef(first, prefixes)
	if len(ref) <= 7 {
		t.Fatalf("colliding prefix was not extended: %q", ref)
	}
	resolved, err := resolveHash([]string{second.Hash, first.Hash}, ref)
	if err != nil || resolved != first.Hash {
		t.Fatalf("resolved %v, %v", resolved, err)
	}
	hashes := []string{first.Hash, second.Hash}
	selected, err := selectHashes(hashes, []string{ref, torrentRef(second, prefixes), "<" + ref + ">"})
	if err != nil || !slices.Equal(selected, hashes) {
		t.Fatalf("selected %v, want each once: %v", selected, err)
	}
	for _, ambiguous := range []string{"a", "abcdef0"} {
		if _, err := resolveHash(hashes, ambiguous); err == nil || !strings.Contains(err.Error(), "matches 2 torrents") {
			t.Fatalf("ambiguous prefix %q: %v", ambiguous, err)
		}
	}
	for unique, want := range map[string]*rtapi.Torrent{"abcdef01": first, "ABCDEF09": second, "<abcdef09>": second} {
		if resolved, err := resolveHash(hashes, unique); err != nil || resolved != want.Hash {
			t.Fatalf("resolveHash(%q) = %v, %v", unique, resolved, err)
		}
	}
	for _, empty := range []string{"", " ", "<>"} {
		if _, err := resolveHash(hashes[:1], empty); err == nil {
			t.Fatalf("resolveHash(%q) succeeded", empty)
		}
	}
	if _, err := resolveHash(hashes, first.Hash+"0"); err == nil {
		t.Fatal("a reference longer than a hash resolved")
	}
}

// Commands on torrents ask rTorrent for the ones named, not for all of them.
func TestCommandsAskOnlyForTheTorrentsNamed(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	for _, text := range []string{"stop aaa", "start aaa", "check aaa", "announce aaa", "info aaa", "files aaa", "setlabel aaa tv", "del aaa"} {
		command(app, text)
		drain(telegramFake)
	}
	for _, call := range rtorrentFake.lists() {
		if fields := strings.Join(call[2:], " "); fields != "d.hash=" {
			t.Errorf("listed %s, want only hashes", fields)
		}
	}
	for _, call := range rtorrentFake.called("d.name") {
		if call[0] != strings.Repeat("A", 40) {
			t.Errorf("asked about %s, which no command named", call[0])
		}
	}

	// Several are asked for in one request, and one that goes meanwhile is
	// named.
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents, f.requests = handlerTorrents(), nil })
	if got := lastSentText(t, telegramFake, app, "stop bbb aaa ccc"); got != "Stopped: Ubuntu, Debian, Arch" {
		t.Errorf("stopping three = %q", got)
	}
	if requests := rtorrentFake.requestsContaining("d.name"); len(requests) != 1 {
		t.Errorf("asked about three torrents in %d requests", len(requests))
	}
	for i, name := range []string{"bbb", "aaa", "ccc"} {
		rtorrentFake.set(func(f *fakeRtorrent) {
			f.torrents, f.calls = handlerTorrents(), nil
			f.onCall = func(method string) {
				if method == "d.name" { // the hashes are listed by now
					f.torrents = filterTorrents(f.torrents, func(torrent *rtapi.Torrent) bool {
						return torrent.Hash != strings.Repeat(strings.ToUpper(name[:1]), 40)
					})
				}
			}
		})
		if got := lastSentText(t, telegramFake, app, "stop bbb aaa ccc"); got != "stop: "+strings.Repeat(name[:1], 8)+": it is no longer loaded" {
			t.Errorf("with torrent %d gone = %q", i, got)
		}
		if calls := rtorrentFake.countCalls("d.stop"); calls != 0 {
			t.Errorf("with torrent %d gone, %d were stopped", i, calls)
		}
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents, f.onCall = handlerTorrents(), nil })

	// Without a torrent named, there is nothing to ask.
	asked := len(rtorrentFake.requestsContaining(""))
	for _, name := range []string{"stop", "check", "announce", "info", "del"} {
		if got := lastSentText(t, telegramFake, app, name); got != name+": at least one torrent hash is required" {
			t.Errorf("%s without a hash = %q", name, got)
		}
	}
	if now := len(rtorrentFake.requestsContaining("")); now != asked {
		t.Errorf("asked rTorrent %d times about no torrent", now-asked)
	}

	command(app, "stop all")
	command(app, "start all")
	lists := rtorrentFake.lists()
	if fields := strings.Join(lists[len(lists)-2][2:], " "); fields != "d.hash= d.name=" {
		t.Errorf("listed %s to stop all, want the names", fields)
	}
	if fields := strings.Join(lists[len(lists)-1][2:], " "); !strings.HasPrefix(fields, "not=$d.is_active= d.hash= d.name= ") || strings.Contains(fields, "rate") {
		t.Errorf("listed %s to start all, want those that do not run", fields)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = nil })
	drain(telegramFake)
	if got := lastSentText(t, telegramFake, app, "stop all"); got != "stop: no torrents are loaded" {
		t.Errorf("stop all with no torrents = %q", got)
	}
}

func TestDataRootContainmentAndRemoval(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "downloads")
	child := filepath.Join(root, "torrent")
	sibling := filepath.Join(base, "keep")
	for _, path := range []string{child, sibling} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "sentinel"), []byte(path), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := deletionRelative(root, child); err != nil {
		t.Fatalf("safe child rejected: %v", err)
	}
	for _, unsafe := range []string{"relative", root, base, sibling} {
		if _, err := deletionRelative(root, unsafe); err == nil {
			t.Fatalf("unsafe target %q accepted", unsafe)
		}
	}
	pathsOverlap := func(left, right string) bool { return overlapCanonical(canonicalPath(left), canonicalPath(right)) }
	if !pathsOverlap(child, filepath.Join(child, "nested")) || pathsOverlap(child, sibling) {
		t.Fatal("path overlap detection is incorrect")
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(".", alias); err == nil {
		if !pathsOverlap(filepath.Join(alias, "torrent"), child) {
			t.Fatal("in-root symlink alias bypassed overlap detection")
		}
		terminal := filepath.Join(root, "terminal-link")
		if err := os.Symlink("torrent", terminal); err != nil {
			t.Fatal(err)
		}
		opened, _, err := validateTorrentData(root, terminal)
		if opened != nil {
			opened.Close()
		}
		if err == nil {
			t.Fatal("terminal symlink was accepted for recursive removal")
		}
	} else {
		t.Logf("symlink checks unavailable: %v", err)
	}
	opened, relative, err := validateTorrentData(root, child)
	if err != nil {
		t.Fatal(err)
	}
	if err := opened.RemoveAll(relative); err != nil {
		opened.Close()
		t.Fatal(err)
	}
	opened.Close()
	if _, err := os.Stat(child); !os.IsNotExist(err) {
		t.Fatalf("child still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sibling, "sentinel")); err != nil {
		t.Fatalf("sibling was damaged: %v", err)
	}

	link := filepath.Join(root, "escape")
	if err := os.Symlink(sibling, link); err == nil {
		opened, _, err := validateTorrentData(root, link)
		if opened != nil {
			opened.Close()
		}
		if err == nil {
			t.Fatal("symlink escape was accepted")
		}
		if _, err := os.Stat(filepath.Join(sibling, "sentinel")); err != nil {
			t.Fatalf("symlink escape damaged sibling: %v", err)
		}
	}
}

type fakeTelegram struct {
	// mu lets chats handled side by side use the fake.
	mu           sync.Mutex
	chatActions  int
	chatIDs      []int64
	threadIDs    []int
	methods      []string
	file         []byte
	getFileCalls int
	// fileSize is the size getFile says the file has, and getFileErrors how
	// many getFile requests get a 502.
	fileSize, getFileErrors int
	// downloads are how many file downloads were tried, downloadErrors how
	// many of them get a 502, and downloadsCut how many break off. When it is
	// not 0, downloadStatus is what every download gets.
	downloads, downloadErrors, downloadsCut, downloadStatus int
	sent                                                    chan sentMessage
	// rateLimited answers that many sendMessage calls with 429 and retryAfter.
	rateLimited int
	retryAfter  int
	// serverErrors answers that many sendMessage calls with 502, dropped
	// fails that many with a reset connection, and timeouts that many with
	// a timeout.
	serverErrors, dropped, timeouts int
	sendAttempts                    int
	documents                       []sentDocument
	photos                          []sentPhoto
	edits                           []sentMessage
	answers                         []callbackAnswer
	taps                            map[string][]string // what each was answered with, by its ID, when not nil
	forbidden                       map[int64]bool      // chats that have blocked the bot
	// failing are the chats sends to get 502.
	failing  map[int64]bool
	commands string // the command menu, as JSON
	// incoming are the updates getUpdates gets, as JSON.
	incoming chan string
	allowed  string // the kinds of updates getUpdates asked for, as JSON
	// migrated maps groups that have become supergroups to their new IDs.
	migrated map[int64]int64
	// goneTopics are forum topics that no longer exist.
	goneTopics map[int]bool
	// refused maps chats to the Bad Request description sends to them get.
	refused map[int64]string
	// pins records pinChatMessage and unpinChatMessage calls, as
	// "pin CHAT MESSAGE", with " quietly" for silent pins, or "unpin ...".
	pins []string
	// pinRefused are the chats where the bot may not pin messages.
	pinRefused map[int64]bool
	// editRefused maps messages to the Bad Request description edits of
	// them get.
	editRefused map[int]string
	// onEdit is called when a message is about to be edited, with its new text.
	onEdit func(text string)
	// getMe are what getMe requests get, in order: a status and a body, or
	// status 0 for a connection that fails. Once they run out, the bot is
	// "rtelegram_bot".
	getMe []telegramReply
	// clockAhead is how far ahead of this machine's clock Telegram's is, on a
	// fakeNet.
	clockAhead time.Duration
	// shown is what each message is, by "CHAT MESSAGE", since Telegram refuses an
	// edit that changes nothing.
	shown map[string]string
	// inline says that inline mode is on, and noSettings that Telegram does not
	// let the bot change that. typed are the answers to inline queries.
	inline, noSettings bool
	typed              []typedAnswer
}

// A typedAnswer is an answer to an inline query, as Telegram gets it.
type typedAnswer struct {
	id, cache, next string
	personal        bool
	results         []typedLine
}

type typedLine struct {
	Type, ID, Title, Description string
	Content                      struct {
		Text string `json:"message_text"`
	} `json:"input_message_content"`
}

// typedAnswerOf reads an answer to an inline query, and refuses what Telegram
// does.
func typedAnswerOf(request *http.Request) (typedAnswer, error) {
	answer := typedAnswer{id: request.FormValue("inline_query_id"), cache: request.FormValue("cache_time"), next: request.FormValue("next_offset"), personal: request.FormValue("is_personal") == "true"}
	if err := json.Unmarshal([]byte(request.FormValue("results")), &answer.results); err != nil || answer.results == nil {
		return answer, fmt.Errorf("can't parse the results %q: %v", request.FormValue("results"), err)
	}
	known := make(map[string]bool)
	for _, result := range answer.results {
		if result.Type != "article" || result.ID == "" || len(result.ID) > 64 || known[result.ID] || result.Title == "" || result.Content.Text == "" {
			return answer, fmt.Errorf("result %+v is invalid", result)
		}
		known[result.ID] = true
	}
	if len(answer.results) > 50 {
		return answer, fmt.Errorf("RESULTS_TOO_MUCH")
	}
	return answer, nil
}

// switches reports whether a request has a button that starts an inline query,
// which Telegram refuses for a bot without inline mode.
func switches(request *http.Request) bool {
	return slices.ContainsFunc(slices.Concat(keyboard(request)...), func(button models.InlineKeyboardButton) bool { return button.SwitchInlineQueryCurrentChat != nil })
}

// wrongButtons says what Telegram refuses in a request's buttons, or "".
func wrongButtons(request *http.Request) string {
	buttons := slices.Concat(keyboard(request)...)
	if len(buttons) > 100 {
		return "reply markup is too long"
	}
	for _, button := range buttons {
		switch data := button.CallbackData; {
		case strings.TrimSpace(button.Text) == "":
			return "text buttons are unallowed in the inline keyboard"
		case button.CopyText != nil && (button.CopyText.Text == "" || telegramLength(button.CopyText.Text) > 256):
			return "BUTTON_COPY_TEXT_INVALID"
		case len(data) > 64 || !utf8.ValidString(data) || data == "" && button.CopyText == nil && button.SwitchInlineQueryCurrentChat == nil && button.URL == "":
			return "BUTTON_DATA_INVALID"
		}
	}
	return ""
}

type telegramReply struct {
	status int
	body   string
}

type sentMessage struct {
	chatID    int64
	messageID int
	threadID  int
	text      string
	code      []string // the parts of text that a tap copies
	buttons   [][]models.InlineKeyboardButton
	silent    bool
}

// code returns the parts of a request's text that are marked as code.
func code(request *http.Request) (parts []string) {
	var marks []models.MessageEntity
	if raw := request.FormValue("entities"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &marks); err != nil {
			return []string{err.Error()}
		}
	}
	text := utf16.Encode([]rune(request.FormValue("text")))
	for _, mark := range marks {
		if mark.Type != models.MessageEntityTypeCode || mark.Offset+mark.Length > len(text) {
			return []string{fmt.Sprintf("a mark of %+v", mark)}
		}
		parts = append(parts, string(utf16.Decode(text[mark.Offset:][:mark.Length])))
	}
	return parts
}

type callbackAnswer struct {
	text  string
	alert bool
}

// keyboard decodes a request's inline keyboard, if it has one.
func keyboard(request *http.Request) [][]models.InlineKeyboardButton {
	var markup models.InlineKeyboardMarkup
	if raw := request.FormValue("reply_markup"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &markup)
	}
	return markup.InlineKeyboard
}

type sentDocument struct {
	chatID   int64
	filename string
	content  string
}

// A sentPhoto is one that was sent, or put into the message messageID.
type sentPhoto struct {
	chatID              int64
	messageID, threadID int
	caption             string
	content             []byte
	buttons             [][]models.InlineKeyboardButton
}

// photo reads a request with a photo, which its form has in field.
func photo(request *http.Request, field, caption string) (sentPhoto, error) {
	sent := sentPhoto{caption: caption, buttons: keyboard(request)}
	sent.chatID, _ = strconv.ParseInt(request.FormValue("chat_id"), 10, 64)
	sent.messageID, _ = strconv.Atoi(request.FormValue("message_id"))
	sent.threadID, _ = strconv.Atoi(request.FormValue("message_thread_id"))
	upload, _, err := request.FormFile(field)
	if err != nil {
		return sent, err
	}
	defer upload.Close()
	sent.content, err = io.ReadAll(upload)
	return sent, err
}

// firstPhoto is the ID of the first photo; those of messages are lower.
const firstPhoto = 1_000_000

type errorHTTPClient struct{ err error }

func (c errorHTTPClient) Do(*http.Request) (*http.Response, error) { return nil, c.err }

func (f *fakeTelegram) Do(request *http.Request) (*http.Response, error) {
	if err := request.Context().Err(); err != nil {
		return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: err}
	}
	method := filepath.Base(request.URL.Path)
	if method == "editMessageText" && f.onEdit != nil {
		if err := request.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		f.onEdit(request.FormValue("text"))
	}
	if method == "getUpdates" {
		if err := request.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.allowed = request.FormValue("allowed_updates")
		f.mu.Unlock()
		// Telegram holds the request until there is something to answer, or for
		// as long as it is asked to.
		seconds, _ := strconv.Atoi(request.FormValue("timeout"))
		select {
		case update := <-f.incoming:
			return response(http.StatusOK, `{"ok":true,"result":[`+update+`]}`), nil
		case <-time.After(time.Duration(seconds) * time.Second):
			return response(http.StatusOK, `{"ok":true,"result":[]}`), nil
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if request.Method == http.MethodGet {
		f.downloads++
		if f.downloadErrors > 0 {
			f.downloadErrors--
			return response(http.StatusBadGateway, "Bad Gateway"), nil
		}
		if f.downloadStatus != 0 {
			return response(f.downloadStatus, ""), nil
		}
		answer := response(http.StatusOK, string(f.file))
		if f.downloadsCut > 0 {
			f.downloadsCut--
			answer.Body = io.NopCloser(io.MultiReader(strings.NewReader("d4:in"), iotest.ErrReader(io.ErrUnexpectedEOF)))
		}
		return answer, nil
	}
	if err := request.ParseMultipartForm(1 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return nil, err
	}
	if !f.inline && switches(request) {
		return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: BUTTON_TYPE_INVALID"}`), nil
	}
	if wrong := wrongButtons(request); wrong != "" {
		return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: `+wrong+`"}`), nil
	}
	if (method == "sendMessage" || method == "editMessageText") && strings.TrimSpace(request.FormValue("text")) == "" {
		return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message text is empty"}`), nil
	}
	if method == "answerCallbackQuery" && telegramLength(request.FormValue("text")) > 200 {
		return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: MESSAGE_TOO_LONG"}`), nil
	}
	var result string
	switch method {
	case "answerInlineQuery":
		answer, err := typedAnswerOf(request)
		if err != nil {
			return response(http.StatusBadRequest, fmt.Sprintf(`{"ok":false,"error_code":400,"description":%q}`, "Bad Request: "+err.Error())), nil
		}
		f.typed = append(f.typed, answer)
		result = "true"
	case "setMySettings":
		if f.noSettings {
			return response(http.StatusNotFound, `{"ok":false,"error_code":404,"description":"Not Found: method not found"}`), nil
		}
		f.methods = append(f.methods, method+" "+request.FormValue("supports_inline_queries")+" "+request.FormValue("inline_query_placeholder"))
		f.inline = request.FormValue("supports_inline_queries") == "true"
		result = "true"
	case "sendChatAction":
		f.chatActions++
		result = "true"
	case "sendMessage":
		f.sendAttempts++
		if f.rateLimited > 0 {
			f.rateLimited--
			return response(http.StatusTooManyRequests, fmt.Sprintf(
				`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":%d}}`, f.retryAfter)), nil
		}
		switch {
		case f.serverErrors > 0:
			f.serverErrors--
			return response(http.StatusBadGateway, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`), nil
		case f.dropped > 0:
			f.dropped--
			return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: syscall.ECONNRESET}
		case f.timeouts > 0:
			f.timeouts--
			return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: context.DeadlineExceeded}
		}
		chatID, _ := strconv.ParseInt(request.FormValue("chat_id"), 10, 64)
		threadID, _ := strconv.Atoi(request.FormValue("message_thread_id"))
		if len(utf16.Encode([]rune(request.FormValue("text")))) > maxTelegramMessage {
			return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message is too long"}`), nil
		}
		switch to, migrated := f.migrated[chatID]; {
		case f.failing[chatID]:
			return response(http.StatusBadGateway, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`), nil
		case f.forbidden[chatID]:
			return response(http.StatusForbidden, `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`), nil
		case migrated:
			return response(http.StatusBadRequest, fmt.Sprintf(`{"ok":false,"error_code":400,`+
				`"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":%d}}`, to)), nil
		case f.goneTopics[threadID]:
			return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message thread not found"}`), nil
		case f.refused[chatID] != "":
			return response(http.StatusBadRequest, fmt.Sprintf(`{"ok":false,"error_code":400,"description":%q}`, f.refused[chatID])), nil
		}
		f.chatIDs = append(f.chatIDs, chatID)
		f.threadIDs = append(f.threadIDs, threadID)
		f.methods = append(f.methods, method)
		messageID := len(f.chatIDs)
		f.show(request, chatID, messageID)
		if f.sent != nil {
			f.sent <- sentMessage{chatID: chatID, messageID: messageID, threadID: threadID, text: request.FormValue("text"), code: code(request), buttons: keyboard(request),
				silent: request.FormValue("disable_notification") == "true"}
		}
		result = fmt.Sprintf(`{"message_id":%d,"date":0,"chat":{"id":%d,"type":"private"}}`, messageID, chatID)
	case "editMessageText":
		chatID, _ := strconv.ParseInt(request.FormValue("chat_id"), 10, 64)
		messageID, _ := strconv.Atoi(request.FormValue("message_id"))
		if len(utf16.Encode([]rune(request.FormValue("text")))) > maxTelegramMessage {
			return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: MESSAGE_TOO_LONG"}`), nil
		}
		if messageID >= firstPhoto {
			return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: there is no text in the message to edit"}`), nil
		}
		if description := f.editRefused[messageID]; description != "" {
			return response(http.StatusBadRequest, fmt.Sprintf(`{"ok":false,"error_code":400,"description":%q}`, description)), nil
		}
		if !f.show(request, chatID, messageID) {
			return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: message is not modified: specified new message content and reply markup are exactly the same as a current content and reply markup of the message"}`), nil
		}
		f.chatIDs = append(f.chatIDs, chatID)
		f.methods = append(f.methods, method)
		f.edits = append(f.edits, sentMessage{chatID: chatID, messageID: messageID, text: request.FormValue("text"), code: code(request), buttons: keyboard(request)})
		result = fmt.Sprintf(`{"message_id":%d,"date":0,"chat":{"id":%d,"type":"private"}}`, messageID, chatID)
	case "pinChatMessage", "unpinChatMessage":
		chatID, _ := strconv.ParseInt(request.FormValue("chat_id"), 10, 64)
		if f.pinRefused[chatID] {
			return response(http.StatusBadRequest, `{"ok":false,"error_code":400,"description":"Bad Request: not enough rights to manage pinned messages in the chat"}`), nil
		}
		pin := strings.TrimSuffix(method, "ChatMessage") + " " + request.FormValue("chat_id") + " " + request.FormValue("message_id")
		if request.FormValue("disable_notification") == "true" {
			pin += " quietly"
		}
		f.pins = append(f.pins, pin)
		result = "true"
	case "answerCallbackQuery":
		f.answers = append(f.answers, callbackAnswer{text: request.FormValue("text"), alert: request.FormValue("show_alert") == "true"})
		if f.taps != nil {
			id := request.FormValue("callback_query_id")
			f.taps[id] = append(f.taps[id], request.FormValue("text"))
		}
		result = "true"
	case "sendDocument":
		chatID, _ := strconv.ParseInt(request.FormValue("chat_id"), 10, 64)
		if to, migrated := f.migrated[chatID]; migrated {
			return response(http.StatusBadRequest, fmt.Sprintf(`{"ok":false,"error_code":400,`+
				`"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":%d}}`, to)), nil
		}
		upload, header, err := request.FormFile("document")
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(upload)
		upload.Close()
		if err != nil {
			return nil, err
		}
		f.documents = append(f.documents, sentDocument{chatID: chatID, filename: header.Filename, content: string(content)})
		result = fmt.Sprintf(`{"message_id":%d,"date":0,"chat":{"id":%d,"type":"private"}}`, 2_000_000+len(f.documents), chatID)
	case "sendPhoto", "editMessageMedia":
		field, caption := "photo", request.FormValue("caption")
		if method == "editMessageMedia" {
			var media struct{ Type, Media, Caption string }
			if err := json.Unmarshal([]byte(request.FormValue("media")), &media); err != nil || media.Type != "photo" {
				return nil, fmt.Errorf("media = %q", request.FormValue("media"))
			}
			field, caption = strings.TrimPrefix(media.Media, "attach://"), media.Caption
		}
		sent, err := photo(request, field, caption)
		if err != nil {
			return nil, err
		}
		if description := cmp.Or(f.refused[sent.chatID], f.editRefused[sent.messageID]); description != "" {
			return response(http.StatusBadRequest, fmt.Sprintf(`{"ok":false,"error_code":400,"description":%q}`, description)), nil
		}
		if method == "sendPhoto" {
			sent.messageID = firstPhoto + len(f.photos)
		}
		f.methods, f.photos = append(f.methods, method), append(f.photos, sent)
		result = fmt.Sprintf(`{"message_id":%d,"date":0,"chat":{"id":%d,"type":"private"}}`, sent.messageID, sent.chatID)
	case "getMyCommands":
		f.methods = append(f.methods, method)
		result = cmp.Or(f.commands, "[]")
	case "setMyCommands":
		f.methods = append(f.methods, method)
		f.commands = request.FormValue("commands")
		result = "true"
	case "getMe":
		f.methods = append(f.methods, method)
		if len(f.getMe) > 0 {
			reply := f.getMe[0]
			f.getMe = f.getMe[1:]
			if reply.status == 0 {
				return nil, &url.Error{Op: "Post", URL: request.URL.String(), Err: errors.New("dial tcp: lookup api.telegram.org: no such host")}
			}
			return response(reply.status, reply.body), nil
		}
		result = fmt.Sprintf(`{"id":1,"is_bot":true,"first_name":"rtelegram","username":"rtelegram_bot","supports_inline_queries":%t}`, f.inline)
	case "getFile":
		f.getFileCalls++
		if f.getFileErrors > 0 {
			f.getFileErrors--
			return response(http.StatusBadGateway, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`), nil
		}
		result = fmt.Sprintf(`{"file_id":"file","file_unique_id":"unique","file_size":%d,"file_path":"files/a.torrent"}`, cmp.Or(f.fileSize, 4))
	default:
		return nil, fmt.Errorf("unexpected Telegram method %q", method)
	}
	return response(http.StatusOK, `{"ok":true,"result":`+result+`}`), nil
}

// show notes what a message is, and reports whether that is new.
func (f *fakeTelegram) show(request *http.Request, chatID int64, messageID int) bool {
	key, content := fmt.Sprint(chatID, messageID), request.FormValue("text")+"\x00"+request.FormValue("reply_markup")
	if f.shown == nil {
		f.shown = make(map[string]string)
	}
	if f.shown[key] == content {
		return false
	}
	f.shown[key] = content
	return true
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func newTestBot(t *testing.T, client telegram.HttpClient, token string) *telegram.Bot {
	t.Helper()
	bot, err := telegram.New(token, telegram.WithSkipGetMe(), telegram.WithHTTPClient(time.Second, fileSender{client}))
	if err != nil {
		t.Fatal(err)
	}
	return bot
}

func TestSendRoutesToExplicitChat(t *testing.T) {
	fake := &fakeTelegram{}
	app := &application{
		bot: newTestBot(t, fake, "123:SECRET"), logger: log.New(io.Discard, "", 0), token: "123:SECRET",
		masters: principals{ids: map[int64]struct{}{7: {}}}, botUsername: "rtelegram_bot",
	}
	for _, chatID := range []int64{111, 222} {
		if _, err := app.send(context.Background(), chatID, "hello"); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.edit(context.Background(), 333, 1, "updated"); err != nil {
		t.Fatal(err)
	}
	app.handle(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: 7}, Chat: models.Chat{ID: -100, Type: models.ChatTypeSupergroup},
		MessageThreadID: 42, Text: "/help",
	}})
	if !reflect.DeepEqual(fake.chatIDs, []int64{111, 222, 333, -100}) {
		t.Fatalf("messages routed to %v", fake.chatIDs)
	}
	if !reflect.DeepEqual(fake.threadIDs, []int{0, 0, 42}) {
		t.Fatalf("message threads = %v", fake.threadIDs)
	}
	if !reflect.DeepEqual(fake.methods, []string{"sendMessage", "sendMessage", "editMessageText", "sendMessage"}) {
		t.Fatalf("Telegram methods = %v", fake.methods)
	}
}

func TestWhoamiReportsUserAndChatIDs(t *testing.T) {
	fake := &fakeTelegram{sent: make(chan sentMessage, 1)}
	app := &application{
		bot: newTestBot(t, fake, "123:SECRET"), logger: log.New(io.Discard, "", 0), token: "123:SECRET",
		masters: principals{ids: map[int64]struct{}{4242: {}}}, botUsername: "ThisBot",
	}
	app.handle(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: 4242, Username: "Alice"}, Chat: models.Chat{ID: -100, Type: models.ChatTypeSupergroup},
		Text: "/whoami@ThisBot",
	}})
	message := <-fake.sent
	if message.chatID != -100 || !strings.HasPrefix(message.text, "User ID: 4242 (@Alice)\nChat ID: -100\n") {
		t.Fatalf("whoami reply = %+v", message)
	}
}

func TestUnauthorizedPrivateUsersAreLoggedOnce(t *testing.T) {
	fake := &fakeTelegram{}
	var logs bytes.Buffer
	app := &application{
		bot: newTestBot(t, fake, "123:SECRET"), logger: log.New(&logs, "", 0), token: "123:SECRET",
		masters: principals{ids: map[int64]struct{}{7: {}}},
	}
	stranger := &models.User{ID: 555, Username: "mallory"}
	for _, chat := range []models.Chat{
		{ID: 555, Type: models.ChatTypePrivate},
		{ID: 555, Type: models.ChatTypePrivate},
		{ID: -100, Type: models.ChatTypeGroup},
	} {
		app.handle(context.Background(), &models.Update{Message: &models.Message{From: stranger, Chat: chat, Text: "/list"}})
	}
	app.handle(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: 666}, Chat: models.Chat{ID: -100, Type: models.ChatTypeGroup}, Text: "/list",
	}})
	if got := strings.Count(logs.String(), "Telegram user ID 555 (@mallory) is not a master"); got != 1 || !strings.Contains(logs.String(), "add 555 to RT_MASTERS") {
		t.Fatalf("logged the stranger %d times: %q", got, logs.String())
	}
	if strings.Contains(logs.String(), "666") || len(fake.methods) != 0 {
		t.Fatalf("group member logged or replied to: logs=%q methods=%v", logs.String(), fake.methods)
	}
}

func TestSendRetriesRateLimitedMessages(t *testing.T) {
	fake := &fakeTelegram{rateLimited: 2}
	var logs bytes.Buffer
	app := &application{bot: newTestBot(t, fake, "123:SECRET"), logger: log.New(&logs, "", 0), token: "123:SECRET"}
	if _, err := app.send(context.Background(), 111, "Completed: debian.iso"); err != nil {
		t.Fatal(err)
	}
	if fake.sendAttempts != 3 || !reflect.DeepEqual(fake.chatIDs, []int64{111}) {
		t.Fatalf("attempts=%d delivered to %v", fake.sendAttempts, fake.chatIDs)
	}
	if !strings.Contains(logs.String(), "rate limit") {
		t.Fatalf("retries were not logged: %q", logs.String())
	}
}

// Failures a moment may cure are tried again, a few times, waiting longer
// each time; a timeout is not, since Telegram may have sent the message.
func TestSendRetriesFailuresAMomentMayCure(t *testing.T) {
	for _, test := range []struct {
		name     string
		fake     *fakeTelegram
		attempts int
		sent     bool
	}{
		{"server errors", &fakeTelegram{serverErrors: 2}, 3, true},
		{"dropped connections", &fakeTelegram{dropped: 1}, 2, true},
		{"a long outage", &fakeTelegram{serverErrors: maxTelegramAttempts}, maxTelegramAttempts, false},
		{"a timeout", &fakeTelegram{timeouts: 1}, 1, false},
	} {
		var logs bytes.Buffer
		app := &application{bot: newTestBot(t, test.fake, "123:SECRET"), logger: log.New(&logs, "", 0), token: "123:SECRET", retryDelay: time.Millisecond}
		_, err := app.send(context.Background(), 111, "Completed: debian.iso")
		if (err == nil) != test.sent || test.fake.sendAttempts != test.attempts {
			t.Errorf("%s: err=%v after %d attempts, want %d", test.name, err, test.fake.sendAttempts, test.attempts)
		}
		if strings.Contains(logs.String(), "SECRET") {
			t.Errorf("%s: the log has the token: %q", test.name, logs.String())
		}
	}
}

// Telegram's own answers that the library could not decode, such as a
// supergroup's ID on 32-bit systems, are not passing failures; a page in
// front of Telegram while it is down is.
func TestTransientFailures(t *testing.T) {
	for text, want := range map[string]bool{
		`error decode response body for method sendMessage, <html><body>502 Bad Gateway</body></html>, invalid character '<'`: true,
		`error decode response body for method sendMessage, {"ok":false,"error_code":400,"description":"Bad Request: group chat was upgraded to a supergroup chat",` +
			`"parameters":{"migrate_to_chat_id":-1001234567890}}, json: cannot unmarshal number -1001234567890 into Go struct field of type int`: false,
		"error response from telegram for method sendMessage, 502 Bad Gateway": true,
		"error response from telegram for method sendMessage, 420 Flood":       false,
		"bad request, Bad Request: message is too long":                        false,
	} {
		if got := transientFailure(errors.New(text)); got != want {
			t.Errorf("transientFailure(%.60q) = %v, want %v", text, got, want)
		}
	}
}

func TestSendGivesUpOnLongRateLimits(t *testing.T) {
	fake := &fakeTelegram{rateLimited: 1, retryAfter: 3600}
	app := &application{bot: newTestBot(t, fake, "123:SECRET"), logger: log.New(io.Discard, "", 0), token: "123:SECRET"}
	started := time.Now()
	_, err := app.send(context.Background(), 111, "hello")
	if err == nil || !strings.Contains(err.Error(), "retry_after 3600") {
		t.Fatalf("expected the rate-limit error, got %v", err)
	}
	if fake.sendAttempts != 1 || time.Since(started) > time.Second {
		t.Fatalf("attempts=%d after %s", fake.sendAttempts, time.Since(started))
	}
}

func TestSendAttachesLongRepliesAsFile(t *testing.T) {
	fake := &fakeTelegram{}
	app := &application{bot: newTestBot(t, fake, "123:SECRET"), logger: log.New(io.Discard, "", 0), token: "123:SECRET"}
	fits := strings.Repeat("x", maxTelegramMessage*maxMessageChunks)
	if _, err := app.send(context.Background(), 111, fits); err != nil {
		t.Fatal(err)
	}
	if fake.sendAttempts != maxMessageChunks || len(fake.documents) != 0 {
		t.Fatalf("%d-chunk reply: %d messages, %d files", maxMessageChunks, fake.sendAttempts, len(fake.documents))
	}

	long := strings.Repeat("<abcdef0> some.torrent.name\n", 1000)
	messageID, err := app.send(context.Background(), 222, long)
	if err != nil || messageID != 0 {
		t.Fatalf("messageID=%d err=%v", messageID, err)
	}
	want := []sentDocument{{chatID: 222, filename: "rtelegram.txt", content: long}}
	if fake.sendAttempts != maxMessageChunks || !reflect.DeepEqual(fake.documents, want) {
		t.Fatalf("long reply: %d messages, files %+v", fake.sendAttempts, fake.documents)
	}
}

// A change that fails for some torrents says which, and why, and which it is
// not known about.
// A command for many torrents names ten of them, a line each.
func TestCommandsForManyTorrentsNameTen(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, seedingTorrents(6))
	if got := lastSentText(t, telegramFake, app, "stop all"); got != "Stopped: seed 1, seed 2, seed 3, seed 4, seed 5, seed 6" {
		t.Errorf("stop all of a few = %q", got)
	}
	var many rtapi.Torrents
	for i := range maxBulkNames + 2 {
		many = append(many, &rtapi.Torrent{Name: fmt.Sprintf("t%d", i), Hash: hashOf(fmt.Sprint(i)), State: rtapi.Seeding})
	}
	app, telegramFake, _ = buttonApp(t, many)
	if got := lastSentText(t, telegramFake, app, "stop all"); got != "Stopped 12 torrents.\n• t0\n• t1\n• t2\n• t3\n• t4\n• t5\n• t6\n• t7\n• t8\n• t9\n• and 2 more" {
		t.Errorf("stop all of many = %q", got)
	}
}

func TestMutationErrorsSayHowFarTheyGot(t *testing.T) {
	torrents := rtapi.Torrents{{Name: "one", Hash: "A"}, {Name: "two", Hash: "B"}, {Name: "three", Hash: "C"}, {Name: "four", Hash: "D"}}
	fault := fmt.Errorf("rtapi: d.stop: %w", &rtapi.XMLRPCFault{Code: -503, Message: "Inactive download."})
	gone := fmt.Errorf("rtapi: d.stop: %w", rtapi.ErrNotFound)
	timeout := errors.New("rtapi: send request: i/o timeout")
	tests := []struct {
		name     string
		torrents rtapi.Torrents
		err      error
		want     string
	}{
		{"one torrent refused", torrents[:1], &rtapi.BatchError{Err: fault, Failed: map[string]error{"A": fault}}, "stop: rTorrent refused: Inactive download"},
		{"one torrent gone", torrents[:1], &rtapi.BatchError{Err: gone, Failed: map[string]error{"A": gone}}, "stop: it is no longer loaded"},
		{"one torrent unanswered", torrents[:1], &rtapi.BatchError{Err: timeout, Unconfirmed: []string{"A"}}, "stop: send request: i/o timeout"},
		{"some refused", torrents, &rtapi.BatchError{Err: fault, Failed: map[string]error{"B": fault, "D": gone}},
			"stop: done for 2 of 4 torrents.\n\nrTorrent refused 2:\n• two: Inactive download\n• four: it is no longer loaded"},
		{"some unanswered", torrents, &rtapi.BatchError{Err: timeout, Failed: map[string]error{"A": fault}, Unconfirmed: []string{"C", "D"}},
			"stop: done for 1 of 4 torrents.\n\nrTorrent refused 1:\n• one: Inactive download\n\n" +
				"It is not known whether it reached 2, so look before trying again (send request: i/o timeout):\n• three\n• four"},
		{"another error", torrents, timeout, "stop: send request: i/o timeout; it may have reached some of the torrents, so look before trying again"},
	}
	for _, test := range tests {
		if got := mutationError("stop", test.torrents, test.err); got != test.want {
			t.Errorf("%s = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestEditChangedSkipsUnchangedTelegramRequests(t *testing.T) {
	fake := &fakeTelegram{}
	app := &application{bot: newTestBot(t, fake, "123:SECRET"), logger: log.New(io.Discard, "", 0), token: "123:SECRET"}
	current := "same"
	if err := app.editChanged(context.Background(), 111, 1, &current, "same"); err != nil {
		t.Fatal(err)
	}
	if len(fake.methods) != 0 {
		t.Fatalf("unchanged text made Telegram calls: %v", fake.methods)
	}
	if err := app.editChanged(context.Background(), 111, 1, &current, "changed"); err != nil {
		t.Fatal(err)
	}
	if current != "changed" || !reflect.DeepEqual(fake.methods, []string{"editMessageText"}) {
		t.Fatalf("current=%q methods=%v", current, fake.methods)
	}
}

func TestSendRedactsTokenFromErrorsAndLogs(t *testing.T) {
	const token = "123:SUPERSECRET"
	var logs bytes.Buffer
	client := errorHTTPClient{err: fmt.Errorf("request containing %s failed", token)}
	app := &application{bot: newTestBot(t, client, token), logger: log.New(&logs, "", 0), token: token}
	_, err := app.send(context.Background(), 111, "hello")
	if err == nil {
		t.Fatal("send unexpectedly succeeded")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(logs.String(), token) {
		t.Fatalf("token leaked: error=%q logs=%q", err, logs.String())
	}
}

func TestTelegramUploadReachesRtorrentAsRawBytesWithoutToken(t *testing.T) {
	const token = "123:SUPERSECRET"
	file := []byte("d4:infod4:name4:testee")
	telegramFake := &fakeTelegram{file: file, sent: make(chan sentMessage, 4)}
	rtorrentFake, client := newFakeRtorrent(t)
	info := sha1.Sum([]byte("d4:name4:teste"))
	hash := strings.ToUpper(hex.EncodeToString(info[:]))
	rtorrentFake.onLoad(func(string) *rtapi.Torrent { return &rtapi.Torrent{Name: "test", Hash: hash} })
	app := &application{
		bot:          newTestBot(t, telegramFake, token),
		httpClient:   telegramFake,
		rtorrent:     client,
		logger:       log.New(io.Discard, "", 0),
		token:        token,
		downloadRoot: "/remote",
	}
	message := &models.Message{
		Chat:     models.Chat{ID: 111, Type: models.ChatTypePrivate},
		Document: &models.Document{FileID: "file", FileName: "a.torrent", FileSize: int64(len(file))},
	}
	app.receiveTorrent(context.Background(), 111, message, "d=/remote/path linux")
	expectSent(t, telegramFake.sent, 111, "Added: <"+strings.ToLower(hash[:minPrefixLength])+"> test")
	app.wg.Wait()

	loads := rtorrentFake.requestsContaining("load.raw")
	if len(loads) != 1 {
		t.Fatalf("got %d load.raw_start requests, want 1", len(loads))
	}
	for _, want := range []string{base64.StdEncoding.EncodeToString(file), "/remote/path", "linux"} {
		if !strings.Contains(loads[0], want) {
			t.Fatalf("raw load request is missing %q: %s", want, loads[0])
		}
	}
	if leaked := rtorrentFake.requestsContaining(token); len(leaked) != 0 {
		t.Fatalf("token crossed the rTorrent boundary: %s", leaked[0])
	}
}

func TestShutdownInterruptsWaitingForRtorrent(t *testing.T) {
	rtorrentFake, client := newFakeRtorrent(t)
	stall := make(chan struct{})
	rtorrentFake.set(func(f *fakeRtorrent) { f.stall = stall })
	t.Cleanup(func() { close(stall) })
	app := &application{
		bot: newTestBot(t, &fakeTelegram{}, "123:SECRET"), rtorrent: client,
		logger: log.New(io.Discard, "", 0), token: "123:SECRET",
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.list(ctx, 111, nil)
	}()
	time.AfterFunc(20*time.Millisecond, cancel)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("list kept waiting for rTorrent after shutdown")
	}
}

func TestProcessOptionsIgnoresNotes(t *testing.T) {
	tests := []struct{ caption, directory, label string }{
		{"d=/data/tv l=shows", "/data/tv", "shows"},
		{"Software", "", "Software"},
		{"/data/movies", "/data/movies", ""},
		{"d=/data/tv linux", "/data/tv", "linux"},
		{"l=tv /data/tv", "/data/tv", "tv"},
		{"Ubuntu ISO for later", "", ""},
		{"see https://example.org/info for details", "", ""},
		{"d=/data/tv two words", "/data/tv", ""},
		{"", "", ""},
	}
	for _, test := range tests {
		if directory, label := processOptions(test.caption); directory != test.directory || label != test.label {
			t.Errorf("processOptions(%q) = %q, %q; want %q, %q", test.caption, directory, label, test.directory, test.label)
		}
	}
}

func TestTorrentInfoShowsDoneAndTheYear(t *testing.T) {
	added := uint64(time.Date(2023, 11, 14, 12, 0, 0, 0, time.Local).Unix())
	finished := formatTorrentInfo(&rtapi.Torrent{Name: "done", State: rtapi.Seeding, Size: 10, Completed: 10, Age: added})
	if !strings.Contains(finished, "\nAdded: 2023-11-14 12:00\n") || strings.Contains(finished, "ETA") {
		t.Fatalf("finished torrent info = %q", finished)
	}
	stalled := formatTorrentInfo(&rtapi.Torrent{Name: "stalled", State: rtapi.Leeching, Size: 10, Completed: 5, Left: 5, Age: added})
	if !strings.Contains(stalled, "\n▓▓▓▓▓░░░░░ 5 B left, ETA: unknown\n") {
		t.Fatalf("stalled torrent info = %q", stalled)
	}
	moving := formatTorrentInfo(&rtapi.Torrent{Name: "moving", State: rtapi.Leeching, Size: 10, Completed: 5, Left: 5, ETA: 90, Age: added})
	if !strings.Contains(moving, "ETA: 1m30s") {
		t.Fatalf("downloading torrent info = %q", moving)
	}
}

func TestConfineDirectory(t *testing.T) {
	tests := []struct{ root, requested, want string }{
		{"/data", "movies", "/data/movies"},
		{"/data", "/data/tv/", "/data/tv"},
		{"/data", "/data", "/data"},
		{"/data/", "a/../b", "/data/b"},
		{"/", "/anywhere", "/anywhere"},
		{"/data", "/data/../etc", ""},
		{"/data", "../etc", ""},
		{"/data", "/datax", ""},
		{"/data", "/home/user/.ssh", ""},
		{"relative", "movies", ""},
		{"", "movies", ""},
		{"/data", "ünï ✨", "/data/ünï ✨"},
		{"/data", "two\nlines", ""},
		{"/data", "/data/a\x7fb", ""},
	}
	for _, test := range tests {
		got, err := confineDirectory(test.root, test.requested)
		if got != test.want || (err == nil) != (test.want != "") {
			t.Errorf("confineDirectory(%q, %q) = %q, %v; want %q", test.root, test.requested, got, err, test.want)
		}
	}
}

func TestUploadDirectoriesStayInsideTheDownloadRoot(t *testing.T) {
	file := []byte("d4:infod4:name4:testee")
	tests := []struct {
		caption, root string
		directory     string // the d.directory.set argument, if loaded
		reply         string
	}{
		{"d=movies", "", `d.directory.set="/downloads/movies"`, ""},
		{"d=/downloads/tv", "", `d.directory.set="/downloads/tv"`, ""},
		{"d=/home/user/.ssh", "", "", "receiver: /home/user/.ssh is outside the download root /downloads; set -download-root to allow it"},
		{"d=/mnt/disk2/movies", "/mnt", `d.directory.set="/mnt/disk2/movies"`, ""},
	}
	for _, test := range tests {
		t.Run(test.caption, func(t *testing.T) {
			telegramFake := &fakeTelegram{file: file, sent: make(chan sentMessage, 4)}
			rtorrentFake, client := newFakeRtorrent(t)
			app := &application{
				bot: newTestBot(t, telegramFake, "123:SECRET"), httpClient: telegramFake, rtorrent: client,
				logger: log.New(io.Discard, "", 0), token: "123:SECRET", downloadRoot: test.root,
			}
			message := &models.Message{
				Chat:     models.Chat{ID: 111, Type: models.ChatTypePrivate},
				Document: &models.Document{FileID: "file", FileName: "a.torrent", FileSize: int64(len(file))},
			}
			app.receiveTorrent(context.Background(), 111, message, test.caption)
			app.wg.Wait()
			loads := rtorrentFake.loadCalls()
			if test.reply != "" {
				expectSent(t, telegramFake.sent, 111, test.reply)
				if len(loads) != 0 {
					t.Fatalf("a refused directory reached rTorrent: %v", loads)
				}
				return
			}
			if len(loads) != 1 || !slices.Contains(loads[0], test.directory) {
				t.Fatalf("load calls = %q, want one with %s", loads, test.directory)
			}
		})
	}
}

func TestUploadRejectsInvalidTorrentFiles(t *testing.T) {
	telegramFake := &fakeTelegram{file: []byte("<html>not a torrent</html>"), sent: make(chan sentMessage, 4)}
	rtorrentFake, client := newFakeRtorrent(t)
	app := &application{
		bot: newTestBot(t, telegramFake, "123:SECRET"), httpClient: telegramFake, rtorrent: client,
		logger: log.New(io.Discard, "", 0), token: "123:SECRET",
	}
	message := &models.Message{
		Chat:     models.Chat{ID: 111, Type: models.ChatTypePrivate},
		Document: &models.Document{FileID: "file", FileName: "bad.torrent", FileSize: 26},
	}
	app.receiveTorrent(context.Background(), 111, message, "")
	expectSent(t, telegramFake.sent, 111, "receiver: bad.torrent is not a valid torrent file: not a bencoded dictionary")
	if len(rtorrentFake.loadCalls()) != 0 {
		t.Fatal("an invalid file was sent to rTorrent")
	}
}

func TestTorrentInfoHashHashesTheInfoDictionary(t *testing.T) {
	info := "d6:lengthi5e4:name5:a.txt12:piece lengthi16384e6:pieces20:" + strings.Repeat("x", 20) + "e"
	sum := sha1.Sum([]byte(info))
	want := strings.ToUpper(hex.EncodeToString(sum[:]))
	if got, err := torrentInfoHash([]byte("d8:announce20:udp://tracker:80/ann4:info" + info + "e")); err != nil || got != want {
		t.Fatalf("torrentInfoHash = %q, %v; want %q", got, err, want)
	}
	for _, bad := range []string{
		"", "not a torrent", "d8:announce", "d4:infoi1ee", "d4:infod4:name", "d99:info",
		"d4:info" + strings.Repeat("l", 100) + strings.Repeat("e", 100) + "e",
	} {
		if hash, err := torrentInfoHash([]byte(bad)); err == nil {
			t.Fatalf("torrentInfoHash(%q) = %q, want an error", bad, hash)
		}
	}
}

func TestMagnetInfo(t *testing.T) {
	const hash = "1C60CBECF4C632EDC7AB546623454B33A295CCEA"
	raw, _ := hex.DecodeString(hash)
	tests := []struct{ source, hash, name string }{
		{"magnet:?xt=urn:btih:" + strings.ToLower(hash) + "&dn=Debian+12&tr=udp%3A%2F%2Ftracker", hash, "Debian 12"},
		{"magnet:?xt=urn:btih:" + base32.StdEncoding.EncodeToString(raw), hash, "magnet 1c60cbe"},
		{"MAGNET:?dn=v2+only&xt=urn:btmh:1220" + strings.Repeat("ab", 32), "", "v2 only"},
		{"magnet:?xt=urn:btih:nothex", "", "magnet link"},
		{"https://tracker.example/a.torrent?passkey=secret", "", ""},
	}
	for _, test := range tests {
		if hash, name := magnetInfo(test.source); hash != test.hash || name != test.name {
			t.Errorf("magnetInfo(%q) = %q, %q; want %q, %q", test.source, hash, name, test.hash, test.name)
		}
	}
}

func TestSourceNameOmitsQueryStrings(t *testing.T) {
	for source, want := range map[string]string{
		"https://tracker.example/download/linux.torrent?passkey=secret": "linux.torrent",
		"https://tracker.example/?id=1&passkey=secret":                  "tracker.example",
		"/home/user/watch/local.torrent":                                "local.torrent",
	} {
		if got := sourceName(source); got != want {
			t.Errorf("sourceName(%q) = %q, want %q", source, got, want)
		}
	}
}

func TestAddConfirmsWhatRtorrentLoaded(t *testing.T) {
	const magnetHash = "1C60CBECF4C632EDC7AB546623454B33A295CCEA"
	magnet := "magnet:?xt=urn:btih:" + magnetHash + "&dn=Debian+12"
	link := "https://tracker.example/dl/linux.torrent?passkey=secret"
	tests := []struct {
		name    string
		source  string
		loaded  rtapi.Torrents
		loads   *rtapi.Torrent
		reply   string
		request bool
	}{
		{"magnet appears", magnet, nil, &rtapi.Torrent{Name: "Debian 12", Hash: magnetHash},
			"Added: <1c6> Debian 12", true},
		{"magnet already loaded", magnet, rtapi.Torrents{{Name: "Debian 12", Hash: magnetHash}}, nil,
			"add: Debian 12 is already loaded", false},
		{"link appears", link, nil, &rtapi.Torrent{Name: "linux", Hash: strings.Repeat("B", 40)},
			"Added: <bbb> linux", true},
		{"nothing appears", link, nil, nil,
			"add: rTorrent did not load linux.torrent within 0s", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rtorrentFake, client := newFakeRtorrent(t, test.loaded...)
			rtorrentFake.onLoad(func(string) *rtapi.Torrent { return test.loads })
			telegramFake := &fakeTelegram{sent: make(chan sentMessage, 4)}
			app := &application{
				bot: newTestBot(t, telegramFake, "123:SECRET"), rtorrent: client,
				logger: log.New(io.Discard, "", 0), token: "123:SECRET",
			}
			app.add(context.Background(), 111, []string{test.source})
			select {
			case message := <-telegramFake.sent:
				if !strings.HasPrefix(message.text, test.reply) || strings.Contains(message.text, "secret") {
					t.Fatalf("reply = %q, want prefix %q without the passkey", message.text, test.reply)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("add sent no reply")
			}
			app.wg.Wait()
			if requested := len(rtorrentFake.loadCalls()) != 0; requested != test.request {
				t.Fatalf("load requested = %v, want %v", requested, test.request)
			}
		})
	}
}

// Adding what the disk has no room for deserves a word while it is easy to stop.
func TestAddWarnsOfWhatDoesNotFit(t *testing.T) {
	hash := hashOf("film")
	for _, test := range []struct {
		state           string
		completed, free uint64
		want            string
	}{
		{rtapi.Leeching, 0, 4 << 30, "\n\n⚠️ It needs 10.0 GiB, and only 4.0 GiB is free where it goes."},
		{rtapi.Leeching, 5 << 30, 5<<30 - 1, "\n\n⚠️ It needs 5.0 GiB, and only 5.0 GiB is free where it goes."},
		{rtapi.Leeching, 5 << 30, 5 << 30, ""},
		{rtapi.Leeching, 0, 0, ""}, // rTorrent does not know
		{rtapi.Hashing, 0, 1, ""},  // the data may be there
		{rtapi.Seeding, 10 << 30, 1, ""},
	} {
		app, telegramFake, rtorrentFake := buttonApp(t, nil)
		rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = test.free })
		rtorrentFake.onLoad(func(string) *rtapi.Torrent {
			return &rtapi.Torrent{Name: "film", Hash: hash, State: test.state, Size: 10 << 30, Completed: test.completed}
		})
		command(app, "add "+hash)
		if got := nextSent(t, telegramFake).text; !strings.HasPrefix(got, "Added: <") || !strings.HasSuffix(got, "> film"+test.want) {
			t.Errorf("%s with %d free: %q", test.state, test.free, got)
		}
		app.wg.Wait()
	}

	// Not knowing is no reason to worry anyone.
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace, f.faults = 1, map[string]bool{"d.free_diskspace": true} })
	rtorrentFake.onLoad(func(string) *rtapi.Torrent {
		return &rtapi.Torrent{Name: "film", Hash: hash, State: rtapi.Leeching, Size: 10}
	})
	if got := lastSentText(t, telegramFake, app, "add "+hash); !strings.HasSuffix(got, "> film") {
		t.Errorf("when rTorrent does not say: %q", got)
	}
}

// deldata checks again once rTorrent has removed the torrent, as removing
// many does: a torrent that appeared meanwhile without saying where its data
// is keeps the data.
func TestDeldataChecksAgainAfterRemoving(t *testing.T) {
	root := t.TempDir()
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{dataTorrent(t, "show", "A", filepath.Join(root, "show"), false)})
	app.dataRoot = root
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.erase" {
				f.torrents = append(f.torrents, &rtapi.Torrent{Name: "newcomer", Hash: strings.Repeat("B", 40), State: rtapi.Stopped})
			}
		}
	})
	command(app, "deldata "+strings.Repeat("A", 40)+" confirm")
	if reply := nextSent(t, telegramFake).text; reply != "Removed show from rTorrent, but kept its data: rTorrent did not report where newcomer keeps its data, so it may share it" ||
		!exists(t, filepath.Join(root, "show")) {
		t.Fatalf("reply = %q", reply)
	}
}

// A torrent added without a folder of its own keeps its data in a folder it
// shares with other files. deldata deletes the files rTorrent lists for the
// torrent, and the folders that leaves empty, and nothing else.
func TestDeldataDeletesOnlyTheTorrentsFiles(t *testing.T) {
	root := t.TempDir()
	movies := filepath.Join(root, "movies")
	for _, file := range []string{"film.mkv", filepath.Join("subs", "film.srt"), "other.mkv", filepath.Join("old", "notes.txt")} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(movies, file)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(movies, file), []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hash := strings.Repeat("A", 40)
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{
		{Name: "film", Hash: hash, State: rtapi.Seeding, Path: movies, Directory: movies, MultiFile: true},
	})
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.files = map[string][]rtapi.File{hash: {{Path: "film.mkv"}, {Path: "subs/film.srt"}, {Path: "never/downloaded.nfo"}}}
	})
	app.dataRoot = root
	command(app, "deldata "+hash+" confirm")
	if reply := nextSent(t, telegramFake).text; reply != "Deleted with data: film\n2 files that are not part of it stay in "+movies+"." {
		t.Fatalf("reply = %q", reply)
	}
	for file, want := range map[string]bool{"film.mkv": false, "subs": false, "other.mkv": true, filepath.Join("old", "notes.txt"): true} {
		if exists(t, filepath.Join(movies, file)) != want {
			t.Errorf("%s exists = %v, want %v", file, !want, want)
		}
	}

	// With nothing else in it, the folder goes too, with empty folders the
	// torrent did not list.
	for _, file := range []string{"other.mkv", filepath.Join("old", "notes.txt")} {
		os.Remove(filepath.Join(movies, file))
	}
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = rtapi.Torrents{{Name: "film", Hash: hash, State: rtapi.Seeding, Path: movies, Directory: movies, MultiFile: true}}
	})
	command(app, "deldata "+hash+" confirm")
	if reply := nextSent(t, telegramFake).text; reply != "Deleted with data: film" || exists(t, movies) {
		t.Fatalf("reply = %q, folder exists = %v", reply, exists(t, movies))
	}
}

// A file rTorrent lists outside the torrent's folder stops the deletion
// before anything is deleted, and a torrent whose files cannot be listed
// stays loaded.
func TestDeldataRefusesFilesOutsideTheFolder(t *testing.T) {
	root := t.TempDir()
	show := filepath.Join(root, "show")
	for _, file := range []string{filepath.Join(show, "a.mkv"), filepath.Join(root, "outside.mkv")} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hash := strings.Repeat("A", 40)
	torrent := func() rtapi.Torrents {
		return rtapi.Torrents{{Name: "show", Hash: hash, State: rtapi.Seeding, Path: show, Directory: show, MultiFile: true}}
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrent())
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.files = map[string][]rtapi.File{hash: {{Path: "a.mkv"}, {Path: "../outside.mkv"}}}
	})
	app.dataRoot = root
	command(app, "deldata "+hash+" confirm")
	if reply := nextSent(t, telegramFake).text; !strings.HasPrefix(reply, `Removed show from rTorrent, but kept its data: deleting it failed: rTorrent lists the file "../outside.mkv"`) ||
		!exists(t, filepath.Join(show, "a.mkv")) || !exists(t, filepath.Join(root, "outside.mkv")) {
		t.Fatalf("reply = %q", reply)
	}

	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = torrent()
		f.faults = map[string]bool{"f.multicall": true}
	})
	command(app, "deldata "+hash+" confirm")
	if reply := nextSent(t, telegramFake).text; !strings.HasPrefix(reply, "deldata: its files could not be listed: ") || len(rtorrentFake.called("d.erase")) != 1 {
		t.Fatalf("reply = %q, %d removals", reply, len(rtorrentFake.called("d.erase")))
	}
}

func TestDeldataRefusesUnknownOrSharedData(t *testing.T) {
	targetHash := strings.Repeat("A", 40)
	otherHash := strings.Repeat("B", 40)
	// Each case returns the loaded torrents, target first. Every path a case
	// names exists on disk, as real torrent data would.
	tests := []struct {
		name     string
		torrents func(root, show string) rtapi.Torrents
		reply    string
		deleted  bool
	}{
		{"opened torrent nested in the data", func(root, show string) rtapi.Torrents {
			return rtapi.Torrents{
				{Name: "show", Hash: targetHash, Path: show, MultiFile: true},
				{Name: "extra", Hash: otherHash, Path: filepath.Join(show, "extra")},
			}
		}, "deldata: its data overlaps that of extra, which stays", false},
		{"unopened multi-file cross-seed", func(root, show string) rtapi.Torrents {
			return rtapi.Torrents{
				{Name: "show", Hash: targetHash, Path: show, MultiFile: true},
				{Name: "show", Hash: otherHash, Directory: show, MultiFile: true},
			}
		}, "deldata: its data overlaps that of show, which stays", false},
		{"unopened single-file inside the data", func(root, show string) rtapi.Torrents {
			return rtapi.Torrents{
				{Name: "show", Hash: targetHash, Path: show, MultiFile: true},
				{Name: "episode.mkv", Hash: otherHash, Directory: show},
			}
		}, "deldata: its data overlaps that of episode.mkv, which stays", false},
		{"unopened single-file beside the data", func(root, show string) rtapi.Torrents {
			return rtapi.Torrents{
				{Name: "show", Hash: targetHash, Path: show, MultiFile: true},
				{Name: "movie.mkv", Hash: otherHash, Directory: root},
			}
		}, "Deleted with data: show", true},
		{"other location unknown", func(root, show string) rtapi.Torrents {
			return rtapi.Torrents{
				{Name: "show", Hash: targetHash, Path: show, MultiFile: true},
				{Name: "lost", Hash: otherHash},
			}
		}, "deldata: rTorrent did not report where lost", false},
		{"single-file name rewritten by libtorrent", func(root, show string) rtapi.Torrents {
			return rtapi.Torrents{
				{Name: "show", Hash: targetHash, Path: show, MultiFile: true},
				{Name: "a/b", Hash: otherHash, Directory: root},
			}
		}, "deldata: rTorrent did not report where a/b", false},
		{"unopened target", func(root, show string) rtapi.Torrents {
			return rtapi.Torrents{{Name: "show", Hash: targetHash, Directory: show, MultiFile: true}}
		}, "Deleted with data: show", true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			show := filepath.Join(root, "show")
			if err := os.MkdirAll(filepath.Join(show, "extra"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{filepath.Join(show, "episode.mkv"), filepath.Join(show, "extra", "bonus.mkv"), filepath.Join(root, "movie.mkv")} {
				if err := os.WriteFile(file, []byte(file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rtorrentFake, client := newFakeRtorrent(t, test.torrents(root, show)...)
			rtorrentFake.files = map[string][]rtapi.File{targetHash: {{Path: "episode.mkv"}, {Path: "extra/bonus.mkv"}}}
			telegramFake := &fakeTelegram{sent: make(chan sentMessage, 4)}
			app := &application{
				bot:      newTestBot(t, telegramFake, "123:SECRET"),
				rtorrent: client,
				logger:   log.New(io.Discard, "", 0),
				token:    "123:SECRET",
				dataRoot: root,
			}
			app.deldata(context.Background(), 111, []string{targetHash, "confirm"})

			select {
			case message := <-telegramFake.sent:
				if !strings.HasPrefix(message.text, test.reply) {
					t.Fatalf("reply = %q, want prefix %q", message.text, test.reply)
				}
			default:
				t.Fatal("deldata sent no reply")
			}
			erased := len(rtorrentFake.called("d.erase")) != 0
			_, err := os.Stat(show)
			if erased != test.deleted || os.IsNotExist(err) != test.deleted {
				t.Fatalf("erased=%v data removed=%v, want both %v", erased, os.IsNotExist(err), test.deleted)
			}
			if _, err := os.Stat(filepath.Join(root, "movie.mkv")); err != nil {
				t.Fatalf("sibling data was damaged: %v", err)
			}
		})
	}
}

// referenceHashPrefixes is the obvious, quadratic definition, kept as an
// oracle for the sorted implementation: every hash cut to the fewest
// characters, at least three, at which no two different hashes look alike.
func referenceHashPrefixes(torrents rtapi.Torrents) map[string]string {
	var hashes []string
	for _, torrent := range torrents {
		if hash := strings.ToLower(strings.TrimSpace(torrent.Hash)); hash != "" && !slices.Contains(hashes, hash) {
			hashes = append(hashes, hash)
		}
	}
	cut := func(hash string, length int) string { return hash[:min(length, len(hash))] }
	length := 3
	for alike := true; alike; {
		alike = false
		for i, hash := range hashes {
			for _, other := range hashes[i+1:] {
				alike = alike || cut(hash, length) == cut(other, length)
			}
		}
		if alike {
			length++
		}
	}
	result := make(map[string]string, len(hashes))
	for _, hash := range hashes {
		result[hash] = cut(hash, length)
	}
	return result
}

func randomTorrents(count int) rtapi.Torrents {
	random := rand.New(rand.NewPCG(1, 2))
	torrents := make(rtapi.Torrents, count)
	for i := range torrents {
		hash := fmt.Sprintf("%016X%016X%08X", random.Uint64(), random.Uint64(), random.Uint32())
		torrents[i] = &rtapi.Torrent{Name: fmt.Sprint("torrent ", i), Hash: hash}
	}
	return torrents
}

func TestHashPrefixesMatchQuadraticReference(t *testing.T) {
	planted := randomTorrents(500)
	random := rand.New(rand.NewPCG(3, 4))
	for i := 1; i < len(planted); i += 3 {
		// Share a 7-12 character prefix with an earlier hash.
		prefix := planted[random.IntN(i)].Hash[:7+random.IntN(6)]
		planted[i].Hash = prefix + planted[i].Hash[len(prefix):]
	}
	planted[2].Hash = strings.ToLower(planted[2].Hash)
	planted = append(planted,
		&rtapi.Torrent{Hash: planted[10].Hash},
		&rtapi.Torrent{Hash: " " + planted[20].Hash[:12] + " "},
		&rtapi.Torrent{},
	)
	for name, torrents := range map[string]rtapi.Torrents{
		"none": nil, "one": randomTorrents(1), "a few": randomTorrents(20), "hundreds": randomTorrents(500), "planted": planted,
	} {
		got, want := hashPrefixes(torrents), referenceHashPrefixes(torrents)
		if len(got) != len(want) {
			t.Fatalf("%s: got %d prefixes, want %d", name, len(got), len(want))
		}
		for hash, prefix := range want {
			if got[hash] != prefix {
				t.Fatalf("%s: prefix for %s = %q, want %q", name, hash, got[hash], prefix)
			}
		}
	}
}

// Every torrent shows the same number of characters: the fewest that tell
// them all apart, at least three, and as many as that takes.
func TestHashPrefixesShareOneLength(t *testing.T) {
	hash := func(start string) string { return start + strings.Repeat("0", 40-len(start)) }
	for _, test := range []struct {
		hashes []string
		want   int
	}{
		{[]string{hash("A")}, 3},
		{[]string{hash("A"), hash("B"), hash("C")}, 3},
		{[]string{hash("AB1"), hash("AB2"), hash("F")}, 3},
		{[]string{hash("ABC1"), hash("ABC2"), hash("F")}, 4},
		{[]string{hash("ABCDEF0123451"), hash("ABCDEF0123452"), hash("F")}, 13},
	} {
		prefixes := prefixesOf(test.hashes)
		for _, h := range test.hashes {
			if want := strings.ToLower(h[:test.want]); prefixes[strings.ToLower(h)] != want {
				t.Errorf("%v: prefix of %s = %q, want %q", test.hashes, h, prefixes[strings.ToLower(h)], want)
			}
		}
	}
}

func BenchmarkHashPrefixes(b *testing.B) {
	torrents := randomTorrents(5000)
	for b.Loop() {
		hashPrefixes(torrents)
	}
}

func TestVersionExitsBeforeConfigurationOrNetwork(t *testing.T) {
	oldVersion := version
	version = "v9.9.9"
	defer func() { version = oldVersion }()
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"-version"}, func(string) string { return "" }, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "v9.9.9\n" {
		t.Fatalf("version output = %q", stdout.String())
	}
}

func TestHelpExitsBeforeConfigurationOrNetwork(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"-h"}, func(string) string { return "" }, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "-token") {
		t.Fatalf("help output = %q", stderr.String())
	}
}

func TestPlainRendererAndIECFormatter(t *testing.T) {
	torrent := &rtapi.Torrent{
		Name: "literal_*_[name]`", Hash: "abcdef012345", State: rtapi.Stopped,
		Completed: 1536, Percent: "50%", Ratio: 1.5,
	}
	text := formatTorrent(torrent, "abcdef0")
	for _, want := range []string{"literal_*_[name]`", "R: 1.50", "1.5 KiB"} {
		if !strings.Contains(text, want) {
			t.Fatalf("renderer %q does not contain %q", text, want)
		}
	}
	if strings.Contains(text, "%!") {
		t.Fatalf("formatter diagnostic leaked: %q", text)
	}
}

func expectSent(t *testing.T, messages <-chan sentMessage, chatID int64, text string) {
	t.Helper()
	select {
	case message := <-messages:
		if message.chatID != chatID || message.text != text {
			t.Fatalf("message = %+v, want chat=%d text=%q", message, chatID, text)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %q", text)
	}
}
