package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

const passkey = "PASSKEY0123456789"

// A fakeTracker has a feed at /rss, and .torrent files of the sizes given at
// /dl/NAME, for those who give the passkey. Others get a page to log in.
type fakeTracker struct {
	server *httptest.Server
	mu     sync.Mutex
	feed   string
	sizes  map[string]int64
	files  map[string][]byte // of some releases, whatever their size
	status int               // of what is asked for, when not 0
	asked  []string          // the paths asked for
	agents []string
}

func newFakeTracker(t *testing.T) *fakeTracker {
	t.Helper()
	tracker := &fakeTracker{sizes: make(map[string]int64)}
	tracker.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		tracker.asked = append(tracker.asked, r.URL.Path)
		tracker.agents = append(tracker.agents, r.UserAgent())
		name, download := strings.CutPrefix(r.URL.Path, "/dl/")
		size, exists := tracker.sizes[name]
		switch {
		case tracker.status != 0:
			w.WriteHeader(tracker.status)
		case r.URL.Query().Get("passkey") != passkey:
			io.WriteString(w, "\n<!DOCTYPE html>\n<html><body>Log in</body></html>")
		case r.URL.Path == "/rss":
			io.WriteString(w, tracker.feed)
		case download && tracker.files[name] != nil:
			w.Write(tracker.files[name])
		case download && exists:
			w.Write(releaseFile(name, size))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(tracker.server.Close)
	return tracker
}

func (f *fakeTracker) set(change func(*fakeTracker)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// address is where the feed is, with the user's key.
func (f *fakeTracker) address() string { return f.server.URL + "/rss?passkey=" + passkey }

func (f *fakeTracker) host() string { return strings.TrimPrefix(f.server.URL, "http://") }

// list has the feed list releases, whose .torrent files are there. As many
// trackers do, it does not say how large they are.
func (f *fakeTracker) list(titles ...string) {
	var items []string
	for _, title := range titles {
		items = append(items, fmt.Sprintf(`<item><title>%[1]s</title><guid>%[2]s/details?id=%[1]s</guid><link>%[2]s/dl/%[1]s?passkey=%[3]s</link></item>`, title, f.server.URL, passkey))
	}
	f.set(func(f *fakeTracker) {
		f.feed = rss(strings.Join(items, "\n"))
		for _, title := range titles {
			if _, set := f.sizes[title]; !set {
				f.sizes[title] = 2 << 30
			}
		}
	})
}

// askedFor returns how often path was asked for since the last call.
func (f *fakeTracker) askedFor(path string) int {
	count := 0
	f.set(func(f *fakeTracker) {
		for _, asked := range f.asked {
			if asked == path {
				count++
			}
		}
		f.asked = nil
	})
	return count
}

func rss(items string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Some Tracker</title>` + items + `</channel></rss>`
}

// releaseFile is a .torrent file of a release of this size.
func releaseFile(name string, size int64) []byte {
	return fmt.Appendf(nil, "d8:announce20:udp://tracker:80/ann4:infod6:lengthi%de4:name%d:%s12:piece lengthi16384e6:pieces0:ee", size, len(name), name)
}

// feedApp has no indexer, but an rTorrent that loads a tracker's .torrent
// files.
func feedApp(t *testing.T) (*application, *fakeTelegram, *fakeRtorrent, *fakeTracker, *bytes.Buffer) {
	t.Helper()
	tracker := newFakeTracker(t)
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	logs := new(bytes.Buffer)
	app.logger, app.downloadRoot, app.feedInterval = log.New(logs, "", 0), "/downloads", defaultFeedInterval
	rtorrentFake.onLoad(func(body string) *rtapi.Torrent {
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		for name, size := range tracker.sizes {
			if file := releaseFile(name, size); strings.Contains(body, base64Of(file)) {
				hash, _ := torrentInfoHash(file)
				return &rtapi.Torrent{Name: name, Hash: hash}
			}
		}
		return nil
	})
	t.Cleanup(func() {
		if strings.Contains(logs.String(), passkey) {
			t.Errorf("the key is in the log: %s", logs)
		}
	})
	return app, telegramFake, rtorrentFake, tracker, logs
}

// added checks the watch rules, and returns the names of what they added. Each
// is announced once rTorrent has it, in any order.
func added(t *testing.T, app *application, telegramFake *fakeTelegram) []string {
	t.Helper()
	names := []string{}
	for _, text := range checkWatchesOnce(app, telegramFake) {
		_, name, found := strings.Cut(text, "> ")
		if !found || !strings.HasPrefix(text, "Added: <") {
			t.Errorf("a check of the rules sent %q", text)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestReadFeedsOfAllKinds(t *testing.T) {
	const hash = "0123456789ABCDEF0123456789ABCDEF01234567"
	for name, test := range map[string]struct {
		feed string
		want searchResult
	}{
		"an enclosure beside the page": {rss(`<item><title>Some.Show.S01E01</title><link>https://t.example/torrents/1</link><guid isPermaLink="false">1</guid>
			<enclosure url="https://t.example/download/1.KEY" length="1500000000" type="application/x-bittorrent"/></item>`),
			searchResult{Title: "Some.Show.S01E01", GUID: "1", Link: "https://t.example/download/1.KEY", Size: 1500000000, Seeders: unknownSeeders}},
		"Nyaa": {rss(`<item><title>[Group] Show - 05 (1080p)</title><link>https://nyaa.example/download/1.torrent</link>
			<guid isPermaLink="true">https://nyaa.example/view/1</guid><pubDate>Thu, 01 Oct 2026 12:00:00 -0000</pubDate>
			<nyaa:seeders> 31 </nyaa:seeders><nyaa:leechers>4</nyaa:leechers><nyaa:infoHash>` + hash + `</nyaa:infoHash><nyaa:size>1.5 GiB</nyaa:size>
			<description><![CDATA[<a href="https://nyaa.example/view/1">#1</a> | 1.5 GiB]]></description></item>`),
			searchResult{Title: "[Group] Show - 05 (1080p)", GUID: "https://nyaa.example/view/1", Link: "https://nyaa.example/download/1.torrent", Size: 3 << 29, Seeders: 31, InfoHash: hash}},
		"ezRSS": {rss(`<item><title>Show 1x02</title><link>https://t.example/episode/2</link><guid>https://t.example/episode/2</guid>
			<enclosure url="https://t.example/get/2" length="734003200" type="application/x-bittorrent"/>
			<torrent xmlns="http://xmlns.ezrss.it/0.1/"><fileName>x.torrent</fileName><contentLength>734003201</contentLength><infoHash>` + hash + `</infoHash>
			<magnetURI>magnet:?xt=urn:btih:` + hash + `</magnetURI><seeds>7</seeds></torrent></item>`),
			searchResult{Title: "Show 1x02", GUID: "https://t.example/episode/2", Link: "https://t.example/get/2", Size: 734003201, Seeders: 7, InfoHash: hash}},
		"a page and a magnet link": {rss(`<item><title>Film</title><link>https://t.example/film</link><torrent:magnetURI><![CDATA[magnet:?xt=urn:btih:` + hash + `&dn=Film]]></torrent:magnetURI></item>`),
			searchResult{Title: "Film", Link: "magnet:?xt=urn:btih:" + hash + "&dn=Film", Seeders: unknownSeeders}},
		"a magnet for a link": {rss(`<item><title>Show 1x03</title><link>magnet:?xt=urn:btih:` + hash + `&amp;dn=Show&amp;tr=udp%3A%2F%2Ft</link><guid>g</guid>
			<enclosure url="magnet:?xt=urn:btih:` + hash + `&amp;dn=Show&amp;tr=udp%3A%2F%2Ft" length="0" type="application/x-bittorrent"/></item>`),
			searchResult{Title: "Show 1x03", GUID: "g", Link: "magnet:?xt=urn:btih:" + hash + "&dn=Show&tr=udp%3A%2F%2Ft", Seeders: unknownSeeders}},
		"names in lower case": {rss(`<item><title>Film&nbsp;of
			2026</title><seeders>-3</seeders><contentlength>2147483648</contentlength><size>2 GiB</size><seeds>12</seeds>
			<link>https://t.example/torrents/download/5.KEY</link></item>`),
			searchResult{Title: "Film of 2026", Link: "https://t.example/torrents/download/5.KEY", Size: 2 << 30, Seeders: 12}},
		"an & as it is, and HTML's entities": {rss(`<item><title>Tom &amp; Jerry &ndash; &eacute;t&eacute; &unknown;</title>
			<link>https://t.example/torrents.php?action=download&id=9&authkey=a&torrent_pass=KEY&copy=1</link></item>`),
			searchResult{Title: "Tom & Jerry – été &unknown;", Link: "https://t.example/torrents.php?action=download&id=9&authkey=a&torrent_pass=KEY&copy=1", Seeders: unknownSeeders}},
		"escaped twice": {rss(`<item><title>Tom &amp;amp; Jerry</title><link>https://t.example/dl?id=1&amp;amp;key=KEY</link></item>`),
			searchResult{Title: "Tom & Jerry", Link: "https://t.example/dl?id=1&key=KEY", Seeders: unknownSeeders}},
		"a picture": {rss(`<item><title>Film</title><enclosure url="https://t.example/poster.jpg" length="99999999" type="image/jpeg"/><link>https://t.example/dl/7</link></item>`),
			searchResult{Title: "Film", Link: "https://t.example/dl/7", Size: 99999999, Seeders: unknownSeeders}},
		"a file of no kind": {rss(`<item><title>Film</title><link>https://t.example/film</link><enclosure url="https://t.example/film.torrent?key=KEY" length="23456"/></item>`),
			searchResult{Title: "Film", Link: "https://t.example/film.torrent?key=KEY", Seeders: unknownSeeders}},
		"relative links": {rss("<item><title>\n Film \n</title><link>\n /dl/7?key=KEY \n</link></item>"),
			searchResult{Title: "Film", Link: "https://feed.example/dl/7?key=KEY", Seeders: unknownSeeders}},
		"Atom": {`<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>T</title><link href="https://t.example"/>
			<entry><title type="html">Film &amp;amp; more</title><id>urn:1</id><link rel="alternate" type="text/html" href="https://t.example/film"/>
			<link rel="enclosure" type="application/x-bittorrent" href="https://t.example/dl/1" length="3221225472"/></entry></feed>`,
			searchResult{Title: "Film & more", GUID: "urn:1", Link: "https://t.example/dl/1", Size: 3 << 30, Seeders: unknownSeeders}},
		"links of no kind": {`<feed xmlns="http://www.w3.org/2005/Atom"><entry><title>Film</title><link href="https://t.example/film"/><link href="/film.TORRENT?key=KEY"/></entry></feed>`,
			searchResult{Title: "Film", Link: "https://feed.example/film.TORRENT?key=KEY", Seeders: unknownSeeders}},
		"RSS 1.0": {`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/"><channel><title>T</title></channel>
			<item rdf:about="1"><title>Film</title><link>https://t.example/film.torrent</link></item></rdf:RDF>`,
			searchResult{Title: "Film", Link: "https://t.example/film.torrent", Seeders: unknownSeeders}},
		"an indexer's": {rss(torznabItem("Film", "https://i.example/dl?apikey=KEY", 5<<30, 3)),
			searchResult{Title: "Film", GUID: "guid-Film", Link: "https://i.example/dl?apikey=KEY", Size: 5 << 30, Seeders: 3, Indexer: "TestIndexer"}},
		"Latin letters of another age": {"<?xml version='1.0' encoding='ISO-8859-1'?><rss><channel><item><title>Am\xe9lie \x96 5 \x80</title><link>https://t.example/1</link></item></channel></rss>",
			searchResult{Title: "Amélie – 5 €", Link: "https://t.example/1", Seeders: unknownSeeders}},
		"Cyrillic ones": {"\n<?xml version=\"1.0\" encoding=\"windows-1251\"?><rss><channel><item><title>\xd4\xe8\xeb\xfc\xec \xb9 \xb8\xff</title><link>https://t.example/1</link></item></channel></rss>",
			searchResult{Title: "Фильм № ёя", Link: "https://t.example/1", Seeders: unknownSeeders}},
		"broken letters": {"\xef\xbb\xbf<?xml version=\"1.0\" encoding=\"utf-8\"?><rss><channel><item><title>Fi\x01lm \xff 1\uFFFF</title><link>https://t.example/1</link></item></channel></rss>",
			searchResult{Title: "Film � 1", Link: "https://t.example/1", Seeders: unknownSeeders}},
	} {
		// What has no title, or nothing to download, is not a release.
		text := strings.Replace(test.feed, "</channel>", `<item><title>No link</title></item><item><link>https://t.example/untitled</link></item></channel>`, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/elsewhere") // which counts in redirects only
			io.WriteString(w, text)
		}))
		test.want.Link = strings.Replace(test.want.Link, "https://feed.example", server.URL, 1)
		got, err := readFeed(context.Background(), nil, server.URL+"/rss?key=KEY")
		server.Close()
		if err != nil || len(got) != 1 || got[0] != test.want {
			t.Errorf("%s: %v\n got %+v\nwant %+v", name, err, got, test.want)
		}
	}
}

// The characters from 0x80 on, as Python's codecs have them. The few bytes that
// stand for nothing are left to the control characters of their numbers.
func TestCodePages(t *testing.T) {
	var body []byte
	for b := 0x80; b <= 0xFF; b++ {
		body = append(body, byte(b))
	}
	for encoding, want := range map[string]string{
		"windows-1252": "€\u0081‚ƒ„…†‡ˆ‰Š‹Œ\u008dŽ\u008f\u0090‘’“”•–—˜™š›œ\u009džŸ\u00a0¡¢£¤¥¦§¨©ª«¬\u00ad®¯°±²³´µ¶·¸¹º»¼½¾¿" +
			"ÀÁÂÃÄÅÆÇÈÉÊËÌÍÎÏÐÑÒÓÔÕÖ×ØÙÚÛÜÝÞßàáâãäåæçèéêëìíîïðñòóôõö÷øùúûüýþÿ",
		"windows-1251": "ЂЃ‚ѓ„…†‡€‰Љ‹ЊЌЋЏђ‘’“”•–—\u0098™љ›њќћџ\u00a0ЎўЈ¤Ґ¦§Ё©Є«¬\u00ad®Ї°±Ііґµ¶·ё№є»јЅѕї" +
			"АБВГДЕЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯабвгдежзийклмнопрстуфхцчшщъыьэюя",
	} {
		prolog := `<?xml version="1.0" encoding="` + encoding + `"?>`
		if got, err := feedText(append([]byte(prolog), body...)); err != nil || got != prolog+want {
			t.Errorf("%s: %q, %v", encoding, strings.TrimPrefix(got, prolog), err)
		}
	}
}

// Errors say what is wrong, and never quote the address, which has the key.
func TestFeedErrorsHideTheKey(t *testing.T) {
	answer, status := "", 0
	header := http.Header{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, values := range header {
			w.Header()[name] = values
		}
		if header.Get("Location") != "" {
			w.WriteHeader(http.StatusFound)
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		io.WriteString(w, answer)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	secrets := []string{"PASSWORD1", "PATHKEY12", "QUERYKEY3"}
	address := "http://user:PASSWORD1@" + host + "/feeds/PATHKEY12/rss?cat=1&passkey=QUERYKEY3"
	secret := func(err error) bool {
		return slices.ContainsFunc(append(secrets, "/feeds", "cat="), func(part string) bool { return strings.Contains(err.Error(), part) })
	}
	for text, want := range map[string]string{
		"<HTML><head><title>Log in</title>": "what is there is not a feed but a web page; does it want a login?",
		"  <!doctype html>":                 "what is there is not a feed but a web page; does it want a login?",
		"\uFEFF<!DOCTYPE HTML>":             "what is there is not a feed but a web page; does it want a login?",
		"":                                  "what is there is not a feed: EOF",
		"Not found":                         "what is there is not a feed: EOF",
		"<rss><channel><item><title>x":      "what is there is not a feed: XML syntax error on line 1: unexpected EOF",
		"<opml/>":                           "what is there is not a feed",
		`<?xml version="1.0" encoding="utf-16"?><rss/>`:                                  "the feed is in utf-16, which rtelegram does not read",
		`<error code="100" description="Not 1 of ` + strings.Join(secrets, ", ") + `"/>`: "Not 1 of [REDACTED], [REDACTED], [REDACTED]",
	} {
		answer = text
		if _, err := readFeed(context.Background(), nil, address); err == nil || err.Error() != host+": "+want {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
	}
	answer = rss("")
	if found, err := readFeed(context.Background(), nil, address); err != nil || len(found) != 0 {
		t.Errorf("an empty feed: %v, %v", found, err)
	}
	answer = strings.Repeat(" ", maxFeedSize+1)
	if _, err := readFeed(context.Background(), nil, address); err == nil || err.Error() != host+": its answer is larger than 16.0 MiB" {
		t.Errorf("a large feed: %v", err)
	}

	// Go's errors quote addresses, and what servers answer.
	for location, want := range map[string]string{
		"http://[bad/PATHKEY12?passkey=QUERYKEY3": "failed to parse Location header",
		"ftp://x/PATHKEY12?passkey=QUERYKEY3":     "unsupported protocol scheme",
		"/loop?passkey=QUERYKEY3":                 "too many redirects",
	} {
		header.Set("Location", location)
		if _, err := readFeed(context.Background(), nil, address); err == nil || secret(err) || !strings.HasPrefix(err.Error(), host+": "+want) {
			t.Errorf("a redirect to %s: %v", location, err)
		}
	}
	header.Del("Location")

	// What a server says is wrong is worth reading, when it says it to programs.
	for text, want := range map[string]string{
		`<?xml version="1.0" encoding="UTF-8"?><error code="429" description="Indexer is disabled till 12:00 for QUERYKEY3."/>`: ": Indexer is disabled till 12:00 for [REDACTED].",
		`{"message": "Search failed", "description": "at line 5"}`:                                                              ": Search failed",
		`{"error": 5}`:                   "",
		"<html><body>Wait</body></html>": "",
		"":                               "",
		`<error description="` + strings.Repeat("x", 500) + `"/>`: ": " + strings.Repeat("x", maxCutTitle-1) + "…",
	} {
		answer, status = text, http.StatusTooManyRequests
		if _, err := readFeed(context.Background(), nil, address); err == nil || err.Error() != host+": HTTP 429 Too Many Requests"+want {
			t.Errorf("%s: %v", text, err)
		}
	}
	server.Close()
	for _, address := range []string{address, "http://%zz/feeds/PATHKEY12"} {
		if _, err := readFeed(context.Background(), nil, address); err == nil || secret(err) {
			t.Errorf("a server that is gone: %v", err)
		}
	}
}

func TestFeedsThatTakeTooLong(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		}
		<-release
	}))
	defer server.Close()
	defer close(release)
	for _, path := range []string{"/", "/slow"} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err := fetchRelease(ctx, nil, "tracker", server.URL+path, 100)
		cancel()
		if err == nil || err.Error() != "tracker: it took too long to answer" {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestParseWatchReadsFeeds(t *testing.T) {
	const feed = "https://t.example/rss?passkey=K&cat=1"
	for text, want := range map[string]watchRule{
		feed: {Query: feed},
		feed + ` some show "web dl" 1080p|2160p -hdr & - l=tv once`: {Query: feed + ` some show "web dl" 1080p|2160p -hdr`, Label: "tv", Once: true},
		"show HTTPS://T.example/Rss?K=v once=episode min=1G":        {Query: "https://T.example/Rss?K=v show", Episodes: true, Min: 1 << 30},
		"show s02 once=Episodes":                                    {Query: "show s02", Episodes: true},
	} {
		want.Name = "rule"
		if got, err := parseWatch("rule", strings.Fields(text)); err != nil || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s = %+v, %v\nwant %+v", text, got, err, want)
		}
	}
	for text, want := range map[string]string{
		feed + " " + feed:          "a rule follows one feed; add a rule for each",
		"https:// show":            "that is not the address of a feed",
		"http://%zz/K show":        "that is not the address of a feed",
		`"https://t.example/ K" x`: "that is not the address of a feed",
		"show once=2":              "once=2: say once=episode, or once at the end",
	} {
		if _, err := parseWatch("rule", strings.Fields(text)); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
	if _, err := parseWatch(feed, []string{"show"}); err == nil || err.Error() != "give the rule a name first: watch add NAME https://… WORDS" {
		t.Errorf("an address for a name: %v", err)
	}
	for query, want := range map[string]string{
		feed:           "feed t.example",
		feed + " a b":  "feed t.example: a b",
		"some show s3": "some show s3",
	} {
		if got := (watchRule{Query: query}).what(); got != want {
			t.Errorf("%s shows as %q, want %q", query, got, want)
		}
	}
}

func TestWordsOfFeeds(t *testing.T) {
	for _, test := range []struct {
		title, words string
		want         bool
	}{
		{"Some.Show.S03E05.1080p.WEB-DL", `show some 1080p "web dl"`, true},
		{"Some.Show.S03E05.1080p.WEB-DL", "some show s03", true},
		{"Some.Show.S03E05.1080p.WEB-DL", "some show S03E05", true},
		{"Some.Show.S03E05.1080p.WEB-DL", `"show s03"`, true},
		{"Some.Show.S03.1080p", "some show s03", true},
		{"Some.Show.S03E05.1080p", "some show s0", false},
		{"Some.Show.S03E05.1080p", "some show s3", false},
		{"Some.Show.S03E05.1080p", "some show s04", false},
		{"Some.Show.S03Extras", "some show s03", false},
		{"Some.Shows.S03E05", "some show", false},
		{"Some.Show.S03E05.2160p", "some 1080p|2160p", true},
		{"Some.Show.S03E05.720p", "some 1080p|2160p", false},
		{"Some.Show.S03E05.2160p.HDR", "some -hdr", false},
		{"Some.Show.S03E05.2160p.DV", "some -hdr|dv", false},
		{"Some.Show.S03E05.2160p", "some -hdr|dv", true},
		{"Anything", "", true},
	} {
		if got := titleWanted(test.title, quotedFields(test.words)); got != test.want {
			t.Errorf("%s with %s: %v", test.title, test.words, got)
		}
	}
}

func TestEpisodeOf(t *testing.T) {
	for title, want := range map[string]string{
		"Some.Show.S02E05.1080p.WEB.x264-GRP":  "some show s2e5",
		"Some Show s2e05 720p":                 "some show s2e5",
		"Some Show 2x05 720p":                  "some show s2e5",
		"Some.Show.2024.S02E05.2160p":          "some show s2e5",
		"Some.Show.S02E05E06.1080p":            "some show s2e5",
		"Some Show S10E100":                    "some show s10e100",
		"1923.S01E01.1080p":                    "1923 s1e1",
		"[Group] Some Show S01E00":             "group some show s1e0",
		"Late.Show.2026.10.05.Guest.1080p":     "late show 2026-10-05",
		"Late.Show.2026.10.06.Guest.1080p":     "late show 2026-10-06",
		"Some.Show.S02.1080p":                  "",
		"Some.Film.2026.1080p.BluRay.10bit":    "",
		"Some.Film.2026.10.Bit":                "",
		"Some Clip 1920x1080":                  "",
		"S02E05.Some.Show":                     "",
		"Some.Show.Season.2.Episode.5":         "",
		"Фильм.S01E02":                         "фильм s1e2",
		"Some.Show.S02E05.2026.10.05.WEB.h264": "some show s2e5",
	} {
		if got := episodeOf(title); got != want {
			t.Errorf("%s: %q, want %q", title, got, want)
		}
	}
}

func TestTorrentSize(t *testing.T) {
	const pieces = "12:piece lengthi16384e6:pieces0:"
	for text, want := range map[string]uint64{
		"d4:infod6:lengthi1500000000e4:name1:x" + pieces + "ee":                                                  1500000000,
		"d4:infod5:filesld6:lengthi100e4:pathl1:aeed4:attr1:p6:lengthi23e4:pathl1:beee4:name1:x" + pieces + "ee": 123,
		"d4:infod5:filesle4:name1:x" + pieces + "ee":                                                             0,
		"d4:infod4:name1:x" + pieces + "ee":                                                                      0,
		"d4:infod6:length3:1234:name1:xee":                                                                       0,
		"d4:infod6:lengthi-5e4:name1:xee":                                                                        0,
		"d4:infod5:files2:xx4:name1:xee":                                                                         0,
		"d4:infod5:filesli5ed6:lengthi7eee4:name1:xee":                                                           7,
		"d6:lengthi99e4:infod4:name1:xee":                                                                        0,
		"d4:infod5:filesd6:lengthi7ee6:lengthi8e4:name0:ee":                                                      8,
		"not a torrent": 0,
		"":              0,
	} {
		if got := torrentSize([]byte(text)); got != want {
			t.Errorf("%s: %d, want %d", text, got, want)
		}
	}
}

// A rule follows a feed without an indexer. The key in the feed's address is
// for the tracker only.
func TestWatchFollowsAFeed(t *testing.T) {
	app, telegramFake, rtorrentFake, tracker, _ := feedApp(t)
	now := time.Now()
	app.now = func() time.Time { return now } // no second ends between adding and telling
	tracker.list("Some.Show.S03E01.1080p", "Some.Show.S03E01.720p", "Other.Show.S01E01.1080p")
	command(app, "watch add tv "+tracker.address()+" some show s03 1080p l=tv")
	sent := nextSent(t, telegramFake)
	if want := "Watching tv: feed " + tracker.host() + ": some show s03 1080p, label tv. New releases are added as they appear. " +
		"What there is now is skipped: 1 of 3 releases would do. Tap one to add it anyway.\n\n1. Some.Show.S03E01.1080p"; sent.text != want {
		t.Fatalf("watch add = %q, want %q", sent.text, want)
	}
	if checkWatchesOnce(app, telegramFake); len(rtorrentFake.loadCalls()) != 0 {
		t.Fatal("what was there is added")
	}
	if tracker.askedFor("/rss") != 2 || !strings.HasPrefix(tracker.agents[0], "rtelegram/") {
		t.Errorf("the tracker was asked by %q", tracker.agents)
	}
	press(app, master, sent.messageID, "fd:0")
	app.wg.Wait()
	if got := nextSent(t, telegramFake).text; !strings.HasSuffix(got, "> Some.Show.S03E01.1080p") {
		t.Errorf("a release added anyway = %q", got)
	}

	tracker.list("Some.Show.S03E02.1080p", "Some.Show.S03E02.720p", "Some.Show.S04E01.1080p", "Some.Show.S03E02.1080p.PROPER", "Some.Show.S03E01.1080p")
	if got := added(t, app, telegramFake); !slices.Equal(got, []string{"Some.Show.S03E02.1080p", "Some.Show.S03E02.1080p.PROPER"}) {
		t.Fatalf("a new episode: %q", got)
	}
	loads := rtorrentFake.called("load.raw_start")
	for _, load := range loads {
		if !strings.Contains(strings.Join(load, " "), `d.custom1.set="tv"`) {
			t.Errorf("load = %q", load)
		}
	}
	if len(loads) != 3 {
		t.Errorf("%d loads, want 3", len(loads))
	}
	if got := rtorrentFake.requestsContaining(passkey); len(got) > 0 {
		t.Errorf("rTorrent got the key: %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "watch"); got != "Watch rules:\ntv: feed "+tracker.host()+": some show s03 1080p, label tv\n    added 2 releases, the last 0s ago"+tapARule {
		t.Errorf("watch = %q", got)
	}

	// A feed that has nothing yet, and one whose releases are all others'.
	tracker.list()
	if got := lastSentText(t, telegramFake, app, "watch add all "+tracker.address()); got != "Watching all: feed "+tracker.host()+". There are no releases now; new ones are added as they appear." {
		t.Errorf("a feed of nothing = %q", got)
	}
	tracker.list("a", "b")
	if got := lastSentText(t, telegramFake, app, "watch add more "+tracker.address()+" zzz"); !strings.HasSuffix(got,
		": zzz. Of the 2 releases there now, none is one it looks for; new ones that are will be added as they appear.") {
		t.Errorf("a feed of others = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "watch add nothing else"); got !=
		"watch: no indexer is configured; set -indexer-url and RT_INDEXER_KEY, or give the address of a feed: watch add NAME https://… WORDS" {
		t.Errorf("a search without an indexer = %q", got)
	}
}

// Rules that follow one feed share a request of it.
func TestRulesShareAFeed(t *testing.T) {
	app, telegramFake, _, tracker, logs := feedApp(t)
	tracker.list("old")
	for _, name := range []string{"one", "two", "three"} {
		lastSentText(t, telegramFake, app, "watch add "+name+" "+tracker.address()+" "+name)
	}
	tracker.askedFor("/rss")
	tracker.list("release one", "release three")
	if got := added(t, app, telegramFake); !slices.Equal(got, []string{"release one", "release three"}) {
		t.Errorf("added %q", got)
	}
	if count := tracker.askedFor("/rss"); count != 1 {
		t.Errorf("the feed was asked for %d times", count)
	}
	tracker.set(func(f *fakeTracker) { f.status = 403 })
	checkWatchesOnce(app, telegramFake)
	if count := tracker.askedFor("/rss"); count != 1 || strings.Count(logs.String(), "[ERROR] watch one: "+tracker.host()+": HTTP 403 Forbidden") != 1 {
		t.Errorf("a feed that fails was asked for %d times; log: %s", count, logs)
	}
}

// Feeds for people link to web pages. A rule that follows one would add
// nothing, so making it fails.
func TestFeedsForPeopleAreRefused(t *testing.T) {
	app, telegramFake, _, tracker, _ := feedApp(t)
	add := func() string { return lastSentText(t, telegramFake, app, "watch add tv "+tracker.address()+" show") }
	refused := func(title, why string) string {
		return "watch: the feed's releases cannot be added: the link of " + title + " does not lead to a .torrent file (" + why +
			"). Many trackers have another feed for programs, with links to the files"
	}
	item := func(title, link string) string {
		return "<item><title>" + title + "</title><link>" + link + "</link></item>"
	}
	files := tracker.server.URL + "/dl/"
	tracker.sizes["film"], tracker.sizes["show"] = 1, 1
	for feed, want := range map[string]string{
		item("film", files+"film?passkey="+passkey) + item("show", files+"show"): refused("show", tracker.host()+" sent a web page, not a .torrent file"),
		item("film", files+"film"):                        refused("film", tracker.host()+" sent a web page, not a .torrent file"),
		item("show", files+"missing?passkey="+passkey):    refused("show", tracker.host()+": HTTP 404 Not Found"),
		item("show", tracker.address()):                   refused("show", "not a bencoded dictionary"),
		item("film", files) + item("show", magnetFor("")): "",
	} {
		tracker.set(func(f *fakeTracker) { f.feed = rss(strings.ReplaceAll(feed, "&", "&amp;")) })
		if got := add(); got != want && (want != "" || !strings.HasPrefix(got, "Watching tv: ")) {
			t.Errorf("%s:\n got %q\nwant %q", feed, got, want)
		}
		if _, made, _ := app.dropWatch("tv"); made != (want == "") {
			t.Errorf("%s: made a rule = %v", feed, made)
		}
	}
	tracker.set(func(f *fakeTracker) { f.status = 503 })
	if got := add(); got != "watch: "+tracker.host()+": HTTP 503 Service Unavailable" {
		t.Errorf("a feed that is not there = %q", got)
	}
}

// A size that a feed does not say is known once its .torrent file is here, and
// one whose size is wrong does not come again, nor hold up others.
func TestFeedReleasesAreJudgedByTheirFiles(t *testing.T) {
	app, telegramFake, _, tracker, logs := feedApp(t)
	tracker.list()
	lastSentText(t, telegramFake, app, "watch add films "+tracker.address()+" min=1G max=4G")
	var titles []string
	for i := range maxWatchAddsPerCheck + 1 {
		title := fmt.Sprintf("large %d", i)
		tracker.sizes[title], titles = 4<<30+1, append(titles, title)
	}
	tracker.sizes["small"], tracker.sizes["least"], tracker.sizes["most"] = 1<<30-1, 1<<30, 4<<30
	tracker.list(append(titles, "small", "least", "most")...)
	if got := added(t, app, telegramFake); !slices.Equal(got, []string{"least", "most"}) {
		t.Fatalf("added %q", got)
	}
	for _, line := range []string{
		"[INFO] watch films: large 0 is not one it wants: its size, 4.0 GiB, is more than 4.0 GiB",
		"[INFO] watch films: small is not one it wants: its size, 1024.0 MiB, is less than 1.0 GiB",
	} {
		if !strings.Contains(logs.String(), line) {
			t.Errorf("the log has no %q: %s", line, logs)
		}
	}
	tracker.askedFor("")
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 || tracker.askedFor("/dl/large 0") != 0 {
		t.Errorf("then: %q", sent)
	}
	if rule := onlyRule(t, app); len(rule.Tries) != 0 || rule.Added != 2 {
		t.Errorf("the rule has added %d, and tries %v", rule.Added, rule.Tries)
	}

	// Fetching goes on for a while only.
	titles = nil
	for i := range maxWatchFetches + 5 {
		title := fmt.Sprintf("huge %d", i)
		tracker.sizes[title], titles = 5<<30, append(titles, title)
	}
	tracker.list(titles...)
	checkWatchesOnce(app, telegramFake)
	if rule := onlyRule(t, app); len(rule.Seen) != maxWatchAddsPerCheck+4+maxWatchFetches {
		t.Errorf("one check looked at %d releases", len(rule.Seen)-maxWatchAddsPerCheck-4)
	}
}

// Of each episode, one release is added: the first that works.
func TestWatchAddsEachEpisodeOnce(t *testing.T) {
	app, telegramFake, rtorrentFake, tracker, _ := feedApp(t)
	check := func(want ...string) {
		t.Helper()
		slices.Sort(want)
		if got := added(t, app, telegramFake); !slices.Equal(got, want) {
			t.Errorf("added %q, want %q", got, want)
		}
	}
	tracker.list("Show.S01E01.1080p", "Show.S01E02.720p")
	if got := lastSentText(t, telegramFake, app, "watch add tv "+tracker.address()+" show 1080p once=episode max=3G"); !strings.Contains(got, ": show 1080p, at most 3.0 GiB, each episode once. ") {
		t.Fatalf("watch add = %q", got)
	}
	// What was there has the first episode, but the second only as others are.
	tracker.list("Show.S01E01.1080p.PROPER", "Show.S01E02.1080p.A", "Show.S01E02.1080p.B", "Show.S01.1080p")
	check("Show.S01E02.1080p.A", "Show.S01.1080p")
	tracker.list("Show 2026 S01E02 1080p C", "Show.S01.1080p.Other", "Another.Show.S01E02.1080p")
	check("Show.S01.1080p.Other", "Another.Show.S01E02.1080p")

	// One that fails leaves the episode to others.
	tracker.list("Show.S01E03.1080p.A", "Show.S01E03.1080p.B", "Show.S01E03.1080p.C")
	tracker.set(func(f *fakeTracker) { delete(f.sizes, "Show.S01E03.1080p.A") })
	check("Show.S01E03.1080p.B")
	tracker.set(func(f *fakeTracker) { f.sizes["Show.S01E03.1080p.A"] = 1 })
	check()

	// So does one that turns out not to be wanted.
	tracker.set(func(f *fakeTracker) { f.sizes["Show.S01E05.1080p.A"] = 4 << 30 })
	tracker.list("Show.S01E05.1080p.A")
	check()
	tracker.list("Show.S01E05.1080p.A", "Show.S01E05.1080p.B")
	check("Show.S01E05.1080p.B")

	// One that rTorrent has already is there, too.
	file := releaseFile("Show.S01E04.1080p.A", 2<<30)
	hash, _ := torrentInfoHash(file)
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, &rtapi.Torrent{Name: "Show.S01E04.1080p.A", Hash: hash})
	})
	tracker.list("Show.S01E04.1080p.A", "Show.S01E04.1080p.B")
	check()

	// Episodes are remembered for as long as the feed has releases of them.
	var titles []string
	for i := range maxWatchSeen {
		titles = append(titles, fmt.Sprintf("Show.S02E%03d.720p", i))
	}
	app.state.change(func(data *stateData) {
		for _, title := range titles {
			data.Watch[0].Seen = append(data.Watch[0].Seen, title)
		}
	})
	tracker.list("Show.S01E04.1080p.C", "Show.S01E06.1080p")
	check("Show.S01E06.1080p")
	check()
	if rule := onlyRule(t, app); len(rule.Seen) != maxWatchSeen || !slices.Contains(rule.Seen, "episode:show s1e4") || slices.Contains(rule.Seen, "episode:show s1e3") {
		t.Errorf("remembers %d, the first %q", len(rule.Seen), rule.Seen[:3])
	}
}

// Trackers are down for hours. A feed that fails for longer has a reason, as a
// key that changed, which the chat should hear of once.
func TestWatchTellsOfFeedsThatFail(t *testing.T) {
	app, telegramFake, _, tracker, _ := feedApp(t)
	now := day(1, 12, 0)
	app.now = func() time.Time { return now }
	app.state = &state{path: filepath.Join(t.TempDir(), "state.json")}
	other := newFakeTracker(t)
	tracker.list()
	other.list()
	lastSentText(t, telegramFake, app, "watch add tv "+tracker.address())
	lastSentText(t, telegramFake, app, "watch add films "+tracker.address()+" film")
	lastSentText(t, telegramFake, app, "watch add works "+other.address())
	groupCommand(app, -100, 5, "/watch add group "+tracker.address())
	groupCommand(app, -100, 6, "/watch add topic "+tracker.address())
	drain(telegramFake)
	tracker.set(func(f *fakeTracker) { f.status = 403 })
	check := func(after time.Duration, want ...string) {
		t.Helper()
		now = now.Add(after)
		if sent := checkWatchesOnce(app, telegramFake); !slices.Equal(sent, want) {
			t.Errorf("at %s: %q, want %q", now.Format("2 15:04"), sent, want)
		}
	}
	check(0)
	check(watchSilence - time.Minute)
	if got := lastSentText(t, telegramFake, app, "watch"); got != "Watch rules:\n"+
		"tv: feed "+tracker.host()+"\n    ⚠️ the feed at "+tracker.host()+" has failed for 23h59m: HTTP 403 Forbidden\n"+
		"films: feed "+tracker.host()+": film\n    ⚠️ the feed at "+tracker.host()+" has failed for 23h59m: HTTP 403 Forbidden\n"+
		"works: feed "+other.host()+"\n"+
		"group: feed "+tracker.host()+"\n    ⚠️ the feed at "+tracker.host()+" has failed for 23h59m: HTTP 403 Forbidden\n"+
		"topic: feed "+tracker.host()+"\n    ⚠️ the feed at "+tracker.host()+" has failed for 23h59m: HTTP 403 Forbidden"+tapARule {
		t.Errorf("watch = %q", got)
	}
	fails := "⚠️ The feed at " + tracker.host() + " has failed for 1d: HTTP 403 Forbidden. Until it works, nothing new comes for these watch rules: "
	check(time.Minute, fails+"tv, films", fails+"group", fails+"topic")
	check(48 * time.Hour)
	saved, err := loadState(app.state.path)
	if err != nil || !saved.data.Watch[0].Told || saved.data.Watch[0].Down != day(1, 12, 0).Unix() || saved.data.Watch[2].Down != 0 {
		t.Errorf("saved %+v, %v", saved.data.Watch, err)
	}
	tracker.set(func(f *fakeTracker) { f.status = 0 })
	works := "✅ The feed at " + tracker.host() + " works again, after 3d1h. New releases come again for these watch rules: "
	check(time.Hour, works+"tv, films", works+"group", works+"topic")
	check(time.Hour)

	// Shorter failures are nobody's business, and start afresh each time.
	for range 3 {
		tracker.set(func(f *fakeTracker) { f.status = 500 })
		check(watchSilence / 2)
		check(watchSilence / 3)
		tracker.set(func(f *fakeTracker) { f.status = 0 })
		check(time.Hour)
	}

	// The indexer can go, too.
	app.state.change(func(data *stateData) { data.Watch = []watchRule{{Name: "news", Query: "news", ChatID: 111}} })
	check(0)
	check(watchSilence, "⚠️ The indexer has failed for 1d: no indexer is configured; set -indexer-url and RT_INDEXER_KEY. "+
		"Until it works, nothing new comes for these watch rules: news")
}

func TestDoctorLooksAtFeeds(t *testing.T) {
	app, telegramFake, _, _ := healthy(t)
	app.feedInterval = defaultFeedInterval
	examine := func() string {
		var found checkup
		app.examineWatches(&found)
		return strings.TrimPrefix(found.report(), "🩺 ")
	}
	if got := examine(); got != "Everything looks fine.\n\n" {
		t.Errorf("without rules = %q", got)
	}
	since := app.clock().Add(-3 * time.Hour).Unix()
	rules := []watchRule{
		{Name: "tv", Query: "https://t.example/rss?key=K a", Down: since, Why: "HTTP 403 Forbidden."}, {Name: "news", Query: "news", Down: since, Why: "it is gone"},
		{Name: "films", Query: "https://t.example/rss?key=K", Down: since, Why: "HTTP 403 Forbidden."}, {Name: "works", Query: "https://t.example/rss"},
	}
	app.state.change(func(data *stateData) { data.Watch = rules })
	tv := "⚠️ The feed at t.example has failed for 3h: HTTP 403 Forbidden. Until it works, nothing new comes for these watch rules: tv, films"
	if got := examine(); got != "2 things to look at:\n\n"+tv+"\n\n⚠️ The indexer has failed for 3h: it is gone. Until it works, nothing new comes for these watch rules: news" {
		t.Errorf("without an indexer = %q", got)
	}
	app.indexer = newIndexer("http://indexer", "key") // which is looked at by itself
	if got := examine(); got != "1 thing to look at:\n\n"+tv {
		t.Errorf("with an indexer = %q", got)
	}
	app.state.change(func(data *stateData) { data.Watch = rules[3:] })
	const fine = "✅ New releases are looked for every 15m, for 1 watch rule"
	if got := examine(); got != "Everything looks fine.\n\n"+fine {
		t.Errorf("with feeds that work = %q", got)
	}
	app.indexer = nil
	if got := lastSentText(t, telegramFake, app, "doctor"); !strings.Contains(got, fine) {
		t.Errorf("doctor = %q", got)
	}
}

func base64Of(data []byte) string { return base64.StdEncoding.EncodeToString(data) }
