package main

import (
	"context"
	"fmt"
	"io"
	"log"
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

func TestParseSize(t *testing.T) {
	for text, want := range map[string]uint64{
		"1024": 1024, "500K": 500 << 10, "5M": 5 << 20, "1.5G": 3 << 29, "5MB": 5 << 20,
		"5MiB": 5 << 20, "2t": 2 << 40, " 8m ": 8 << 20, "0": 0,
	} {
		if got, err := parseSize(text); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", text, got, err, want)
		}
	}
	for _, text := range []string{"", "abc", "-1", "5X", "1e400", "M"} {
		if got, err := parseSize(text); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", text, got)
		}
	}
}

// subscribe subscribes chat 111 to events without the /notify screen.
func subscribe(t *testing.T, app *application, chatID int64, events ...string) {
	t.Helper()
	if err := app.state.update(func(data *stateData) {
		if data.Notify == nil {
			data.Notify = make(map[int64]notifySettings)
		}
		data.Notify[chatID] = notifySettings{Events: events}
	}); err != nil {
		t.Fatal(err)
	}
}

// drain returns the texts of every message sent so far.
func drain(telegramFake *fakeTelegram) []string {
	var texts []string
	for {
		select {
		case message := <-telegramFake.sent:
			texts = append(texts, message.text)
		default:
			return texts
		}
	}
}

func TestCompletedTorrentsAreAnnouncedOnce(t *testing.T) {
	torrents := rtapi.Torrents{
		{Name: "old", Hash: strings.Repeat("A", 40), State: rtapi.Seeding, Size: 10, Completed: 10, Finished: 1000},
		{Name: "new", Hash: strings.Repeat("B", 40), State: rtapi.Leeching, Size: 2 << 30, Completed: 1},
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	subscribe(t, app, 111, eventCompleted)
	ctx := context.Background()

	w := &watcher{}
	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("first check announced existing torrents: %q", sent)
	}

	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents[1].State, f.torrents[1].Completed, f.torrents[1].Finished, f.torrents[1].Ratio = rtapi.Seeding, 2<<30, 2000, 0.25
	})
	app.checkEvents(ctx, w, time.Now())
	message := nextSent(t, telegramFake)
	if message.text != "✅ Completed: new\n2.0 GiB, ratio 0.25" || !hasButton(message.buttons, "ℹ Details") {
		t.Fatalf("announcement = %q %v", message.text, buttonTexts(message.buttons))
	}
	// Details needs nothing remembered: it works after the bot restarts.
	app.screens = screenStore{}
	press(app, master, message.messageID, "t:"+strings.Repeat("B", 40))
	if card := lastEdit(t, telegramFake); !strings.HasPrefix(card.text, "new\nSeeding") || !hasButton(card.buttons, "🔄 Refresh") {
		t.Fatalf("details = %q %v", card.text, buttonTexts(card.buttons))
	}
	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("announced twice: %q", sent)
	}

	// Another torrent finishing in the same second is still announced.
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, &rtapi.Torrent{Name: "same second", Hash: strings.Repeat("C", 40), State: rtapi.Seeding, Finished: 2000})
	})
	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 1 || !strings.HasPrefix(sent[0], "✅ Completed: same second") {
		t.Fatalf("same-second completion = %q", sent)
	}

	// After a restart, only completions since the last check are announced.
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, &rtapi.Torrent{Name: "while offline", Hash: strings.Repeat("D", 40), State: rtapi.Seeding, Finished: 3000})
	})
	app.checkEvents(ctx, &watcher{}, time.Now())
	if sent := drain(telegramFake); len(sent) != 1 || !strings.HasPrefix(sent[0], "✅ Completed: while offline") {
		t.Fatalf("after restart = %q", sent)
	}
}

func TestNewErrorsAreAnnouncedOnce(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	subscribe(t, app, 111, eventErrors)
	ctx := context.Background()
	w := &watcher{}

	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("existing errors were announced: %q", sent)
	}
	setError := func(message string) {
		rtorrentFake.set(func(f *fakeRtorrent) {
			f.torrents[0].State, f.torrents[0].Message = rtapi.Error, message
			if message == "" {
				f.torrents[0].State = rtapi.Leeching
			}
		})
	}
	setError("Tracker: [Failure reason \"unregistered torrent\"]")
	app.checkEvents(ctx, w, time.Now())
	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 1 || sent[0] != "⚠️ Error: Debian\nTracker: [Failure reason \"unregistered torrent\"]" {
		t.Fatalf("error announcements = %q", sent)
	}
	setError("")
	app.checkEvents(ctx, w, time.Now())
	setError("Tracker: [Timeout was reached]")
	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 1 || !strings.HasSuffix(sent[0], "Timeout was reached]") {
		t.Fatalf("a recurring error was not announced again: %q", sent)
	}
}

func TestStalledDownloadsAreAnnouncedOnce(t *testing.T) {
	torrents := rtapi.Torrents{{Name: "slow", Hash: strings.Repeat("A", 40), State: rtapi.Leeching, Size: 1000, Completed: 100}}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	app.stallAfter = 30 * time.Minute
	subscribe(t, app, 111, eventStalled)
	ctx := context.Background()
	w := &watcher{}
	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	for _, minutes := range []int{0, 29} {
		app.checkEvents(ctx, w, start.Add(time.Duration(minutes)*time.Minute))
	}
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("announced before stallAfter: %q", sent)
	}
	app.checkEvents(ctx, w, start.Add(31*time.Minute))
	app.checkEvents(ctx, w, start.Add(40*time.Minute))
	if sent := drain(telegramFake); len(sent) != 1 || sent[0] != "🐢 Stalled: slow\nNo progress for 31m, at 10.0%" {
		t.Fatalf("stall announcements = %q", sent)
	}

	// A tracker that fails now and then neither ends a stall nor hides it.
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[0].Completed = 200 })
	app.checkEvents(ctx, w, start.Add(41*time.Minute))
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents[0].State, f.torrents[0].Message = rtapi.Error, "Tracker: [Timeout was reached]"
	})
	app.checkEvents(ctx, w, start.Add(50*time.Minute))
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[0].State, f.torrents[0].Message = rtapi.Leeching, "" })
	app.checkEvents(ctx, w, start.Add(60*time.Minute))
	app.checkEvents(ctx, w, start.Add(72*time.Minute))
	if sent := drain(telegramFake); len(sent) != 1 || sent[0] != "🐢 Stalled: slow\nNo progress for 31m, at 20.0%" {
		t.Fatalf("a new stall after progress = %q", sent)
	}
}

// The first look after a chat turns a kind of event on is a first look: it
// tells how things are, and nothing of what happened before.
func TestEventsTurnedOnStartAfresh(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{download("slow")})
	app.stallAfter, app.lowDisk = 30*time.Minute, 5<<30
	rtorrentFake.set(func(f *fakeRtorrent) { f.pid, f.freeSpace = 100, 1<<30 })
	w := &watcher{}
	at := func(minute int, events ...string) string {
		t.Helper()
		subscribe(t, app, 111, events...)
		app.checkEvents(context.Background(), w, day(1, 10, 0).Add(time.Duration(minute)*time.Minute))
		return strings.Join(drain(telegramFake), "|")
	}
	const lowDisk = "💾 Low disk space: 1.0 GiB free where rTorrent saves data."
	if got := at(0, eventStalled, eventDisk, eventRtorrent); got != lowDisk {
		t.Fatalf("at first = %q", got)
	}
	if got := at(10, eventErrors); got != "" {
		t.Fatalf("with only errors on = %q", got)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.pid = 200 })
	if got := at(40, eventStalled, eventDisk, eventRtorrent); got != lowDisk {
		t.Fatalf("with them on again = %q", got)
	}
	if got := at(75, eventStalled, eventDisk, eventRtorrent); got != "🐢 Stalled: slow\nNo progress for 35m, at 10.0%" {
		t.Fatalf("later = %q", got)
	}
}

func TestLowDiskSpaceIsAnnouncedWithHysteresis(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	app.lowDisk = 5 << 30
	subscribe(t, app, 111, eventDisk)
	ctx := context.Background()
	w := &watcher{}

	for _, free := range []uint64{3 << 30, 3 << 30, 5<<30 + 100<<20, 4 << 30} {
		rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = free })
		app.checkEvents(ctx, w, time.Now())
	}
	if sent := drain(telegramFake); len(sent) != 1 || sent[0] != "💾 Low disk space: 3.0 GiB free where rTorrent saves data." {
		t.Fatalf("low disk announcements = %q", sent)
	}
	for _, free := range []uint64{6 << 30, 2 << 30} {
		rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = free })
		app.checkEvents(ctx, w, time.Now())
	}
	if sent := drain(telegramFake); len(sent) != 1 || !strings.Contains(sent[0], "2.0 GiB free") {
		t.Fatalf("after recovery = %q", sent)
	}

	// Without downloads, seeding torrents tell where data goes.
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.freeSpace = 1 << 30
		f.torrents = rtapi.Torrents{
			{Name: "stopped", Hash: strings.Repeat("A", 40), State: rtapi.Stopped, Age: 9},
			{Name: "seeding", Hash: strings.Repeat("B", 40), State: rtapi.Seeding, Age: 1},
		}
	})
	seeding := &watcher{}
	app.checkEvents(ctx, seeding, time.Now())
	app.checkEvents(ctx, seeding, time.Now()) // still low: not repeated
	if sent := drain(telegramFake); len(sent) != 1 || !strings.Contains(sent[0], "1.0 GiB free") {
		t.Fatalf("with only seeding torrents = %q", sent)
	}

	// A download that waits for peers still says where data goes, before what
	// uploads from another disk.
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = rtapi.Torrents{
			{Name: "giving", Hash: strings.Repeat("B", 40), State: rtapi.Seeding, UpRate: 1 << 20},
			{Name: "waiting", Hash: strings.Repeat("D", 40), State: rtapi.Leeching},
		}
		f.spaceOf = map[string]uint64{strings.Repeat("B", 40): 1 << 40, strings.Repeat("D", 40): 2 << 30}
	})
	app.checkEvents(ctx, &watcher{}, time.Now())
	if sent := drain(telegramFake); len(sent) != 1 || !strings.Contains(sent[0], "2.0 GiB free") {
		t.Fatalf("with a download on a full disk = %q", sent)
	}

	// Torrents rTorrent has not opened report no free space, which is not
	// a full disk.
	recovered := &watcher{}
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.freeSpace = 100 << 30
		f.torrents = rtapi.Torrents{
			{Name: "stopped", Hash: strings.Repeat("A", 40), State: rtapi.Stopped, Age: 9},
			{Name: "complete", Hash: strings.Repeat("C", 40), State: rtapi.Complete, Age: 5},
		}
	})
	app.checkEvents(ctx, recovered, time.Now())
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("with no active torrents = %q", sent)
	}

	app.lowDisk = 0
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = handlerTorrents() })
	before := len(rtorrentFake.called("d.free_diskspace"))
	app.checkEvents(ctx, w, time.Now())
	if after := len(rtorrentFake.called("d.free_diskspace")); after != before {
		t.Fatal("disk space was checked with -low-disk 0")
	}
}

// The watcher asks rTorrent only for what subscribed chats want: free space
// where downloads land, in one request, and the trackers of new errors.
func TestWatcherAsksOnlyForWhatChatsWant(t *testing.T) {
	var torrents rtapi.Torrents
	for i := range 12 {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprint("download ", i), Hash: fmt.Sprintf("%040X", i), State: rtapi.Leeching})
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	app.lowDisk = 5 << 30
	// Downloads may land on different disks; the fullest counts.
	rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace, f.spaceOf = 9<<30, map[string]uint64{torrents[9].Hash: 1 << 30} })
	subscribe(t, app, 111, eventCompleted)
	ctx := context.Background()
	w := &watcher{}
	app.checkEvents(ctx, w, time.Now())
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents[0].State, f.torrents[0].Message = rtapi.Error, "Unregistered torrent"
	})
	app.checkEvents(ctx, w, time.Now())
	if calls := rtorrentFake.called("d.free_diskspace", "t.url", "t.multicall"); len(calls) != 0 {
		t.Fatalf("calls for events nobody wants: %v", calls)
	}

	subscribe(t, app, 111, eventDisk)
	app.checkEvents(ctx, w, time.Now())
	if requests, calls := rtorrentFake.requestsContaining("d.free_diskspace"), rtorrentFake.called("d.free_diskspace"); len(requests) != 1 || len(calls) != maxDiskChecks {
		t.Fatalf("free space asked in %d requests with %d calls", len(requests), len(calls))
	}
	if sent := drain(telegramFake); len(sent) != 1 || !strings.Contains(sent[0], "1.0 GiB free") {
		t.Fatalf("low disk = %q", sent)
	}
}

func TestEventsGoOnlyToSubscribedChats(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	subscribe(t, app, 111, eventErrors)
	subscribe(t, app, 222, eventCompleted, eventErrors)
	subscribe(t, app, 333, eventCompleted)
	if err := app.state.update(func(data *stateData) {
		data.Notify[-100] = notifySettings{Events: []string{eventCompleted}, Thread: 42}
	}); err != nil {
		t.Fatal(err)
	}
	telegramFake.forbidden = map[int64]bool{222: true}
	ctx := context.Background()
	w := &watcher{}
	app.checkEvents(ctx, w, time.Now())

	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[2].Finished = 5000 })
	app.checkEvents(ctx, w, time.Now())
	topic, private := nextSent(t, telegramFake), nextSent(t, telegramFake)
	if topic.chatID != -100 || topic.threadID != 42 || private.chatID != 333 || private.threadID != 0 {
		t.Fatalf("completion went to %+v and %+v", topic, private)
	}
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("completion also went elsewhere: %q", sent)
	}
	app.state.read(func(data *stateData) {
		if _, ok := data.Notify[222]; ok {
			t.Fatal("a chat that blocked the bot stayed subscribed")
		}
		if _, ok := data.Notify[111]; !ok {
			t.Fatal("another chat was unsubscribed")
		}
	})
}

func TestNotifyScreenTogglesAndRemembersTheTopic(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	command(app, "notify")
	screen := nextSent(t, telegramFake)
	if !hasButton(screen.buttons, "⬜ Completed downloads") || !hasButton(screen.buttons, "All on") {
		t.Fatalf("notify screen = %v", buttonTexts(screen.buttons))
	}
	events := func() []string {
		var subscribed []string
		app.state.read(func(data *stateData) { subscribed = data.Notify[111].Events })
		return subscribed
	}

	press(app, master, screen.messageID, "nt:completed")
	if got := events(); !slices.Equal(got, []string{eventCompleted}) || !hasButton(lastEdit(t, telegramFake).buttons, "✅ Completed downloads") {
		t.Fatalf("after toggling completed: %v", got)
	}
	press(app, master, screen.messageID, "nt:on")
	if got := events(); len(got) != len(notifyEvents) {
		t.Fatalf("all on = %v", got)
	}
	press(app, master, screen.messageID, "nt:off")
	if got := events(); got != nil {
		t.Fatalf("all off = %v", got)
	}
	// What this version has no notification for changes nothing.
	edits := len(telegramFake.edits)
	for _, data := range []string{"nt:", "nt:x", "nt:Completed"} {
		press(app, master, screen.messageID, data)
		if answer := lastAnswer(t, telegramFake); !strings.HasPrefix(answer.text, "This button no longer applies.") || !answer.alert || events() != nil || len(telegramFake.edits) != edits {
			t.Errorf("%s: answered %+v, and %v are on", data, answer, events())
		}
	}

	app.handle(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: master}, Chat: models.Chat{ID: -100, Type: models.ChatTypeSupergroup},
		MessageThreadID: 42, Text: "/notify on",
	}})
	app.state.read(func(data *stateData) {
		if settings := data.Notify[-100]; settings.Thread != 42 || len(settings.Events) != len(notifyEvents) {
			t.Fatalf("group settings = %+v", settings)
		}
	})
	drain(telegramFake)
	if usage := lastSentText(t, telegramFake, app, "notify sometimes"); usage != "notify: use notify, notify on, or notify off" {
		t.Fatalf("usage = %q", usage)
	}
}

// lastSentText runs a command and returns the bot's reply.
func lastSentText(t *testing.T, telegramFake *fakeTelegram, app *application, text string) string {
	t.Helper()
	command(app, text)
	return nextSent(t, telegramFake).text
}

func TestNotificationCardHasNoBack(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	subscribe(t, app, 111, eventCompleted)
	w := &watcher{}
	app.checkEvents(context.Background(), w, time.Now())
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[1].Finished = 9000 })
	app.checkEvents(context.Background(), w, time.Now())
	message := nextSent(t, telegramFake)

	press(app, master, message.messageID, "t:"+strings.Repeat("B", 40))
	card := lastEdit(t, telegramFake)
	if !strings.HasPrefix(card.text, "Ubuntu\n") || hasButton(card.buttons, "« Back") || !hasButton(card.buttons, "🔄 Refresh") {
		t.Fatalf("card from a notification = %q %v", card.text, buttonTexts(card.buttons))
	}
}

func TestNotificationFlags(t *testing.T) {
	env := map[string]string{"RT_TOKEN": "123:SECRET", "RT_MASTERS": "7"}
	getenv := func(name string) string { return env[name] }
	for _, args := range [][]string{{"-watch-interval", "1s"}, {"-low-disk", "lots"}, {"-stall-after", "-1m"}} {
		if _, err := parseConfig(args, getenv, io.Discard); err == nil {
			t.Errorf("parseConfig(%v) succeeded", args)
		}
	}
	cfg, err := parseConfig(nil, getenv, io.Discard)
	if err != nil || cfg.watchInterval != defaultWatchInterval || cfg.stallAfter != defaultStallAfter || cfg.lowDisk != 5<<30 {
		t.Fatalf("defaults = %v %v %d, %v", cfg.watchInterval, cfg.stallAfter, cfg.lowDisk, err)
	}
}

// With no chat subscribed, the watcher does not list torrents; once one
// subscribes, it is told only of what happens from then on.
func TestWatcherIdlesWithoutSubscribersAndStartsAfresh(t *testing.T) {
	seeding := func(name, hash string, finished uint64) *rtapi.Torrent {
		return &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: rtapi.Seeding, Finished: finished}
	}
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{seeding("earlier", "A", 100)})
	ctx := context.Background()
	w := &watcher{}
	subscribe(t, app, 111, eventCompleted, eventErrors)
	app.checkEvents(ctx, w, time.Now())

	subscribe(t, app, 111) // every notification turned off
	asked := len(rtorrentFake.requestsContaining(""))
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, seeding("meanwhile", "B", 200),
			&rtapi.Torrent{Name: "broken", Hash: strings.Repeat("C", 40), State: rtapi.Error, Message: "Tracker: [Timeout was reached]"})
	})
	app.checkEvents(ctx, w, time.Now())
	app.checkEvents(ctx, w, time.Now())
	if now := len(rtorrentFake.requestsContaining("")); now != asked {
		t.Fatalf("asked rTorrent %d times with nobody subscribed", now-asked)
	}

	subscribe(t, app, 111, eventCompleted, eventErrors)
	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Fatalf("announced what happened while nobody was subscribed: %q", sent)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = append(f.torrents, seeding("later", "D", 300)) })
	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 1 || !strings.Contains(sent[0], "Completed: later") {
		t.Fatalf("after subscribing = %q", sent)
	}
}

// A check that finds more than a few events of a kind sends one message
// listing them, rather than one each.
func TestManyEventsComeInOneMessage(t *testing.T) {
	var torrents rtapi.Torrents
	for i := range 12 {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprintf("download %02d", i), Hash: fmt.Sprintf("%040X", i+1),
			State: rtapi.Leeching, Size: 1 << 20, Completed: 1 << 19, Percent: "50.0%"})
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	app.stallAfter = 30 * time.Minute
	subscribe(t, app, 111, eventCompleted, eventStalled)
	ctx := context.Background()
	w := &watcher{}
	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	app.checkEvents(ctx, w, start)
	finish := func(from, to int, at uint64) {
		rtorrentFake.set(func(f *fakeRtorrent) {
			for _, torrent := range f.torrents[from:to] {
				torrent.State, torrent.Completed, torrent.Finished = rtapi.Seeding, torrent.Size, at
			}
		})
	}

	finish(0, 3, 1000)
	app.checkEvents(ctx, w, start.Add(time.Minute))
	for i := range 3 {
		if message := nextSent(t, telegramFake); message.text != fmt.Sprintf("✅ Completed: download %02d\n1.0 MiB, ratio 0.00", i) ||
			!hasButton(message.buttons, "ℹ Details") {
			t.Fatalf("completion %d = %q %v", i, message.text, buttonTexts(message.buttons))
		}
	}
	finish(3, 7, 2000)
	app.checkEvents(ctx, w, start.Add(2*time.Minute))
	message := nextSent(t, telegramFake)
	want := "✅ Completed: 4 downloads\n• download 03, 1.0 MiB\n• download 04, 1.0 MiB\n• download 05, 1.0 MiB\n• download 06, 1.0 MiB"
	if message.text != want || len(message.buttons) != 0 {
		t.Fatalf("four completions = %q %v, want %q", message.text, buttonTexts(message.buttons), want)
	}

	app.checkEvents(ctx, w, start.Add(31*time.Minute))
	stalled := drain(telegramFake)
	if len(stalled) != 1 || !strings.HasPrefix(stalled[0], "🐢 Stalled: 5 downloads\n• download 07, at 50.0%, no progress for 31m\n") ||
		!strings.HasSuffix(stalled[0], "\n• download 11, at 50.0%, no progress for 31m") {
		t.Fatalf("five stalls = %q", stalled)
	}
}

func TestTogetherListsUpToTen(t *testing.T) {
	var events []event
	for i := range 12 {
		events = append(events, event{kind: eventCompleted, text: "alone", line: fmt.Sprintf("line %d", i), hash: "H"})
	}
	if got := together(events[:3], "%d of them"); len(got) != 3 || got[0].text != "alone" {
		t.Fatalf("three events = %+v", got)
	}
	got := together(events, "%d of them")
	if len(got) != 1 || got[0].kind != eventCompleted || got[0].hash != "" ||
		!strings.HasPrefix(got[0].text, "12 of them\n• line 0\n") || !strings.HasSuffix(got[0].text, "\n• line 9\n• and 2 more") {
		t.Fatalf("twelve events = %+v", got)
	}
}

// A failing tracker shows torrent by torrent, as each announces. The first
// errors come at once; more with the same tracker and message wait an hour,
// then come in one message unless they have cleared. The wait doubles while
// they keep coming, and starts over once the tracker is calm.
func TestErrorsFromAFailingTrackerAreHeldTogether(t *testing.T) {
	failing, _ := url.Parse("https://failing.example/announce")
	other, _ := url.Parse("https://other.example/announce")
	var torrents rtapi.Torrents
	for i := range 9 {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprintf("seed %d", i+1), Hash: fmt.Sprintf("%040X", i+1), State: rtapi.Seeding, Tracker: failing})
	}
	torrents = append(torrents, &rtapi.Torrent{Name: "elsewhere", Hash: strings.Repeat("F", 40), State: rtapi.Seeding, Tracker: other})
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	subscribe(t, app, 111, eventErrors)
	ctx := context.Background()
	w := &watcher{}
	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	at := func(minute int) []sentMessage {
		app.checkEvents(ctx, w, start.Add(time.Duration(minute)*time.Minute))
		var sent []sentMessage
		for {
			select {
			case message := <-telegramFake.sent:
				sent = append(sent, message)
			default:
				return sent
			}
		}
	}
	const (
		timeout      = "Tracker: [Timeout was reached]"
		unregistered = `Tracker: [Failure reason "Unregistered torrent"]`
		unresolved   = "Tracker: [Could not resolve host]"
	)
	set := func(state, message string, indexes ...int) {
		rtorrentFake.set(func(f *fakeRtorrent) {
			for _, i := range indexes {
				f.torrents[i].State, f.torrents[i].Message = state, message
			}
		})
	}
	at(0)

	set(rtapi.Error, timeout, 0, 1)
	if sent := at(1); len(sent) != 2 || sent[0].text != "⚠️ Error: seed 1\n"+timeout || !hasButton(sent[1].buttons, "ℹ Details") {
		t.Fatalf("the first errors = %+v", sent)
	}
	if calls := rtorrentFake.trackerCalls(); len(calls) != 2 {
		t.Fatalf("fetched %d trackers, want those of the 2 torrents with new errors", len(calls))
	}

	// More of the same wait; another tracker's error does not.
	set(rtapi.Error, timeout, 2, 3, 4, 5, 6, 7, 8)
	set(rtapi.Error, unregistered, 9)
	if sent := at(10); len(sent) != 1 || sent[0].text != "⚠️ Error: elsewhere\n"+unregistered {
		t.Fatalf("while the failing tracker's errors wait = %+v", sent)
	}
	// While they wait, one clears, one is stopped, one's error changes, and one
	// clears and gets another error, which comes at once.
	set(rtapi.Seeding, "", 2, 5)
	set(rtapi.Stopped, timeout, 3)
	set(rtapi.Error, unresolved, 4)
	at(30)
	set(rtapi.Error, unregistered, 5)
	if sent := at(40); len(sent) != 1 || sent[0].text != "⚠️ Error: seed 6\n"+unregistered {
		t.Fatalf("a new error while others wait = %+v", sent)
	}
	if sent := at(60); len(sent) != 0 {
		t.Fatalf("before the hour was up: %+v", sent)
	}
	want := "⚠️ Errors: 4 torrents\n• failing.example, 3 torrents: " + timeout + "\n• failing.example: " + unresolved + " (seed 5)" +
		"\n\n/errors lists every torrent with an error."
	if sent := at(61); len(sent) != 1 || sent[0].text != want || len(sent[0].buttons) != 0 {
		t.Fatalf("after the hour = %+v, want %q", sent, want)
	}

	// While they keep coming, the wait doubles: two hours, then four.
	set(rtapi.Error, timeout, 2)
	for _, minute := range []int{90, 180} {
		if sent := at(minute); len(sent) != 0 {
			t.Fatalf("at minute %d, during the second wait: %+v", minute, sent)
		}
	}
	if sent := at(181); len(sent) != 1 || sent[0].text != "⚠️ Error: seed 3\n"+timeout {
		t.Fatalf("after two hours = %+v", sent)
	}

	// A wait that ends with nothing waiting means the tracker is calm, so the
	// next error comes at once.
	set(rtapi.Seeding, "", 0, 1, 2, 3, 4, 5, 6, 7, 8)
	at(200)
	at(181 + 240)
	set(rtapi.Error, timeout, 0)
	if sent := at(422); len(sent) != 1 || sent[0].text != "⚠️ Error: seed 1\n"+timeout {
		t.Fatalf("once calm = %+v", sent)
	}
	// And the next wait is an hour again.
	set(rtapi.Error, timeout, 1)
	if sent := at(430); len(sent) != 0 {
		t.Fatalf("during the first wait after the calm: %+v", sent)
	}
	if sent := at(482); len(sent) != 1 || sent[0].text != "⚠️ Error: seed 2\n"+timeout {
		t.Fatalf("an hour after the calm = %+v", sent)
	}
}

// An error that changes while it waits comes once, with its new message.
func TestAnErrorThatChangesWhileItWaitsComesOnce(t *testing.T) {
	tracker, _ := url.Parse("https://tracker.example/announce")
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{
		{Name: "first", Hash: strings.Repeat("A", 40), State: rtapi.Seeding, Tracker: tracker},
		{Name: "second", Hash: strings.Repeat("B", 40), State: rtapi.Seeding, Tracker: tracker},
	})
	subscribe(t, app, 111, eventErrors)
	ctx := context.Background()
	w := &watcher{}
	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	at := func(minute int) []string {
		app.checkEvents(ctx, w, start.Add(time.Duration(minute)*time.Minute))
		return drain(telegramFake)
	}
	setError := func(i int, message string) {
		rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[i].State, f.torrents[i].Message = rtapi.Error, message })
	}
	at(0)
	setError(0, "Tracker: [Timeout was reached]")
	at(1)
	setError(1, "Tracker: [Timeout was reached]")
	at(10)
	setError(1, "Tracker: [Could not resolve host]")
	at(20)
	if sent := at(61); len(sent) != 1 || sent[0] != "⚠️ Error: second\nTracker: [Could not resolve host]" {
		t.Fatalf("when the wait is over = %q", sent)
	}
	if sent := at(62); len(sent) != 0 {
		t.Fatalf("came again: %q", sent)
	}
}

// Turning error notifications off forgets the errors held back, so once they
// are on again, the next error comes at once.
func TestErrorHoldsEndWhenNobodyWantsErrors(t *testing.T) {
	tracker, _ := url.Parse("https://tracker.example/announce")
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{
		{Name: "first", Hash: strings.Repeat("A", 40), State: rtapi.Seeding, Tracker: tracker},
		{Name: "second", Hash: strings.Repeat("B", 40), State: rtapi.Seeding, Tracker: tracker},
	})
	subscribe(t, app, 111, eventErrors)
	ctx := context.Background()
	w := &watcher{}
	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	at := func(minute int) []string {
		app.checkEvents(ctx, w, start.Add(time.Duration(minute)*time.Minute))
		return drain(telegramFake)
	}
	setError := func(i int) {
		rtorrentFake.set(func(f *fakeRtorrent) {
			f.torrents[i].State, f.torrents[i].Message = rtapi.Error, "Tracker: [Timeout was reached]"
		})
	}
	at(0)
	setError(0)
	if sent := at(1); len(sent) != 1 {
		t.Fatalf("the first error = %q", sent)
	}
	subscribe(t, app, 111, eventCompleted)
	at(2)
	subscribe(t, app, 111, eventErrors)
	if sent := at(3); len(sent) != 0 {
		t.Fatalf("an error from before they were on = %q", sent)
	}
	setError(1)
	if sent := at(4); len(sent) != 1 || sent[0] != "⚠️ Error: second\nTracker: [Timeout was reached]" {
		t.Fatalf("after turning errors off and on = %q", sent)
	}
}

// completionApp is an app that announces completions in chat 111, and a
// function that checks for them at a minute and returns what was announced.
func completionApp(t *testing.T, torrents ...*rtapi.Torrent) (app *application, rtorrentFake *fakeRtorrent, w *watcher, at func(now time.Time) string) {
	t.Helper()
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	subscribe(t, app, 111, eventCompleted)
	w = &watcher{}
	return app, rtorrentFake, w, func(now time.Time) string {
		app.checkEvents(context.Background(), w, now)
		var names []string
		for _, text := range drain(telegramFake) {
			name, _, _ := strings.Cut(strings.TrimPrefix(text, "✅ Completed: "), "\n")
			names = append(names, name)
		}
		return strings.Join(names, ", ")
	}
}

// download is a torrent that downloads, and finish has it finish at a time by
// rTorrent's clock.
func download(name string) *rtapi.Torrent {
	return &rtapi.Torrent{Name: name, Hash: hashOf(name), State: rtapi.Leeching, Size: 100, Completed: 10}
}

func finish(rtorrentFake *fakeRtorrent, name string, at time.Time) {
	rtorrentFake.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			if torrent.Name == name {
				torrent.State, torrent.Completed, torrent.Finished = rtapi.Seeding, torrent.Size, unix(at)
			}
		}
	})
}

// A finish time from a clock that was wrong neither hides the completions
// after it nor keeps the torrent's own from being announced, once.
func TestCompletionsStampedByAWrongClock(t *testing.T) {
	old := download("old")
	app, rtorrentFake, w, at := completionApp(t, old, download("ahead"), download("next"), download("behind"), download("last"), download("stopped"))
	finish(rtorrentFake, "old", day(1, 9, 0))
	if got := at(day(1, 10, 0)); got != "" {
		t.Fatalf("at first, announced %s", got)
	}
	finish(rtorrentFake, "ahead", day(20, 10, 0))
	if got := at(day(1, 10, 1)); got != "ahead" {
		t.Fatalf("one stamped ahead: announced %q", got)
	}
	finish(rtorrentFake, "next", day(1, 10, 1))
	if got := at(day(1, 10, 2)); got != "next" {
		t.Fatalf("the one after it: announced %q", got)
	}
	finish(rtorrentFake, "behind", time.Unix(77, 0))
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[5].State = rtapi.Stopped })
	if got := at(day(1, 10, 3)); got != "behind" {
		t.Fatalf("one stamped behind, and one stopped: announced %q", got)
	}
	asked := rtorrentFake.countCalls("d.name")
	if got := at(day(1, 10, 4)); got != "" || rtorrentFake.countCalls("d.name") != asked {
		t.Fatalf("with nothing new: announced %q, and asked about %d torrents", got, rtorrentFake.countCalls("d.name")-asked)
	}

	// The same goes for ones that finish while the bot is not there.
	finish(rtorrentFake, "last", day(1, 10, 5))
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, &rtapi.Torrent{Name: "came and went ahead", Hash: hashOf("came"), State: rtapi.Seeding, Finished: unix(day(21, 0, 0))})
	})
	*w = watcher{}
	if got := at(day(1, 10, 6)); got != "last, came and went ahead" {
		t.Fatalf("after a restart: announced %q", got)
	}
	for _, now := range []time.Time{day(1, 10, 7), day(20, 11, 0), day(22, 0, 0)} {
		if got := at(now); got != "" {
			t.Fatalf("at %s: announced %q again", now, got)
		}
	}
	app.state.read(func(data *stateData) {
		if data.CompletedWatermark != unix(day(21, 0, 0)) || len(data.CompletedAt) != 1 {
			t.Errorf("in the end the watermark is %d, for %v", data.CompletedWatermark, data.CompletedAt)
		}
	})
}

// A watermark from a clock that was ahead, as earlier versions kept, is
// replaced by what has finished by now.
func TestAWatermarkAheadOfTheClockIsReplaced(t *testing.T) {
	app, rtorrentFake, _, at := completionApp(t, download("missed"), download("old"), download("next"))
	finish(rtorrentFake, "old", day(1, 9, 0))
	finish(rtorrentFake, "missed", day(1, 9, 30))
	app.state.change(func(data *stateData) {
		data.CompletedWatermark, data.CompletedAt = unix(day(20, 0, 0)), []string{hashOf("gone")}
	})
	if got := at(day(1, 10, 0)); got != "" {
		t.Fatalf("at first, announced %s", got)
	}
	// Neither of these is missed: one that was seen downloading, and one that
	// came and finished between two looks.
	finish(rtorrentFake, "next", day(1, 10, 1))
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = append(f.torrents, download("quick")) })
	finish(rtorrentFake, "quick", day(1, 10, 2))
	if got := at(day(1, 10, 2)); got != "next, quick" {
		t.Fatalf("announced %q", got)
	}
}

// A clock set back a little, as when a NAS asks for the time, is not one that
// was wrong: what finished meanwhile is still announced.
func TestCompletionsWhenTheClockIsSetBackALittle(t *testing.T) {
	_, rtorrentFake, w, at := completionApp(t, download("old"), download("first"), download("offline"))
	finish(rtorrentFake, "old", day(1, 9, 0))
	at(day(1, 10, 0))
	finish(rtorrentFake, "first", day(1, 10, 1))
	if got := at(day(1, 10, 1)); got != "first" {
		t.Fatalf("announced %q", got)
	}
	*w = watcher{} // rtelegram restarts
	finish(rtorrentFake, "offline", day(1, 10, 2))
	if got := at(day(1, 10, 0)); got != "offline" {
		t.Fatalf("after the clock was set back: announced %q", got)
	}
}

// This machine's clock can be the wrong one: a NAS without a battery starts in
// 1970, until it has asked for the time. That neither repeats nor loses
// anything.
func TestCompletionsWhileThisMachinesClockIsBehind(t *testing.T) {
	app, rtorrentFake, w, at := completionApp(t, download("old"), download("offline"), download("first"), download("second"))
	finish(rtorrentFake, "old", day(1, 9, 0))
	at(day(1, 10, 0))

	*w = watcher{} // the NAS restarts, and rTorrent is first to know the time
	finish(rtorrentFake, "offline", day(1, 11, 0))
	boot := time.Unix(60, 0)
	if got := at(boot); got != "offline" {
		t.Fatalf("at first: announced %q", got)
	}
	finish(rtorrentFake, "first", day(1, 11, 30))
	if got := at(boot.Add(time.Minute)); got != "first" {
		t.Fatalf("then: announced %q", got)
	}
	if got := at(boot.Add(2 * time.Minute)); got != "" {
		t.Fatalf("announced %q again", got)
	}
	finish(rtorrentFake, "second", day(1, 11, 45))
	if got := at(day(1, 11, 46)); got != "second" {
		t.Fatalf("once it knows the time: announced %q", got)
	}
	app.state.read(func(data *stateData) {
		if data.CompletedWatermark != unix(day(1, 11, 45)) || !slices.Equal(data.CompletedAt, []string{hashOf("second")}) {
			t.Errorf("then the watermark is %d, for %v", data.CompletedWatermark, data.CompletedAt)
		}
	})

	// It can be so at the first look ever, too.
	app, rtorrentFake, _, at = completionApp(t, download("old"), download("next"))
	finish(rtorrentFake, "old", day(1, 9, 0))
	if got := at(boot); got != "" {
		t.Fatalf("at the first look ever: announced %q", got)
	}
	finish(rtorrentFake, "next", day(1, 9, 1))
	if got := at(boot.Add(time.Minute)) + at(day(1, 10, 0)); got != "next" {
		t.Fatalf("after it: announced %q", got)
	}
}

// A torrent that finishes between the two lists of one check is announced
// once, as is one that was checked, and downloaded some of it again.
func TestCompletionsAtOddMoments(t *testing.T) {
	_, rtorrentFake, _, at := completionApp(t, download("between"), download("again"), download("later"))
	at(day(1, 10, 0))
	lists := 0
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.multicall.filtered" {
				if lists++; lists == 2 {
					f.torrents[0].State, f.torrents[0].Finished = rtapi.Seeding, unix(day(1, 10, 1))
				}
			}
		}
	})
	if got := at(day(1, 10, 1)) + "|" + at(day(1, 10, 2)); got != "between|" {
		t.Fatalf("announced %q", got)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.onCall = nil })

	finish(rtorrentFake, "again", day(1, 10, 3))
	if got := at(day(1, 10, 3)); got != "again" {
		t.Fatalf("announced %q", got)
	}
	// One that is checked, and lacks something again, keeps the time it first
	// finished, whether or not that is the last time one did.
	refetch := func(minute int) {
		t.Helper()
		rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[1].State, f.torrents[1].Completed = rtapi.Leeching, 50 })
		quiet := at(day(1, 10, minute))
		finish(rtorrentFake, "again", day(1, 10, 3))
		if quiet += at(day(1, 10, minute+1)); quiet != "" {
			t.Fatalf("announced %q again", quiet)
		}
	}
	refetch(4)
	finish(rtorrentFake, "later", day(1, 10, 6))
	if got := at(day(1, 10, 6)); got != "later" {
		t.Fatalf("announced %q", got)
	}
	refetch(7)
}

// What one look found is told even if the next one fails, as it is not found
// again; the log says once why it fails.
func TestAFailedLookKeepsWhatTheOthersFound(t *testing.T) {
	app, rtorrentFake, _, at := completionApp(t, download("done"))
	subscribe(t, app, 111, eventCompleted, eventErrors)
	var logs strings.Builder
	app.logger = log.New(&logs, "", 0)
	at(day(1, 10, 0))
	finish(rtorrentFake, "done", day(1, 10, 1))
	fail := func(from int) {
		lists := 0
		rtorrentFake.set(func(f *fakeRtorrent) {
			f.faults = nil
			f.onCall = func(method string) {
				if method == "d.multicall.filtered" {
					if lists++; lists == from {
						f.faults = map[string]bool{method: true, "d.multicall2": true} // the fake's lock is held
					}
				}
			}
		})
	}
	fail(3) // the downloads, the completions, and then the errors
	if got := at(day(1, 10, 2)); got != "done" {
		t.Fatalf("announced %q", got)
	}
	at(day(1, 10, 3))
	if strings.Count(logs.String(), "[ERROR] watching rTorrent: ") != 1 {
		t.Errorf("logged %q", logs.String())
	}
	fail(0)
	at(day(1, 10, 4))
	fail(1)
	if got := at(day(1, 10, 5)); got != "" || strings.Count(logs.String(), "[ERROR] watching rTorrent: ") != 2 {
		t.Errorf("failing again: announced %q, logged %q", got, logs.String())
	}
}

// The state is saved when a completion is announced, not at every check, which
// would keep a NAS's disks awake.
func TestCompletionsAreSavedOnlyWhenTheyChange(t *testing.T) {
	app, rtorrentFake, _, at := completionApp(t, download("a"), download("b"), download("ahead"))
	path := filepath.Join(t.TempDir(), "state.json")
	app.state.path = path
	saved := func(now time.Time) bool {
		t.Helper()
		os.Remove(path)
		at(now)
		return exists(t, path)
	}
	finish(rtorrentFake, "a", day(1, 9, 0))
	finish(rtorrentFake, "ahead", day(9, 0, 0))
	if !saved(day(1, 10, 0)) {
		t.Error("the first look was not saved")
	}
	if saved(day(1, 10, 1)) || saved(day(1, 11, 0)) {
		t.Error("looks that found nothing were saved")
	}
	finish(rtorrentFake, "b", day(1, 11, 0))
	if !saved(day(1, 11, 1)) || saved(day(1, 11, 2)) {
		t.Error("a completion was not saved once")
	}
	subscribe(t, app, 111, eventErrors)
	if !saved(day(1, 11, 3)) || saved(day(1, 11, 4)) {
		t.Error("that nobody wants completions was not saved once")
	}
}

// Chats are told when rTorrent has not answered for a minute, when it
// answers again, and when it restarted, which they learn from its process
// ID; a moment without an answer is not an outage.
func TestRTorrentOutagesAndRestartsAreAnnounced(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	subscribe(t, app, 111, eventRtorrent, eventCompleted)
	answering := func(on bool) {
		rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"system.pid": !on, "d.multicall2": !on} })
	}
	ctx, w := context.Background(), &watcher{}
	start := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) []string {
		app.checkEvents(ctx, w, start.Add(time.Duration(seconds)*time.Second))
		return drain(telegramFake)
	}
	at(0)

	answering(false)
	at(30)
	answering(true)
	if sent := at(60); len(sent) != 0 {
		t.Fatalf("after one unanswered check = %q", sent)
	}

	answering(false)
	if sent := at(90); len(sent) != 0 {
		t.Fatalf("at first = %q", sent)
	}
	if sent := at(150); len(sent) != 1 || !strings.HasPrefix(sent[0], "🔴 rTorrent is not answering: ") {
		t.Fatalf("after a minute = %q", sent)
	}
	// While rTorrent is down, the watcher asks it nothing more.
	lists := len(rtorrentFake.lists())
	if sent := at(180); len(sent) != 0 || len(rtorrentFake.lists()) != lists {
		t.Fatalf("still down = %q", sent)
	}
	answering(true)
	rtorrentFake.set(func(f *fakeRtorrent) { f.pid = 5678 })
	if sent := at(390); len(sent) != 1 || sent[0] != "🟢 rTorrent is answering again, after 5m. It restarted." {
		t.Fatalf("back = %q", sent)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[1].Finished = 9000 })
	if sent := at(420); len(sent) != 1 || !strings.HasPrefix(sent[0], "✅ Completed: Ubuntu") {
		t.Fatalf("once back, other events = %q", sent)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.pid = 9999 })
	if sent := at(450); len(sent) != 1 || sent[0] != "🔄 rTorrent restarted." {
		t.Fatalf("a restart between checks = %q", sent)
	}
	// In a container, a restarted rTorrent may get the process ID it had;
	// its session totals start again from zero.
	rtorrentFake.set(func(f *fakeRtorrent) { f.totals = [2]uint64{1 << 20, 5 << 30} })
	if sent := at(465); len(sent) != 1 || sent[0] != "🔄 rTorrent restarted." {
		t.Fatalf("a restart with the same process ID = %q", sent)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.totals = [2]uint64{2 << 20, 5<<30 + 1} })
	if sent := at(470); len(sent) != 0 {
		t.Fatalf("growing totals = %q", sent)
	}

	// Back without having restarted.
	answering(false)
	at(480)
	if sent := at(540); len(sent) != 1 || !strings.HasPrefix(sent[0], "🔴 rTorrent is not answering: ") {
		t.Fatalf("down again = %q", sent)
	}
	answering(true)
	if sent := at(600); len(sent) != 1 || sent[0] != "🟢 rTorrent is answering again, after 2m." {
		t.Fatalf("back without a restart = %q", sent)
	}

	// Chats that do not want to know are not told, and the watcher does not
	// ask rTorrent for its process ID for them.
	subscribe(t, app, 111, eventCompleted)
	before := len(rtorrentFake.called("system.pid"))
	rtorrentFake.set(func(f *fakeRtorrent) { f.pid = 1 })
	if sent := at(630); len(sent) != 0 || len(rtorrentFake.called("system.pid")) != before {
		t.Fatalf("without the subscription = %q", sent)
	}
}

func TestRestartWithoutTrafficOrANewPID(t *testing.T) {
	torrents := handlerTorrents()
	torrents[0].Age, torrents[1].Age = 10, 10
	app, tg, rt := buttonApp(t, torrents)
	subscribe(t, app, 111, eventRtorrent)
	w := &watcher{}
	check := func(want string) {
		t.Helper()
		app.checkEvents(t.Context(), w, time.Now())
		if got := strings.Join(drain(tg), "\n"); got != want {
			t.Fatalf("announced %q, want %q", got, want)
		}
	}
	check("")
	rt.set(func(f *fakeRtorrent) { f.torrents[0].Age++ })
	check("") // only one was loaded again
	rt.set(func(f *fakeRtorrent) { f.torrents[1].Age++ })
	check("") // now the other one
	rt.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.load_date": true} })
	check("") // a failed lookup must not lose the sample
	rt.set(func(f *fakeRtorrent) {
		f.faults = nil
		f.torrents[0].Age, f.torrents[1].Age = 20, 20
	})
	check("🔄 rTorrent restarted.")
	check("")
	rt.set(func(f *fakeRtorrent) { f.torrents = f.torrents[1:] })
	check("") // losing one torrent is no restart
	rt.set(func(f *fakeRtorrent) { f.torrents[0].Age++ })
	check("🔄 rTorrent restarted.")
	rt.set(func(f *fakeRtorrent) { f.torrents = nil })
	check("")
}

// Notifications that could not be sent, as while Telegram is down, are sent
// at a later check, in order, unless the chat stopped wanting them or they
// grew too old.
func TestUnsentNotificationsAreSentLater(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	app.retryDelay = time.Millisecond
	subscribe(t, app, 111, eventCompleted)
	ctx, w := context.Background(), &watcher{}
	start := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) []string {
		now := start.Add(time.Duration(seconds) * time.Second)
		app.checkOutbox(ctx, now)
		app.checkEvents(ctx, w, now)
		return drain(telegramFake)
	}
	at(0)

	telegramFake.serverErrors = 100
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[1].Finished = 9000 })
	if sent := at(30); len(sent) != 0 || len(app.outbox.waiting) != 1 {
		t.Fatalf("while Telegram fails: sent %q, %d wait", sent, len(app.outbox.waiting))
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[2].Finished = 9001 })
	at(60)
	telegramFake.serverErrors = 0
	if sent := at(90); len(sent) != 0 {
		t.Fatalf("tried again after %q, sooner than the wait", sent)
	}
	if sent := at(180); len(sent) != 2 || !strings.HasPrefix(sent[0], "✅ Completed: Ubuntu") || !strings.HasPrefix(sent[1], "✅ Completed: Arch") {
		t.Fatalf("once Telegram is back = %q", sent)
	}
	if sent := at(210); len(sent) != 0 || len(app.outbox.waiting) != 0 {
		t.Fatalf("sent twice: %q", sent)
	}

	// Too old, or for a chat that no longer wants them, they are dropped.
	telegramFake.serverErrors = 100
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[3].Finished = 9002 })
	at(240)
	telegramFake.serverErrors = 0
	if sent := at(240 + int(maxNoticeAge/time.Second) + 30); len(sent) != 0 || len(app.outbox.waiting) != 0 {
		t.Fatalf("a day later = %q", sent)
	}
	telegramFake.serverErrors = 100
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[4].Finished = 9003 })
	at(100000)
	subscribe(t, app, 111, eventErrors)
	telegramFake.serverErrors = 0
	if sent := at(100090); len(sent) != 0 || len(app.outbox.waiting) != 0 {
		t.Fatalf("after unsubscribing = %q", sent)
	}
}

func TestFormatMinutes(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0m", 29 * time.Second: "0m", 31 * time.Second: "1m", 59 * time.Minute: "59m",
		time.Hour: "1h", 90 * time.Minute: "1h30m", 25*time.Hour + time.Minute: "25h1m",
	} {
		if got := formatMinutes(d); got != want {
			t.Errorf("formatMinutes(%s) = %q, want %q", d, got, want)
		}
	}
}

// Names and messages of any length leave a notification one message long.
func TestNotificationsFitAMessage(t *testing.T) {
	long := strings.Repeat("long ", 800)
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	subscribe(t, app, 111, eventErrors)
	ctx, w := context.Background(), &watcher{}
	app.checkEvents(ctx, w, time.Now())
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[0].State, f.torrents[0].Message = rtapi.Error, "Tracker: ["+long+"]" })
	app.checkEvents(ctx, w, time.Now())
	if sent := drain(telegramFake); len(sent) != 1 || !strings.HasPrefix(sent[0], "⚠️ Error: Debian\nTracker: [long ") || telegramLength(sent[0]) > maxCardMessage+50 {
		t.Errorf("an error with a long message came as %d messages: %.60q", len(sent), sent)
	}

	var alone, shared rtapi.Torrents
	var events []event
	for i := range 12 {
		alone = append(alone, &rtapi.Torrent{Name: long, Message: fmt.Sprint(i, " ", long)})
		shared = append(shared, &rtapi.Torrent{Name: long, Message: fmt.Sprint(i/2, " ", long)})
		events = append(events, event{kind: eventCompleted, line: long})
	}
	for name, text := range map[string]string{
		"errors of one torrent each": errorGroups(alone), "errors of two torrents each": errorGroups(shared),
		"completed torrents": together(events, "✅ Completed: %d downloads")[0].text,
	} {
		if length := telegramLength(text); length > maxTelegramMessage-100 || strings.Count(text, "\n• ") < 6 {
			t.Errorf("%s: %d units, %d lines", name, length, strings.Count(text, "\n• "))
		}
	}
}

// An rTorrent that hangs, and of whose version it is known that it can freeze,
// needs someone to restart it.
func TestAFrozenRTorrentIsNamed(t *testing.T) {
	const hangs, freezes = "🔴 rTorrent is not answering: it took too long", " is known to freeze. If it does not come back, restart it, and update it to 0.16.19 or newer."
	for library, says := range map[string]string{"0.16.12": hangs + ".\nrTorrent 0.9.8" + freezes, "0.16.13": hangs, "": hangs} {
		app, telegramFake, rtorrentFake := buttonApp(t, nil)
		app.rtorrent.Timeout = 50 * time.Millisecond
		subscribe(t, app, 111, eventRtorrent)
		now := time.Now()
		down := func(w *watcher, want string) {
			t.Helper()
			stall := make(chan struct{})
			rtorrentFake.set(func(f *fakeRtorrent) { f.stall = stall })
			app.checkEvents(context.Background(), w, now.Add(time.Minute))
			app.checkEvents(context.Background(), w, now.Add(time.Minute+downAfter))
			close(stall)
			rtorrentFake.set(func(f *fakeRtorrent) { f.stall = nil })
			if sent := drain(telegramFake); len(sent) != 1 || sent[0] != want {
				t.Errorf("libtorrent %q: sent %q, want %q", library, sent, want)
			}
		}
		// Of one that never answered, nobody knows which version it is.
		down(&watcher{}, hangs)

		rtorrentFake.set(func(f *fakeRtorrent) { f.library = library })
		w := &watcher{}
		for range 3 {
			app.checkEvents(context.Background(), w, now)
		}
		if asked := len(rtorrentFake.called("system.client_version")); asked != 1 {
			t.Errorf("asked %d times for the version", asked)
		}
		down(w, says)

		// It is another one once it has restarted.
		rtorrentFake.set(func(f *fakeRtorrent) { f.pid, f.library = 5678, "0.16.33" })
		app.checkEvents(context.Background(), w, now.Add(10*time.Minute))
		drain(telegramFake)
		down(w, hangs)
	}
}

// Another reason than that it took too long has nothing to do with freezing.
func TestAnRTorrentThatIsGoneIsNotFrozen(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, nil)
	subscribe(t, app, 111, eventRtorrent)
	rtorrentFake.set(func(f *fakeRtorrent) { f.library = "0.16.12" })
	w, now := &watcher{}, time.Now()
	app.checkEvents(context.Background(), w, now)
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"system.pid": true} })
	app.checkEvents(context.Background(), w, now.Add(time.Minute))
	app.checkEvents(context.Background(), w, now.Add(time.Minute+downAfter))
	if sent := drain(telegramFake); len(sent) != 1 || !strings.HasPrefix(sent[0], "🔴 rTorrent is not answering: ") || strings.Contains(sent[0], "freeze") {
		t.Errorf("sent %q", sent)
	}
}

// A notification says why rTorrent does not answer, but not where it is.
func TestOutageNoticesHideTheAddress(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	client, err := rtapi.NewClient("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	app.rtorrent = client
	subscribe(t, app, 111, eventRtorrent)
	w, now := &watcher{}, time.Now()
	app.checkEvents(context.Background(), w, now)
	app.checkEvents(context.Background(), w, now.Add(downAfter))
	if sent := drain(telegramFake); len(sent) != 1 || !strings.HasPrefix(sent[0], "🔴 rTorrent is not answering: ") || strings.Contains(sent[0], "127.0.0.1") {
		t.Errorf("sent %q", sent)
	}
	if got := lastSentText(t, telegramFake, app, "version"); !strings.HasPrefix(got, "rTorrent/libtorrent: not answering (") || strings.Contains(got, "127.0.0.1") {
		t.Errorf("version = %q", got)
	}
}
