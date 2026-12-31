package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

const master = 7

// buttonApp is an authorized private chat with the bot, over a fake
// rTorrent holding torrents.
func buttonApp(t *testing.T, torrents rtapi.Torrents) (*application, *fakeTelegram, *fakeRtorrent) {
	t.Helper()
	rtorrentFake, client := newFakeRtorrent(t, torrents...)
	telegramFake := &fakeTelegram{sent: make(chan sentMessage, 16)}
	app := &application{
		bot: newTestBot(t, telegramFake, "123:SECRET"), rtorrent: client,
		logger: log.New(io.Discard, "", 0), token: "123:SECRET",
		masters: principals{ids: map[int64]struct{}{master: {}}}, botUsername: "ThisBot",
		noLive: true, state: &state{},
	}
	return app, telegramFake, rtorrentFake
}

// Chats are handled side by side: one waiting for rTorrent holds up only
// itself. Each chat's updates are handled in order, and a chat whose
// command takes a while shows the bot typing.
func TestChatsAreHandledSideBySide(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	app.typingDelay = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		app.wg.Wait()
	}()
	message := func(chatID int64, text string) *models.Update {
		return &models.Update{Message: &models.Message{From: &models.User{ID: master}, Chat: models.Chat{ID: chatID, Type: models.ChatTypePrivate}, Text: text}}
	}
	stall := make(chan struct{})
	var released sync.Once
	release := func() { released.Do(func() { close(stall) }) }
	defer release() // before the handlers are waited for, should the test fail
	rtorrentFake.set(func(f *fakeRtorrent) { f.stall = stall })
	app.dispatch(ctx, message(111, "list"))
	app.dispatch(ctx, message(111, "help"))
	app.dispatch(ctx, message(222, "help"))
	if help := nextSent(t, telegramFake); help.chatID != 222 || help.text != helpText {
		t.Fatalf("while chat 111 waits for rTorrent, chat 222 got %d %q", help.chatID, help.text)
	}
	// Chat 111's help, which needs nothing from rTorrent, waits its turn.
	time.Sleep(500 * time.Millisecond)
	if early := drain(telegramFake); len(early) != 0 {
		t.Fatalf("answered before rTorrent did: %q", early)
	}
	release()
	if list := nextSent(t, telegramFake); list.chatID != 111 || !strings.HasPrefix(list.text, "<aaa> Debian") {
		t.Fatalf("first in chat 111 = %d %q", list.chatID, list.text)
	}
	if help := nextSent(t, telegramFake); help.chatID != 111 || help.text != helpText {
		t.Fatalf("second in chat 111 = %d %q", help.chatID, help.text)
	}
	cancel()
	app.wg.Wait()
	telegramFake.mu.Lock()
	defer telegramFake.mu.Unlock()
	if telegramFake.chatActions != 1 {
		t.Fatalf("the bot showed itself typing %d times, want once, for the command that waited", telegramFake.chatActions)
	}
}

func command(app *application, text string) {
	app.handle(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: master}, Chat: models.Chat{ID: 111, Type: models.ChatTypePrivate}, Text: text,
	}})
}

func press(app *application, from int64, messageID int, data string) {
	app.handle(context.Background(), &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "query", From: models.User{ID: from}, Data: data,
		Message: models.MaybeInaccessibleMessage{
			Type:    models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{ID: messageID, Chat: models.Chat{ID: 111, Type: models.ChatTypePrivate}},
		},
	}})
}

// A text too long for buttons goes to the chat that a group has become, as
// others do.
func TestALongScreenFollowsItsChat(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	telegramFake.migrated = map[int64]int64{-100: -200}
	for _, length := range []int{10, maxTelegramMessage + 10} {
		sent, err := app.postScreen(context.Background(), -100, strings.Repeat("x", length), nil, nil)
		if err != nil || sent.chatID != -200 {
			t.Errorf("%d characters went to chat %d: %v", length, sent.chatID, err)
		}
		drain(telegramFake)
	}
}

func nextSent(t *testing.T, telegramFake *fakeTelegram) sentMessage {
	t.Helper()
	select {
	case message := <-telegramFake.sent:
		return message
	case <-time.After(2 * time.Second):
		t.Fatal("no message was sent")
		return sentMessage{}
	}
}

func lastEdit(t *testing.T, telegramFake *fakeTelegram) sentMessage {
	t.Helper()
	if len(telegramFake.edits) == 0 {
		t.Fatal("no message was edited")
	}
	return telegramFake.edits[len(telegramFake.edits)-1]
}

func lastAnswer(t *testing.T, telegramFake *fakeTelegram) callbackAnswer {
	t.Helper()
	if len(telegramFake.answers) == 0 {
		t.Fatal("the button press was not answered")
	}
	return telegramFake.answers[len(telegramFake.answers)-1]
}

// buttonTexts lists button labels row by row, as "label=data".
func buttonTexts(buttons [][]models.InlineKeyboardButton) []string {
	var texts []string
	for _, row := range buttons {
		for _, b := range row {
			texts = append(texts, b.Text+"="+b.CallbackData)
		}
	}
	return texts
}

func hasButton(buttons [][]models.InlineKeyboardButton, label string) bool {
	return slices.ContainsFunc(buttonTexts(buttons), func(text string) bool { return strings.HasPrefix(text, label+"=") })
}

func TestListsPageWithButtons(t *testing.T) {
	var torrents rtapi.Torrents
	for i := range 25 {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprintf("torrent %02d", i+1), Hash: fmt.Sprintf("%02X%038X", i+1, 0), State: rtapi.Stopped})
	}
	app, telegramFake, _ := buttonApp(t, torrents)

	command(app, "list")
	first := nextSent(t, telegramFake)
	if !strings.HasSuffix(first.text, "Page 1 of 3, 25 torrents") || !strings.Contains(first.text, "torrent 10") || strings.Contains(first.text, "torrent 11") {
		t.Fatalf("first page = %q", first.text)
	}
	// Ten torrents, the pages, and a row to act on all 25.
	if got := len(first.buttons); got != 12 || hasButton(first.buttons, "◀") || !hasButton(first.buttons, "▶") || !hasButton(first.buttons, "📄 All") ||
		!hasButton(first.buttons, "☰ All 25…") {
		t.Fatalf("first page buttons = %v", buttonTexts(first.buttons))
	}

	press(app, master, first.messageID, "pg:1")
	second := lastEdit(t, telegramFake)
	if second.messageID != first.messageID || !strings.Contains(second.text, "torrent 11") || !hasButton(second.buttons, "◀") || !hasButton(second.buttons, "▶") {
		t.Fatalf("second page = %q %v", second.text, buttonTexts(second.buttons))
	}

	press(app, master, first.messageID, "pg:2")
	last := lastEdit(t, telegramFake)
	if !strings.Contains(last.text, "torrent 25") || len(last.buttons) != 7 || hasButton(last.buttons, "▶") {
		t.Fatalf("last page = %q %v", last.text, buttonTexts(last.buttons))
	}

	press(app, master, first.messageID, "all")
	all := nextSent(t, telegramFake)
	if strings.Count(all.text, "torrent ") != 25 {
		t.Fatalf("full list = %q", all.text)
	}
}

// A list that rTorrent filtered shows hashes as long as every other list, by
// all the torrents there are, and one that is empty asks for no hashes.
func TestFilteredListsTellAllTorrentsApart(t *testing.T) {
	torrents := rtapi.Torrents{
		{Name: "twin", Hash: "ABCDE1" + strings.Repeat("0", 34), State: rtapi.Seeding},
		{Name: "failing", Hash: "ABCDE2" + strings.Repeat("0", 34), State: rtapi.Error, Message: "Tracker: [Timeout was reached]"},
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	for _, text := range []string{"errors", "search is:error", "search failing"} {
		if got := lastSentText(t, telegramFake, app, text); !strings.HasPrefix(got, "<abcde2> failing\n") {
			t.Errorf("%s = %q", text, got)
		}
	}
	rtorrentFake.takeListed()
	if got := lastSentText(t, telegramFake, app, "checking"); got != "No torrents checking" {
		t.Errorf("checking = %q", got)
	}
	if listed := rtorrentFake.takeListed(); len(listed) != 0 {
		t.Errorf("an empty list took %v", listed)
	}
}

// 📄 All sends the whole list, and says so when there is nothing left of it.
func TestAllOfAListThatEmptied(t *testing.T) {
	torrents := seedingTorrents(30)
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	command(app, "seeding")
	list := nextSent(t, telegramFake)
	if !hasButton(list.buttons, "📄 All") {
		t.Fatalf("buttons = %v", buttonTexts(list.buttons))
	}
	press(app, master, list.messageID, "all")
	if all := nextSent(t, telegramFake); strings.Count(all.text, "\n") != 30 {
		t.Fatalf("all = %q", all.text)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = nil })
	press(app, master, list.messageID, "all")
	if edit := lastEdit(t, telegramFake); edit.messageID != list.messageID || edit.text != "No torrents seeding" || len(edit.buttons) != 0 {
		t.Fatalf("the list = %q %v", edit.text, buttonTexts(edit.buttons))
	}
	if sent, answer := drain(telegramFake), lastAnswer(t, telegramFake); len(sent) != 0 || answer.alert {
		t.Fatalf("sent %q, answered %+v", sent, answer)
	}
}

// A tap on a hash copies it, to be pasted after a command. Telegram counts
// where it is in UTF-16.
func TestHashesCanBeCopied(t *testing.T) {
	hash := strings.Repeat("0123456789", 4)
	app, telegramFake, _ := buttonApp(t, handlerTorrents())
	for text, want := range map[string][]string{
		"nothing to copy":                   nil,
		"Show 20261231 deadbeef [1a2b3c4d]": nil,
		"<1c6> Debian\n<A0f> 🎬 Émile\n1.0 GiB\n\n<c3d> 日本 <3": {"1c6", "A0f", "c3d"},
		"Added: <b> 🎬":                                          {"b"},
		"<x1> <> <1c6 1c6> <1 c6> abc 1c6":                      nil,
		"Hash: " + hash + "\n<" + hash + ">":                    {hash, hash},
		"<" + hash + "0> " + hash + "0 x" + hash:                nil,
		"🎬\nTo go back: /retrack ö.org é🎬\n<abc> To go back: x": {"/retrack ö.org é🎬", "abc"},
		strings.Repeat("<abc>\n", maxMarks+20):                  slices.Repeat([]string{"abc"}, maxMarks),
	} {
		app.send(context.Background(), 111, text)
		if sent := nextSent(t, telegramFake); !slices.Equal(sent.code, want) {
			t.Errorf("of %q, a tap copies %q, want %q", text, sent.code, want)
		}
	}

	command(app, "list")
	list := nextSent(t, telegramFake)
	if !slices.Equal(list.code, []string{"aaa", "bbb", "ccc", "ddd", "eee"}) {
		t.Errorf("of a list, a tap copies %q", list.code)
	}
	press(app, master, list.messageID, "t:"+strings.Repeat("B", 40))
	if card := lastEdit(t, telegramFake); !slices.Equal(card.code, []string{strings.Repeat("b", 40)}) {
		t.Errorf("of a card, a tap copies %q", card.code)
	}
	if err := app.edit(context.Background(), 111, list.messageID, "<bbb> Ubuntu"); err != nil || !slices.Equal(lastEdit(t, telegramFake).code, []string{"bbb"}) {
		t.Errorf("of a live view, a tap copies %q, %v", lastEdit(t, telegramFake).code, err)
	}
}

func TestTorrentCardActsAndGoesBack(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	command(app, "list")
	list := nextSent(t, telegramFake)

	press(app, master, list.messageID, "t:"+strings.Repeat("B", 40))
	card := lastEdit(t, telegramFake)
	if !strings.Contains(card.text, "Ubuntu\nSeeding") {
		t.Fatalf("card = %q", card.text)
	}
	for _, label := range []string{"⏸ Stop", "🔍 Check", "🗑 Remove", "🔄 Refresh", "« Back"} {
		if !hasButton(card.buttons, label) {
			t.Fatalf("card is missing %s: %v", label, buttonTexts(card.buttons))
		}
	}
	if hasButton(card.buttons, "💣 Remove + data") || hasButton(card.buttons, "▶ Start") {
		t.Fatalf("card offers unavailable actions: %v", buttonTexts(card.buttons))
	}

	press(app, master, list.messageID, "a:stop")
	if calls := rtorrentFake.called("d.stop"); len(calls) != 1 || calls[0][0] != strings.Repeat("B", 40) {
		t.Fatalf("d.stop calls = %v", calls)
	}
	if answer := lastAnswer(t, telegramFake); answer.text != "Stopped" || answer.alert {
		t.Fatalf("answer = %+v", answer)
	}

	press(app, master, list.messageID, "back")
	if back := lastEdit(t, telegramFake); !strings.HasPrefix(back.text, "<aaa> Debian\n") {
		t.Fatalf("back = %q", back.text)
	}
}

func TestRemoveButtonAsksFirst(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	command(app, "list")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "t:"+strings.Repeat("E", 40))

	press(app, master, list.messageID, "a:del")
	ask := lastEdit(t, telegramFake)
	if !strings.HasPrefix(ask.text, "Remove Gentoo from rTorrent?") || !hasButton(ask.buttons, "✅ Remove") || !hasButton(ask.buttons, "Cancel") {
		t.Fatalf("confirmation = %q %v", ask.text, buttonTexts(ask.buttons))
	}
	press(app, master, list.messageID, "n")
	if cancelled := lastEdit(t, telegramFake); !strings.HasPrefix(cancelled.text, "Gentoo\nError") {
		t.Fatalf("cancel = %q", cancelled.text)
	}
	// A late press on the old confirmation, after Cancel, must not remove.
	press(app, master, list.messageID, "y:del")
	if calls := rtorrentFake.called("d.erase"); len(calls) != 0 {
		t.Fatalf("cancel or a stale confirmation erased: %v", calls)
	}
	if answer := lastAnswer(t, telegramFake); !answer.alert {
		t.Fatalf("stale confirmation = %+v", answer)
	}

	press(app, master, list.messageID, "a:del")
	press(app, master, list.messageID, "y:del")
	if calls := rtorrentFake.called("d.erase"); len(calls) != 1 {
		t.Fatalf("d.erase calls = %v", calls)
	}
	if after := lastEdit(t, telegramFake); strings.Contains(after.text, "Gentoo") || !strings.Contains(after.text, "Debian") {
		t.Fatalf("list after removal = %q", after.text)
	}
	if answer := lastAnswer(t, telegramFake); answer.text != "Removed: Gentoo" {
		t.Fatalf("answer = %+v", answer)
	}
}

// Removing the last torrent a list shows leaves the message saying what was
// removed, not that the search finds nothing.
func TestRemovingTheLastResultSaysSo(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, handlerTorrents())
	command(app, "search gentoo")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "t:"+strings.Repeat("E", 40))
	press(app, master, list.messageID, "a:del")
	press(app, master, list.messageID, "y:del")
	if after := lastEdit(t, telegramFake); after.text != "Removed: Gentoo" || len(after.buttons) != 0 {
		t.Fatalf("message after removing the only match = %q %v", after.text, buttonTexts(after.buttons))
	}
	// Paging an emptied list still says it is empty.
	command(app, "search ubuntu")
	other := nextSent(t, telegramFake)
	command(app, "del bbb")
	nextSent(t, telegramFake)
	press(app, master, other.messageID, "pg:0")
	if after := lastEdit(t, telegramFake); after.text != "No matches" {
		t.Fatalf("emptied list = %q", after.text)
	}
}

func TestDeldataCommandAsksWithButtons(t *testing.T) {
	root := t.TempDir()
	show := filepath.Join(root, "show")
	if err := os.MkdirAll(show, 0o700); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("A", 40)
	app, telegramFake, _ := buttonApp(t, rtapi.Torrents{{Name: "show", Hash: hash, Path: show}})
	app.dataRoot = root

	command(app, "deldata aaaaaaa")
	ask := nextSent(t, telegramFake)
	if !strings.HasPrefix(ask.text, "Remove show and delete its data from disk?") || !hasButton(ask.buttons, "💣 Delete data") {
		t.Fatalf("confirmation = %q %v", ask.text, buttonTexts(ask.buttons))
	}
	if _, err := os.Stat(show); err != nil {
		t.Fatalf("data deleted before confirmation: %v", err)
	}

	press(app, master, ask.messageID, "y:deldata")
	if done := lastEdit(t, telegramFake); done.text != "Deleted with data: show" || len(done.buttons) != 0 {
		t.Fatalf("result = %q %v", done.text, buttonTexts(done.buttons))
	}
	if _, err := os.Stat(show); !os.IsNotExist(err) {
		t.Fatalf("data still exists: %v", err)
	}
	press(app, master, ask.messageID, "y:deldata")
	if answer := lastAnswer(t, telegramFake); !answer.alert || !strings.Contains(answer.text, "expired") {
		t.Fatalf("second press = %+v", answer)
	}
}

func TestButtonsRefuseStrangersAndExpiredMessages(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	command(app, "info aaaaaaa")
	card := nextSent(t, telegramFake)

	press(app, 999, card.messageID, "a:stop")
	if answer := lastAnswer(t, telegramFake); !strings.Contains(answer.text, "owners") {
		t.Fatalf("stranger's press = %+v", answer)
	}
	press(app, master, card.messageID+100, "a:stop")
	if answer := lastAnswer(t, telegramFake); !answer.alert || !strings.Contains(answer.text, "expired") {
		t.Fatalf("expired press = %+v", answer)
	}
	if calls := rtorrentFake.called("d.stop"); len(calls) != 0 || len(telegramFake.edits) != 0 {
		t.Fatalf("refused presses acted: stops=%v edits=%d", calls, len(telegramFake.edits))
	}
}

// restarted returns app as it is after a restart: with what the state file
// kept, and nothing else.
func restarted(t *testing.T, app *application) *application {
	t.Helper()
	app.wg.Wait()
	app.state.path = filepath.Join(t.TempDir(), "state.json")
	if err := app.state.update(func(*stateData) {}); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadState(app.state.path)
	if err != nil {
		t.Fatal(err)
	}
	return &application{bot: app.bot, rtorrent: app.rtorrent, logger: app.logger, token: app.token, masters: app.masters,
		dataRoot: app.dataRoot, retryDelay: app.retryDelay, noLive: true, state: loaded}
}

// The buttons of lists and cards work after the bot restarts.
func TestListsAndCardsOutliveARestart(t *testing.T) {
	var torrents rtapi.Torrents
	for i := range 25 {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprintf("t%02d", i), Hash: fmt.Sprintf("%02X%038X", i, 0), State: rtapi.Seeding})
	}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	command(app, "search is:seeding -t24")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "pg:1")
	if answer := lastAnswer(t, telegramFake); answer.alert {
		t.Fatalf("page 2 = %+v", answer)
	}

	app = restarted(t, app)
	press(app, master, list.messageID, "pg:2")
	if page := lastEdit(t, telegramFake); !strings.Contains(page.text, "Page 3 of 3, 24 torrents") {
		t.Fatalf("page 3 after a restart = %q", page.text)
	}
	press(app, master, list.messageID, "t:"+torrents[21].Hash)
	if card := lastEdit(t, telegramFake); !strings.Contains(card.text, "t21") || !hasButton(card.buttons, "« Back") {
		t.Fatalf("card after a restart = %q %v", card.text, buttonTexts(card.buttons))
	}

	app = restarted(t, app)
	press(app, master, list.messageID, "a:check")
	if checked := rtorrentFake.called("d.check_hash"); len(checked) != 1 || checked[0][0] != torrents[21].Hash {
		t.Fatalf("checked %v from a card after a restart", checked)
	}
	press(app, master, list.messageID, "back")
	if page := lastEdit(t, telegramFake); !strings.Contains(page.text, "Page 3 of 3, 24 torrents") {
		t.Fatalf("back from a card after a restart = %q", page.text)
	}

	// The latest torrents are the same ones again, however many there were.
	command(app, "latest 12")
	latest := nextSent(t, telegramFake)
	app = restarted(t, app)
	press(app, master, latest.messageID, "pg:1")
	if page := lastEdit(t, telegramFake); !strings.Contains(page.text, "Page 2 of 2, 12 torrents") {
		t.Fatalf("latest after a restart = %q", page.text)
	}
}

// What a message asked before a restart cannot be confirmed after it, but its
// Cancel button works.
func TestQuestionsDoNotOutliveARestart(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	app.dataRoot = t.TempDir()
	hash := strings.Repeat("B", 40)
	command(app, "seeding")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "t:"+hash)
	press(app, master, list.messageID, "a:deldata")
	if question := lastEdit(t, telegramFake); !hasButton(question.buttons, "💣 Delete data") {
		t.Fatalf("question = %q", question.text)
	}
	app = restarted(t, app)
	press(app, master, list.messageID, "y:deldata")
	if answer := lastAnswer(t, telegramFake); !answer.alert || rtorrentFake.countCalls("d.erase") != 0 {
		t.Fatalf("confirmed after a restart: %+v", answer)
	}
	press(app, master, list.messageID, "n")
	if card := lastEdit(t, telegramFake); !strings.Contains(card.text, "Ubuntu") || !hasButton(card.buttons, "💣 Remove + data") || !hasButton(card.buttons, "« Back") {
		t.Fatalf("cancelled after a restart = %q %v", card.text, buttonTexts(card.buttons))
	}

	command(app, "search a")
	found := nextSent(t, telegramFake)
	press(app, master, found.messageID, "bk")
	press(app, master, found.messageID, "ba:deldata")
	if question := lastEdit(t, telegramFake); !strings.Contains(question.text, "This cannot be undone.") {
		t.Fatalf("question = %q", question.text)
	}
	app = restarted(t, app)
	for _, data := range []string{"bc", "ba:del", "ba:deldata"} {
		press(app, master, found.messageID, data)
		app.wg.Wait()
		if answer := lastAnswer(t, telegramFake); !answer.alert || rtorrentFake.countCalls("d.erase") != 0 {
			t.Fatalf("%s after a restart: %+v", data, answer)
		}
	}
	press(app, master, found.messageID, "back")
	if again := lastEdit(t, telegramFake); again.text != found.text {
		t.Fatalf("cancelled after a restart = %q, want %q", again.text, found.text)
	}

	// Files, and a list that is gone, are forgotten.
	press(app, master, list.messageID, "files")
	app = restarted(t, app)
	press(app, master, list.messageID, "fo:0")
	if answer := lastAnswer(t, telegramFake); !answer.alert || !strings.Contains(answer.text, "expired") {
		t.Fatalf("files after a restart = %+v", answer)
	}
}

// /notify and /limit work from any message that ever showed them.
func TestSettingsButtonsNeverExpire(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	command(app, "notify")
	notify := nextSent(t, telegramFake)
	command(app, "limit")
	limit := nextSent(t, telegramFake)
	app = restarted(t, app)
	press(app, master, notify.messageID, "nt:errors")
	if edit := lastEdit(t, telegramFake); edit.messageID != notify.messageID || !hasButton(edit.buttons, "✅ New errors") {
		t.Fatalf("notify after a restart = %q %v", edit.text, buttonTexts(edit.buttons))
	}
	press(app, master, notify.messageID, "nt:of an older version")
	app.state.read(func(data *stateData) {
		if events := data.Notify[111].Events; len(events) != 1 || events[0] != "errors" {
			t.Errorf("events = %v", events)
		}
	})
	press(app, master, limit.messageID, "lm:d:5242880")
	if edit := lastEdit(t, telegramFake); edit.messageID != limit.messageID || !strings.Contains(edit.text, "↓ 5.0 MiB/s") {
		t.Fatalf("limit after a restart = %q", edit.text)
	}
	if rtorrentFake.limits[0] != 5<<20 {
		t.Fatalf("limits = %v", rtorrentFake.limits)
	}
	press(app, 666, notify.messageID, "nt:off")
	if answer := lastAnswer(t, telegramFake); answer.text != "Only the bot's owners can use these buttons." {
		t.Fatalf("a stranger's press = %+v", answer)
	}
}

// The state keeps the newest maxSavedScreens screens, one for each message,
// and none of a chat that became another.
func TestSavedScreensAreBounded(t *testing.T) {
	app := &application{state: &state{}, logger: log.New(io.Discard, "", 0)}
	list := func(page int) *screen { return &screen{list: &listSpec{kind: "seeding"}, page: page} }
	for i := range maxSavedScreens + 5 {
		app.remember(screenKey{111, i}, list(0))
	}
	app.remember(screenKey{111, 10}, list(3))
	app.remember(screenKey{-5, 10}, list(1))
	app.forget(screenKey{111, 11})
	saved := app.state.data.Screens
	if len(saved) != maxSavedScreens-1 || saved[0].Message != 6 || saved[len(saved)-2].Page != 3 || saved[len(saved)-1].Chat != -5 {
		t.Fatalf("saved %d: %+v", len(saved), saved)
	}
	app.moveChat(-5, -100005)
	app.screens = screenStore{}
	if app.screenAt(screenKey{-5, 10}) != nil || app.screenAt(screenKey{111, 11}) != nil || app.screenAt(screenKey{111, 0}) != nil {
		t.Error("a forgotten screen came back")
	}
	if scr := app.screenAt(screenKey{111, 10}); scr == nil || scr.page != 3 || scr.list.kind != "seeding" {
		t.Errorf("screen = %+v", scr)
	}
	// One that another version saved, of a kind this one lacks, has expired.
	app.state.data.Screens = []savedScreen{{Chat: 111, Message: 1, Kind: "holograms"}}
	if scr := app.screenAt(screenKey{111, 1}); scr != nil {
		t.Errorf("screen = %+v", scr)
	}
}

func TestInfoCardRefreshes(t *testing.T) {
	app, telegramFake, rtorrentFake := buttonApp(t, handlerTorrents())
	command(app, "info bbbbbbb")
	card := nextSent(t, telegramFake)
	if !hasButton(card.buttons, "🔄 Refresh") || hasButton(card.buttons, "« Back") {
		t.Fatalf("info card buttons = %v", buttonTexts(card.buttons))
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents[1].UpRate = 5 << 20 })
	press(app, master, card.messageID, "a:refresh")
	if refreshed := lastEdit(t, telegramFake); !strings.Contains(refreshed.text, "↑ 5.0 MiB") {
		t.Fatalf("refreshed card = %q", refreshed.text)
	}
	if answer := lastAnswer(t, telegramFake); answer.text != "Updated" {
		t.Fatalf("answer = %+v", answer)
	}

	// While rTorrent fails, the card stays as it is, buttons and all.
	edits := len(telegramFake.edits)
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.name": true} })
	for _, data := range []string{"a:refresh", "n"} {
		press(app, master, card.messageID, data)
		if answer := lastAnswer(t, telegramFake); !answer.alert || len(telegramFake.edits) != edits {
			t.Fatalf("%s while rTorrent fails: %+v, %d edits", data, answer, len(telegramFake.edits)-edits)
		}
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults = nil })
	press(app, master, card.messageID, "a:refresh")
	if answer := lastAnswer(t, telegramFake); answer.text != "Updated" {
		t.Fatalf("refresh once rTorrent answers: %+v", answer)
	}

	// A torrent that is gone says so.
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = f.torrents[:1] })
	press(app, master, card.messageID, "a:refresh")
	if gone := lastEdit(t, telegramFake); gone.text != "This torrent is no longer loaded." {
		t.Fatalf("card of a removed torrent = %q", gone.text)
	}
}

// When the list cannot be read after a torrent went, the card is done with
// all the same: rTorrent was asked to remove the torrent, and its buttons
// would act on one that is likely gone.
func TestDeletingFromACardWhenItCannotCheck(t *testing.T) {
	root := t.TempDir()
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{dataTorrent(t, "show", "A", filepath.Join(root, "show"), false)})
	app.dataRoot = root
	command(app, "deldata aaa")
	card := nextSent(t, telegramFake)
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.erase" {
				f.faults = map[string]bool{"d.multicall2": true} // the fake's lock is held
			}
		}
	})
	press(app, master, card.messageID, "y:deldata")
	edit := lastEdit(t, telegramFake)
	if !strings.HasPrefix(edit.text, "deldata: rTorrent was asked to remove show, but the torrents could not be listed afterwards (") ||
		!strings.HasSuffix(edit.text, "), so its data was not deleted. Check the list before trying again.") || len(edit.buttons) != 0 {
		t.Errorf("card = %q %v", edit.text, buttonTexts(edit.buttons))
	}
	if !exists(t, filepath.Join(root, "show")) {
		t.Error("the data was deleted")
	}
}
