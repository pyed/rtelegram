package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// Fetching trackers takes a call per torrent, so only the replies that show
// them may ask for them.
func TestOnlyTrackerRepliesFetchTrackers(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	for _, text := range []string{"list", "down", "seeding", "paused", "checking", "errors", "active",
		"search deb", "latest", "count", "speed", "sort name", "unregistered", "labels", "labels -", "status", "traffic"} {
		command(app, text)
		drain(telegramFake)
	}
	app.checkEvents(context.Background(), &watcher{}, time.Now())
	app.checkDigest(context.Background(), time.Now())
	app.checkStatus(context.Background(), time.Now())
	app.wg.Wait()
	if calls := rtorrentFake.called("t.url"); len(calls) != 0 {
		t.Fatalf("lists without trackers fetched %d trackers", len(calls))
	}

	// A digest names the trackers of torrents with errors, and only those.
	command(app, "digest now")
	drain(telegramFake)
	if calls := rtorrentFake.called("t.url"); len(calls) != 1 || calls[0][0] != strings.Repeat("E", 40)+":t0" {
		t.Fatalf("digest fetched trackers %v, want only the errored torrent's", calls)
	}

	command(app, "trackers")
	if text := nextSent(t, telegramFake).text; !strings.Contains(text, "tracker.example.org: 2 torrents") {
		t.Fatalf("trackers = %q", text)
	}
	if calls := rtorrentFake.called("t.url"); len(calls) != 1+len(handlerTorrents()) {
		t.Fatalf("trackers fetched %d trackers, want one per torrent", len(calls))
	}

	command(app, "list other.net")
	if text := nextSent(t, telegramFake).text; !strings.Contains(text, "Ubuntu") || strings.Contains(text, "Debian") {
		t.Fatalf("list other.net = %q", text)
	}

	before := len(rtorrentFake.called("t.url"))
	command(app, "info bbbbbbb")
	if text := nextSent(t, telegramFake).text; !strings.Contains(text, "tracker.other.net") {
		t.Fatalf("info card = %q, want its tracker", text)
	}
	if fetched := len(rtorrentFake.called("t.url")) - before; fetched != 1 {
		t.Fatalf("info fetched %d trackers, want only its torrent's", fetched)
	}
}

// The checks that come round every half a minute to five have rTorrent describe
// the torrents that matter to them, not every torrent, most of which rest.
func TestTheChecksDescribeFewTorrents(t *testing.T) {
	const resting = 400
	torrents := statusTorrents()
	for i := range resting {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprint("resting ", i), Hash: hashOf(fmt.Sprint(i)), State: rtapi.Seeding, Finished: uint64(1000 + i), Started: 1})
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	app.stallAfter, app.lowDisk = time.Hour, 1<<30
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = 1 << 40 })
	ctx, w := context.Background(), &watcher{}
	subscribe(t, app, 111, eventCompleted, eventErrors, eventStalled, eventDisk, eventRtorrent)
	command(app, "status")
	drain(telegramFake)
	app.checkEvents(ctx, w, day(1, 10, 0))

	cost := func(check func()) (values int, trackers int) {
		calls := rtorrentFake.countCalls("t.url")
		rtorrentFake.takeListed()
		check()
		for _, count := range rtorrentFake.takeListed() {
			values += count
		}
		return values, rtorrentFake.countCalls("t.url") - calls
	}
	// Three torrents that lack something, one that finished last, and two
	// errors.
	if values, trackers := cost(func() { app.checkEvents(ctx, w, day(1, 10, 1)) }); values > 80 || trackers != 0 {
		t.Errorf("a check for notifications listed %d values, and %d trackers", values, trackers)
	}
	if values, trackers := cost(func() { app.checkStatus(ctx, day(1, 10, 1)) }); values > 50 || trackers != 0 {
		t.Errorf("a status message listed %d values, and %d trackers", values, trackers)
	}
	if values, _ := cost(func() { app.countTraffic(ctx, day(1, 10, 1)) }); values != 4*len(torrents) {
		t.Errorf("the traffic count listed %d values, want 4 of each torrent", values)
	}
	if values, _ := cost(func() { command(app, "active") }); values > 40+len(torrents) {
		t.Errorf("/active listed %d values, want the few active torrents, and the hashes", values)
	}
	if values, _ := cost(func() { command(app, "down") }); values > 40+len(torrents) {
		t.Errorf("/down listed %d values, want the few downloads, and the hashes", values)
	}
	if values, _ := cost(func() { command(app, "head 3") }); values > 3*len(torrents) {
		t.Errorf("/head 3 listed %d values, want the names and hashes", values)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[len(f.torrents)-1].State = rtapi.Complete })
	if values, _ := cost(func() { command(app, "paused") }); values > 40+len(torrents) {
		t.Errorf("/paused listed %d values, want the one that is, and the hashes", values)
	}
	// Of many torrents it asks in one list, not for each.
	names := rtorrentFake.countCalls("d.name")
	command(app, "head 300")
	if asked := rtorrentFake.countCalls("d.name") - names; asked != 0 {
		t.Errorf("/head 300 asked for the names of %d torrents one by one", asked)
	}
	// Without downloads, the space is asked for through the few that upload.
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = filterTorrents(f.torrents, func(torrent *rtapi.Torrent) bool { return torrent.State == rtapi.Seeding })
	})
	if values, _ := cost(func() { app.checkEvents(ctx, w, day(1, 10, 2)) }); values > 80 {
		t.Errorf("without downloads, a check for notifications listed %d values", values)
	}
}

// Confirming an add polls rTorrent every second, so it lists only hashes and
// then fetches the one new torrent.
func TestAddConfirmationListsOnlyHashes(t *testing.T) {
	library := make(rtapi.Torrents, 200)
	for i := range library {
		library[i] = &rtapi.Torrent{Name: fmt.Sprintf("torrent %d", i), Hash: fmt.Sprintf("%03X", i+1) + strings.Repeat("0", 37), Age: uint64(i)}
	}
	for _, source := range []string{
		"magnet:?xt=urn:btih:" + strings.Repeat("F", 40) + "&dn=New",
		"https://tracker.example/new.torrent",
	} {
		rtorrentFake, client := newFakeRtorrent(t, library...)
		added := &rtapi.Torrent{Name: "New", Hash: strings.Repeat("F", 40), Age: 1 << 40, State: rtapi.Leeching}
		telegramFake := &fakeTelegram{sent: make(chan sentMessage, 4)}
		app := &application{
			bot: newTestBot(t, telegramFake, "123:SECRET"), rtorrent: client,
			logger: log.New(io.Discard, "", 0), addTimeout: 5 * time.Second, addPollInterval: 10 * time.Millisecond,
		}
		// The torrent appears on the third look.
		go func() {
			for rtorrentFake.countCalls("d.multicall2") < 3 {
				time.Sleep(time.Millisecond)
			}
			rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = append(f.torrents, added) })
		}()
		app.add(context.Background(), 111, []string{source})
		if text := nextSent(t, telegramFake).text; text != "Added: <fff> New" {
			t.Fatalf("%s: reply = %q", source, text)
		}
		app.wg.Wait()
		polls := 0
		for _, call := range rtorrentFake.called("d.multicall2") {
			polls++
			if fields := strings.Join(call[2:], " "); fields != "d.hash=" {
				t.Fatalf("%s: listed %s, want only hashes", source, fields)
			}
		}
		if polls < 3 {
			t.Fatalf("%s: %d hash lists; the test expects the torrent to appear on the third", source, polls)
		}
		if names := rtorrentFake.called("d.name"); len(names) != 1 || names[0][0] != added.Hash {
			t.Fatalf("%s: fetched details of %v, want only the new torrent", source, names)
		}
	}
}

// A link's hash is not known in advance, so the newest torrent that appeared
// is the one reported.
func TestAddConfirmationReportsTheNewestOfSeveral(t *testing.T) {
	rtorrentFake, client := newFakeRtorrent(t, &rtapi.Torrent{Name: "old", Hash: strings.Repeat("A", 40), Age: 1})
	rtorrentFake.onLoad(func(string) *rtapi.Torrent {
		rtorrentFake.torrents = append(rtorrentFake.torrents, &rtapi.Torrent{Name: "other", Hash: strings.Repeat("C", 40), Age: 50})
		return &rtapi.Torrent{Name: "linked", Hash: strings.Repeat("B", 40), Age: 100}
	})
	telegramFake := &fakeTelegram{sent: make(chan sentMessage, 4)}
	app := &application{
		bot: newTestBot(t, telegramFake, "123:SECRET"), rtorrent: client,
		logger: log.New(io.Discard, "", 0), addTimeout: time.Second, addPollInterval: 10 * time.Millisecond,
	}
	app.add(context.Background(), 111, []string{"https://tracker.example/linked.torrent"})
	if text := nextSent(t, telegramFake).text; text != "Added: <bbb> linked" {
		t.Fatalf("reply = %q", text)
	}
	app.wg.Wait()

	// A magnet link has the hash, so nothing else that comes is taken for it.
	rtorrentFake.onLoad(func(string) *rtapi.Torrent {
		rtorrentFake.torrents = append(rtorrentFake.torrents, &rtapi.Torrent{Name: "newest", Hash: strings.Repeat("E", 40), Age: 900})
		return &rtapi.Torrent{Name: "by magnet", Hash: strings.Repeat("D", 40), Age: 800}
	})
	app.add(context.Background(), 111, []string{"magnet:?xt=urn:btih:" + strings.Repeat("D", 40)})
	if text := nextSent(t, telegramFake).text; text != "Added: <ddd> by magnet" {
		t.Fatalf("reply to a magnet link = %q", text)
	}
	app.wg.Wait()
}
