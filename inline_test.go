package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// typed has a master type text after the bot's name in a kind of chat, and
// returns the answer.
func typed(t *testing.T, app *application, telegramFake *fakeTelegram, chat, text, offset string) typedAnswer {
	t.Helper()
	id := "query " + strconv.Itoa(len(telegramFake.typed))
	app.handle(context.Background(), &models.Update{InlineQuery: &models.InlineQuery{ID: id, From: &models.User{ID: master}, Query: text, Offset: offset, ChatType: chat}})
	if len(telegramFake.typed) == 0 || telegramFake.typed[len(telegramFake.typed)-1].id != id {
		t.Fatalf("typing %q got no answer; %+v", text, telegramFake.typed)
	}
	answer := telegramFake.typed[len(telegramFake.typed)-1]
	if !answer.personal {
		t.Errorf("the answer to %q is for everyone", text)
	}
	return answer
}

// lines are an answer's results, each as TITLE|DETAILS|COMMAND.
func (a typedAnswer) lines() string {
	var lines []string
	for _, result := range a.results {
		lines = append(lines, result.Title+"|"+result.Description+"|"+result.Content.Text)
	}
	return strings.Join(lines, "\n")
}

func typedApp(t *testing.T) (*application, *fakeTelegram, *fakeRtorrent, *time.Time) {
	now := day(10, 12, 0)
	app, telegramFake, rtorrentFake := buttonApp(t, rtapi.Torrents{
		{Name: "ubuntu server", Hash: "AB" + strings.Repeat("0", 38), State: rtapi.Stopped, Size: 3 << 30, Completed: 1 << 30, Started: unix(now.Add(-40 * oneDay))},
		{Name: "Debian 13", Hash: "AC" + strings.Repeat("0", 38), State: rtapi.Seeding, Size: 4 << 30, Completed: 4 << 30, Started: unix(now.Add(-3 * oneDay)), Label: "linux"},
		{Name: "Ubuntu 26.04", Hash: "ABC" + strings.Repeat("0", 37), State: rtapi.Leeching, Size: 2 << 30, Completed: 1 << 30, Started: unix(now.Add(-2 * time.Hour))},
	})
	app.now = func() time.Time { return now }
	return app, telegramFake, rtorrentFake, &now
}

// What is typed after the bot's name finds torrents as /search does, the newest
// first, and what is sent with a tap on one shows its card.
func TestSearchAsYouType(t *testing.T) {
	app, telegramFake, rtorrentFake, now := typedApp(t)
	const (
		newest = "Ubuntu 26.04|Leeching · 50.0% of 2.0 GiB · added 2h ago|/info abc"
		debian = "Debian 13|Seeding · 4.0 GiB · added 3d ago|/info ac0"
		oldest = "ubuntu server|Stopped · 33.3% of 3.0 GiB · added 40d ago|/info ab0"
	)
	for text, want := range map[string][]string{
		"":                       {newest, debian, oldest},
		"  ":                     {newest, debian, oldest},
		"u":                      {newest, oldest},
		"UBUNTU":                 {newest, oldest},
		"ubuntu is:":             {newest, oldest}, // as long as it is no term
		"ubuntu is: ":            {newest, oldest},
		"ubuntu is:stoppe":       {newest, oldest},
		"ubuntu is:stopped":      {oldest},
		"is:":                    {newest, debian, oldest},
		"label:linux":            {debian},
		"sort:name -26":          {debian, oldest},
		"limit:1":                {newest},
		"nothing has this":       nil,
		`"ubuntu s`:              {oldest},
		"lable:x ubuntu":         {`⚠️ "lable:x" is not a term; put quotes around it to look for it in names, or use words of the name, label:NAME, tracker:HOST, folder:PATH, is:STATE, …|Tap to see what to write|/search`},
		"lable:x ubuntu is:stop": {`⚠️ "lable:x" is not a term; put quotes around it to look for it in names, or use words of the name, label:NAME, tracker:HOST, folder:PATH, is:STATE, …|Tap to see what to write|/search`},
	} {
		answer := typed(t, app, telegramFake, "sender", text, "")
		if got := answer.lines(); got != strings.Join(want, "\n") {
			t.Errorf("%q finds\n%s\nwant\n%s", text, got, strings.Join(want, "\n"))
		}
		if cache := map[bool]string{false: "10", true: "0"}[strings.HasPrefix(text, "lable")]; answer.cache != cache || answer.next != "" {
			t.Errorf("%q is kept for %q s, and goes on at %q", text, answer.cache, answer.next)
		}
	}
	// A tap sends the command from the user's account.
	command(app, strings.TrimPrefix(typed(t, app, telegramFake, "sender", "debian", "").results[0].Content.Text, "/"))
	if card := nextSent(t, telegramFake); !strings.HasPrefix(card.text, "Debian 13\nSeeding ") || len(card.buttons) == 0 {
		t.Errorf("a tap on Debian shows %q", card.text)
	}
	groupCommand(app, -5, 7, typed(t, app, telegramFake, "supergroup", "debian", "").results[0].Content.Text)
	if card := nextSent(t, telegramFake); card.chatID != -5 || card.threadID != 7 || !strings.HasPrefix(card.text, "Debian 13\n") {
		t.Errorf("in a group, a tap on Debian shows %+v", card)
	}
	for _, chat := range []string{"group", "supergroup", ""} {
		if got := typed(t, app, telegramFake, chat, "debian", "").lines(); !strings.HasSuffix(got, "|/info@ThisBot ac0") {
			t.Errorf("in a chat of kind %q: %q", chat, got)
		}
	}

	// In other chats the bot would not see what is sent, and to strangers it says
	// nothing. Neither asks rTorrent.
	*now = now.Add(time.Hour)
	lists := len(rtorrentFake.lists())
	for _, chat := range []string{"private", "channel"} {
		if answer := typed(t, app, telegramFake, chat, "debian", ""); len(answer.results) != 0 {
			t.Errorf("in a chat of kind %q: %q", chat, answer.lines())
		}
	}
	answers := len(telegramFake.typed)
	for _, from := range []*models.User{{ID: 8}, nil} {
		app.handle(context.Background(), &models.Update{InlineQuery: &models.InlineQuery{ID: "stranger", From: from, ChatType: "sender"}})
	}
	if len(telegramFake.typed) != answers || len(rtorrentFake.lists()) != lists {
		t.Errorf("a stranger got %+v", telegramFake.typed[answers:])
	}
}

// Each letter that is typed asks again, so one list of torrents answers what is
// typed for a while, unless it lacks what a filter reads.
func TestTypingAsksForFewLists(t *testing.T) {
	app, telegramFake, rtorrentFake, now := typedApp(t)
	for _, step := range []struct {
		texts string // with commas between them
		wait  time.Duration
		lists int
	}{
		{"d,de,deb,debi,debian,debian is:seeding,size>1G,", 0, 1},
		{"debian l,debian label:,debian label:l,debian", 9 * time.Second, 2},
		{"tracker:example", 0, 3},
		{"label:x tracker:example,label:x,tracker:example", 0, 4},
		{"deb,debian", 10 * time.Second, 5},
	} {
		*now = now.Add(step.wait)
		for _, text := range strings.Split(step.texts, ",") {
			typed(t, app, telegramFake, "sender", text, "")
		}
		if got := len(rtorrentFake.lists()); got != step.lists {
			t.Errorf("after typing %s, there were %d lists, not %d", step.texts, got, step.lists)
		}
	}
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, &rtapi.Torrent{Name: "debian new", Hash: strings.Repeat("F", 40), State: rtapi.Seeding, Started: unix(*now)})
	})
	if got := typed(t, app, telegramFake, "sender", "debian", ""); len(got.results) != 1 {
		t.Errorf("found %q", got.lines())
	}
	*now = now.Add(typedAge)
	if got := typed(t, app, telegramFake, "sender", "debian", ""); len(got.results) != 2 || got.results[0].Title != "debian new" {
		t.Errorf("a while later, found %q", got.lines())
	}
}

// Telegram takes 50 results at a time, and asks for more as they are scrolled.
func TestTypedResultsGoOn(t *testing.T) {
	var torrents rtapi.Torrents
	for i := range 120 {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprintf("film %03d", i), Hash: fmt.Sprintf("%02X%038X", i, 0), State: rtapi.Seeding, Started: uint64(1e9 - i)})
	}
	app, telegramFake, _ := buttonApp(t, torrents)
	var names []string
	offset := ""
	for _, want := range []string{"50", "100", ""} {
		answer := typed(t, app, telegramFake, "sender", "film", offset)
		for _, result := range answer.results {
			names = append(names, result.Title)
		}
		if offset = answer.next; offset != want {
			t.Fatalf("after %d, it goes on at %q, not %q", len(names), offset, want)
		}
	}
	if len(names) != 120 || names[0] != "film 000" || !slices.IsSorted(names) {
		t.Errorf("found %d films: %q", len(names), names)
	}
	for offset, count := range map[string]int{"-7": 50, "x": 50, "119": 1, "120": 0, "99999": 0} {
		if answer := typed(t, app, telegramFake, "sender", "film", offset); len(answer.results) != count {
			t.Errorf("at %s, there are %d results, not %d", offset, len(answer.results), count)
		}
	}
}

// What goes wrong shows in the place of results. An answer that Telegram does
// not take is logged.
func TestTypedSearchThatFails(t *testing.T) {
	app, telegramFake, _, now := typedApp(t)
	typed(t, app, telegramFake, "sender", "debian", "")
	takeDown(t, app)
	if got := typed(t, app, telegramFake, "sender", "ubuntu", ""); len(got.results) != 2 {
		t.Errorf("with a list, found %q", got.lines())
	}
	*now = now.Add(typedAge)
	got := typed(t, app, telegramFake, "group", "ubuntu", "")
	if len(got.results) != 1 || got.cache != "0" || !strings.HasPrefix(got.lines(), "⚠️ rTorrent ") || !strings.HasSuffix(got.lines(), "|Tap to have the bot look into it|/doctor@ThisBot") {
		t.Errorf("while rTorrent is down: %q, kept for %s s", got.lines(), got.cache)
	}
	var logs bytes.Buffer
	app.logger = log.New(&logs, "", 0)
	app.bot = newTestBot(t, errorHTTPClient{errors.New("no way to /bot123:SECRET/")}, "123:SECRET")
	app.handle(context.Background(), &models.Update{InlineQuery: &models.InlineQuery{ID: "x", From: &models.User{ID: master}, ChatType: "private"}})
	if got := logs.String(); !strings.HasPrefix(got, "[ERROR] Answer what is typed: ") || !strings.Contains(got, "no way") || strings.Contains(got, "SECRET") {
		t.Errorf("logged %q", got)
	}
}

// What is typed is answered while the chat waits for something else, and each
// query gets its answer.
func TestTypingWaitsForNoChat(t *testing.T) {
	app, telegramFake, rtorrentFake, _ := typedApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	stall := make(chan struct{})
	defer func() {
		cancel()
		app.wg.Wait()
	}()
	query := func(text string) *models.Update {
		return &models.Update{InlineQuery: &models.InlineQuery{ID: text, From: &models.User{ID: master}, Query: text, ChatType: "sender"}}
	}
	answered := func(count int) {
		t.Helper()
		for tries := 0; ; tries++ {
			telegramFake.mu.Lock()
			got := len(telegramFake.typed)
			telegramFake.mu.Unlock()
			if got == count {
				return
			}
			if tries == 500 {
				t.Fatalf("%d of %d queries were answered", got, count)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	for _, text := range []string{"u", "ub", "ubu", "ubun", "label:linux", "ubunt"} {
		app.dispatch(ctx, query(text))
	}
	answered(6)
	if lists := len(rtorrentFake.lists()); lists > 2 {
		t.Errorf("six queries took %d lists", lists)
	}
	defer close(stall) // before the handlers are waited for
	rtorrentFake.set(func(f *fakeRtorrent) { f.stall = stall })
	message := func(chatID int64, text string) *models.Update {
		return &models.Update{Message: &models.Message{From: &models.User{ID: master}, Chat: models.Chat{ID: chatID, Type: models.ChatTypePrivate}, Text: text}}
	}
	app.dispatch(ctx, message(111, "list"))
	app.dispatch(ctx, query("ubuntu"))
	answered(7)
	if sent := drain(telegramFake); len(sent) != 0 {
		t.Errorf("sent %q", sent)
	}
	// Nor does a chat wait for what is typed.
	app.dispatch(ctx, query("tracker:example")) // asks for another list
	app.dispatch(ctx, message(222, "help"))
	if help := nextSent(t, telegramFake); help.chatID != 222 {
		t.Errorf("chat %d was sent %q", help.chatID, help.text)
	}
	answered(7)
}

// Telegram has bots search as you type only once that is turned on, which
// /search offers. Until then it takes no button that starts it.
func TestTurningOnSearchAsYouType(t *testing.T) {
	app, telegramFake, _, _ := typedApp(t)
	command(app, "search")
	offer := nextSent(t, telegramFake)
	if !strings.HasPrefix(offer.text, "search: give "+filterUsage+"\n\nThe bot can also search as you type @ThisBot and ") || strings.Join(buttonTexts(offer.buttons), ",") != "🔎 Turn on search as you type=in:on" {
		t.Fatalf("while it is off: %q %q", offer.text, buttonTexts(offer.buttons))
	}
	telegramFake.noSettings = true
	press(app, master, offer.messageID, "in:on")
	if answer := lastAnswer(t, telegramFake); !answer.alert || !strings.Contains(answer.text, "/setinline to @BotFather") || len(telegramFake.edits) != 0 {
		t.Fatalf("when Telegram does not let it: %+v", answer)
	}
	telegramFake.noSettings = false
	press(app, 8, offer.messageID, "in:on")
	if telegramFake.inline {
		t.Fatal("a stranger turned it on")
	}
	telegramFake.methods = nil
	press(app, master, offer.messageID, "in:on")
	if answer := lastAnswer(t, telegramFake); answer.alert || answer.text != "Search as you type is on" || telegramFake.methods[0] != "setMySettings true Search torrents" {
		t.Fatalf("turned on: %+v with %q", answer, telegramFake.methods)
	}
	check := func(message sentMessage) {
		t.Helper()
		if !strings.Contains(message.text, "\n\nOr search as you type: write @ThisBot and the words ") || len(message.buttons) != 1 || message.buttons[0][0].Text != "🔎 Search as you type" ||
			message.buttons[0][0].SwitchInlineQueryCurrentChat == nil || *message.buttons[0][0].SwitchInlineQueryCurrentChat != "" {
			t.Errorf("once it is on: %q %+v", message.text, message.buttons)
		}
	}
	check(lastEdit(t, telegramFake))
	command(app, "search")
	check(nextSent(t, telegramFake))

	telegramFake.getMe = []telegramReply{{}}
	if got := lastSentText(t, telegramFake, app, "search"); got != "search: give "+filterUsage {
		t.Errorf("when it cannot tell: %q", got)
	}
}
