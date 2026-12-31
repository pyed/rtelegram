package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// aFile and aFolder are torrents with their data at a path of rTorrent's
// machine: one file, or a folder of them.
func aFile(hash, state, folder, name string) *rtapi.Torrent {
	return &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: state, Size: 100, Completed: 100, Started: 1,
		Directory: folder, Path: folder + "/" + name}
}

func aFolder(hash, state, folder, name string) *rtapi.Torrent {
	return &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: state, Size: 100, Completed: 100, Started: 1,
		Directory: folder + "/" + name, Path: folder + "/" + name, MultiFile: true}
}

func moveApp(t *testing.T, torrents ...*rtapi.Torrent) (*application, *fakeTelegram, *fakeRtorrent, *bytes.Buffer) {
	t.Helper()
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	logs := &bytes.Buffer{}
	app.logger = log.New(logs, "", 0)
	return app, telegramFake, rtorrentFake, logs
}

// places lists where rTorrent has each torrent, by the first letter of its hash.
func places(rtorrentFake *fakeRtorrent) string {
	var places []string
	rtorrentFake.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			places = append(places, torrent.Hash[:1]+" "+torrent.Directory)
		}
	})
	return strings.Join(places, ", ")
}

func movedData(rtorrentFake *fakeRtorrent) (list []string) {
	rtorrentFake.set(func(f *fakeRtorrent) { list = slices.Clone(f.moved) })
	return list
}

// Moving asks first, saying from where and to where, and what moves along, and
// then has rTorrent do it.
func TestMove(t *testing.T) {
	app, telegramFake, rtorrentFake, _ := moveApp(t,
		aFile("A", rtapi.Seeding, "/downloads/complete", "Film.mkv"),
		aFolder("B", rtapi.Complete, "/downloads/complete", "Show S01"),
		aFolder("C", rtapi.Seeding, "/downloads/complete", "Show S01"), // a cross-seed of it
		aFile("D", rtapi.Seeding, "/downloads/movies", "Other.mkv"),
	)
	ask := func(text string) sentMessage {
		t.Helper()
		command(app, text)
		return nextSent(t, telegramFake)
	}
	question := ask("move aaa movies")
	if want := "Move Film.mkv from complete to movies?"; question.text != want || strings.Join(buttonTexts(question.buttons), ",") != "📁 Move=mv:go,Cancel=mv:no" {
		t.Fatalf("question = %q %v, want %q", question.text, buttonTexts(question.buttons), want)
	}
	if moves := movedData(rtorrentFake); len(moves) != 0 || rtorrentFake.countCalls("d.stop") != 0 {
		t.Fatalf("moved %q before it was asked to", moves)
	}
	press(app, master, question.messageID, "mv:go")
	press(app, master, question.messageID, "mv:go") // a second tap does nothing
	app.wg.Wait()
	if outcome := lastEdit(t, telegramFake); outcome.text != "Moved Film.mkv to movies." || len(outcome.buttons) != 0 {
		t.Errorf("outcome = %q %v", outcome.text, buttonTexts(outcome.buttons))
	}
	if answer := lastAnswer(t, telegramFake); !answer.alert {
		t.Errorf("the second tap got %+v", answer)
	}
	if moves := movedData(rtorrentFake); !slices.Equal(moves, []string{"/downloads/complete/Film.mkv -> /downloads/movies/Film.mkv"}) {
		t.Errorf("moved %q", moves)
	}
	if checks := rtorrentFake.called("execute.capture_nothrow"); len(checks) != 1 || strings.Join(checks[0][5:], " ") !=
		"/downloads/complete/Film.mkv /downloads /downloads/movies /downloads/movies/Film.mkv" {
		t.Errorf("rTorrent was asked to look at %q", checks)
	}

	// Two at once, with a cross-seed, and to a folder that is new. Quotes hold a
	// folder with spaces together.
	question = ask(`mv bbb aaa "new shows/tv"`)
	if want := "Move 2 torrents to new shows/tv?\n• Film.mkv: from movies\n• Show S01: from complete\n\nWith the same data, and so moving along:\n• Show S01\n\n" +
		"No torrent has data in new shows/tv yet."; question.text != want {
		t.Fatalf("question = %q, want %q", question.text, want)
	}
	press(app, master, question.messageID, "mv:go")
	app.wg.Wait()
	if outcome := lastEdit(t, telegramFake).text; outcome != "Moved 3 torrents to new shows/tv.\n• Film.mkv\n• Show S01\n• Show S01" {
		t.Errorf("outcome = %q", outcome)
	}
	want := "A /downloads/new shows/tv, B /downloads/new shows/tv/Show S01, C /downloads/new shows/tv/Show S01, D /downloads/movies"
	if got := places(rtorrentFake); got != want {
		t.Errorf("rTorrent has %s, want %s", got, want)
	}
	rtorrentFake.set(func(f *fakeRtorrent) {
		if states := f.torrents[0].State + f.torrents[1].State + f.torrents[2].State; states != rtapi.Seeding+rtapi.Complete+rtapi.Seeding {
			t.Errorf("states = %s: what ran runs, and nothing else", states)
		}
	})

	// Cancel does nothing, and says so.
	question = ask("move aaa .")
	if question.text != "Move Film.mkv from new shows/tv to the download folder?" {
		t.Errorf("to the download folder = %q", question.text)
	}
	press(app, master, question.messageID, "mv:no")
	if edit := lastEdit(t, telegramFake); edit.text != "Nothing was moved." || len(edit.buttons) != 0 || places(rtorrentFake) != want {
		t.Errorf("cancelled = %q", edit.text)
	}
	press(app, master, question.messageID, "mv:go")
	if app.wg.Wait(); !lastAnswer(t, telegramFake).alert || places(rtorrentFake) != want {
		t.Error("moved after all")
	}

	for text, reply := range map[string]string{
		"move":                     moveUsage,
		"move eee movies":          "move: ",
		"move aaa /etc":            "move: /etc is outside the download root /downloads",
		"move aaa ../etc":          "move: ../etc is outside the download root /downloads",
		"move ddd movies":          "The data of Other.mkv is in movies already.",
		"move ddd aaa movies":      "Move Film.mkv from new shows/tv to movies?\n\nThere already:\n• Other.mkv",
		"move ddd /downloads/":     "Move Other.mkv from movies to the download folder?",
		"move ddd /downloads/a//b": "Move Other.mkv from movies to a/b?\n\nNo torrent has data in a/b yet.",
	} {
		if got := ask(text).text; !strings.HasPrefix(got, reply) || strings.HasSuffix(reply, ".") && got != reply {
			t.Errorf("%s = %q, want %q", text, got, reply)
		}
	}
}

// Without a folder, the question offers those that torrents' data is in, the
// most used first. A reply names another.
func TestChoosingAFolder(t *testing.T) {
	torrents := func() []*rtapi.Torrent {
		return []*rtapi.Torrent{
			aFile("A", rtapi.Seeding, "/downloads/complete", "Film.mkv"),
			aFolder("B", rtapi.Seeding, "/downloads/tv", "Show"),
			aFolder("C", rtapi.Seeding, "/downloads/tv", "Show 2"),
			aFile("D", rtapi.Seeding, "/downloads/movies", "Other.mkv"),
			aFile("E", rtapi.Seeding, "/downloads", "Loose.mkv"),
			aFile("F", rtapi.Seeding, "/elsewhere", "Old.mkv"),
		}
	}
	app, telegramFake, rtorrentFake, _ := moveApp(t, torrents()...)
	command(app, "move aaa")
	picker := nextSent(t, telegramFake)
	if want := "Move Film.mkv from complete to which folder? Choose one, or reply to this message with another, such as movies/new."; picker.text != want {
		t.Fatalf("picker = %q, want %q", picker.text, want)
	}
	if got := strings.Join(buttonTexts(picker.buttons), ","); got != "📁 tv=mv:0,📁 the download folder=mv:1,📁 movies=mv:2,Cancel=mv:no" {
		t.Fatalf("buttons = %s", got)
	}
	if len(picker.buttons) != 3 || len(picker.buttons[0]) != 2 {
		t.Errorf("the buttons are in %d rows", len(picker.buttons))
	}
	// A command in reply is a command, and quotes with nothing in them nothing.
	replyTo(app, picker.messageID, "/count")
	if got := nextSent(t, telegramFake).text; !strings.Contains(got, "Total: 6") {
		t.Errorf("replying /count got %q", got)
	}
	if replyTo(app, picker.messageID, `""`); len(drain(telegramFake)) != 0 {
		t.Error("an empty reply was answered")
	}
	for _, choice := range []string{"mv:3", "mv:-1", "mv:x", "mv:go"} {
		if press(app, master, picker.messageID, choice); !lastAnswer(t, telegramFake).alert {
			t.Errorf("%s was taken", choice)
		}
	}
	press(app, master, picker.messageID, "mv:0")
	if edit := lastEdit(t, telegramFake); edit.text != "Move Film.mkv from complete to tv?" || strings.Join(buttonTexts(edit.buttons), ",") != "📁 Move=mv:go,Cancel=mv:no" {
		t.Fatalf("question = %q %v", edit.text, buttonTexts(edit.buttons))
	}
	press(app, master, picker.messageID, "mv:2") // a button that is gone
	if !lastAnswer(t, telegramFake).alert {
		t.Error("a folder of the picker before was taken")
	}
	// Nor does the question take another folder.
	replyTo(app, picker.messageID, "music")
	if sent := drain(telegramFake); slices.Contains(sent, "See the message you replied to.") {
		t.Errorf("a reply to the question got %q", sent)
	}
	press(app, master, picker.messageID, "mv:go")
	app.wg.Wait()
	if moves := movedData(rtorrentFake); !slices.Equal(moves, []string{"/downloads/complete/Film.mkv -> /downloads/tv/Film.mkv"}) {
		t.Errorf("moved %q", moves)
	}

	// From a card, which was opened from a list, and back to it.
	app, telegramFake, rtorrentFake, _ = moveApp(t, torrents()...)
	command(app, "search other")
	press(app, master, nextSent(t, telegramFake).messageID, "t:"+strings.Repeat("D", 40))
	card := lastEdit(t, telegramFake)
	if !hasButton(card.buttons, "📁 Move") || !hasButton(card.buttons, "« Back") {
		t.Fatalf("card buttons = %v", buttonTexts(card.buttons))
	}
	press(app, master, card.messageID, "a:move")
	if edit := lastEdit(t, telegramFake); !strings.HasPrefix(edit.text, "Move Other.mkv from movies to which folder? ") ||
		strings.Join(buttonTexts(edit.buttons), ",") != "📁 tv=mv:0,📁 the download folder=mv:1,📁 complete=mv:2,« Back=n" {
		t.Fatalf("picker = %q %v", edit.text, buttonTexts(edit.buttons))
	}
	press(app, master, card.messageID, "n")
	if edit := lastEdit(t, telegramFake); edit.text != card.text {
		t.Fatalf("back on the card = %q", edit.text)
	}
	// What is typed after going back is no folder.
	replyTo(app, card.messageID, "music")
	if sent := drain(telegramFake); len(sent) != 1 || strings.Contains(sent[0], "See the message") {
		t.Errorf("a reply to the card got %q", sent)
	}
	press(app, master, card.messageID, "a:move")
	for text, reply := range map[string]string{
		"/etc/cron.d": "move: /etc/cron.d is outside the download root /downloads",
		"..":          "move: .. is outside the download root /downloads",
	} {
		replyTo(app, card.messageID, text)
		if got := nextSent(t, telegramFake).text; !strings.HasPrefix(got, reply) {
			t.Errorf("replying %s got %q, want %q", text, got, reply)
		}
	}
	replyTo(app, card.messageID, "/downloads/new films")
	if got := nextSent(t, telegramFake).text; got != "See the message you replied to." {
		t.Errorf("replying a folder got %q", got)
	}
	question := lastEdit(t, telegramFake)
	if question.text != "Move Other.mkv from movies to new films?\n\nNo torrent has data in new films yet." || strings.Join(buttonTexts(question.buttons), ",") != "📁 Move=mv:go,Cancel=n" {
		t.Fatalf("question = %q %v", question.text, buttonTexts(question.buttons))
	}
	press(app, master, card.messageID, "mv:go")
	app.wg.Wait()
	if edit := lastEdit(t, telegramFake); edit.text != "Moved Other.mkv to new films." || strings.Join(buttonTexts(edit.buttons), ",") != "« Back to the torrent=n" {
		t.Fatalf("outcome = %q %v", edit.text, buttonTexts(edit.buttons))
	}
	press(app, master, card.messageID, "n")
	if edit := lastEdit(t, telegramFake); !strings.Contains(edit.text, "Other.mkv") || !strings.Contains(edit.text, "new films") || !hasButton(edit.buttons, "📁 Move") || !hasButton(edit.buttons, "« Back") {
		t.Fatalf("the card again = %q", edit.text)
	}

	// Of a torrent that went meanwhile, there is nothing to move.
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = append(f.torrents[:3:3], f.torrents[4:]...) })
	press(app, master, card.messageID, "a:move")
	if answer := lastAnswer(t, telegramFake); !answer.alert || answer.text != "it is no longer loaded" {
		t.Errorf("moving a torrent that is gone got %+v", answer)
	}

	// For all of a list, and back to it. A menu's torrents that left the list
	// meanwhile do not move.
	app, telegramFake, rtorrentFake, _ = moveApp(t, torrents()...)
	command(app, "search mkv")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "bk")
	if menu := lastEdit(t, telegramFake); !hasButton(menu.buttons, "📁 Move") {
		t.Fatalf("menu = %v", buttonTexts(menu.buttons))
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[5].Name = "Old" })
	press(app, master, list.messageID, "ba:move")
	if edit := lastEdit(t, telegramFake); edit.text != "Move 3 torrents to which folder? Choose one, or reply to this message with another, such as movies/new.\n• Film.mkv\n• Other.mkv\n• Loose.mkv" ||
		strings.Join(buttonTexts(edit.buttons), ",") != "📁 tv=mv:0,📁 the download folder=mv:1,📁 complete=mv:2,📁 movies=mv:3,« Back=back" {
		t.Fatalf("picker = %q %v", edit.text, buttonTexts(edit.buttons))
	}
	press(app, master, list.messageID, "bc")
	if !lastAnswer(t, telegramFake).alert {
		t.Error("confirmed a move without a folder")
	}
	replyTo(app, list.messageID, `"music videos"`)
	if got := nextSent(t, telegramFake).text; got != "See the message you replied to." {
		t.Errorf("replying a folder got %q", got)
	}
	press(app, master, list.messageID, "mv:go")
	app.wg.Wait()
	if edit := lastEdit(t, telegramFake); edit.text != "Moved 3 torrents to music videos.\n• Film.mkv\n• Other.mkv\n• Loose.mkv" ||
		strings.Join(buttonTexts(edit.buttons), ",") != "« Back to the list=back" {
		t.Fatalf("outcome = %q %v", edit.text, buttonTexts(edit.buttons))
	}
	press(app, master, list.messageID, "back")
	if edit := lastEdit(t, telegramFake); !strings.Contains(edit.text, "Loose.mkv") || strings.Contains(edit.text, "Old") {
		t.Errorf("the list again = %q", edit.text)
	}
	if got := places(rtorrentFake); !strings.HasSuffix(got, "F /elsewhere") {
		t.Errorf("rTorrent has %s", got)
	}

	// Not for the whole library.
	command(app, "list")
	list = nextSent(t, telegramFake)
	press(app, master, list.messageID, "bk")
	if menu := lastEdit(t, telegramFake); hasButton(menu.buttons, "📁 Move") {
		t.Errorf("the menu of every torrent = %v", buttonTexts(menu.buttons))
	}
	if press(app, master, list.messageID, "ba:move"); !lastAnswer(t, telegramFake).alert {
		t.Error("moving the whole library was offered")
	}

	// With no other folder to offer, one has to be typed.
	app, telegramFake, _, _ = moveApp(t, aFile("A", rtapi.Seeding, "/downloads", "Film.mkv"), aFile("B", rtapi.Seeding, "/elsewhere", "Old.mkv"))
	command(app, "move aaa")
	if picker := nextSent(t, telegramFake); picker.text != "Move Film.mkv from the download folder to which folder? Reply to this message with one, such as movies/new." ||
		strings.Join(buttonTexts(picker.buttons), ",") != "Cancel=mv:no" {
		t.Errorf("picker = %q %v", picker.text, buttonTexts(picker.buttons))
	}
}

// Only the most used folders are offered, by what tells them apart.
func TestManyFoldersToChooseFrom(t *testing.T) {
	torrents := []*rtapi.Torrent{aFile("A", rtapi.Seeding, "/downloads", "Film.mkv")}
	long := "/downloads/" + strings.Repeat("a long way down/", 5)
	for i := range 30 {
		torrent := aFile("B", rtapi.Seeding, long+string(rune('a'+i%26))+string(rune('a'+i/26)), "x")
		torrent.Hash = hashOf(torrent.Directory)
		torrents = append(torrents, torrent)
	}
	app, telegramFake, _, _ := moveApp(t, torrents...)
	command(app, "move aaa")
	buttons := buttonTexts(nextSent(t, telegramFake).buttons)
	if len(buttons) != maxFolderChoices+1 || buttons[0] != "📁 …down/a long way down/a long way down/aa=mv:0" {
		t.Errorf("buttons = %q", buttons)
	}
	for name, want := range map[string]string{
		strings.Repeat("é", maxButtonRunes):         strings.Repeat("é", maxButtonRunes),
		"x" + strings.Repeat("é", maxButtonRunes):   "…" + strings.Repeat("é", maxButtonRunes-1),
		"xyz" + strings.Repeat("é", maxButtonRunes): "…" + strings.Repeat("é", maxButtonRunes-1),
	} {
		if got := folderButton(name); got != want {
			t.Errorf("the button for %s says %s, want %s", name, got, want)
		}
	}
}

// Torrents with the same data move together, also when each was asked for.
func TestMovingTorrentsWithTheSameData(t *testing.T) {
	app, telegramFake, rtorrentFake, _ := moveApp(t, aFolder("A", rtapi.Seeding, "/downloads", "Show"), aFolder("B", rtapi.Seeding, "/downloads", "Show"))
	command(app, "move aaa bbb tv")
	question := nextSent(t, telegramFake)
	if want := "Move 2 torrents to tv?\n• Show: from the download folder\n• Show: from the download folder\n\nNo torrent has data in tv yet."; question.text != want {
		t.Errorf("question = %q, want %q", question.text, want)
	}
	press(app, master, question.messageID, "mv:go")
	app.wg.Wait()
	if got := places(rtorrentFake); got != "A /downloads/tv/Show, B /downloads/tv/Show" || len(movedData(rtorrentFake)) != 1 {
		t.Errorf("rTorrent has %s", got)
	}
}

// All of the disk can be the download folder.
func TestMovingAnywhere(t *testing.T) {
	app, telegramFake, rtorrentFake, _ := moveApp(t, aFile("A", rtapi.Seeding, "/downloads/complete", "Film"), aFile("B", rtapi.Seeding, "/media/films", "Other"))
	app.downloadRoot = "/"
	for _, step := range []struct{ command, question, outcome, places string }{
		{"move aaa /media/films", "Move Film from downloads/complete to media/films?", "Moved Film to media/films.", "A /media/films, B /media/films"},
		{"move aaa /", "Move Film from media/films to the download folder?", "Moved Film to the download folder.", "A /, B /media/films"},
	} {
		command(app, step.command)
		question := nextSent(t, telegramFake)
		press(app, master, question.messageID, "mv:go")
		app.wg.Wait()
		if got := lastEdit(t, telegramFake).text; question.text != step.question || got != step.outcome || places(rtorrentFake) != step.places {
			t.Errorf("%s: %q, %q, and rTorrent has %s", step.command, question.text, got, places(rtorrentFake))
		}
	}
}

// A folder is a torrent's own when it is called what the torrent is, or what
// another torrent with the same data is. Files are called anything.
func TestFoldersNamedAfterTorrents(t *testing.T) {
	named := func(hash, name, directory string) *rtapi.Torrent {
		return &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: rtapi.Seeding, Directory: directory, MultiFile: true}
	}
	file := aFile("A", rtapi.Seeding, "/downloads", "film.2160p.mkv")
	file.Name = "Film"
	app, telegramFake, _, _ := moveApp(t, file, named("B", "Some/Show", "/downloads/Some_Show"),
		named("C", "The.Show.S01", "/downloads/The Show"), named("D", "The Show", "/downloads/The Show"), named("E", "a show", "/downloads/The Show"))
	for text, want := range map[string]string{
		"move aaa tv": "Move Film from the download folder to tv?",
		"move bbb tv": "Move Some/Show from the download folder to tv?",
		"move ccc tv": "Move The.Show.S01 from the download folder to tv?\n\nWith the same data, and so moving along:\n• The Show\n• a show",
	} {
		if got := lastSentText(t, telegramFake, app, text); !strings.HasPrefix(got, want) {
			t.Errorf("%s = %q, want %q", text, got, want)
		}
	}
}

// However many torrents and reasons there are, the question and the report fit
// a message.
func TestMovesOfManyTorrents(t *testing.T) {
	name := func(kind string, i int) string {
		return kind + strings.Repeat(" long name", 13) + string(rune('A'+i%26)) + string(rune('A'+i/26))
	}
	var torrents []*rtapi.Torrent
	add := func(torrent *rtapi.Torrent) {
		torrent.Hash = hashOf(torrent.Directory + torrent.Name)
		torrents = append(torrents, torrent)
	}
	for i := range 40 {
		add(aFile("", rtapi.Seeding, "/downloads", name("film", i)))
		add(aFile("", rtapi.Hashing, "/downloads", name("checked", i)))
		add(aFile("", rtapi.Seeding, "/downloads/films", name("sorted", i)))
	}
	app, telegramFake, _, _ := moveApp(t, torrents...)
	command(app, "search name")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "bk:move")
	replyTo(app, list.messageID, "films")
	question := lastEdit(t, telegramFake).text
	press(app, master, list.messageID, "mv:go")
	app.wg.Wait()
	report := lastEdit(t, telegramFake).text
	for start, text := range map[string]string{"Move 40 torrents to films?\n• film long name": question, "Moved 40 torrents to films.\n• film long name": report} {
		if length := telegramLength(text); length > maxPageText || length < maxPageText-10 || !strings.HasPrefix(text, start) {
			t.Errorf("%d characters: %.100q", length, text)
		}
	}
}

// What is gone, or moved by someone else, since the question is not moved.
func TestMovingWhatIsGone(t *testing.T) {
	app, telegramFake, rtorrentFake, _ := moveApp(t, aFile("A", rtapi.Seeding, "/downloads", "Film"), aFile("B", rtapi.Seeding, "/downloads", "Other"))
	for _, meanwhile := range []struct {
		change func(f *fakeRtorrent)
		want   string
	}{
		{func(f *fakeRtorrent) { f.torrents[0].Directory = "/downloads/tv" }, "The data of Film is in tv already."},
		{func(f *fakeRtorrent) { f.torrents = f.torrents[1:] }, "None of those torrents is loaded any more."},
	} {
		rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[0].Directory = "/downloads" })
		command(app, "move aaa tv")
		question := nextSent(t, telegramFake)
		rtorrentFake.set(meanwhile.change)
		press(app, master, question.messageID, "mv:go")
		app.wg.Wait()
		if got := lastEdit(t, telegramFake).text; got != meanwhile.want {
			t.Errorf("outcome = %q, want %q", got, meanwhile.want)
		}
	}
	if moves := movedData(rtorrentFake); len(moves) != 0 {
		t.Errorf("moved %q", moves)
	}
}

// Data that others may use, or that cannot go there, stays, and the reply says
// why before anything is asked of rTorrent.
func TestWhatCannotMove(t *testing.T) {
	for name, test := range map[string]struct {
		torrents []*rtapi.Torrent
		command  string
		want     string
	}{
		"being checked": {[]*rtapi.Torrent{aFile("A", rtapi.Hashing, "/downloads", "Film")}, "move aaa movies", "Film: rTorrent is checking its data"},
		"a cross-seed being checked": {[]*rtapi.Torrent{aFile("A", rtapi.Seeding, "/downloads", "Film"), aFile("B", rtapi.Hashing, "/downloads", "Film")},
			"move aaa movies", "Film: rTorrent is checking its data"},
		"no metadata yet": {[]*rtapi.Torrent{aFile("A", rtapi.Leeching, "/downloads", strings.Repeat("a", 40)+".meta")}, "move aaa movies",
			strings.Repeat("a", 40) + ".meta: it is a magnet link that has no metadata yet"},
		"data inside it": {[]*rtapi.Torrent{aFolder("A", rtapi.Seeding, "/downloads", "Show"), aFile("B", rtapi.Seeding, "/downloads/Show", "Extra")},
			"move aaa tv", "Show: its data overlaps that of Extra"},
		"data around it": {[]*rtapi.Torrent{aFile("A", rtapi.Seeding, "/downloads/Show", "Extra"), aFolder("B", rtapi.Seeding, "/downloads", "Show")},
			"move aaa tv", "Extra: its data overlaps that of Show"},
		"a folder of another name": {[]*rtapi.Torrent{{Name: "Show", Hash: strings.Repeat("A", 40), State: rtapi.Seeding, Directory: "/downloads/mixed", MultiFile: true}},
			"move aaa tv", "Show: its folder, /downloads/mixed, is not named after it, and may hold other files"},
		"into itself": {[]*rtapi.Torrent{aFolder("A", rtapi.Seeding, "/downloads", "Show")}, "move aaa Show/more", "Show: that folder is part of its data"},
		"another's data there": {[]*rtapi.Torrent{aFolder("A", rtapi.Seeding, "/downloads", "Show"), aFolder("B", rtapi.Stopped, "/downloads/tv", "Show")},
			"move aaa tv", "Show: Show has its data at /downloads/tv/Show"},
		"another's data inside what would be there": {[]*rtapi.Torrent{aFolder("A", rtapi.Seeding, "/downloads", "Show"), aFile("B", rtapi.Stopped, "/downloads/tv/Show", "Extra")},
			"move aaa tv", "Show: Extra has its data at /downloads/tv/Show"},
	} {
		t.Run(name, func(t *testing.T) {
			app, telegramFake, rtorrentFake, _ := moveApp(t, test.torrents...)
			command(app, test.command)
			reply := nextSent(t, telegramFake)
			if _, folder, _ := strings.Cut(test.command, "aaa "); reply.text != "Nothing can move to "+folder+".\n\nNot moving:\n• "+test.want || len(reply.buttons) != 0 {
				t.Errorf("reply = %q %v, want %q", reply.text, buttonTexts(reply.buttons), test.want)
			}
			if rtorrentFake.countCalls("execute.capture_nothrow")+rtorrentFake.countCalls("d.stop") != 0 {
				t.Error("rTorrent was asked to move it")
			}
			// A card says so too, with a way back.
			command(app, "info aaa")
			card := nextSent(t, telegramFake)
			press(app, master, card.messageID, "a:move")
			replyTo(app, card.messageID, test.command[len("move aaa "):])
			if edit := lastEdit(t, telegramFake); edit.text != reply.text || strings.Join(buttonTexts(edit.buttons), ",") != "« Back=n" {
				t.Errorf("on the card = %q %v", edit.text, buttonTexts(edit.buttons))
			}
		})
	}
	// A folder with a file of another torrent in it is no reason: rTorrent does
	// not overwrite anything.
	app, telegramFake, _, _ := moveApp(t, aFile("A", rtapi.Seeding, "/downloads", "Film"),
		&rtapi.Torrent{Name: "Loose files", Hash: strings.Repeat("B", 40), State: rtapi.Seeding, Directory: "/downloads/movies", MultiFile: true})
	if got := lastSentText(t, telegramFake, app, "move aaa movies"); got != "Move Film from the download folder to movies?\n\nNo torrent has data in movies yet." {
		t.Errorf("into a folder that is a torrent's = %q", got)
	}
	// Two with one name cannot both go.
	app, telegramFake, _, _ = moveApp(t, aFile("A", rtapi.Seeding, "/downloads/a", "Film"), aFile("B", rtapi.Seeding, "/downloads/b", "Film"))
	if got := lastSentText(t, telegramFake, app, "move aaa bbb movies"); got != "Move Film from a to movies?\n\nNo torrent has data in movies yet.\n\nNot moving:\n• Film: Film, which moves there too, has the same name" {
		t.Errorf("two of one name = %q", got)
	}
	// Nothing moves while nobody knows where some data is.
	app, telegramFake, _, _ = moveApp(t, aFile("A", rtapi.Seeding, "/downloads", "Film"), &rtapi.Torrent{Name: "a/b", Hash: strings.Repeat("B", 40), State: rtapi.Stopped, Directory: "/downloads"})
	if got := lastSentText(t, telegramFake, app, "move aaa movies"); got != "move: rTorrent did not report where a/b keeps its data, and they may share it" {
		t.Errorf("with data nobody knows where = %q", got)
	}
}

// Links on this machine's disks tell which paths are the same.
func TestMoveFollowsLinks(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]int{"disk/Show/1.mkv": 1})
	if err := os.Symlink(filepath.Join(root, "disk"), filepath.Join(root, "link")); err != nil {
		t.Skip(err)
	}
	app, telegramFake, _, _ := moveApp(t, aFolder("A", rtapi.Seeding, "/downloads/disk", "Show"), aFolder("B", rtapi.Seeding, "/downloads/link", "Show"))
	app.paths = mapped(t, "/downloads", root)
	if got := lastSentText(t, telegramFake, app, "move aaa tv"); !strings.HasSuffix(got, "Show: its data overlaps that of Show") {
		t.Errorf("one of two paths to the same data = %q", got)
	}
}

// What rTorrent finds wrong stays where it is, and the rest moves.
func TestMovesThatFail(t *testing.T) {
	app, telegramFake, rtorrentFake, logs := moveApp(t,
		aFile("A", rtapi.Seeding, "/downloads", "a"), aFile("B", rtapi.Seeding, "/downloads", "b"), aFile("C", rtapi.Seeding, "/downloads", "c"))
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.immovable = map[string]string{"/downloads/b": "there is something at /downloads/movies/b already"}
		f.missing = map[string]bool{"/downloads/movies": true}
	})
	command(app, "move aaa bbb movies")
	question := nextSent(t, telegramFake)
	press(app, master, question.messageID, "mv:go")
	app.wg.Wait()
	want := "Moved a to movies.\n\n⚠️ Running before, and not now:\n• a: rTorrent does not say why. Does /downloads/movies exist, and may rTorrent write to it?" +
		"\n\nNot moved:\n• b: there is something at /downloads/movies/b already"
	if got := lastEdit(t, telegramFake).text; got != want {
		t.Errorf("outcome = %q, want %q", got, want)
	}
	if !strings.Contains(logs.String(), "[ERROR] moving the data of b to /downloads/movies: rtapi: move data: there is something at ") {
		t.Errorf("log = %q", logs)
	}

	for name, change := range map[string]func(f *fakeRtorrent){
		"Download directory is protected: '/downloads/tv'": func(f *fakeRtorrent) { f.protected = map[string]bool{"/downloads/tv": true} },
		"Bad return code": func(f *fakeRtorrent) { f.faults = map[string]bool{"mv": true} },
	} {
		app, telegramFake, rtorrentFake, _ := moveApp(t, aFile("C", rtapi.Seeding, "/downloads", "c"))
		rtorrentFake.set(change)
		command(app, "move ccc tv")
		press(app, master, nextSent(t, telegramFake).messageID, "mv:go")
		app.wg.Wait()
		if got := lastEdit(t, telegramFake).text; got != "Nothing moved to tv.\n\nNot moved:\n• c: rTorrent refused: "+name {
			t.Errorf("outcome = %q, want %q", got, name)
		}
		rtorrentFake.set(func(f *fakeRtorrent) {
			if f.torrents[0].State != rtapi.Seeding || f.torrents[0].Directory != "/downloads" || len(f.moved) != 0 {
				t.Errorf("%s: the torrent is %+v", name, f.torrents[0])
			}
		})
	}
}

// When rTorrent does not answer, the bot looks whether it did as asked.
func TestMovesWithoutAnAnswer(t *testing.T) {
	const slow = "rTorrent is not answering: it took too long"
	for name, test := range map[string]struct {
		lost  string // answers to requests with this get lost
		later bool   // and all after them, or, with gone, the torrents
		gone  bool
		want  string
		moved int
	}{
		"it moved":      {"execute.raw_nothrow", false, false, "Moved 2 torrents to tv.\n• a\n• b", 2},
		"it did not":    {"execute.capture_nothrow", false, false, "Nothing moved to tv.\n\nNot moved:\n• a: " + slow + "\n• b: " + slow, 0},
		"it went away":  {"execute.raw_nothrow", true, false, "Nothing moved to tv.\n\nNot moved:\n• a: " + slow + ", so look where it is before trying again\n• b: it was not tried, since " + slow, 1},
		"it is gone":    {"execute.raw_nothrow", false, true, "Nothing moved to tv.\n\nNot moved:\n• a: " + slow + ", so look where it is before trying again\n• b: it was not tried, since " + slow, 1},
		"it hangs soon": {"execute.capture_nothrow", true, false, "Nothing moved to tv.\n\nNot moved:\n• a: " + slow + ", so look where it is before trying again\n• b: it was not tried, since " + slow, 0},
	} {
		t.Run(name, func(t *testing.T) {
			app, telegramFake, rtorrentFake, _ := moveApp(t, aFile("A", rtapi.Seeding, "/downloads", "a"), aFile("B", rtapi.Seeding, "/downloads", "b"))
			command(app, "move aaa bbb tv")
			question := nextSent(t, telegramFake)
			lost := false
			app.rtorrent.HTTPClient = &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
				body, _ := io.ReadAll(request.Body)
				request.Body = io.NopCloser(bytes.NewReader(body))
				response, err := rtorrentFake.RoundTrip(request)
				if lost && test.later || strings.Contains(string(body), test.lost) {
					lost = true
					if test.gone {
						rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = nil })
					}
					return nil, context.DeadlineExceeded
				}
				return response, err
			})}
			press(app, master, question.messageID, "mv:go")
			app.wg.Wait()
			if got := lastEdit(t, telegramFake).text; got != test.want {
				t.Errorf("outcome = %q, want %q", got, test.want)
			}
			if moves := movedData(rtorrentFake); len(moves) != test.moved {
				t.Errorf("moved %q", moves)
			}
		})
	}
	// Nor is anything asked while rTorrent is down.
	app, telegramFake, _, _ := moveApp(t, aFile("A", rtapi.Seeding, "/downloads", "a"))
	command(app, "move aaa tv")
	question := nextSent(t, telegramFake)
	takeDown(t, app)
	press(app, master, question.messageID, "mv:go")
	app.wg.Wait()
	if got := lastEdit(t, telegramFake).text; !strings.HasPrefix(got, "Nothing was moved: rTorrent is not answering: ") {
		t.Errorf("with rTorrent down = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "move aaa"); !strings.HasPrefix(got, "move: rTorrent is not answering: ") {
		t.Errorf("/move with rTorrent down = %q", got)
	}
}

// After a restart, a question about moving is forgotten, but its way back to
// the card or the list works.
func TestQuestionsAboutMovingDoNotSurviveARestart(t *testing.T) {
	app, telegramFake, rtorrentFake, _ := moveApp(t, aFile("A", rtapi.Seeding, "/downloads", "Film.mkv"), aFile("B", rtapi.Seeding, "/downloads", "Other.mkv"))
	for open, back := range map[string]string{"info aaa": "n", "search mkv": "back"} {
		command(app, open)
		message := nextSent(t, telegramFake)
		for _, button := range map[string][]string{"n": {"a:move"}, "back": {"bk", "ba:move"}}[back] {
			press(app, master, message.messageID, button)
		}
		replyTo(app, message.messageID, "tv")
		nextSent(t, telegramFake)
		app.screens = screenStore{}
		press(app, master, message.messageID, "mv:go")
		app.wg.Wait()
		if moves := movedData(rtorrentFake); len(moves) != 0 || !lastAnswer(t, telegramFake).alert {
			t.Errorf("%s: moved %q", open, moves)
		}
		press(app, master, message.messageID, back)
		if edit := lastEdit(t, telegramFake); edit.text != message.text {
			t.Errorf("%s: back = %q, want %q", open, edit.text, message.text)
		}
	}
}

// A rule moves what comes to match into its folder, once: what is taken from
// there afterwards stays where it went.
func TestRulesMoveData(t *testing.T) {
	bench := newRuleBench(t, rtapi.Torrents{
		aFile("A", rtapi.Seeding, "/downloads/complete", "film a"),
		aFile("B", rtapi.Leeching, "/downloads/complete", "film b"),
		aFile("C", rtapi.Seeding, "/downloads/movies/best", "film c"),
		aFile("D", rtapi.Hashing, "/downloads/complete", "film d"),
		aFile("E", rtapi.Seeding, "/downloads/complete", "a show"),
	})
	app, telegramFake := bench.app, bench.telegram
	for text, want := range map[string]string{
		"rules add films move film":               "rules: say to which folder, as move=movies",
		"rules add films move= film":              "rules: say to which folder, as move=movies",
		"rules add films move=/etc film":          "rules: /etc is outside the download root /downloads",
		"rules add films move=. film":             "rules: name a folder inside the download folder, where all data is already",
		"rules add films move=/downloads/ film":   "rules: name a folder inside the download folder, where all data is already",
		`rules add f move="new films" nosuchname`: "Rule f moves torrents matching nosuchname to new films.\n\nIt has nothing to do now.\n\nOnce it is on, it checks every 15 minutes.",
	} {
		if got := lastSentText(t, telegramFake, app, text); !strings.HasPrefix(got, want) {
			t.Errorf("%s = %q, want %q", text, got, want)
		}
	}
	// One that is not running shows that finished downloads move, too.
	command(app, "rules add films move=./movies/ film -is:downloading")
	draft := nextSent(t, telegramFake)
	if want := "Rule films moves torrents matching film -is:downloading to movies.\n\nIt would do this to 1 torrent now:\n• film a\n\n" +
		"Turning it on does this to them now; after that, it checks every 15 minutes."; draft.text != want {
		t.Fatalf("draft = %q, want %q", draft.text, want)
	}
	press(app, master, draft.messageID, "ru:on")
	app.wg.Wait()
	if got := lastEdit(t, telegramFake).text; got != "Rule films is on: it moves torrents matching film -is:downloading to movies.\n\nMoved film a to movies." {
		t.Fatalf("turned on = %q", got)
	}
	if rules := bench.rules(); len(rules) != 1 || rules[0].command() != "/rules add films move=movies film -is:downloading" {
		t.Errorf("rules = %+v", rules)
	}
	if sent := bench.check(); len(sent) != 0 {
		t.Errorf("a check with nothing to do said %q", sent)
	}

	// film b finishes, film d is checked, and a person moves film a away.
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents[0].Directory = "/downloads/keep"
		f.torrents[1].State, f.torrents[3].State = rtapi.Seeding, rtapi.Seeding
	})
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule films\nMoved 2 torrents to movies.\n• film b\n• film d" {
		t.Errorf("the next check said %q", sent)
	}
	want := "A /downloads/keep, B /downloads/movies, C /downloads/movies/best, D /downloads/movies, E /downloads/complete"
	if got := places(bench.rtorrent); got != want {
		t.Errorf("rTorrent has %s, want %s", got, want)
	}
	// So it is after a restart of the bot, as the state says, and for a second
	// rule, which moves film b on: neither takes back what the other took.
	bench.app.ruleMemories = nil
	bench.app.state.data.Rules = append(bench.app.state.data.Rules, torrentRule{Name: "best", Action: bulkMove, Folder: "best", Filter: `"film b"`, ChatID: 111})
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule best\nMoved film b to best." {
		t.Errorf("a second rule said %q", sent)
	}
	for range 3 {
		if sent := bench.check(); len(sent) != 0 {
			t.Errorf("the rules went on: %q", sent)
		}
	}
	// What the state keeps is no more than what is loaded, and goes with the rule.
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents[:0:0], append(f.torrents[1:], aFile("F", rtapi.Seeding, "/downloads", "film f"))...)
	})
	bench.check()
	if marks := bench.app.state.data.Moved["films"]; strings.Join(marks, " ") != strings.Repeat("B", 16)+" "+strings.Repeat("D", 16)+" "+strings.Repeat("F", 16) {
		t.Errorf("moved by films: %q", marks)
	}
	command(app, "rules del films")
	if moved := bench.app.state.data.Moved; len(moved) != 1 || moved["best"] == nil {
		t.Errorf("after the rule went: %v", moved)
	}
}

// What a rule cannot move it says once, and tries again after a while.
func TestRulesThatCannotMove(t *testing.T) {
	bench := newRuleBench(t, rtapi.Torrents{aFile("A", rtapi.Seeding, "/downloads", "film")}, torrentRule{Name: "films", Action: bulkMove, Folder: "movies", Filter: "film"})
	const taken = "there is something at /downloads/movies/film already"
	bench.rtorrent.set(func(f *fakeRtorrent) { f.immovable = map[string]string{"/downloads/film": taken} })
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule films\nNothing moved to movies.\n\nNot moved:\n• film: "+taken {
		t.Fatalf("said %q", sent)
	}
	// It tries again an hour later, then two hours, and so on, up to a day.
	var tries []int
	bench.rtorrent.set(func(f *fakeRtorrent) { f.calls = nil })
	for i := 1; i <= 4*(1+2+4+8+16+24+24); i++ {
		if sent := bench.check(); len(sent) != 0 {
			t.Fatalf("after %s it said %q", time.Duration(i)*rulesInterval, sent)
		}
		if bench.rtorrent.countCalls("execute.capture_nothrow") > 0 {
			tries = append(tries, i/4)
			bench.rtorrent.set(func(f *fakeRtorrent) { f.calls = nil })
		}
	}
	if !slices.Equal(tries, []int{1, 3, 7, 15, 31, 55, 79}) {
		t.Errorf("tried again after %v hours", tries)
	}
	// Another reason is news, and so is that it moved.
	bench.rtorrent.set(func(f *fakeRtorrent) { f.immovable["/downloads/film"] = "there is no data at /downloads/film" })
	var sent []string
	for range 4 * 24 {
		sent = append(sent, bench.check()...)
	}
	if len(sent) != 1 || !strings.HasSuffix(sent[0], "there is no data at /downloads/film") {
		t.Errorf("with another reason it said %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.immovable = nil })
	sent = nil
	for range 4 * 24 {
		sent = append(sent, bench.check()...)
	}
	if len(sent) != 1 || sent[0] != "🤖 Rule films\nMoved film to movies." {
		t.Errorf("once it can, it said %q", sent)
	}

	// A torrent with the same data that came since is no news, either.
	bench = newRuleBench(t, rtapi.Torrents{aFile("A", rtapi.Seeding, "/downloads", "film")}, torrentRule{Name: "films", Action: bulkMove, Folder: "movies", Filter: "label:-", Muted: true})
	bench.rtorrent.set(func(f *fakeRtorrent) { f.immovable = map[string]string{"/downloads/film": taken} })
	if sent := bench.check(); len(sent) != 1 || !strings.HasSuffix(sent[0], taken) { // which a muted rule says, too
		t.Errorf("said %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, aFile("B", rtapi.Seeding, "/downloads", "film"))
		f.torrents[1].Label = "cross-seed"
	})
	for range 8 {
		if sent := bench.check(); len(sent) != 0 {
			t.Errorf("with a cross-seed it said %q", sent)
		}
	}
	// Muted, it does not say what it moved.
	bench.rtorrent.set(func(f *fakeRtorrent) { f.immovable = nil })
	for range 16 {
		if sent := bench.check(); len(sent) != 0 {
			t.Errorf("a muted rule said %q", sent)
		}
	}
	if got := places(bench.rtorrent); got != "A /downloads/movies, B /downloads/movies" {
		t.Errorf("rTorrent has %s", got)
	}

	// Nor does it say more than once that its folder is no good any more, or that
	// nobody knows where some data is.
	bench = newRuleBench(t, rtapi.Torrents{aFile("A", rtapi.Seeding, "/downloads", "film")}, torrentRule{Name: "films", Action: bulkMove, Folder: "/downloads/movies", Filter: "film"})
	bench.app.downloadRoot = "/data"
	if sent := append(bench.check(), bench.check()...); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule films\nIt moves nothing: /downloads/movies is outside the download root /data") {
		t.Errorf("with another download root it said %q", sent)
	}
	bench.app.downloadRoot = ""
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, &rtapi.Torrent{Name: "a/b", Hash: strings.Repeat("B", 40), State: rtapi.Stopped, Directory: "/downloads"})
	})
	if sent := append(bench.check(), bench.check()...); len(sent) != 1 || sent[0] != "🤖 Rule films\nNothing was moved: rTorrent did not report where a/b keeps its data, and they may share it" {
		t.Errorf("with data nobody knows where it said %q", sent)
	}
	if moves := movedData(bench.rtorrent); len(moves) != 0 {
		t.Errorf("moved %q", moves)
	}
	// Once that is solved, it says so when it comes back.
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[1].Path = "/downloads/a_b" })
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule films\nMoved film to movies." {
		t.Errorf("once all places are known it said %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents[1].Path = ""
		f.torrents = append(f.torrents, aFile("C", rtapi.Seeding, "/downloads", "film 2"))
	})
	if sent := append(bench.check(), bench.check()...); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule films\nNothing was moved: ") {
		t.Errorf("when it was not known again it said %q", sent)
	}
}

// Data that a rule moved, and a person took elsewhere, stays there when a
// torrent with the same data comes that the rule did not see before.
func TestRulesLeaveWhatPeopleMoved(t *testing.T) {
	bench := newRuleBench(t, rtapi.Torrents{aFile("A", rtapi.Seeding, "/downloads", "film")}, torrentRule{Name: "films", Action: bulkMove, Folder: "movies", Filter: "film"})
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule films\nMoved film to movies." {
		t.Fatalf("said %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents[0].Directory, f.torrents[0].Path = "/downloads/best", "/downloads/best/film"
		f.torrents = append(f.torrents, aFile("B", rtapi.Seeding, "/downloads/best", "film"), aFile("C", rtapi.Seeding, "/downloads", "film 2"))
	})
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule films\nMoved film 2 to movies." {
		t.Errorf("said %q", sent)
	}
	if got := places(bench.rtorrent); got != "A /downloads/best, B /downloads/best, C /downloads/movies" {
		t.Errorf("rTorrent has %s", got)
	}
	mark := func(hash string) string { return strings.Repeat(hash, 16) }
	if marks := bench.app.state.data.Moved["films"]; !slices.Equal(marks, []string{mark("A"), mark("B"), mark("C")}) {
		t.Errorf("marks = %q", marks)
	}
	// It does not look at them again, nor says that it would.
	if text, targets, err := bench.app.whatNow(context.Background(), bench.rules()[0]); err != nil || len(targets) != 0 {
		t.Errorf("now it would do this: %s, %v", text, err)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.calls = nil })
	if sent := bench.check(); len(sent) != 0 || len(movedData(bench.rtorrent)) != 2 {
		t.Errorf("then it said %q", sent)
	}

	// While rTorrent does not list what it has, nothing is forgotten.
	bench.app.state.data.Moved["films"] = []string{mark("9"), mark("A")}
	client := bench.app.rtorrent
	takeDown(t, bench.app)
	bench.app.noteMoved(context.Background(), torrentRule{Name: "films"}, rtapi.Torrents{aFile("B", "", "", "")})
	if marks := bench.app.state.data.Moved["films"]; !slices.Equal(marks, []string{mark("9"), mark("A"), mark("B")}) {
		t.Errorf("marks = %q", marks)
	}
	bench.app.rtorrent = client

	// Nor is anything kept for a rule that is deleted while it moves something.
	bench = newRuleBench(t, rtapi.Torrents{aFile("A", rtapi.Seeding, "/downloads", "film")}, torrentRule{Name: "films", Action: bulkMove, Folder: "movies", Filter: "film"})
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "execute.capture_nothrow" {
				bench.app.dropRule("films")
			}
		}
	})
	if bench.check(); len(movedData(bench.rtorrent)) != 1 || len(bench.app.state.data.Moved) != 0 {
		t.Errorf("a deleted rule left %v", bench.app.state.data.Moved)
	}
}

// Turning on a rule moves only what it showed.
func TestTurningOnARuleThatMoves(t *testing.T) {
	bench := newRuleBench(t, rtapi.Torrents{aFile("A", rtapi.Seeding, "/downloads", "film")})
	command(bench.app, "rules add films move=movies film")
	draft := nextSent(t, bench.telegram)
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, aFile("B", rtapi.Seeding, "/downloads", "film 2"))
	})
	press(bench.app, master, draft.messageID, "ru:on")
	bench.app.wg.Wait()
	if got := places(bench.rtorrent); got != "A /downloads/movies, B /downloads" {
		t.Errorf("rTorrent has %s", got)
	}
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule films\nMoved film 2 to movies." {
		t.Errorf("the next check said %q", sent)
	}

	bench = newRuleBench(t, rtapi.Torrents{aFile("A", rtapi.Seeding, "/downloads", "film")})
	command(bench.app, "rules add films move=movies film")
	draft = nextSent(t, bench.telegram)
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents = nil })
	press(bench.app, master, draft.messageID, "ru:on")
	bench.app.wg.Wait()
	if got := lastEdit(t, bench.telegram).text; !strings.HasSuffix(got, "\n\nThere is nothing to move any more.") {
		t.Errorf("with nothing left to move = %q", got)
	}
}

// A single-file torrent that was never opened is where its directory and name
// say, and any other where its directory says: d.base_path can be out of date.
func TestDataPath(t *testing.T) {
	for want, torrent := range map[string]rtapi.Torrent{
		"/downloads/tv/Show":   {Name: "Show", MultiFile: true, Directory: "/downloads/tv/Show", Path: "/old/Show"},
		"/downloads/film.mkv":  {Name: "film", Directory: "/downloads", Path: "/old/film.mkv"},
		"/downloads/new":       {Name: "new", Directory: "/downloads"},
		"/only/a/path":         {Name: "x", Path: "/only/a/path"},
		"":                     {Name: "a/b", Directory: "/downloads"},
		"/downloads/a_b":       {Name: "a/b", Directory: "/downloads", Path: "/downloads/a_b"},
		"/downloads/no\\slash": {Name: "x", Directory: "/downloads", Path: "/downloads/no\\slash"},
	} {
		if os.PathSeparator != '/' && strings.Contains(want, `\`) {
			continue // no such name here
		}
		if got := filepath.ToSlash(dataPath(&torrent)); got != want {
			t.Errorf("%+v is at %q, want %q", torrent, got, want)
		}
	}
}
