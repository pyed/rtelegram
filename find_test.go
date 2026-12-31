package main

import (
	"context"
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pyed/rtapi"
)

const indexerKey = "INDEXERKEY123"

// fakeIndexer is a Torznab endpoint at /api that requires indexerKey, and
// serves .torrent downloads at /dl/NAME, with /dl/redirect sending a magnet.
type fakeIndexer struct {
	server  *httptest.Server
	mu      sync.Mutex
	items   map[string][]string // query → item XML
	queries []string
}

func newFakeIndexer(t *testing.T) *fakeIndexer {
	t.Helper()
	ix := &fakeIndexer{items: make(map[string][]string)}
	ix.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("apikey") != indexerKey {
			io.WriteString(w, `<?xml version="1.0"?><error code="100" description="Invalid API Key `+r.URL.Query().Get("apikey")+`"/>`)
			return
		}
		switch {
		case r.URL.Path == "/api" && r.URL.Query().Get("t") == "caps":
			io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><caps><server title="Prowlarr"/><searching><search available="yes" supportedParams="q"/></searching></caps>`)
		case r.URL.Path == "/api":
			ix.mu.Lock()
			query := r.URL.Query().Get("q")
			ix.queries = append(ix.queries, r.URL.Query().Get("t")+":"+query)
			items := strings.Join(ix.items[query], "")
			ix.mu.Unlock()
			fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel>%s</channel></rss>`, items)
		case r.URL.Path == "/dl/redirect":
			http.Redirect(w, r, magnetFor("redirected"), http.StatusFound)
		case r.URL.Path == "/dl/file":
			io.WriteString(w, "d4:infod4:name4:testee")
		case r.URL.Path == "/dl/large":
			// As much as a .torrent file may have, and a byte more when asked.
			w.Write(make([]byte, maxTorrentFileSize))
			io.WriteString(w, r.URL.Query().Get("more"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ix.server.Close)
	return ix
}

func (ix *fakeIndexer) setItems(query string, items ...string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.items[query] = items
}

func (ix *fakeIndexer) download(name string) string {
	return ix.server.URL + "/dl/" + name + "?apikey=" + indexerKey
}

// hashOf derives a stable info-hash from a name.
func hashOf(name string) string {
	sum := sha1.Sum([]byte(name))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// base32Of is an info-hash the other way magnet links can have it.
func base32Of(hash string) string {
	raw, err := hex.DecodeString(hash)
	if err != nil {
		panic(err)
	}
	return base32.StdEncoding.EncodeToString(raw)
}

func magnetFor(name string) string {
	return "magnet:?xt=urn:btih:" + hashOf(name) + "&dn=" + url.QueryEscape(name)
}

func torznabItem(title, link string, size uint64, seeders int) string {
	return fmt.Sprintf(`<item><title>%s</title><guid>guid-%s</guid><link>%s</link><size>%d</size>`+
		`<prowlarrindexer id="1">TestIndexer</prowlarrindexer>`+
		`<torznab:attr name="seeders" value="%d"/></item>`, html.EscapeString(title), html.EscapeString(title), html.EscapeString(link), size, seeders)
}

// loadByName makes the fake rTorrent load a torrent for any magnet made by
// magnetFor, and for the /dl/file download.
func loadByName(rtorrentFake *fakeRtorrent, names ...string) {
	fileHash := sha1.Sum([]byte("d4:name4:teste"))
	rtorrentFake.onLoad(func(body string) *rtapi.Torrent {
		if strings.Contains(body, "load.raw") {
			return &rtapi.Torrent{Name: "downloaded file", Hash: strings.ToUpper(hex.EncodeToString(fileHash[:]))}
		}
		for _, name := range names {
			if body := strings.ToUpper(body); strings.Contains(body, hashOf(name)) || strings.Contains(body, base32Of(hashOf(name))) {
				return &rtapi.Torrent{Name: name, Hash: hashOf(name)}
			}
		}
		return nil
	})
}

// A .torrent file from an indexer may be as large as one sent to the bot, and
// so may the answer to a search.
func TestIndexerDownloadsLargeTorrentFiles(t *testing.T) {
	ix := newFakeIndexer(t)
	client := newIndexer(ix.server.URL+"/api", indexerKey)
	large := ix.server.URL + "/dl/large?apikey=" + indexerKey
	if data, err := fetchRelease(context.Background(), nil, "indexer", large, maxTorrentFileSize); err != nil || len(data) != maxTorrentFileSize {
		t.Errorf("a file as large as may be = %d bytes, %v", len(data), err)
	}
	if _, err := fetchRelease(context.Background(), nil, "indexer", large+"&more=1", maxTorrentFileSize); err == nil || err.Error() != "indexer: its answer is larger than 16.0 MiB" {
		t.Errorf("a larger file = %v", err)
	}
	client.endpoint = ix.server.URL + "/dl/large?more=1"
	if _, err := client.search(context.Background(), "x"); err == nil || err.Error() != "indexer: its answer is larger than 16.0 MiB" {
		t.Errorf("a large answer to a search = %v", err)
	}

	app, telegramFake, _, _, _ := watchApp(t)
	app.indexer = newIndexer(ix.server.URL+"/api", indexerKey)
	err := app.grab(context.Background(), 111, "find", searchResult{Title: "large", Link: large}, rtapi.DotTorrentWithOptions{}, nil)
	if err == nil || strings.Contains(err.Error(), "larger than") {
		t.Errorf("adding 16 MiB of zeroes = %v %q", err, drain(telegramFake))
	}
}

func TestIndexerSearchParsesTorznab(t *testing.T) {
	ix := newFakeIndexer(t)
	ix.setItems("ubuntu",
		torznabItem("Ubuntu 24.04", ix.download("file"), 6<<30, 120),
		`<item><title>Enclosure only</title><enclosure url="https://example.org/e.torrent" length="2147483648"/></item>`,
		`<item><title>Magnet attr</title><link>https://example.org/m.torrent</link>`+
			`<torznab:attr name="magneturl" value="magnet:?xt=urn:btih:`+hashOf("m")+`"/><torznab:attr name="infohash" value="`+hashOf("m")+`"/></item>`,
		`<item><title>No link</title></item>`,
	)
	results, err := newIndexer(ix.server.URL+"/api", indexerKey).search(context.Background(), "ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("results = %+v", results)
	}
	if r := results[0]; r.Title != "Ubuntu 24.04" || r.Size != 6<<30 || r.Seeders != 120 || r.Indexer != "TestIndexer" || r.GUID != "guid-Ubuntu 24.04" {
		t.Fatalf("first result = %+v", r)
	}
	if r := results[1]; r.Link != "https://example.org/e.torrent" || r.Size != 2<<30 || r.Seeders != unknownSeeders {
		t.Fatalf("enclosure result = %+v", r)
	}
	if r := results[2]; !strings.HasPrefix(r.Link, "magnet:") || r.key() != hashOf("m") {
		t.Fatalf("magnet result = %+v", r)
	}
	if ix.queries[0] != "search:ubuntu" {
		t.Fatalf("queries = %v", ix.queries)
	}
}

// A result whose size is missing or odd is still a result, and hides no other.
func TestIndexerSearchTakesOddSizes(t *testing.T) {
	ix := newFakeIndexer(t)
	item := func(title, rest string) string {
		return "<item><title>" + title + "</title><link>https://example.org/" + title + ".torrent</link>" + rest + "</item>"
	}
	want := map[string]uint64{}
	var items []string
	for _, test := range []struct {
		title, rest string
		size        uint64
	}{
		{"plain", "<size>2048</size>", 2048},
		{"empty", "<size></size>", 0},
		{"spaced", "<size> 2048\n</size>", 2048},
		{"units", "<size>1.5 GB</size>", 3 << 29},
		{"words", "<size>large</size>", 0},
		{"exponent", "<size>1.5e9</size>", 1500000000},
		{"negative", "<size>-1</size>", 0},
		{"huge", "<size>99999999999999999999999</size>", 0},
		{"nan", "<size>NaN</size>", 0},
		{"enclosed", `<size/><enclosure url="https://example.org/x" length="1048576"/>`, 1 << 20},
		// That of the .torrent file, as RSS has it.
		{"file", `<enclosure url="https://example.org/x.torrent" length="1048575"/>`, 0},
		{"attribute", `<torznab:attr name="size" value="8192"/>`, 8192},
		{"both", `<size>2048</size><torznab:attr name="size" value="8192"/>`, 2048},
	} {
		want[test.title] = test.size
		items = append(items, item(test.title, test.rest))
	}
	ix.setItems("x", items...)
	results, err := newIndexer(ix.server.URL+"/api", indexerKey).search(context.Background(), "x")
	if err != nil || len(results) != len(items) {
		t.Fatalf("%d results of %d, %v", len(results), len(items), err)
	}
	for _, result := range results {
		if result.Size != want[result.Title] {
			t.Errorf("%s: size %d, want %d", result.Title, result.Size, want[result.Title])
		}
	}
}

func TestIndexerErrorsHideTheKey(t *testing.T) {
	ix := newFakeIndexer(t)
	if _, err := newIndexer(ix.server.URL+"/api", "wrong").search(context.Background(), "x"); err == nil || err.Error() != "indexer: Invalid API Key [REDACTED]" {
		t.Fatalf("wrong key = %v", err)
	}
	if _, err := newIndexer(ix.server.URL+"/missing", indexerKey).search(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing endpoint = %v", err)
	}
	address := ix.server.URL + "/api"
	ix.server.Close()
	_, err := newIndexer(address, indexerKey).search(context.Background(), "x")
	if err == nil || strings.Contains(err.Error(), indexerKey) {
		t.Fatalf("connection error = %v", err)
	}
}

func TestFindShowsResultsAndAddsThem(t *testing.T) {
	ix := newFakeIndexer(t)
	ix.setItems("linux",
		torznabItem("Few seeders", magnetFor("few"), 1<<30, 3),
		torznabItem("Torrent file", ix.download("file"), 2<<30, 50),
		torznabItem("Redirects", ix.download("redirect"), 3<<30, 20),
	)
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	app.indexer = newIndexer(ix.server.URL+"/api", indexerKey)
	loadByName(rtorrentFake, "few", "redirected")

	command(app, "find linux")
	app.wg.Wait()
	results := nextSent(t, telegramFake)
	if !strings.HasPrefix(results.text, "Results for linux.") || !strings.Contains(results.text, "1. Torrent file\n2.0 GiB, 50 seeders, TestIndexer") {
		t.Fatalf("results = %q", results.text)
	}
	if got := buttonTexts(results.buttons); len(got) != 3 || !strings.HasPrefix(got[0], "1. Torrent file=fd:0") || !strings.HasPrefix(got[2], "3. Few seeders=fd:2") {
		t.Fatalf("buttons = %v", got)
	}

	for index, want := range []string{"Added: <", "Added: <", "Added: <"} {
		press(app, master, results.messageID, fmt.Sprintf("fd:%d", index))
		app.wg.Wait()
		if got := nextSent(t, telegramFake).text; !strings.HasPrefix(got, want) {
			t.Fatalf("adding result %d = %q", index, got)
		}
	}
	if raw, links := len(rtorrentFake.called("load.raw_start")), len(rtorrentFake.called("load.start_verbose")); raw != 1 || links != 2 {
		t.Fatalf("raw loads = %d, link loads = %d", raw, links)
	}
	for _, request := range rtorrentFake.requestsContaining(indexerKey) {
		t.Fatalf("the indexer key reached rTorrent: %s", request)
	}
}

func TestFindNeedsAnIndexerAndAQuery(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	if got := lastSentText(t, telegramFake, app, "find ubuntu"); got != "find: no indexer is configured; set -indexer-url and RT_INDEXER_KEY" {
		t.Fatalf("without an indexer = %q", got)
	}
	ix := newFakeIndexer(t)
	app.indexer = newIndexer(ix.server.URL+"/api", indexerKey)
	if got := lastSentText(t, telegramFake, app, "find l=tv"); got != "find: use find QUERY [l=LABEL] [d=DIR]" {
		t.Fatalf("without a query = %q", got)
	}
	command(app, "find nothing")
	app.wg.Wait()
	if got := nextSent(t, telegramFake).text; got != "find: nothing found for nothing" {
		t.Fatalf("no results = %q", got)
	}
}

func TestWatchAddsOnlyNewReleases(t *testing.T) {
	ix := newFakeIndexer(t)
	ix.setItems("show", torznabItem("Show S01E01", magnetFor("e1"), 1<<30, 9))
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	app.indexer = newIndexer(ix.server.URL+"/api", indexerKey)
	app.downloadRoot = "/downloads"
	var names []string
	for i := 1; i <= 9; i++ {
		names = append(names, fmt.Sprintf("e%d", i))
	}
	loadByName(rtorrentFake, names...)

	if got := lastSentText(t, telegramFake, app, "watch add tv show l=tv d=tv"); got != "Watching tv: show, label tv, in /downloads/tv. New releases are added as they appear. "+
		"What there is now is skipped: 1 of 1 release would do. Tap one to add it anyway.\n\n1. Show S01E01\n1.0 GiB, 9 seeders, TestIndexer" {
		t.Fatalf("watch add = %q", got)
	}
	app.checkWatches(context.Background())
	app.wg.Wait()
	if sent := drain(telegramFake); len(sent) != 0 || len(rtorrentFake.loadCalls()) != 0 {
		t.Fatalf("existing releases were added: %q", sent)
	}

	var items []string
	for _, name := range names {
		items = append(items, torznabItem("Show "+name, magnetFor(name), 1<<30, 9))
	}
	ix.setItems("show", items...)
	app.checkWatches(context.Background())
	app.wg.Wait()
	loads := rtorrentFake.loadCalls()
	if len(loads) != maxWatchAddsPerCheck {
		t.Fatalf("one check added %d releases", len(loads))
	}
	for _, load := range loads {
		if !strings.Contains(strings.Join(load, " "), `d.custom1.set="tv"`) || !strings.Contains(strings.Join(load, " "), `d.directory.set="/downloads/tv"`) {
			t.Fatalf("load without the rule's label and directory: %q", load)
		}
	}
	if sent := drain(telegramFake); len(sent) != maxWatchAddsPerCheck || !strings.HasPrefix(sent[0], "Added: <") {
		t.Fatalf("announcements = %q", sent)
	}
	app.checkWatches(context.Background())
	app.wg.Wait()
	app.checkWatches(context.Background())
	app.wg.Wait()
	if loads := len(rtorrentFake.loadCalls()); loads != len(names)-1 {
		t.Fatalf("after more checks, %d releases were added, want %d", loads, len(names)-1)
	}
}

// A search that lists more releases than a rule remembers keeps them all
// remembered: none comes back as new and is added.
func TestWatchRemembersEveryListedRelease(t *testing.T) {
	ix := newFakeIndexer(t)
	var items []string
	for i := range maxWatchSeen + 100 {
		items = append(items, torznabItem(fmt.Sprintf("Old %d", i), magnetFor(fmt.Sprintf("old%d", i)), 1<<30, 9))
	}
	ix.setItems("linux", items...)
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	app.indexer = newIndexer(ix.server.URL+"/api", indexerKey)
	loadByName(rtorrentFake, "new")
	lastSentText(t, telegramFake, app, "watch add distros linux")

	ix.setItems("linux", append([]string{torznabItem("New", magnetFor("new"), 1<<30, 9)}, items...)...)
	for range 3 {
		app.checkWatches(context.Background())
		app.wg.Wait()
	}
	if loads := rtorrentFake.loadCalls(); len(loads) != 1 || !strings.Contains(strings.Join(loads[0], " "), hashOf("new")) {
		t.Fatalf("loads = %d, want only the new release", len(loads))
	}
	app.state.read(func(data *stateData) {
		if seen := len(data.Watch[0].Seen); seen != 2*(maxWatchSeen+101) {
			t.Errorf("remembers %d marks, want %d", seen, 2*(maxWatchSeen+101))
		}
	})

	// Releases the indexer no longer lists are forgotten, oldest first.
	ix.setItems("linux", torznabItem("Newer", magnetFor("newer"), 1<<30, 9))
	app.checkWatches(context.Background())
	app.wg.Wait()
	app.state.read(func(data *stateData) {
		if seen := data.Watch[0].Seen; len(seen) != maxWatchSeen || !slices.Equal(seen[len(seen)-2:], []string{hashOf("newer"), "name:newer|TestIndexer"}) {
			t.Errorf("remembers %d marks, the last %q", len(seen), seen[len(seen)-2:])
		}
	})
}

func TestWatchListsAndDeletesRules(t *testing.T) {
	ix := newFakeIndexer(t)
	app, telegramFake, _ := buttonApp(t, nil)
	app.indexer = newIndexer(ix.server.URL+"/api", indexerKey)
	for text, want := range map[string]string{
		"watch":             "No watch rules. Add one with watch add NAME QUERY.",
		"watch add":         watchUsage,
		"watch add x l=tv":  "watch: give a search query, or the address of a feed",
		"watch del missing": "watch: no rule named missing",
	} {
		if got := lastSentText(t, telegramFake, app, text); got != want {
			t.Errorf("%s = %q, want %q", text, got, want)
		}
	}
	lastSentText(t, telegramFake, app, "watch add news some query l=news")
	if got := lastSentText(t, telegramFake, app, "watch add NEWS other"); got != "watch: a rule named NEWS already exists; watch edit NEWS changes it" {
		t.Fatalf("duplicate = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "watch"); got != "Watch rules:\nnews: some query, label news"+tapARule {
		t.Fatalf("list = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "watch del news"); got != "Stopped watching news" {
		t.Fatalf("del = %q", got)
	}
}

func TestIndexerConfig(t *testing.T) {
	env := map[string]string{"RT_TOKEN": "123:SECRET", "RT_MASTERS": "7", "RT_INDEXER_URL": "http://prowlarr:9696/1/api", "RT_INDEXER_KEY": "k"}
	getenv := func(name string) string { return env[name] }
	cfg, err := parseConfig(nil, getenv, io.Discard)
	if err != nil || cfg.indexerURL != "http://prowlarr:9696/1/api" || cfg.indexerKey != "k" || cfg.feedInterval != defaultFeedInterval {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
	for _, args := range [][]string{{"-indexer-url", "prowlarr:9696"}, {"-feed-interval", "1m"}} {
		if _, err := parseConfig(args, getenv, io.Discard); err == nil {
			t.Errorf("parseConfig(%v) succeeded", args)
		}
	}
	if got := indexerName("http://prowlarr:9696/1/api?apikey=k"); got != "prowlarr:9696/1/api" {
		t.Fatalf("indexerName = %q", got)
	}
}

// A label and a directory given with a search go to what is added from it.
func TestFindAddsWithItsOptions(t *testing.T) {
	ix := newFakeIndexer(t)
	ix.setItems("linux", torznabItem("One", magnetFor("one"), 1<<30, 3), torznabItem("Two", magnetFor("two"), 1<<30, 2))
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	app.indexer, app.downloadRoot = newIndexer(ix.server.URL+"/api", indexerKey), "/downloads"
	loadByName(rtorrentFake, "one", "two")
	command(app, `find linux l="tv shows" d=tv`)
	app.wg.Wait()
	results := nextSent(t, telegramFake)
	if !strings.HasPrefix(results.text, "Results for linux.") {
		t.Fatalf("results = %q", results.text)
	}
	press(app, master, results.messageID, "fd:0")
	app.wg.Wait()
	loads := rtorrentFake.loadCalls()
	if len(loads) != 1 || !strings.HasSuffix(strings.Join(loads[0], " "), ` d.directory.set="/downloads/tv" d.custom1.set="tv%20shows"`) {
		t.Fatalf("loads = %q", loads)
	}
	drain(telegramFake)

	// What rTorrent does not take is said.
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"load.start_verbose": true} })
	press(app, master, results.messageID, "fd:1")
	app.wg.Wait()
	if sent := drain(telegramFake); len(sent) != 1 || sent[0] != "find: rTorrent refused: refused" {
		t.Errorf("a result rTorrent refuses = %q", sent)
	}
}

// A directory outside the download root is refused before the indexer is
// asked.
func TestFindChecksItsDirectory(t *testing.T) {
	app, telegramFake, _, ix, _ := watchApp(t)
	if got := lastSentText(t, telegramFake, app, "find release d=/elsewhere"); got != "find: /elsewhere is outside the download root /downloads; set -download-root to allow it" {
		t.Errorf("find with a directory elsewhere = %q", got)
	}
	if len(ix.queries) != 0 {
		t.Errorf("asked the indexer %q", ix.queries)
	}
}

// Results keep their buttons however long the titles and the search are.
func TestFindResultsFitAMessage(t *testing.T) {
	app, telegramFake, _, ix, _ := watchApp(t)
	long := strings.TrimSpace(strings.Repeat("long ", 500))
	var items []string
	for i := range maxFindResults + 1 {
		items = append(items, torznabItem(fmt.Sprint(i, " ", long), magnetFor(fmt.Sprint(i)), 1<<40, 1000))
	}
	ix.setItems(long, items...)
	for _, text := range []string{"find " + long, "watch add long " + long + " l=" + strings.Repeat("x", 500)} {
		command(app, text)
		app.wg.Wait()
		sent := nextSent(t, telegramFake)
		if rows := buttonTexts(sent.buttons); telegramLength(sent.text) > maxTelegramMessage || len(rows) != maxFindResults || !strings.Contains(sent.text, "\n8. 7 long ") {
			t.Errorf("%s: %d units long, with %d buttons", text[:10], telegramLength(sent.text), len(rows))
		}
	}
}
