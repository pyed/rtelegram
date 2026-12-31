package main

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/pyed/rtapi"
)

// /trackers adds up each tracker's torrents, and its buttons list them: only
// those of that very tracker, not of one whose name contains it.
func TestTrackersAddUpAndListTheirTorrents(t *testing.T) {
	torrent := func(name, hash, announce string, size, up uint64) *rtapi.Torrent {
		tracker, err := url.Parse(announce)
		if err != nil {
			t.Fatal(err)
		}
		return &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: rtapi.Seeding, Completed: size, UpTotal: up, Tracker: tracker}
	}
	torrents := rtapi.Torrents{
		torrent("Alien", "A", "https://t.example/a/announce", 5<<30, 1<<30),
		torrent("Brazil", "B", "udp://not.t.example:80/announce", 3<<20, 1<<20),
		torrent("Cosmos", "C", "https://t.example:8443/b/announce", 1<<29, 2<<30),
		{Name: "Dune", Hash: strings.Repeat("D", 40), State: rtapi.Seeding},
	}
	torrents[2].State, torrents[2].Message = rtapi.Error, "Tracker: [Timeout was reached]"
	app, telegramFake, _ := buttonApp(t, torrents)

	command(app, "trackers")
	trackers := nextSent(t, telegramFake)
	if trackers.text != "Trackers\nt.example: 2 torrents, 5.5 GiB, ↑ 3.0 GiB, 1 with errors\nnot.t.example: 1 torrent, 3.0 MiB, ↑ 1.0 MiB\nunknown: 1 torrent, 0 B, ↑ 0 B\n\nTap a tracker to list its torrents. When one has moved: /retrack" {
		t.Fatalf("trackers = %q", trackers.text)
	}
	if got := strings.Join(buttonTexts(trackers.buttons), ","); got != "t.example (2)=to:0,not.t.example (1)=to:1,unknown (1)=to:2" {
		t.Fatalf("tracker buttons = %s", got)
	}
	press(app, master, trackers.messageID, "to:0")
	list := lastEdit(t, telegramFake)
	if list.text != "<aaa> Alien\n<ccc> Cosmos\n" {
		t.Fatalf("t.example = %q", list.text)
	}
	// There is a way back, also after a restart.
	app.screens = screenStore{}
	press(app, master, trackers.messageID, "gr")
	if back := lastEdit(t, telegramFake); !slices.Contains(buttonTexts(list.buttons), "« All trackers=gr") || back.text != trackers.text || !slices.Equal(buttonTexts(back.buttons), buttonTexts(trackers.buttons)) {
		t.Fatalf("back = %q %v", back.text, buttonTexts(back.buttons))
	}
	press(app, master, trackers.messageID, "to:0")
	press(app, master, trackers.messageID, "bk")
	press(app, master, trackers.messageID, "ba:stop")
	if question := lastEdit(t, telegramFake).text; question != "Stop 2 torrents of the tracker t.example?\n• Alien\n• Cosmos" {
		t.Fatalf("stopping them = %q", question)
	}

	command(app, "trackers")
	trackers = nextSent(t, telegramFake)
	for _, stale := range []string{"to:3", "to:-1", "to:x", "lo:0"} {
		press(app, master, trackers.messageID, stale)
		if answer := lastAnswer(t, telegramFake); !answer.alert {
			t.Errorf("%s = %+v", stale, answer)
		}
	}
	press(app, master, trackers.messageID, "to:2")
	if list := lastEdit(t, telegramFake); list.text != "<ddd> Dune\n" {
		t.Errorf("torrents without a tracker = %q", list.text)
	}
}

// More trackers or labels than a message has room for are counted, not cut
// off in the middle, and what follows them stays.
func TestGroupsFitTheirMessage(t *testing.T) {
	groups := make([]group, 500)
	for i := range groups {
		name := fmt.Sprintf("tracker-%03d.example.org", i)
		groups[i] = group{name: name, line: name + ": 1 torrent, ↑ 0 B", count: 1}
	}
	text, keyboard := renderGroups("Trackers", groups, "to", "Tap one.")
	listed := strings.Count(text, ": 1 torrent")
	if telegramLength(text) > maxTelegramMessage || listed < 50 || !strings.HasSuffix(text, fmt.Sprintf("\nand %d more\n\nTap one.", len(groups)-listed)) {
		t.Fatalf("listed %d in %d units: …%q", listed, telegramLength(text), text[len(text)-80:])
	}
	if buttons := buttonTexts(keyboard.InlineKeyboard); len(buttons) != maxGroupButtons || !strings.HasSuffix(buttons[49], "=to:49") {
		t.Fatalf("buttons = %v", buttons)
	}
}

func TestTrackersOfNoTorrents(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	if got := lastSentText(t, telegramFake, app, "trackers"); got != "trackers: No torrents" {
		t.Errorf("trackers = %q", got)
	}
}

// Only lists of a label or a tracker lead back to all of them, and going back
// says when none are left, or why it cannot.
func TestBackToAllLabels(t *testing.T) {
	torrents := rtapi.Torrents{
		{Name: "Alien", Hash: strings.Repeat("A", 40), State: rtapi.Seeding, Label: "films"},
		{Name: "Brazil", Hash: strings.Repeat("B", 40), State: rtapi.Seeding},
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	command(app, "list")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "gr")
	if answer := lastAnswer(t, telegramFake); !answer.alert || len(telegramFake.edits) != 0 {
		t.Fatalf("back from every torrent = %+v", answer)
	}
	command(app, "info aaa")
	press(app, master, nextSent(t, telegramFake).messageID, "gr")
	if answer := lastAnswer(t, telegramFake); !answer.alert || len(telegramFake.edits) != 0 {
		t.Fatalf("back from a card = %+v", answer)
	}
	command(app, "labels films")
	films := nextSent(t, telegramFake)
	if !slices.Contains(buttonTexts(films.buttons), "« All labels=gr") {
		t.Fatalf("buttons = %v", buttonTexts(films.buttons))
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.multicall2": true} })
	press(app, master, films.messageID, "gr")
	if answer := lastAnswer(t, telegramFake); !answer.alert || answer.text == "" || len(telegramFake.edits) != 0 {
		t.Fatalf("back while rTorrent fails = %+v", answer)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = nil })
	press(app, master, films.messageID, "gr")
	if back := lastEdit(t, telegramFake); !strings.HasPrefix(back.text, "Labels\nfilms: 1 torrent") || lastAnswer(t, telegramFake).alert {
		t.Fatalf("back = %q", back.text)
	}
	press(app, master, films.messageID, "lo:0")
	if films := lastEdit(t, telegramFake); !strings.HasPrefix(films.text, "<aaa> Alien\n") || lastAnswer(t, telegramFake).alert {
		t.Fatalf("a label after going back = %q", films.text)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[0].Label = "" })
	press(app, master, films.messageID, "gr")
	if back := lastEdit(t, telegramFake); !strings.HasPrefix(back.text, "No torrent has a label.") || len(back.buttons) != 0 {
		t.Fatalf("back without labels = %q %v", back.text, buttonTexts(back.buttons))
	}
	if app.screenAt(screenKey{111, films.messageID}) != nil {
		t.Fatal("a message without buttons is remembered")
	}
}

// What is searched for is shown as it was typed.
func TestSearchesKeepTheirCapitals(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, greekTorrents())
	command(app, "search ALPha")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "bk")
	if menu := lastEdit(t, telegramFake); menu.text != "What should happen to 1 torrent whose name contains \"ALPha\"?\n• Alpha" {
		t.Errorf("menu = %q", menu.text)
	}
}
