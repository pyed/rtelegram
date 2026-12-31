package main

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// filterNow is when filterTorrentsOf's torrents are looked at.
var filterNow = time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC)

// libraryToFilter holds a torrent of each kind a filter tells apart.
func libraryToFilter() rtapi.Torrents {
	ago := func(d time.Duration) uint64 { return uint64(filterNow.Add(-d).Unix()) }
	hash := func(c string) string { return strings.Repeat(c, 40) }
	torrents := rtapi.Torrents{
		{Name: "Big.Bunny 1080p", Hash: hash("A"), State: rtapi.Seeding, Size: 10 << 30, Completed: 10 << 30, Ratio: 2.5, UpTotal: 25 << 30, UpRate: 1 << 20,
			Label: "Movies", Started: ago(41 * oneDay), Finished: ago(40 * oneDay), Directory: "/downloads/films/Big.Bunny", MultiFile: true, Private: true, TrackerCount: 1,
			Tracker: &url.URL{Scheme: "https", Host: "tracker.example.org"}},
		// It has a fourth of its size, and four times that much uploaded.
		{Name: "Some Show", Hash: hash("B"), State: rtapi.Leeching, Size: 4 << 30, Completed: 1 << 30, Left: 3 << 30, Ratio: 4, UpTotal: 4 << 30, DownRate: 5 << 20,
			Label: "TV%20Shows", Started: ago(2 * time.Hour), Directory: "/downloads/tv", Tracker: &url.URL{Scheme: "https", Host: "other.net"}},
		{Name: "partial", Hash: hash("C"), State: rtapi.Leeching, Partial: true, Size: 8 << 30, Completed: 2 << 30, Ratio: 0.5, UpTotal: 1 << 30,
			Started: ago(12 * oneDay), Finished: ago(10 * oneDay)},
		{Name: "halted", Hash: hash("D"), State: rtapi.Stopped, Size: 1 << 30, Left: 1 << 30, Age: ago(100 * oneDay)},
		{Name: "done", Hash: hash("E"), State: rtapi.Complete, Size: 1 << 30, Completed: 1 << 30, Started: ago(401 * oneDay), Finished: ago(400 * oneDay)},
		{Name: "gone 2160p", Hash: hash("F"), State: rtapi.Error, Size: 3 << 30, Completed: 3 << 30, Private: true, TrackerCount: 1,
			Message: `Tracker: [Failure reason "Unregistered torrent"]`, Started: ago(5 * oneDay), Finished: ago(5 * oneDay)},
		{Name: "check -x size>1G", Hash: hash("1"), State: rtapi.Hashing},
	}
	for _, torrent := range torrents {
		torrent.Active = torrent.State == rtapi.Seeding || torrent.State == rtapi.Leeching || torrent.State == rtapi.Error
	}
	return torrents
}

func shortNames(torrents rtapi.Torrents) string {
	names := make([]string, len(torrents))
	for i, torrent := range torrents {
		names[i], _, _ = strings.Cut(torrent.Name, " ")
	}
	return strings.Join(names, " ")
}

func TestFiltersChooseTorrents(t *testing.T) {
	app, _, _ := buttonApp(t, libraryToFilter())
	app.now = func() time.Time { return filterNow }
	for query, want := range map[string]string{
		// Words of the name, whatever their case, all of which must be there.
		"bunny":             "Big.Bunny",
		"BUNNY 1080P":       "Big.Bunny",
		"bunny 2160p":       "",
		"1080p|2160p":       "Big.Bunny gone",
		"-bunny -o":         "partial halted check",
		`"some show"`:       "Some",
		`“some show”`:       "Some",
		`-"some show" -one`: "Big.Bunny partial halted check",
		// Quotes make a word of anything.
		`"-x"`:        "check",
		`-"-x" -"n"`:  "Some partial halted",
		`"size>1g"`:   "check",
		`-"size>1G"`:  "Big.Bunny Some partial halted done gone",
		`x "size>1G"`: "check",

		"label:movies":                "Big.Bunny",
		`label:"tv shows"`:            "Some",
		`label:movies|"tv shows"`:     "Big.Bunny Some",
		`-label:movies|"tv shows" -c`: "partial halted done gone",
		"label:mov":                   "",
		"label:- is:finished":         "partial done gone",
		"label:none is:finished":      "partial done gone",
		"tracker:example":             "Big.Bunny",
		"tracker:EXAMPLE|other.net":   "Big.Bunny Some",
		"folder:/films":               "Big.Bunny",
		"folder:big.bunny":            "", // its own folder is not where it was added
		"message:unregistered":        "gone",

		"is:downloading":          "Some",
		"is:seeding":              "Big.Bunny partial",
		"is:complete":             "done",
		"is:stopped":              "halted done",
		"is:checking":             "check",
		"is:error":                "gone",
		"is:active":               "Big.Bunny Some",
		"is:unregistered":         "gone",
		"is:private":              "Big.Bunny gone",
		"is:finished":             "Big.Bunny partial done gone",
		"is:unfinished":           "Some halted check",
		"state:Error|Complete":    "done gone",
		"-is:finished is:stopped": "halted",

		"ratio>2":             "Big.Bunny", // Some Show uploaded its size once, whatever rTorrent divides by
		"ratio>=1":            "Big.Bunny Some",
		"ratio=2.5":           "Big.Bunny",
		"ratio<1 ratio>0":     "partial",
		"size>5G":             "Big.Bunny partial",
		"size>=4g size<=8GiB": "Some partial",
		"size<1G":             "", // a size that is not known is not small
		"left>2G":             "Some",
		"uploaded>3G":         "Big.Bunny Some",
		"upspeed>0":           "Big.Bunny",
		"downspeed>=5M":       "Some",
		"age>30d":             "Big.Bunny halted done",
		"age<3h":              "Some",
		"seeded>30d":          "Big.Bunny done",
		"seeded>1y":           "done",
		"seeded<2w":           "partial gone",
		// What is not known chooses a torrent neither way.
		"-seeded>1d":       "",
		"-seeded<20d":      "Big.Bunny done",
		"-size>5G":         "Some halted done gone",
		"-folder:/films":   "Some",
		"-age<3h -age>30d": "partial gone",
		"seeded>9.5d":      "Big.Bunny partial done",

		"sort:name is:finished":          "Big.Bunny done gone partial",
		"sort:-size limit:3":             "Big.Bunny partial Some",
		"sort:age":                       "check done halted Big.Bunny partial gone Some",
		"sort:-ratio limit:1 is:seeding": "Big.Bunny",
		"limit:2":                        "Big.Bunny Some",
	} {
		filter, err := parseFilter(query)
		if err != nil {
			t.Errorf("%s: %v", query, err)
			continue
		}
		if got := shortNames(filter.apply(libraryToFilter(), filterNow)); got != want {
			t.Errorf("%s chose %q, want %q", query, got, want)
		}
		// So it does of torrents listed with no more than it asks for, and so
		// does a search.
		options := rtapi.ListOptions{Trackers: filter.trackers, Fields: filter.fields}
		if filter.where != nil {
			options.Where = *filter.where
		}
		few, err := app.rtorrent.List(options)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := hashesOf(filter.apply(few, filterNow)), hashesOf(filter.apply(libraryToFilter(), filterNow)); !slices.Equal(got, want) {
			t.Errorf("%s chose %q of torrents listed with what it asks for, want %q", query, got, want)
		}
		found, _, err := app.listTorrents(context.Background(), 111, listSpec{kind: "search", query: query}, 0)
		if got := shortNames(found); err != nil || got != want {
			t.Errorf("a search for %s found %q, %v, want %q", query, got, err, want)
		}
	}
}

// Of the terms that rTorrent can judge, one that every torrent chosen meets
// is left to it.
func TestFiltersHaveRTorrentChoose(t *testing.T) {
	for query, want := range map[string]*rtapi.Condition{
		"is:error":               &rtapi.MayHaveError,
		"is:downloading":         &rtapi.IsDownloading,
		"is:checking":            &rtapi.IsChecking,
		"is:active":              &rtapi.IsTransferring,
		"is:stopped":             &rtapi.IsInactive,
		"is:complete":            &rtapi.IsInactive,
		"is:unregistered":        &rtapi.MayHaveError,
		"message:timeout":        &rtapi.HasMessage,
		"is:stopped|complete":    &rtapi.IsInactive,
		"is:error|unregistered":  &rtapi.MayHaveError,
		"bunny size>1G is:error": &rtapi.MayHaveError,
		"is:error is:active":     &rtapi.MayHaveError,
		// These hold for torrents that rTorrent would leave out.
		"is:error|active":      nil,
		"is:seeding|error":     nil,
		"is:error|seeding":     nil,
		"-is:error":            nil,
		"-message:timeout":     nil,
		"message:timeout|":     nil,
		"is:seeding":           nil,
		"is:finished":          nil,
		"bunny label:x":        nil,
		"bunny -is:error":      nil,
		"-is:error is:active":  &rtapi.IsTransferring,
		"sort:name limit:3":    nil,
		"tracker:x is:active":  &rtapi.IsTransferring,
		"ratio>1 is:checking":  &rtapi.IsChecking,
		"is:private is:active": &rtapi.IsTransferring,
	} {
		filter, err := parseFilter(query)
		if err != nil {
			t.Errorf("%s: %v", query, err)
			continue
		}
		if filter.where != want {
			t.Errorf("%s leaves %+v to rTorrent, want %+v", query, filter.where, want)
		}
	}
}

// Lists ask rTorrent for all that they show, whichever way they ask.
func TestListsAskForAllTheyShow(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, libraryToFilter())
	app.now = func() time.Time { return filterNow }
	all, err := app.rtorrent.List(rtapi.ListOptions{Trackers: true})
	if err != nil {
		t.Fatal(err)
	}
	for name, kind := range listKinds {
		spec := listSpec{kind: name, count: 3, query: map[string]string{"search": "size>1", "label": "movies", "tracker": "other.net"}[name]}
		filter, err := kind.filter(spec)
		if err != nil {
			t.Fatal(err)
		}
		torrents, prefixes, err := app.listTorrents(context.Background(), 111, spec, 0)
		if err != nil || len(torrents) == 0 {
			t.Errorf("%s lists %d torrents, %v", name, len(torrents), err)
			continue
		}
		got, gotButtons, _ := app.renderList(spec, torrents, prefixes, 0)
		want, wantButtons, _ := app.renderList(spec, filter.apply(all, filterNow), hashPrefixes(all), 0)
		if got != want || fmt.Sprint(gotButtons) != fmt.Sprint(wantButtons) {
			t.Errorf("%s shows %q %v\nwant %q %v", name, got, gotButtons, want, wantButtons)
		}
	}

	// Of a few torrents head and tail ask one by one, and of many in a list.
	for sorting := range sortings {
		lastSentText(t, telegramFake, app, "sort "+sorting)
		for _, command := range []string{"head", "tail"} {
			few, many := lastSentText(t, telegramFake, app, command+" 7"), lastSentText(t, telegramFake, app, command+" 100")
			if few != many || strings.Count(few, "<") != len(all) {
				t.Errorf("by %s, %s 7 = %q\n%s 100 = %q", sorting, command, few, command, many)
			}
		}
	}
	if got := lastSentText(t, telegramFake, app, "head 2"); !strings.HasPrefix(got, "<") || strings.Count(got, "<") != 2 {
		t.Errorf("head 2 = %q", got)
	}
}

// A mistake is an error that says what to write, never a filter that chooses
// other torrents than were meant.
func TestFiltersRefuseMistakes(t *testing.T) {
	for query, want := range map[string]string{
		"":               "give something to look for: words of the name, label:NAME",
		"   ":            "give something to look for",
		"lable:keep":     `"lable:keep" is not a term; put quotes around it to look for it in names`,
		"x -lable:keep":  `"lable:keep" is not a term`,
		"label:":         `"label:" is not a term`,
		"16:9":           `"16:9" is not a term`,
		"rate>2":         `"rate>2" is not a term`,
		"is:happy":       "is:happy: a torrent is active, checking, complete, downloading, error, finished, private, seeding, stopped, unfinished, unregistered",
		"is:error|happy": "is:happy: a torrent is",
		"is:error|":      "is:: a torrent is",
		"ratio>much":     "ratio>much: not a number such as 1.5",
		"ratio>-1":       "ratio>-1: not a number",
		"ratio>NaN":      "ratio>NaN: not a number",
		"ratio>Inf":      "ratio>Inf: not a number",
		"ratio>":         "ratio>: not a number",
		"size>big":       "size>big: sizes look like 500K, 5M, or 1.5G",
		"age>30":         "age>30: lengths of time look like 12h, 30d, 2w, or 1y",
		"age>d":          "age>d: lengths of time look like",
		"age>":           "age>: lengths of time look like",
		"seeded>1e300y":  "seeded>1e300y: lengths of time look like",
		"sort:color":     "sort:color: sort by age, downrate, name, ratio, size, upload, uprate, with - before it for the largest first",
		"limit:0":        "limit:0: give a number of torrents",
		"limit:all":      "limit:all: give a number of torrents",
	} {
		if _, err := parseFilter(query); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: %v, want %q", query, err, want)
		}
	}
}

// A time a little ahead is a clock that differs by that much; one far ahead
// is wrong, and so is 0, and says nothing.
func TestSince(t *testing.T) {
	for ahead, want := range map[time.Duration]float64{-2 * time.Hour: 7200, 0: 0, 30 * time.Minute: 0, 2 * time.Hour: -1, 400 * oneDay: -1} {
		seconds, known := since(uint64(filterNow.Add(ahead).Unix()), filterNow)
		if known != (want >= 0) || known && seconds != want {
			t.Errorf("%s ahead = %v seconds ago, %t", ahead, seconds, known)
		}
	}
	if _, known := since(0, filterNow); known {
		t.Error("no time is a time")
	}
}

func TestParseSpan(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"90m": 90 * time.Minute, "12h": 12 * time.Hour, "30d": 30 * oneDay, "2w": 14 * oneDay, "1y": 365 * oneDay, "1.5D": 36 * time.Hour, "0d": 0,
	} {
		if got, err := parseSpan(text); err != nil || got != want {
			t.Errorf("parseSpan(%q) = %s, %v, want %s", text, got, err, want)
		}
	}
}

func TestSplitQuoted(t *testing.T) {
	for text, want := range map[string][]string{
		"a  b\tc\nd":            {"a", "b", "c", "d"},
		`a "b c" d`:             {"a", "b c", "d"},
		`l="tv shows" x`:        {"l=tv shows", "x"},
		`"a"b "" "unclosed one`: {"ab", "", "unclosed one"},
		`“curly quotes”`:        {"curly quotes"},
		"":                      nil,
	} {
		got := quotedFields(text)
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") || len(got) != len(want) {
			t.Errorf("quotedFields(%q) = %q, want %q", text, got, want)
		}
	}
}

// A search asks rTorrent only for what its terms need, and ☰ acts on what it
// shows.
func TestSearchTakesFilters(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, libraryToFilter())
	app.now = func() time.Time { return filterNow }
	labels := func() int { return len(rtorrentFake.requestsContaining("d.custom1=")) }
	trackers := func() int { return len(rtorrentFake.trackerCalls()) }

	if got := lastSentText(t, telegramFake, app, "search BIG ratio>2"); got != "<aaa> Big.Bunny 1080p\n" {
		t.Errorf("search BIG ratio>2 = %q", got)
	}
	if labels() != 0 || trackers() != 0 {
		t.Errorf("a search by name and ratio asked for %d labels and %d trackers", labels(), trackers())
	}
	if got := lastSentText(t, telegramFake, app, `search label:"tv shows"`); got != "<bbb> Some Show\n" {
		t.Errorf("search by label = %q", got)
	}
	if labels() != 1 || trackers() != 0 {
		t.Errorf("a search by label asked for %d lists with labels and %d trackers", labels(), trackers())
	}
	if got := lastSentText(t, telegramFake, app, "search tracker:other.net"); got != "<bbb> Some Show\n" || trackers() != 7 {
		t.Errorf("search by tracker = %q, with %d trackers fetched", got, trackers())
	}
	if got := lastSentText(t, telegramFake, app, "search age>300d"); got != "<eee> done\n" {
		t.Errorf("search by age = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "search sort:-age limit:1"); got != "<bbb> Some Show\n" {
		t.Errorf("the newest torrent = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "search is:happy"); !strings.HasPrefix(got, "search: is:happy: a torrent is ") {
		t.Errorf("search is:happy = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "search label:none size>100G"); got != "No matches" {
		t.Errorf("search without matches = %q", got)
	}

	command(app, "search is:finished -label:movies sort:-size")
	list := nextSent(t, telegramFake)
	if list.text != "<ccc> partial\n<fff> gone 2160p\n<eee> done\n" {
		t.Fatalf("sorted search = %q", list.text)
	}
	press(app, master, list.messageID, "bk")
	press(app, master, list.messageID, "ba:"+bulkStop)
	if ask := lastEdit(t, telegramFake); !strings.HasPrefix(ask.text, "Stop 3 torrents matching is:finished -label:movies sort:-size?") {
		t.Fatalf("confirmation = %q", ask.text)
	}
	press(app, master, list.messageID, "bc")
	app.wg.Wait()
	if stopped := strings.Join(hashesCalled(rtorrentFake, "d.stop"), ""); stopped != "CFE" {
		t.Errorf("stopped %q", stopped)
	}
}

// While data is missing, a ratio counts against the whole size: rTorrent
// divides by what a torrent has so far, which makes any ratio of one that is
// checked, or barely begun, as large as can be.
func TestSeedRatioOfIncompleteTorrents(t *testing.T) {
	for _, test := range []struct {
		torrent rtapi.Torrent
		want    float64
	}{
		{rtapi.Torrent{Size: 100, Completed: 100, UpTotal: 300, Ratio: 3}, 3},
		{rtapi.Torrent{Size: 100, Completed: 1, UpTotal: 300, Ratio: 300}, 3},
		{rtapi.Torrent{Size: 100, Completed: 0, UpTotal: 50, Ratio: 0}, 0.5},
		{rtapi.Torrent{Size: 100, Completed: 25, Partial: true, UpTotal: 50, Ratio: 2}, 2},
		{rtapi.Torrent{Ratio: 1}, 1},
	} {
		if got := seedRatio(&test.torrent); math.Abs(got-test.want) > 1e-9 {
			t.Errorf("seedRatio(%+v) = %v, want %v", test.torrent, got, test.want)
		}
	}
}
