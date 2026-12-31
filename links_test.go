package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

const linkBase = "http://nas.local:8750/files"

// linkShow is a torrent whose files are not in the order people have them in,
// with a page, music, and an episode that has not finished.
var linkShow = &rtapi.Torrent{Name: "My <Show>", Hash: strings.Repeat("A", 40), State: rtapi.Seeding, Completed: 40, MultiFile: true}

var linkFiles = []struct {
	path, content string
	finished      bool
}{
	{"episode 10.mkv", "the tenth", true},
	{"Episode 2.mkv", "the second episode", true},
	{"extras/index.html", "<script>alert(1)</script>", true},
	{"episode 11.mkv", "half of it", false},
	{"extras/Ünï & (3).MP3", "music", true},
}

// linkApp gives links to the files of linkShow.
func linkApp(t *testing.T) (*application, *fakeTelegram, *fakeRtorrent, string, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	show := *linkShow
	show.Path, show.Directory = filepath.Join(root, "show"), filepath.Join(root, "show")
	var files []rtapi.File
	for i, file := range linkFiles {
		where := filepath.Join(show.Path, filepath.FromSlash(file.path))
		if err := os.MkdirAll(filepath.Dir(where), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(where, []byte(file.content), 0o600); err != nil {
			t.Fatal(err)
		}
		done := uint64(0)
		if file.finished {
			done = 1
		}
		files = append(files, rtapi.File{Index: i, Path: file.path, Size: uint64(len(file.content)), Chunks: 1, CompletedChunks: done, Priority: rtapi.FileNormal})
	}
	app, telegramFake, rtorrentFake := fileApp(t, root, &show, files)
	app.links = newLinks(linkBase, ":8750")
	logs := new(bytes.Buffer)
	app.logger = log.New(logs, "", 0)
	return app, telegramFake, rtorrentFake, root, logs
}

// visit opens an address, or one below linkBase, and returns the answer.
func visit(app *application, method, address string, headers ...string) *httptest.ResponseRecorder {
	parsed, err := url.Parse(address)
	if err != nil {
		panic(err)
	}
	request := httptest.NewRequest(method, "http://nas.local:8750"+parsed.EscapedPath(), nil)
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	answer := httptest.NewRecorder()
	app.answerLink(answer, request)
	return answer
}

// linkIn returns the addresses in a message, each on a line of its own.
func linkIn(text string) []string {
	return slices.DeleteFunc(strings.Split(text, "\n"), func(line string) bool { return !strings.HasPrefix(line, "http") })
}

func TestLinksToAllFilesOfATorrent(t *testing.T) {
	app, telegramFake, _, _, logs := linkApp(t)
	command(app, "/link aaa")
	sent := nextSent(t, telegramFake)
	addresses := linkIn(sent.text)
	if len(addresses) != 2 || !strings.HasPrefix(addresses[0], linkBase+"/") || addresses[1] != addresses[0]+"play.m3u8" {
		t.Fatalf("the message is %q", sent.text)
	}
	secret := strings.Trim(strings.TrimPrefix(addresses[0], linkBase), "/")
	if len(secret) < 26 {
		t.Errorf("%q can be guessed", secret)
	}
	if want := "🔗 My <Show>: 4 of 5 files, 57 B\n" + addresses[0] + "\n\n▶ What plays of it (3), one after another, for a player such as VLC:\n" + addresses[1] +
		"\n\nWhoever has the link can read this. It works for a week, or until the bot restarts."; sent.text != want {
		t.Errorf("the message is %q, want %q", sent.text, want)
	}
	if len(sent.buttons) != 1 || len(sent.buttons[0]) != 2 || sent.buttons[0][0].CopyText == nil || sent.buttons[0][0].CopyText.Text != addresses[0] ||
		sent.buttons[0][1].CopyText == nil || sent.buttons[0][1].CopyText.Text != addresses[1] {
		t.Errorf("the buttons are %+v", sent.buttons)
	}

	page := visit(app, "GET", addresses[0])
	if page.Code != 200 || page.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
		page.Header().Get("Content-Security-Policy") != "default-src 'none'; style-src 'unsafe-inline'" {
		t.Errorf("the page is answered with %d, %v", page.Code, page.Header())
	}
	body := page.Body.String()
	if strings.Contains(body, "<Show>") || !strings.Contains(body, "<title>My &lt;Show&gt;</title>") || strings.Contains(body, "episode 11") {
		t.Errorf("the page is %s", body)
	}
	links := []string{`<a href="play.m3u8">`, `<a href="2/Episode_2.mkv">Episode 2.mkv</a> <small>18 B</small>`, `<a href="1/episode_10.mkv">episode 10.mkv</a>`,
		`<a href="3/index.html">extras/index.html</a>`, `<a href="5/n_3.MP3">extras/Ünï &amp; (3).MP3</a>`}
	for at := 0; len(links) > 0; links = links[1:] {
		next := strings.Index(body[at:], links[0])
		if next < 0 {
			t.Fatalf("the page lacks %s after what comes before it: %s", links[0], body)
		}
		at += next
	}

	list := visit(app, "GET", addresses[1])
	if want := "#EXTM3U\n#EXTINF:-1,Episode 2.mkv\n" + addresses[0] + "2/Episode_2.mkv\n#EXTINF:-1,episode 10.mkv\n" + addresses[0] + "1/episode_10.mkv\n" +
		"#EXTINF:-1,Ünï & (3).MP3\n" + addresses[0] + "5/n_3.MP3\n"; list.Code != 200 || list.Body.String() != want ||
		list.Header().Get("Content-Disposition") != "attachment; filename=My_Show.m3u8" {
		t.Errorf("the playlist is %q, %v", list.Body, list.Header())
	}

	for address, want := range map[string]struct{ content, kind, disposition string }{
		"2/Episode_2.mkv": {"the second episode", "video/x-matroska", `inline; filename="Episode 2.mkv"`},
		"1/anything":      {"the tenth", "video/x-matroska", `inline; filename="episode 10.mkv"`},
		"5/n_3.MP3":       {"music", "audio/mpeg", "inline; filename*=utf-8''%C3%9Cn%C3%AF%20&%20%283%29.MP3"},
		// Nothing in a torrent runs in a browser.
		"3/index.html": {"<script>alert(1)</script>", "application/octet-stream", "attachment; filename=index.html"},
	} {
		answer := visit(app, "GET", addresses[0]+address)
		if answer.Code != 200 || answer.Body.String() != want.content || answer.Header().Get("Content-Type") != want.kind ||
			answer.Header().Get("Content-Disposition") != want.disposition || answer.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s is answered with %d %q, %v", address, answer.Code, answer.Body, answer.Header())
		}
	}
	for _, address := range []string{"4/episode_11.mkv", "6/x", "0/x", "-1/x", "x", "../1/x", "play.m3u"} {
		if answer := visit(app, "GET", addresses[0]+address); answer.Code != 404 {
			t.Errorf("%s is answered with %d %q", address, answer.Code, answer.Body)
		}
	}
	// The page's links are relative to an address that ends with a slash.
	if answer := visit(app, "GET", strings.TrimSuffix(addresses[0], "/")); answer.Code != 301 || answer.Header().Get("Location") != secret+"/" {
		t.Errorf("without the slash: %d, %v", answer.Code, answer.Header())
	}
	// A proxy may leave out the path that it has the bot at.
	if answer := visit(app, "GET", "/"+secret+"/1/x"); answer.Body.String() != "the tenth" {
		t.Errorf("without the path of -link-url: %d %q", answer.Code, answer.Body)
	}
	if got := strings.Count(logs.String(), "[INFO] 192.0.2.1 opened a link to My <Show>\n"); got != 1 {
		t.Errorf("the log has who opened it %d times: %s", got, logs)
	}
}

// Players ask for parts of a file, and whether they still have the same one.
func TestLinkToAFileGivesPartsOfIt(t *testing.T) {
	app, telegramFake, _, _, _ := linkApp(t)
	command(app, "link aaa 2")
	sent := nextSent(t, telegramFake)
	addresses := linkIn(sent.text)
	if len(addresses) != 1 || !strings.HasSuffix(addresses[0], "/Episode_2.mkv") || !strings.HasPrefix(sent.text, "🔗 Episode 2.mkv, 18 B\n") ||
		!strings.Contains(sent.text, "Open it in a browser, or in a player such as VLC.") || len(sent.buttons) != 1 || len(sent.buttons[0]) != 1 ||
		sent.buttons[0][0].CopyText.Text != addresses[0] {
		t.Fatalf("the message is %q, %+v", sent.text, sent.buttons)
	}
	part := visit(app, "GET", addresses[0], "Range", "bytes=4-9")
	if part.Code != 206 || part.Body.String() != "second" || part.Header().Get("Content-Range") != "bytes 4-9/18" {
		t.Errorf("a part is answered with %d %q, %v", part.Code, part.Body, part.Header())
	}
	head := visit(app, "HEAD", addresses[0])
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "18" || head.Header().Get("Accept-Ranges") != "bytes" {
		t.Errorf("HEAD is answered with %d %q, %v", head.Code, head.Body, head.Header())
	}
	if again := visit(app, "GET", addresses[0], "If-Modified-Since", head.Header().Get("Last-Modified")); again.Code != 304 {
		t.Errorf("a file that did not change is answered with %d", again.Code)
	}
	// This link leads to that file alone, whatever comes after it.
	for _, below := range []string{"1/x", "play.m3u8", ""} {
		address := addresses[0][:strings.LastIndex(addresses[0], "/")+1] + below
		if answer := visit(app, "GET", address); answer.Body.String() != "the second episode" {
			t.Errorf("%s is answered with %q", address, answer.Body)
		}
	}
	if answer := visit(app, "POST", addresses[0]); answer.Code != 405 || answer.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("POST is answered with %d, %v", answer.Code, answer.Header())
	}
}

// Words choose files, as they do for /files, and other words make another link.
func TestLinksToTheFilesWithWords(t *testing.T) {
	app, telegramFake, _, _, _ := linkApp(t)
	give := func(text string) (string, []string) {
		t.Helper()
		command(app, text)
		sent := nextSent(t, telegramFake)
		return strings.SplitN(sent.text, "\n", 2)[0], linkIn(sent.text)
	}
	said, episodes := give("link aaa EPISODE mkv")
	if said != `🔗 My <Show>: 2 of 3 files matching "EPISODE mkv", 27 B` || len(episodes) != 2 {
		t.Fatalf("the episodes are answered with %q and %q", said, episodes)
	}
	if page := visit(app, "GET", episodes[0]).Body.String(); strings.Count(page, "<li>") != 2 || strings.Contains(page, "index.html") {
		t.Errorf("the page of the episodes is %s", page)
	}
	if answer := visit(app, "GET", episodes[0]+"3/index.html"); answer.Code != 404 {
		t.Errorf("a file that the link is not for is answered with %d", answer.Code)
	}
	if _, all := give("link aaa"); all[0] == episodes[0] {
		t.Error("all files have the link that the episodes have")
	}
	if _, again := give("link aaa EPISODE mkv"); again[0] != episodes[0] {
		t.Error("the episodes have another link the second time")
	}
	// Words that only one file has lead to that file.
	if said, one := give("link aaa extras mp3"); said != "🔗 Ünï & (3).MP3, 5 B" || len(one) != 1 || visit(app, "GET", one[0]).Body.String() != "music" {
		t.Errorf("one file is answered with %q and %q", said, one)
	}

	command(app, "files aaa episode")
	list := nextSent(t, telegramFake)
	if got := buttonTexts(list.buttons[len(list.buttons)-1:]); !slices.Equal(got, []string{"🔗 Link to these=fk:all"}) {
		t.Errorf("the last buttons under some files are %q", got)
	}
	press(app, master, list.messageID, "fk:all")
	if sent := nextSent(t, telegramFake); !strings.HasPrefix(sent.text, `🔗 My <Show>: 2 of 3 files matching "episode", 27 B`) {
		t.Errorf("the button under some files gives %q", sent.text)
	}
	press(app, master, list.messageID, "fo:4")
	press(app, master, list.messageID, "fk:4")
	sent := nextSent(t, telegramFake)
	if _, music := give("link aaa 5"); !strings.HasPrefix(sent.text, "🔗 Ünï & (3).MP3, 5 B") || linkIn(sent.text)[0] != music[0] {
		t.Errorf("a file's button gives %q, and its number %q", sent.text, music)
	}
	command(app, "files aaa 11")
	if list := nextSent(t, telegramFake); hasButton(list.buttons, "🔗 Link to these") {
		t.Errorf("under a file that has not finished are %q", buttonTexts(list.buttons))
	}
}

// Nothing offers to play what does not play.
func TestALinkToNothingThatPlays(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]int{"book/a.pdf": 3, "book/b.epub": 4})
	app, telegramFake, _ := fileApp(t, root, folderTorrent("A", filepath.Join(root, "book")),
		[]rtapi.File{{Index: 0, Path: "a.pdf", Size: 3, Chunks: 1, CompletedChunks: 1}, {Index: 1, Path: "b.epub", Size: 4, Chunks: 1, CompletedChunks: 1}})
	app.links = newLinks(linkBase, "")
	command(app, "link aaa")
	sent := nextSent(t, telegramFake)
	addresses := linkIn(sent.text)
	if len(addresses) != 1 || strings.Contains(sent.text, "▶") || len(sent.buttons[0]) != 1 {
		t.Fatalf("the message is %q, %+v", sent.text, sent.buttons)
	}
	if page := visit(app, "GET", addresses[0]).Body.String(); strings.Contains(page, "▶") || strings.Count(page, "<li>") != 2 {
		t.Errorf("the page is %s", page)
	}
}

func TestLinksRefuse(t *testing.T) {
	app, telegramFake, rtorrentFake, _, _ := linkApp(t)
	for text, want := range map[string]string{
		"link":                "link: use link HASH [FILE NUMBER or WORDS]",
		"link bbb":            "link: ",
		"link aaa 0":          "link: 0 is not a file number, as files HASH shows them",
		"link aaa -1":         "link: -1 is not a file number, as files HASH shows them",
		"link aaa 6":          "link: My <Show> has 5 files",
		"link aaa 4":          "link: episode 11.mkv has not finished downloading",
		"link aaa episode 11": "link: episode 11.mkv has not finished downloading",
		"link aaa season 1":   `link: no file of My <Show> matches "season 1"`,
	} {
		if got := lastSentText(t, telegramFake, app, text); !strings.HasPrefix(got, want) {
			t.Errorf("%s = %q, want %q", text, got, want)
		}
	}
	rtorrentFake.set(func(f *fakeRtorrent) {
		for i := range f.files[linkShow.Hash] {
			f.files[linkShow.Hash][i].CompletedChunks = 0
		}
	})
	if got := lastSentText(t, telegramFake, app, "link aaa"); got != "link: nothing of My <Show> has finished downloading" {
		t.Errorf("with nothing finished: %q", got)
	}
	app.dataRoot = ""
	if got := lastSentText(t, telegramFake, app, "link aaa 1"); !strings.HasPrefix(got, "link: sending files is off; set -data-root") {
		t.Errorf("without a data root: %q", got)
	}
	app.links = nil
	if got := lastSentText(t, telegramFake, app, "link aaa"); got != "link: "+linksOff {
		t.Errorf("without links: %q", got)
	}
}

// A link works for a week, and only one that the bot gave out.
func TestLinksExpire(t *testing.T) {
	app, telegramFake, _, _, _ := linkApp(t)
	now := time.Date(2026, time.December, 31, 12, 0, 0, 0, time.UTC)
	app.now = func() time.Time { return now }
	give := func(text string) string {
		t.Helper()
		command(app, text)
		return linkIn(nextSent(t, telegramFake).text)[0]
	}
	works := func(address string, want bool) {
		t.Helper()
		answer := visit(app, "GET", address)
		if want != (answer.Code == 200) || !want && (answer.Code != 404 || !strings.Contains(answer.Body.String(), "Ask the bot for a new one")) {
			t.Errorf("%s is answered with %d %q", address, answer.Code, answer.Body)
		}
	}
	first, all := give("link aaa 1"), give("link aaa")
	works(first, true)
	for _, address := range []string{"/", "/files", "/files/", "/files/x/", "/files/" + strings.Repeat("A", 26) + "/"} {
		works(address, false)
	}
	now = now.Add(linkLife - time.Second)
	works(first, true)
	// Asked for again, a link stays the same, and works for another week.
	if again := give("link aaa 1"); again != first {
		t.Errorf("another link: %s and %s", first, again)
	}
	now = now.Add(time.Second)
	works(first, true)
	works(all, false)
	if again := give("link aaa"); again == all {
		t.Error("a link that did not work any more was given out again")
	}
	if got := len(app.links.shares); got != 2 {
		t.Errorf("%d links are kept", got)
	}

	// The oldest go when there are too many.
	now = now.Add(time.Minute)
	for i := range maxLinks {
		now = now.Add(time.Second)
		app.links.share(share{hash: fmt.Sprint(i), files: []sharedFile{{}}}, now)
	}
	works(first, false)
	if got := len(app.links.shares); got != maxLinks {
		t.Errorf("%d links are kept", got)
	}
	if !slices.ContainsFunc(slicesOf(app.links.shares), func(kept *share) bool { return kept.hash == "0" }) {
		t.Error("another link went than the oldest")
	}
}

func slicesOf(shares map[string]*share) []*share {
	var all []*share
	for _, one := range shares {
		all = append(all, one)
	}
	return all
}

// Data that moves after a link was given out is found again.
func TestLinksFollowDataThatMoves(t *testing.T) {
	app, telegramFake, rtorrentFake, root, _ := linkApp(t)
	command(app, "link aaa")
	address := linkIn(nextSent(t, telegramFake).text)[0]
	if got := visit(app, "GET", address+"1/x").Body.String(); got != "the tenth" {
		t.Fatalf("the file is %q", got)
	}
	if err := os.Rename(filepath.Join(root, "show"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if answer := visit(app, "GET", address+"1/x"); answer.Code != 404 || !strings.Contains(answer.Body.String(), "not there now") {
		t.Errorf("a file that is gone is answered with %d %q", answer.Code, answer.Body)
	}
	rtorrentFake.set(func(f *fakeRtorrent) {
		moved := *f.torrents[0]
		moved.Path, moved.Directory = filepath.Join(root, "moved"), filepath.Join(root, "moved")
		f.torrents[0] = &moved
	})
	for range 2 {
		if got := visit(app, "GET", address+"1/x").Body.String(); got != "the tenth" {
			t.Errorf("after it moved, the file is %q", got)
		}
	}
	// rTorrent is asked once for each file that is not where it was.
	if got := rtorrentFake.countCalls("f.multicall"); got != 3 {
		t.Errorf("rTorrent was asked for the files %d times", got)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = nil })
	if answer := visit(app, "GET", address+"2/x"); answer.Code != 404 {
		t.Errorf("a file of a torrent that is gone is answered with %d", answer.Code)
	}
}

// A link does not lead outside the data root, nor to what is not a file.
func TestLinksStayInsideTheDataRoot(t *testing.T) {
	app, telegramFake, rtorrentFake, root, _ := linkApp(t)
	command(app, "link aaa 1")
	address := linkIn(nextSent(t, telegramFake).text)[0]
	place := filepath.Join(root, "show", "episode 10.mkv")
	if err := os.Remove(place); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(place, 0o700); err != nil {
		t.Fatal(err)
	}
	if answer := visit(app, "GET", address); answer.Code != 404 {
		t.Errorf("a folder is answered with %d %q", answer.Code, answer.Body)
	}
	if err := os.Remove(place); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.files[linkShow.Hash][0].Path = "../../" + filepath.Base(filepath.Dir(secret)) + "/secret.txt"
	})
	if got := lastSentText(t, telegramFake, app, "link aaa 1"); !strings.HasPrefix(got, "link: ") {
		t.Errorf("a file outside: %q", got)
	}
	if err := os.Symlink(secret, place); err != nil {
		t.Skipf("symlink checks unavailable: %v", err)
	}
	if answer := visit(app, "GET", address); answer.Code != 404 || strings.Contains(answer.Body.String(), "secret") {
		t.Errorf("a symbolic link that leads outside is answered with %d %q", answer.Code, answer.Body)
	}
}

func TestLinksAnswerOnlySoManyAtATime(t *testing.T) {
	app, telegramFake, _, _, _ := linkApp(t)
	command(app, "link aaa 1")
	address := linkIn(nextSent(t, telegramFake).text)[0]
	for range maxLinkRequests {
		app.links.busy <- struct{}{}
	}
	if answer := visit(app, "GET", address); answer.Code != 503 || answer.Header().Get("Retry-After") == "" {
		t.Errorf("one too many is answered with %d, %v", answer.Code, answer.Header())
	}
	<-app.links.busy
	for range 2 {
		if answer := visit(app, "GET", address); answer.Code != 200 {
			t.Errorf("once one is done, the next is answered with %d", answer.Code)
		}
	}
}

func TestLinkButtons(t *testing.T) {
	app, telegramFake, rtorrentFake, root, _ := linkApp(t)
	given := func() []string {
		t.Helper()
		return linkIn(nextSent(t, telegramFake).text)
	}
	command(app, "info aaa")
	card := nextSent(t, telegramFake)
	if got := buttonTexts(card.buttons[len(card.buttons)-2:]); !slices.Equal(got, []string{"📂 Files=files", "🔗 Link=a:link", "🔄 Refresh=a:refresh"}) {
		t.Errorf("the card's last buttons are %q", got)
	}
	press(app, master, card.messageID, "fk:all") // which only the files have
	if got := lastAnswer(t, telegramFake); got.text != "This button no longer applies. Run the command again." || !got.alert {
		t.Errorf("a button that the card does not have says %+v", got)
	}
	press(app, master, card.messageID, "a:link")
	all := given()
	if len(all) != 2 || lastAnswer(t, telegramFake).text != "" {
		t.Errorf("the card gives %q, and says %+v", all, lastAnswer(t, telegramFake))
	}
	press(app, master, card.messageID, "files")
	if list := lastEdit(t, telegramFake); !slices.Equal(buttonTexts(list.buttons[len(list.buttons)-2:]), []string{"🔗 Link to all=fk:all", "« Back=back"}) {
		t.Errorf("the last buttons under all files are %q", buttonTexts(list.buttons))
	}
	press(app, master, card.messageID, "fo:1")
	if file := lastEdit(t, telegramFake); !hasButton(file.buttons, "🔗 Link") || !hasButton(file.buttons, "📥 Send") {
		t.Errorf("the file's buttons are %q", buttonTexts(file.buttons))
	}
	press(app, master, card.messageID, "fk:1")
	if file := given(); len(file) != 1 || !strings.HasSuffix(file[0], "/Episode_2.mkv") {
		t.Errorf("the file's button gives %q", file)
	}
	press(app, master, card.messageID, "fk:all")
	if again := given(); !slices.Equal(again, all) {
		t.Errorf("all files give %q, and the card %q", again, all)
	}
	press(app, master, card.messageID, "fo:3")
	if file := lastEdit(t, telegramFake); hasButton(file.buttons, "🔗 Link") {
		t.Errorf("a file that has not finished has the buttons %q", buttonTexts(file.buttons))
	}
	for data, want := range map[string]string{"fk:3": "episode 11.mkv has not finished downloading", "fk:9": "My <Show> has 5 files", "fk:x": "This button no longer applies.", "fk:-1": "This button no longer applies."} {
		press(app, master, card.messageID, data)
		if got := lastAnswer(t, telegramFake); got.text != want || !got.alert {
			t.Errorf("%s says %+v, want %q", data, got, want)
		}
	}

	// What Telegram does not take is linked to instead.
	big := filepath.Join(root, "show", "episode 10.mkv")
	if err := os.Truncate(big, 60_000_000); err != nil {
		t.Fatal(err)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.files[linkShow.Hash][0].Size = 60_000_000 })
	command(app, "get aaa 1")
	if sent := nextSent(t, telegramFake); !strings.HasPrefix(sent.text, "episode 10.mkv is 57.2 MiB, more than the 50 MB Telegram lets bots send, so here is a link to it instead.\n\n🔗 episode 10.mkv, 57.2 MiB\nhttp") ||
		sent.buttons[0][0].CopyText == nil {
		t.Errorf("a file that is too large: %q", sent.text)
	}
	press(app, master, card.messageID, "fo:0")
	if file := lastEdit(t, telegramFake); !strings.Contains(file.text, "\nIt is too large to send, since Telegram lets bots send up to 50 MB, but a link leads to it.") || !hasButton(file.buttons, "🔗 Link") || hasButton(file.buttons, "📥 Send") {
		t.Errorf("the card of a file that is too large is %q %q", file.text, buttonTexts(file.buttons))
	}
	if err := os.Remove(big); err != nil {
		t.Fatal(err)
	}
	if got := lastSentText(t, telegramFake, app, "get aaa 1"); !strings.HasPrefix(got, "get: episode 10.mkv is 57.2 MiB, more than") {
		t.Errorf("a file that is too large and gone: %q", got)
	}

	// Without links, or with nothing to link to, nothing offers them.
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[0].Completed = 0 })
	command(app, "info aaa")
	if empty := nextSent(t, telegramFake); hasButton(empty.buttons, "🔗 Link") {
		t.Errorf("a torrent without data has the buttons %q", buttonTexts(empty.buttons))
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[0].Completed = 40 })
	app.dataRoot = ""
	for _, text := range []string{"info aaa", "files aaa"} {
		command(app, text)
		if sent := nextSent(t, telegramFake); slices.ContainsFunc(buttonTexts(sent.buttons), func(text string) bool { return strings.HasPrefix(text, "🔗") }) {
			t.Errorf("without a data root, %s has the buttons %q", text, buttonTexts(sent.buttons))
		}
	}
	app.dataRoot, app.links = root, nil
	command(app, "files aaa")
	if list := nextSent(t, telegramFake); hasButton(list.buttons, "🔗 Link to all") {
		t.Errorf("without links, files have the buttons %q", buttonTexts(list.buttons))
	}
	command(app, "info aaa")
	card = nextSent(t, telegramFake)
	if got := buttonTexts(card.buttons[len(card.buttons)-1:]); !slices.Equal(got, []string{"📂 Files=files", "🔄 Refresh=a:refresh"}) {
		t.Errorf("without links, the card's last buttons are %q", got)
	}
	press(app, master, card.messageID, "a:link")
	if got := lastAnswer(t, telegramFake); got.text != "link: "+linksOff || !got.alert {
		t.Errorf("without links, the button says %+v", got)
	}
}

// The bot listens where it was told to, and /doctor looks whether links lead
// there.
func TestLinksAreServed(t *testing.T) {
	app, _, _, root := healthy(t)
	logs := new(bytes.Buffer)
	app.logger = log.New(logs, "", 0)
	app.httpClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	listed := func() string {
		var found checkup
		app.examineLinks(context.Background(), &found)
		if len(found) == 0 {
			return ""
		}
		return found[0].rating + " " + found[0].text
	}
	if got := listed(); got != "" {
		t.Errorf("without links, /doctor says %q", got)
	}

	app.links = newLinks(linkBase, "")
	app.dataRoot = ""
	if got := listed(); got != "❌ Links to files are on, but need -data-root too: the directory on this machine where rTorrent keeps data" {
		t.Errorf("without a data root, /doctor says %q", got)
	}
	app.dataRoot = root
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := taken.Addr().String()
	app.links = newLinks("http://"+address, address)
	for range 2 { // the second time is no news
		app.serveLinks(context.Background())
	}
	if got := strings.Count(logs.String(), "[ERROR] links to files do not work: "); got != 1 {
		t.Errorf("the log says %d times that the port is taken: %s", got, logs)
	}
	if got := listed(); !strings.HasPrefix(got, "❌ Links to files do not work, since the bot cannot listen on "+address+": ") {
		t.Errorf("with the port taken, /doctor says %q", got)
	}
	taken.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.launch(ctx, app.watchLinks)
	until(t, "the bot to listen", func() bool {
		app.links.mu.Lock()
		defer app.links.mu.Unlock()
		return app.links.address == address && app.links.failure == nil
	})
	if got := listed(); got != "✅ Links to files work, at http://"+address {
		t.Errorf("/doctor says %q", got)
	}
	text, _, err := app.linkTo(&rtapi.Torrent{Name: "Film.mkv", Hash: hashOf("film"), Path: filepath.Join(root, "Film.mkv"), Directory: root},
		[]rtapi.File{{Path: "Film.mkv", Size: 3, Chunks: 1, CompletedChunks: 1}}, allFiles, "")
	if err != nil {
		t.Fatal(err)
	}
	link := linkIn(text)[0]
	if !strings.HasSuffix(link, "/Film.mkv") {
		t.Errorf("the only file of a torrent has the link %s", link)
	}
	response, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || len(content) != 3 {
		t.Errorf("the link gives %d, %q, %v", response.StatusCode, content, err)
	}

	// Something else at that address, or nothing, is no proof that links fail.
	other := httptest.NewServer(http.NotFoundHandler())
	app.links.base = other.URL
	if got := listed(); !strings.HasPrefix(got, "⚠️ Links to files begin with "+other.URL+", which does not lead to the bot from here: something else answers there. If ") {
		t.Errorf("with another server there, /doctor says %q", got)
	}
	app.links.base = strings.Replace(other.URL, "http://", "https://", 1)
	if got := listed(); !strings.HasPrefix(got, "⚠️ Links to files begin with "+app.links.base+", which does not lead to the bot from here: http: server gave HTTP response to HTTPS client. If ") {
		t.Errorf("with a server there that has no https://, /doctor says %q", got)
	}
	app.links.base = other.URL
	other.Close()
	if got := listed(); !strings.HasPrefix(got, "⚠️ Links to files begin with "+other.URL+", which does not lead to the bot from here: ") || strings.Contains(got, app.links.probe) || strings.Contains(got, "rTorrent") {
		t.Errorf("with nothing there, /doctor says %q", got)
	}

	// An open player does not keep the bot from stopping.
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	cancel()
	done := make(chan struct{})
	go func() { app.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the bot still listens")
	}
	if strings.Contains(logs.String(), "stopped working") {
		t.Errorf("stopping is no error: %s", logs)
	}
	if _, err := net.Dial("tcp", address); err == nil {
		t.Error("the bot still listens")
	}
}

// until waits for something that happens in the background.
func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

func TestParseLinkAddress(t *testing.T) {
	for _, test := range []struct{ address, listen, base, where, err string }{
		{"", "", "", "", ""},
		{"http://192.168.1.10:8750", "", "http://192.168.1.10:8750", ":8750", ""},
		{"http://192.168.1.10:8750/", "", "http://192.168.1.10:8750", ":8750", ""},
		{"http://nas.local", "", "http://nas.local", ":80", ""},
		{"http://nas.local:8750/a/b//", "127.0.0.1:99", "http://nas.local:8750/a/b", "127.0.0.1:99", ""},
		{"https://files.example.org", ":8750", "https://files.example.org", ":8750", ""},
		{"https://files.example.org", "", "", "", "a proxy has to answer"},
		{"", ":8750", "", "", "-link-listen needs -link-url"},
		{"http://nas.local:8750", "8750", "", "", "-link-listen must be a port"},
		{"http://nas:8750", "", "", "", "Telegram makes no link of an address at nas;"},
		{"http://nas.:8750", "", "", "", "Telegram makes no link"},
		{"http://[fe80::1.2.3.4]:8750", "", "", "", "Telegram makes no link"},
		{"http://localhost:8750", "", "", "", "Telegram makes no link"},
		{"192.168.1.10:8750", "", "", "", "must be an http"},
		{"ftp://nas.local", "", "", "", "must be an http"},
		{"http://", "", "", "", "must be an http"},
		{"http://me:secret@nas.local", "", "", "", "must be an http"},
		{"http://nas.local/?a=b", "", "", "", "must be an http"},
		{"http://nas.local/#a", "", "", "", "must be an http"},
	} {
		base, where, err := parseLinkAddress(test.address, test.listen)
		if base != test.base || where != test.where || (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
			t.Errorf("parseLinkAddress(%q, %q) = %q, %q, %v", test.address, test.listen, base, where, err)
		}
	}
}

func TestLinkNames(t *testing.T) {
	for name, want := range map[string]string{
		"Film.2024.1080p.mkv":            "Film.2024.1080p.mkv",
		"Some Show - S01E02 (1080p).mkv": "Some_Show_-_S01E02_1080p.mkv",
		"Ünï.mkv":                        "n.mkv",
		"日本語.mkv":                        "file.mkv",
		"日本語":                            "file",
		"":                               "file",
		".hidden":                        "file.hidden",
		"a/b":                            "a_b",
		"name.with a space":              "name.with_a_space",
		"name.a b":                       "name.a_b",
		"x.reallylongextension":          "x.reallylongextension",
		strings.Repeat("a", 90) + ".reallylongextension": strings.Repeat("a", 80),
		strings.Repeat("a", 200) + ".flac":               strings.Repeat("a", 80) + ".flac",
	} {
		if got := linkName(name); got != want || url.PathEscape(got) != got {
			t.Errorf("linkName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestNaturally(t *testing.T) {
	want := []string{"", "a", "A", "a1", "a01", "a2", "A3", "a10", "a10b", "a10b2", "b", "season 1/e 9", "season 1/e 10", "season 2/e 1", "x000", "x0001"}
	for i, x := range want {
		for j, y := range want {
			got := naturally(x, y)
			if x == y != (got == 0) || got != -naturally(y, x) {
				t.Errorf("naturally(%q, %q) = %d and %d the other way", x, y, got, naturally(y, x))
			}
			same := strings.EqualFold(x, y) || strings.TrimLeft(strings.TrimPrefix(x, "a"), "0") == strings.TrimLeft(strings.TrimPrefix(y, "a"), "0") // whose order is only fixed
			if !same && (got < 0) != (i < j) {
				t.Errorf("naturally(%q, %q) = %d", x, y, got)
			}
		}
	}
}

// The other settings of a link's address are told apart from an error in it.
func TestLinkSettings(t *testing.T) {
	env := testEnv(map[string]string{"RT_TOKEN": "1:x", "RT_MASTERS": "7"})
	cfg, err := parseConfig([]string{"-link-url", "http://10.0.0.2:8750/"}, env, io.Discard)
	if err != nil || cfg.linkURL != "http://10.0.0.2:8750" || cfg.linkListen != ":8750" {
		t.Errorf("the settings are %q and %q, %v", cfg.linkURL, cfg.linkListen, err)
	}
	if _, err := parseConfig([]string{"-link-url", "nas"}, env, io.Discard); err == nil {
		t.Error("an address that is none was accepted")
	}
	for address, want := range map[string]bool{
		"http://192.168.1.10:8750": false, "http://100.64.0.7:8750": false, "http://nas.local:8750": false, "https://8.8.8.8": false, "http://8.8.8.8:8750": true, "": false,
	} {
		warned := slices.ContainsFunc(securityWarnings(config{linkURL: address}), func(warning string) bool { return strings.Contains(warning, "links to files") })
		if warned != want {
			t.Errorf("%s is warned about: %v", address, warned)
		}
	}
}

// An indexer's clock, often the NAS's own, says nothing about Telegram's.
func TestOnlyTelegramsClockCounts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat))
	}))
	defer server.Close()
	clock := new(serverClock)
	for _, client := range []boundedClient{
		{client: server.Client(), request: time.Minute, upload: time.Minute},
		{client: server.Client(), request: time.Minute, upload: time.Minute, clock: clock},
	} {
		if _, known := clock.ahead(); known {
			t.Error("a clock was read that is not Telegram's")
		}
		request, err := http.NewRequest(http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
	}
	if ahead, known := clock.ahead(); !known || ahead.Round(time.Minute) != -time.Hour {
		t.Errorf("Telegram's clock is %v ahead, %v", ahead, known)
	}
}

// The library and Telegram get along with buttons that copy.
func TestCopyButtonsHaveNoOtherAction(t *testing.T) {
	app, telegramFake, _, _, _ := linkApp(t)
	command(app, "link aaa")
	for _, row := range nextSent(t, telegramFake).buttons {
		for _, copies := range row {
			if (copies != models.InlineKeyboardButton{Text: copies.Text, CopyText: copies.CopyText}) || len(copies.CopyText.Text) > maxCopyText {
				t.Errorf("the button is %+v", copies)
			}
		}
	}
	// An address too long to copy has no button.
	app.links.base += "/" + strings.Repeat("a", maxCopyText)
	command(app, "link aaa 1")
	if sent := nextSent(t, telegramFake); len(sent.buttons) != 0 || len(linkIn(sent.text)) != 1 {
		t.Errorf("a long address has the message %q, %+v", sent.text, sent.buttons)
	}
	if !errors.As(error(tooLargeToSend{}), new(tooLargeToSend)) {
		t.Error("the error is not known by its type")
	}
}
