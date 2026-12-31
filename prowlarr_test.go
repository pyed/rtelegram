package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// A fakeProwlarr answers as Prowlarr's own API does.
type fakeProwlarr struct {
	server   *httptest.Server
	mu       sync.Mutex
	releases []string // each as JSON
	queries  []string
	fail     string        // the message of a failure, unless empty
	stall    chan struct{} // holds up searches until closed, unless nil
}

func newFakeProwlarr(t *testing.T) *fakeProwlarr {
	t.Helper()
	p := new(fakeProwlarr)
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("apikey") != indexerKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/system/status":
			io.WriteString(w, `{"appName": "Prowlarr", "instanceName": "Prowlarr", "version": "2.3.0.5236"}`)
		case "/api/v1/search":
			p.mu.Lock()
			query.Del("apikey")
			p.queries = append(p.queries, query.Encode())
			releases, fail, stall := strings.Join(p.releases, ","), p.fail, p.stall
			p.mu.Unlock()
			if stall != nil {
				<-stall
			}
			if fail != "" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"message": %q, "description": "NzbDrone.Core.Exceptions.SearchFailedException"}`, fail)
				return
			}
			fmt.Fprintf(w, "[%s\n]", releases)
		case "/3/download":
			http.Redirect(w, r, magnetFor(query.Get("link")), http.StatusMovedPermanently)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *fakeProwlarr) set(change func(*fakeProwlarr)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(p)
}

// release is one as Prowlarr writes it, from a tracker, whose page of it is
// guid. Its link leads to the magnet link of the torrent guid.
func (p *fakeProwlarr) release(title, tracker, guid string, seeders int) string {
	return fmt.Sprintf(`
  {
    "guid": "https://tracker.example/%[3]s",
    "age": 1, "ageHours": 30.5, "ageMinutes": 1830.1,
    "size": 2147483648, "files": 3, "grabs": 7,
    "indexerId": 3, "indexer": %[2]q,
    "title": %[1]q, "sortTitle": "x",
    "imdbId": 0, "publishDate": "2026-12-30T08:00:00Z",
    "downloadUrl": %[4]q,
    "magnetUrl": "http://prowlarr:9696/3/download?link=magnet",
    "infoUrl": "https://tracker.example/%[3]s",
    "indexerFlags": ["freeleech"],
    "categories": [{"id": 5000, "name": "TV", "subCategories": []}],
    "seeders": %[5]d, "leechers": 3,
    "protocol": "torrent",
    "fileName": "x.torrent"
  }`, title, tracker, guid, p.server.URL+"/3/download?apikey="+indexerKey+"&link="+url.QueryEscape(guid)+"&file=x", seeders)
}

func noProwlarr(address string) string {
	return "what answers at " + strings.TrimPrefix(address, "http://") + " is not Prowlarr; for another indexer, give the address of its Torznab endpoint"
}

func TestIndexersByTheirAddress(t *testing.T) {
	for address, want := range map[string]string{
		"http://prowlarr:9696":                              "http://prowlarr:9696/api/v1",
		"http://prowlarr:9696/":                             "http://prowlarr:9696/api/v1",
		"http://user:pw@prowlarr:9696/?a=b":                 "http://user:pw@prowlarr:9696/api/v1?a=b",
		"https://nas.example/Prowlarr/":                     "https://nas.example/Prowlarr/api/v1",
		"https://nas.example/trackers/api/v1/search":        "https://nas.example/trackers/api/v1",
		"http://prowlarr:9696/api/v1/search/":               "http://prowlarr:9696/api/v1",
		"http://prowlarr:9696/1/api":                        "",
		"https://nas.example/prowlarr/1/api":                "",
		"https://tracker.example/api/torznab":               "",
		"http://nas:9117/api/v2.0/indexers/all/results/api": "",
		"http://%zz": "",
	} {
		got := newIndexer(address, "key")
		if got.prowlarr != (want != "") || got.endpoint != address && got.endpoint != want || got.key != "key" {
			t.Errorf("%s is %+v, want %s", address, got, want)
		}
	}
}

func TestProwlarrAsksAllItsTrackers(t *testing.T) {
	prowlarr := newFakeProwlarr(t)
	ix := newIndexer(prowlarr.server.URL+"?a=b", indexerKey)
	magnet := `{"title": "Magnet", "magnetUrl": "http://x/3/download?link=m", "protocol": "torrent", "indexer": "Two", "infoHash": "` + hashOf("m") + `"}`
	prowlarr.set(func(p *fakeProwlarr) {
		p.releases = []string{p.release("Some.Show", "One", "1", 12), magnet, `{"title": "Usenet's", "downloadUrl": "http://x", "protocol": "usenet"}`,
			`{"title": "No link", "protocol": "torrent"}`, `{"downloadUrl": "http://x/untitled", "protocol": "torrent"}`,
			`{"title": "Odd size", "downloadUrl": "http://x/odd", "protocol": "torrent", "size": -1, "seeders": 0}`}
	})
	results, err := ix.search(context.Background(), "some show & more")
	want := []searchResult{
		{Title: "Some.Show", Indexer: "One", Size: 2 << 30, Seeders: 12, GUID: "https://tracker.example/1", Link: prowlarr.server.URL + "/3/download?apikey=" + indexerKey + "&link=1&file=x"},
		{Title: "Magnet", Indexer: "Two", Seeders: unknownSeeders, Link: "http://x/3/download?link=m", InfoHash: hashOf("m")},
		{Title: "Odd size", Link: "http://x/odd"},
	}
	if err != nil || !slices.Equal(results, want) {
		t.Errorf("results = %+v, %v\nwant %+v", results, err, want)
	}
	if got := prowlarr.queries; !slices.Equal(got, []string{"a=b&indexerIds=-2&query=some+show+%26+more&type=search"}) {
		t.Errorf("asked %q", got)
	}

	for want, change := range map[string]func(*fakeProwlarr){
		"indexer: HTTP 400 Bad Request: Search failed due to all selected indexers being unavailable": func(p *fakeProwlarr) {
			p.fail = "Search failed due to all selected indexers being unavailable"
		},
		noProwlarr(prowlarr.server.URL): func(p *fakeProwlarr) { p.fail, p.releases = "", []string{"<html>"} },
	} {
		prowlarr.set(change)
		if _, err := ix.search(context.Background(), "x"); err == nil || err.Error() != want {
			t.Errorf("failed with %v, want %s", err, want)
		}
	}
	if _, err := newIndexer(prowlarr.server.URL, "wrong").search(context.Background(), "x"); err == nil || err.Error() != "indexer: HTTP 401 Unauthorized" {
		t.Errorf("with a wrong key: %v", err)
	}
}

// Asking all of the trackers can take a while, which the chat sees.
func TestFindShowsThatItSearches(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	prowlarr := newFakeProwlarr(t)
	app.indexer, app.typingDelay = newIndexer(prowlarr.server.URL, indexerKey), 20*time.Millisecond
	actions := func() int {
		telegramFake.mu.Lock()
		defer telegramFake.mu.Unlock()
		return telegramFake.chatActions
	}
	stall := make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	defer release()
	prowlarr.set(func(p *fakeProwlarr) {
		p.stall, p.releases = stall, []string{p.release("Few", "One", "1", 1), p.release("Many", "Two", "2", 9)}
	})
	command(app, "find some show")
	for deadline := time.Now().Add(5 * time.Second); actions() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the bot does not show that it is at work")
		}
	}
	release()
	app.wg.Wait()
	if got := nextSent(t, telegramFake).text; !strings.Contains(got, "1. Many\n2.0 GiB, 9 seeders, Two\n2. Few\n2.0 GiB, 1 seeder, One") {
		t.Errorf("find = %q", got)
	}
	if actions() != 1 {
		t.Errorf("the bot showed itself typing %d times", actions())
	}
}

// Trackers have the same releases. A rule adds each once, from the tracker where
// it has the most seeders, and one that is there already not again when another
// tracker gets it.
func TestWatchAddsWhatSeveralTrackersHaveOnce(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	prowlarr := newFakeProwlarr(t)
	app.indexer = newIndexer(prowlarr.server.URL, indexerKey)
	var names []string
	for _, tracker := range []string{"One", "Two", "Three"} {
		for _, what := range []string{"old", "first", "new", "again", "fails", "few"} {
			names = append(names, what+"-"+tracker)
		}
	}
	loadByName(rtorrentFake, names...)
	list := func(releases ...string) {
		prowlarr.set(func(p *fakeProwlarr) { p.releases = append(releases, p.releases...) })
	}
	check := func(when string, want ...string) {
		t.Helper()
		if got := added(t, app, telegramFake); !slices.Equal(got, want) {
			t.Errorf("%s: added %q, want %q", when, got, want)
		}
	}
	list(prowlarr.release("Old.Show.S01E01", "One", "old-One", 5))
	lastSentText(t, telegramFake, app, "watch add show show")
	list(prowlarr.release("Old Show S01E01", "Two", "old-Two", 50), prowlarr.release("First.Show.S01E00", "One", "first-One", 1))
	check("a second tracker gets an old one", "first-One")

	list(prowlarr.release("New.Show.S01E02", "One", "new-One", 3), prowlarr.release("New.Show.S01E02", "Two", "new-Two", 7), prowlarr.release("New Show S01E02", "Three", "new-Three", 5))
	check("three have a new one", "new-Two")
	check("still")

	// What one tracker has twice by one name is not the same, as of something
	// that is made anew each day.
	list(prowlarr.release("Daily.Build", "One", "again-One", 3))
	check("a daily one", "again-One")
	list(prowlarr.release("Daily.Build", "One", "again-Three", 3))
	check("the next day's", "again-Three")
	list(prowlarr.release("Daily.Build", "Two", "again-Two", 3))
	check("another tracker's")

	// The next tracker's is taken when the first one's cannot be.
	list(prowlarr.release("Fails", "One", "missing", 9), prowlarr.release("Fails", "Two", "fails-Two", 1))
	prowlarr.set(func(p *fakeProwlarr) {
		p.releases[0] = strings.Replace(p.releases[0], "/3/download", "/4/download", 1)
	})
	check("one that cannot be had", "fails-Two")
	check("still that one")

	// Ones that failed do not keep others from their turn, whatever their
	// seeders.
	var broken []string
	for i := range maxWatchAddsPerCheck {
		broken = append(broken, strings.Replace(prowlarr.release(fmt.Sprintf("Broken %d", i), "One", fmt.Sprint("broken", i), 99), "/3/download", "/4/download", 1))
	}
	list(broken...)
	check("ones that fail")
	list(prowlarr.release("Few", "One", "few-One", 1))
	check("another one", "few-One")
}

// After -indexer-url changed, all that the new indexer has would look new.
func TestWatchSkipsWhatAnotherIndexerHas(t *testing.T) {
	app, telegramFake, rtorrentFake, ix, logs := watchApp(t, "a", "b", "c", "d", "e")
	ix.setItems("show", torznabItem("a", magnetFor("a"), 1, 1))
	lastSentText(t, telegramFake, app, "watch add show show")
	tracker := newFakeTracker(t)
	tracker.list("x")
	lastSentText(t, telegramFake, app, "watch add feed "+tracker.address())
	check := func(when, want string) {
		t.Helper()
		if got := strings.Join(added(t, app, telegramFake), " "); got != want {
			t.Errorf("%s: added %q, want %q", when, got, want)
		}
	}
	prowlarr := newFakeProwlarr(t)
	prowlarr.set(func(p *fakeProwlarr) { p.releases = []string{p.release("B", "One", "b", 1)} })
	app.indexer = newIndexer(prowlarr.server.URL, indexerKey)
	check("another indexer", "")
	if got := logs.String(); got != "[INFO] watch show: the indexer is another one now, so what it has already is skipped\n" {
		t.Errorf("log = %q", got)
	}
	prowlarr.set(func(p *fakeProwlarr) { p.releases = append(p.releases, p.release("C", "One", "c", 1)) })
	check("a new one of it", "c")

	// Rules from before 3.3.0 do not say which indexer theirs was. That it was
	// not Prowlarr itself is certain, and that it was another one is not.
	older := func() {
		app.state.change(func(data *stateData) { data.Watch[0].Indexer = "" })
	}
	older()
	prowlarr.set(func(p *fakeProwlarr) { p.releases = append(p.releases, p.release("D", "One", "d", 1)) })
	check("an older rule at Prowlarr", "")
	older()
	app.indexer = newIndexer(ix.server.URL+"/api", indexerKey)
	ix.setItems("show", torznabItem("a", magnetFor("a"), 1, 1), torznabItem("e", magnetFor("e"), 1, 1))
	check("an older rule", "e")
	app.state.read(func(data *stateData) {
		if at := data.Watch[0].Indexer; at != "/api" || data.Watch[1].Indexer != "" {
			t.Errorf("the rules are for %q and %q", at, data.Watch[1].Indexer)
		}
	})

	// One that moved is the same.
	moved := *app.indexer
	moved.endpoint = strings.Replace(moved.endpoint, "127.0.0.1", "localhost", 1)
	app.indexer = &moved
	ix.setItems("show", torznabItem("b", magnetFor("b"), 1, 1))
	check("the same at another address", "")
	if rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = rtapi.Torrents{} }); strings.Count(logs.String(), "another one") != 2 {
		t.Errorf("log = %q", logs)
	}
}

// A rule remembers of what there is only what it could want, as when it gets
// more seeders. The rest would fill the state file: a search lists hundreds.
func TestWatchRemembersWhatItCouldWant(t *testing.T) {
	app, telegramFake, _, ix, _ := watchApp(t, "few")
	few := torznabItem("Show few", magnetFor("few"), 1<<30, 1)
	ix.setItems("show", few, torznabItem("Show large", magnetFor("large"), 9<<30, 50), torznabItem("Show CAM", magnetFor("cam"), 1<<30, 50),
		torznabItem("Show Few", magnetFor("other"), 1<<30, 50))
	lastSentText(t, telegramFake, app, "watch add show show seeds=5 max=4G not=cam")
	if got := onlyRule(t, app).Seen; !slices.Equal(got, []string{hashOf("few"), "name:show few|TestIndexer", hashOf("other")}) {
		t.Errorf("remembers %q", got)
	}
	ix.setItems("show", strings.Replace(few, `value="1"`, `value="50"`, 1))
	if got := checkWatchesOnce(app, telegramFake); len(got) != 0 {
		t.Errorf("then: %q", got)
	}
}
