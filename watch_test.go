package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseWatchReadsOptions(t *testing.T) {
	for text, want := range map[string]watchRule{
		"some show 1080p":                    {Query: "some show 1080p"},
		`show l="tv shows" d=tv`:             {Query: "show", Label: "tv shows", Dir: "tv"},
		"show not=cam|ts not=x265,av1":       {Query: "show", Not: []string{"cam", "ts", "x265", "av1"}},
		"min=700M show max=2G":               {Query: "show", Min: 700 << 20, Max: 2 << 30},
		"show seeds=5 once":                  {Query: "show", Seeds: 5, Once: true},
		`movie ONCE Not="web dl" Min=1G`:     {Query: "movie", Once: true, Not: []string{"web dl"}, Min: 1 << 30},
		"a=b show":                           {Query: "a=b show"}, // no option, so a word to search for
		`"some show" S01E01`:                 {Query: "some show S01E01"},
		"show not= seeds=0":                  {Query: "show"},
		"show max=1G min=1G":                 {Query: "show", Min: 1 << 30, Max: 1 << 30},
		"Once Upon a Time":                   {Query: "Once Upon a Time"},
		"Once Upon a Time once":              {Query: "Once Upon a Time", Once: true},
		"show once min=1G":                   {Query: "show", Min: 1 << 30, Once: true},
		"show S01 l=tv d=/downloads/tv once": {Query: "show S01", Label: "tv", Dir: "/downloads/tv", Once: true},
	} {
		want.Name = "rule"
		got, err := parseWatch("rule", strings.Fields(text))
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s = %+v, want %+v", text, got, want)
		}
	}
	for text, want := range map[string]string{
		"once l=tv":          "give a search query",
		"seeds=2":            "give a search query",
		"show min=big":       "min=big: sizes look like 500K, 5M, or 1.5G",
		"show max=":          "max=: sizes look like",
		"show seeds=many":    "seeds=many: give a number of seeders",
		"show seeds=-1":      "seeds=-1: give a number of seeders",
		"show min=2G max=1G": "min is more than max",
	} {
		if _, err := parseWatch("rule", strings.Fields(text)); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}

func TestTitlesMatchByWholeWords(t *testing.T) {
	for _, test := range []struct {
		title, phrase string
		want          bool
	}{
		{"Some.Movie.2026.TS.x264-GRP", "ts", true},
		{"Beasts.2026.1080p", "ts", false},
		{"Some Movie WEB-DL 1080p", "web dl", true},
		{"Some Movie WEB 1080p DL", "web dl", false},
		{"Some.Movie.CAM", "cam", true},
		{"CAM Some Movie", "Cam", true},
		{"Фильм.2026.КАМ", "кам", true},
		{"Some Movie", "", false},
		{"Some Movie", "...", false},
		{"TS", "TS x264", false},
	} {
		if got := titleHas(test.title, test.phrase); got != test.want {
			t.Errorf("titleHas(%q, %q) = %v", test.title, test.phrase, got)
		}
	}
}

// watchApp has an indexer, and an rTorrent that loads the torrents names.
func watchApp(t *testing.T, names ...string) (*application, *fakeTelegram, *fakeRtorrent, *fakeIndexer, *bytes.Buffer) {
	t.Helper()
	ix := newFakeIndexer(t)
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	logs := new(bytes.Buffer)
	app.logger = log.New(logs, "", 0)
	app.indexer = newIndexer(ix.server.URL+"/api", indexerKey)
	app.httpClient = ix.server.Client()
	app.downloadRoot = "/downloads"
	loadByName(rtorrentFake, names...)
	return app, telegramFake, rtorrentFake, ix, logs
}

// checkWatchesOnce makes one check, and returns the messages it sent.
func checkWatchesOnce(app *application, telegramFake *fakeTelegram) []string {
	app.checkWatches(context.Background())
	app.wg.Wait()
	return drain(telegramFake)
}

// onlyRule is the bot's one watch rule.
func onlyRule(t *testing.T, app *application) watchRule {
	t.Helper()
	var rules []watchRule
	app.state.read(func(data *stateData) { rules = slices.Clone(data.Watch) })
	if len(rules) != 1 {
		t.Fatalf("%d watch rules, want 1", len(rules))
	}
	return rules[0]
}

func TestWatchTakesOnlyWhatItsOptionsAllow(t *testing.T) {
	app, telegramFake, rtorrentFake, ix, _ := watchApp(t, "good", "nosize", "small", "large", "lonely", "cam")
	if got := lastSentText(t, telegramFake, app, "watch add movies movie not=cam|web-dl min=1G max=4G seeds=5"); got !=
		"Watching movies: movie, not cam or web-dl, at least 1.0 GiB, at most 4.0 GiB, with 5 seeders. There are no releases now; new ones are added as they appear." {
		t.Fatalf("watch add = %q", got)
	}
	ix.setItems("movie",
		torznabItem("Movie.CAM.x264", magnetFor("cam"), 2<<30, 50),
		torznabItem("Movie WEB DL", magnetFor("cam"), 2<<30, 50),
		torznabItem("Movie small", magnetFor("small"), 1<<30-1, 50),
		torznabItem("Movie large", magnetFor("large"), 4<<30+1, 50),
		torznabItem("Movie lonely", magnetFor("lonely"), 2<<30, 4),
		torznabItem("Movie good", magnetFor("good"), 4<<30, 5),
		// Its size is not known, so it is not judged by it.
		torznabItem("Movie nosize", magnetFor("nosize"), 0, 5),
	)
	sent := checkWatchesOnce(app, telegramFake)
	if len(sent) != 2 || !strings.HasSuffix(sent[0], "> good") || !strings.HasSuffix(sent[1], "> nosize") {
		t.Fatalf("added %q, want the two the rule allows", sent)
	}
	// One that gets enough seeders later is taken then.
	ix.setItems("movie", torznabItem("Movie lonely", magnetFor("lonely"), 2<<30, 5))
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 1 || !strings.HasSuffix(sent[0], "> lonely") {
		t.Fatalf("once it had seeders: %q", sent)
	}
	if loads := len(rtorrentFake.loadCalls()); loads != 3 {
		t.Errorf("%d loads, want 3", loads)
	}
}

func TestWatchOnceEndsWithItsRelease(t *testing.T) {
	app, telegramFake, rtorrentFake, ix, _ := watchApp(t, "one", "two")
	lastSentText(t, telegramFake, app, "watch add movie some movie once")
	lastSentText(t, telegramFake, app, "watch add other else")
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 {
		t.Fatalf("with nothing new: %q", sent)
	}
	ix.setItems("some movie", torznabItem("Some Movie 1080p", magnetFor("one"), 1<<30, 9), torznabItem("Some Movie 720p", magnetFor("two"), 1<<30, 9))
	sent := checkWatchesOnce(app, telegramFake)
	if len(sent) != 2 || !strings.HasSuffix(sent[0], "> one") || sent[1] != "Stopped watching movie, which has found its release." {
		t.Fatalf("the release came: %q", sent)
	}
	if rule := onlyRule(t, app); rule.Name != "other" {
		t.Errorf("rule %s is left, want other", rule.Name)
	}
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 || len(rtorrentFake.loadCalls()) != 1 {
		t.Errorf("after it ended: %q, %d loads", sent, len(rtorrentFake.loadCalls()))
	}

	// One rTorrent has already is the release, too.
	lastSentText(t, telegramFake, app, "watch add again another once")
	ix.setItems("another", torznabItem("One", magnetFor("one"), 1<<30, 9))
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 1 || sent[0] != "Stopped watching again, which has found its release." {
		t.Errorf("a release that is loaded already: %q", sent)
	}
}

// A release whose download fails is tried again at the next checks, while
// others go first, and given up after a while, saying so.
func TestWatchTriesFailedReleasesAgain(t *testing.T) {
	app, telegramFake, rtorrentFake, ix, logs := watchApp(t, "late", "new")
	lastSentText(t, telegramFake, app, "watch add tv show")
	broken := torznabItem("Broken", ix.download("missing"), 1<<30, 9)
	ix.setItems("show", broken, broken) // one release that is listed twice has one try a check
	for try := 1; try < maxWatchTries; try++ {
		if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 {
			t.Fatalf("try %d said %q", try, sent)
		}
		if rule := onlyRule(t, app); rule.Tries["guid-Broken"] != try || len(rule.Seen) != 0 {
			t.Fatalf("after try %d: tries %v, seen %v", try, rule.Tries, rule.Seen)
		}
	}
	if lines := strings.Count(logs.String(), "[WARN] watch tv: adding Broken failed, try "); lines != maxWatchTries-1 || strings.Contains(logs.String(), indexerKey) {
		t.Errorf("logged %d tries: %s", lines, logs)
	}
	sent := checkWatchesOnce(app, telegramFake)
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "watch tv: gave up on Broken after 8 tries: ") || strings.Contains(sent[0], indexerKey) {
		t.Fatalf("the last try said %q", sent)
	}
	if rule := onlyRule(t, app); len(rule.Tries) != 0 || !slices.Equal(rule.Seen, []string{"guid-Broken"}) {
		t.Fatalf("after giving up: tries %v, seen %v", rule.Tries, rule.Seen)
	}
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 {
		t.Fatalf("after giving up, said %q", sent)
	}

	// One that comes back is added, and what failed does not hold up others.
	items := []string{}
	for i := range maxWatchAddsPerCheck {
		items = append(items, torznabItem(fmt.Sprintf("Late %d", i), ix.download("missing"), 1<<30, 9))
	}
	ix.setItems("show", items...)
	checkWatchesOnce(app, telegramFake)
	ix.setItems("show", append(items, torznabItem("New", magnetFor("new"), 1<<30, 9))...)
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 1 || !strings.HasSuffix(sent[0], "> new") {
		t.Fatalf("a new release behind failing ones: %q", sent)
	}
	items[0] = torznabItem("Late 0", magnetFor("late"), 1<<30, 9)
	ix.setItems("show", items...)
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 1 || !strings.HasSuffix(sent[0], "> late") {
		t.Fatalf("a release that works again: %q", sent)
	}
	rule := onlyRule(t, app)
	if _, waiting := rule.Tries["guid-Late 0"]; waiting || len(rule.Tries) != maxWatchAddsPerCheck-1 {
		t.Errorf("tries left = %v", rule.Tries)
	}
	// Releases the indexer no longer lists are not waited for.
	ix.setItems("show", torznabItem("Again", ix.download("missing"), 1<<30, 9))
	checkWatchesOnce(app, telegramFake)
	if rule := onlyRule(t, app); len(rule.Tries) != 1 {
		t.Errorf("tries of releases that are gone are kept: %v", rule.Tries)
	}
	if loads := len(rtorrentFake.loadCalls()); loads != 2 {
		t.Errorf("%d loads, want 2", loads)
	}
}

// An indexer that lists a release several times does not use up with it what a
// check adds.
func TestWatchCountsARepeatedReleaseOnce(t *testing.T) {
	app, telegramFake, _, ix, _ := watchApp(t, "one", "two")
	lastSentText(t, telegramFake, app, "watch add tv show")
	items := slices.Repeat([]string{torznabItem("One", magnetFor("one"), 1<<30, 9)}, maxWatchAddsPerCheck)
	ix.setItems("show", append(items, torznabItem("Two", magnetFor("two"), 1<<30, 9))...)
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 2 || !strings.HasSuffix(sent[0], "> one") || !strings.HasSuffix(sent[1], "> two") {
		t.Errorf("one check added %q, want both", sent)
	}
}

// While rTorrent is down, releases wait: neither counted as tries nor
// forgotten.
func TestWatchWaitsForRTorrent(t *testing.T) {
	app, telegramFake, rtorrentFake, ix, logs := watchApp(t, "release")
	lastSentText(t, telegramFake, app, "watch add tv show")
	ix.setItems("show", torznabItem("Release", magnetFor("release"), 1<<30, 9))
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"system.client_version": true} })
	for range maxWatchTries + 1 {
		if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 {
			t.Fatalf("while rTorrent is down: %q", sent)
		}
	}
	if rule := onlyRule(t, app); len(rule.Tries) != 0 || len(rule.Seen) != 0 {
		t.Fatalf("while rTorrent is down: tries %v, seen %v", rule.Tries, rule.Seen)
	}
	if !strings.Contains(logs.String(), "watch tv: 1 release found, but rTorrent is not answering") {
		t.Errorf("log = %q", logs)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = nil })
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 1 || !strings.HasSuffix(sent[0], "> release") {
		t.Fatalf("once rTorrent is back: %q", sent)
	}
}

// An indexer that is down is logged once, not at every check, and what
// comes meanwhile is added when it is back.
func TestWatchLogsAFailingIndexerOnce(t *testing.T) {
	app, telegramFake, _, ix, logs := watchApp(t, "release")
	lastSentText(t, telegramFake, app, "watch add tv show")
	working := app.indexer
	app.indexer = newIndexer(ix.server.URL+"/gone", indexerKey)
	for range 10 {
		if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 {
			t.Fatalf("while the indexer is down: %q", sent)
		}
	}
	if lines := strings.Count(logs.String(), "[ERROR] watch tv: "); lines != 1 {
		t.Errorf("logged the outage %d times: %s", lines, logs)
	}
	app.indexer = working
	ix.setItems("show", torznabItem("Release", magnetFor("release"), 1<<30, 9))
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 1 || !strings.HasSuffix(sent[0], "> release") {
		t.Fatalf("once the indexer is back: %q", sent)
	}
}

// Rules keep their labels as ruTorrent does, whatever is in them.
func TestWatchEncodesLabels(t *testing.T) {
	app, telegramFake, rtorrentFake, ix, _ := watchApp(t, "release")
	now := time.Now()
	app.now = func() time.Time { return now } // no second ends between adding and telling
	lastSentText(t, telegramFake, app, `watch add tv show l="tv shows" d=tv`)
	ix.setItems("show", torznabItem("Release", magnetFor("release"), 1<<30, 9))
	checkWatchesOnce(app, telegramFake)
	loads := rtorrentFake.loadCalls()
	if len(loads) != 1 || !strings.Contains(strings.Join(loads[0], " "), `d.custom1.set="tv%20shows"`) {
		t.Fatalf("loads = %q", loads)
	}
	if got := lastSentText(t, telegramFake, app, "watch"); got != "Watch rules:\ntv: show, label tv shows, in /downloads/tv\n    added 1 release, the last 0s ago"+tapARule {
		t.Errorf("watch = %q", got)
	}
}
