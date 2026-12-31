package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// ruleTime is when the rules' tests begin.
var ruleTime = time.Date(2026, 10, 5, 14, 0, 0, 0, time.UTC)

// A ruleBench checks an application's rules, 15 minutes later each time.
type ruleBench struct {
	*testing.T
	app      *application
	telegram *fakeTelegram
	rtorrent *fakeRtorrent
	logs     *bytes.Buffer
	now      time.Time
}

func newRuleBench(t *testing.T, torrents rtapi.Torrents, rules ...torrentRule) *ruleBench {
	t.Helper()
	bench := &ruleBench{T: t, logs: &bytes.Buffer{}, now: ruleTime}
	bench.app, bench.telegram, bench.rtorrent = buttonApp(t, torrents)
	bench.app.logger = log.New(bench.logs, "", 0)
	bench.app.now = func() time.Time { return bench.now }
	for i := range rules {
		if rules[i].ChatID == 0 {
			rules[i].ChatID = 111
		}
	}
	bench.app.state.data.Rules = rules
	return bench
}

// check checks the rules and returns the messages sent.
func (b *ruleBench) check() []string {
	b.Helper()
	b.now = b.now.Add(rulesInterval)
	b.app.checkRules(context.Background(), b.now)
	return drain(b.telegram)
}

// seed has every torrent seed, as when someone starts those that were stopped.
func (b *ruleBench) seed() {
	b.rtorrent.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			torrent.State = rtapi.Seeding
		}
	})
}

// called returns the first letters of the hashes a method was called with
// since the last time.
func (b *ruleBench) called(method string) string {
	b.Helper()
	hashes := strings.Join(hashesCalled(b.rtorrent, method), "")
	b.rtorrent.set(func(f *fakeRtorrent) { f.calls = nil })
	return hashes
}

func (b *ruleBench) rules() []torrentRule {
	var rules []torrentRule
	b.app.state.read(func(data *stateData) { rules = append(rules, data.Rules...) })
	return rules
}

func TestParseRule(t *testing.T) {
	for text, want := range map[string]torrentRule{
		"stop ratio>2":                             {Action: bulkStop, Filter: "ratio>2"},
		"Tell is:downloading downspeed<10K":        {Action: ruleTell, Filter: "is:downloading downspeed<10K"},
		"START is:stopped -label:keep":             {Action: bulkStart, Filter: "is:stopped -label:keep"},
		"label=tv tracker:tv.example":              {Action: bulkLabel, Label: "tv", Filter: "tracker:tv.example"},
		`label="TV Shows"  "some show" -label:tv`:  {Action: bulkLabel, Label: "TV Shows", Filter: `"some show" -label:tv`},
		`label=“TV Shows” x`:                       {Action: bulkLabel, Label: "TV Shows", Filter: "x"},
		"label=- label:old":                        {Action: bulkLabel, Filter: "label:old"},
		"del is:unregistered":                      {Action: bulkDel, Filter: "is:unregistered"},
		"deldata max=100 is:seeding seeded>30d":    {Action: bulkDelData, Max: 100, Filter: "is:seeding seeded>30d"},
		`deldata MAX=1 folder:"/tv shows" size>1G`: {Action: bulkDelData, Max: 1, Filter: `folder:"/tv shows" size>1G`},
		"deldata keep=200G is:seeding":             {Action: bulkDelData, Keep: 200 << 30, Filter: "is:seeding"},
		"deldata max=5 Keep=1.5T x sort:-size":     {Action: bulkDelData, Max: 5, Keep: 1536 << 30, Filter: "x sort:-size"},
	} {
		want.Name = "x"
		got, err := parseRule("x", text)
		if err != nil || got != want {
			t.Errorf("%s = %+v, %v, want %+v", text, got, err, want)
			continue
		}
		// The command a rule gives for itself makes it again.
		again := strings.Fields(got.command())
		if again[0] != "/rules" || again[1] != "add" || again[2] != "x" {
			t.Fatalf("command = %q", got.command())
		}
		if reread, err := parseRule("x", strings.Join(again[3:], " ")); err != nil || reread != want {
			t.Errorf("%s makes %+v, %v, want %+v", got.command(), reread, err, want)
		}
	}
	for text, want := range map[string]string{
		"pause ratio>2":             `"pause" is not something a rule does: use tell, stop, start, label=NAME, move=FOLDER, del, or deldata`,
		"tell=me ratio>2":           "tell takes no value",
		"tell max=5 ratio>2":        `"max=5" is not a term`,
		"tell x limit:5":            "a rule acts on every torrent that matches",
		"stop=1 ratio>2":            "stop takes no value",
		"stop":                      "give something to look for",
		"label ratio>2":             "say which label, as label=tv",
		"label= ratio>2":            "say which label",
		`label=" " ratio>2`:         "the label is empty",
		"deldata max=0 ratio>2":     "max=0: give the most torrents the rule may remove in a day",
		"del max=many ratio>2":      "max=many: give the most torrents",
		"stop max=5 ratio>2":        `"max=5" is not a term`,
		"deldata lable:x":           `"lable:x" is not a term`,
		"deldata sort:age limit:5":  "a rule acts on every torrent that matches, so sort: and limit: have no place in its filter",
		"stop x limit:5":            "a rule acts on every torrent that matches",
		"deldata x sort:age":        "a rule acts on every torrent that matches",
		"del keep=5G ratio>2":       "keep= is for deldata, as del frees no space",
		"deldata keep=0 ratio>2":    "keep=0: give how much space to keep free, as keep=200G",
		"deldata keep=lots x":       "keep=lots: give how much space",
		"deldata keep=5G sort:age":  "say which torrents may go, such as is:seeding",
		"deldata keep=5G":           "give something to look for",
		"deldata keep=5G x limit:5": "limit: has no place in a rule's filter: max=N before it",
	} {
		if _, err := parseRule("x", text); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
	}
	if _, err := parseRule(strings.Repeat("x", maxRuleName+1), "stop ratio>2"); err == nil {
		t.Error("took a name too long for a button")
	}
}

// /rules add shows what the rule would do, and does it only once it is
// turned on, to the torrents it showed.
func TestAddingARuleShowsItsWorkFirst(t *testing.T) {
	bench := newRuleBench(t, greekTorrents())
	app, telegramFake := bench.app, bench.telegram

	command(app, "rules")
	if list := nextSent(t, telegramFake); !strings.HasPrefix(list.text, "No rules. ") || len(list.buttons) != 0 {
		t.Fatalf("no rules = %q", list.text)
	}
	command(app, "rules add old stop is:seeding")
	draft := nextSent(t, telegramFake)
	names := "\n• Alpha\n• Beta\n• Gamma"
	if !strings.HasPrefix(draft.text, "Rule old stops torrents matching is:seeding.\n\nIt would do this to ") || !strings.Contains(draft.text, " now:"+names+"\n\n") ||
		!strings.HasSuffix(draft.text, "\n\nTurning it on does this to them now; after that, it checks every 15 minutes.") {
		t.Fatalf("draft = %q", draft.text)
	}
	if got := strings.Join(buttonTexts(draft.buttons), ","); got != "✅ Turn on=ru:on,Cancel=ru:cancel" {
		t.Fatalf("draft buttons = %s", got)
	}
	if len(bench.rules()) != 0 || bench.called("d.stop") != "" {
		t.Fatal("the rule acted before it was turned on")
	}
	press(app, master, draft.messageID, "ru:cancel")
	if edit := lastEdit(t, telegramFake); edit.text != "The rule old was not added." || len(edit.buttons) != 0 || len(bench.rules()) != 0 {
		t.Fatalf("cancelled = %q, rules %v", edit.text, bench.rules())
	}
	press(app, master, draft.messageID, "ru:on")
	if answer := lastAnswer(t, telegramFake); !answer.alert || len(bench.rules()) != 0 {
		t.Fatalf("a cancelled draft was turned on: %+v", answer)
	}

	command(app, "rules add old stop is:seeding")
	draft = nextSent(t, telegramFake)
	// One that came to match since the draft is not touched now.
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, &rtapi.Torrent{Name: "newcomer", Hash: strings.Repeat("9", 40), State: rtapi.Seeding})
	})
	press(app, master, draft.messageID, "ru:on")
	app.wg.Wait()
	stopped := bench.called("d.stop")
	if stopped == "" || strings.Contains(stopped, "9") {
		t.Fatalf("stopped %q", stopped)
	}
	if edit := lastEdit(t, telegramFake); !strings.HasPrefix(edit.text, "Rule old is on: it stops torrents matching is:seeding.\n\nStopped ") || !strings.Contains(edit.text, names) {
		t.Fatalf("turned on = %q", edit.text)
	}
	if rules := bench.rules(); len(rules) != 1 || rules[0] != (torrentRule{Name: "old", Action: bulkStop, Filter: "is:seeding", ChatID: 111}) || app.state.data.Told != nil {
		t.Fatalf("rules = %+v, and it keeps %v", rules, app.state.data.Told)
	}
	press(app, master, draft.messageID, "ru:on")
	if answer := lastAnswer(t, telegramFake); !answer.alert || len(bench.rules()) != 1 {
		t.Fatalf("turned on twice: %+v", answer)
	}

	for text, want := range map[string]string{
		"rules add OLD stop ratio>2":         "rules: a rule named OLD already exists",
		"rules add x deldata ratio>2":        "rules: deleting data is off; set -data-root",
		"rules add x stop":                   ruleUsage,
		"rules add x explode ratio>2":        `rules: "explode" is not something a rule does`,
		"rules add x del lable:keep":         `rules: "lable:keep" is not a term`,
		"rules del nothing":                  "rules: no rule named nothing",
		"rules del":                          ruleUsage,
		"rules on":                           ruleUsage,
		"rules add y stop is:stopped":        "Rule y stops torrents matching is:stopped.\n\nIt has nothing to do now.\n\nOnce it is on, it checks every 15 minutes.",
		"rules add z del is:error|private":   "Rule z removes torrents matching is:error|private, and leaves their data on disk, at most 25 a day.",
		"rules add z del max=3 message:gone": "Rule z removes torrents matching message:gone, and leaves their data on disk, at most 3 a day.\n\nIt has nothing to do now.\n\nOnce it is on, others go once two checks in a row, 15 minutes apart, find them.",
	} {
		if got := lastSentText(t, telegramFake, app, text); !strings.HasPrefix(got, want) {
			t.Errorf("%s = %q, want %q", text, got, want)
		}
	}
	if got := lastSentText(t, telegramFake, app, "rules del Old"); got != "Deleted the rule old. This adds it again:\n/rules add old stop is:seeding" {
		t.Errorf("rules del Old = %q", got)
	}
	if got := lastSentText(t, telegramFake, app, "rules del old"); got != "rules: no rule named old" {
		t.Errorf("rules del old, again = %q", got)
	}

	if got := lastSentText(t, telegramFake, app, "rules add z del is:error"); !strings.Contains(got, "⚠️ Errors come and go with tracker outages. ") {
		t.Errorf("removing torrents with errors = %q, want a warning", got)
	}
	for _, text := range []string{"rules add z stop is:error", "rules add z del is:unregistered", "rules add z del errors"} {
		if got := lastSentText(t, telegramFake, app, text); strings.Contains(got, "⚠️") {
			t.Errorf("%s warned: %q", text, got)
		}
	}
}

// Rules that do not remove torrents act at once, once for each torrent, and
// leave alone torrents that are being checked.
func TestRulesActOnWhatComesToMatch(t *testing.T) {
	torrent := func(name, hash, state string, ratio float64) *rtapi.Torrent {
		return &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: state, Size: 100, Completed: 100, Ratio: ratio}
	}
	bench := newRuleBench(t, rtapi.Torrents{
		torrent("alpha", "A", rtapi.Seeding, 3),
		torrent("beta", "B", rtapi.Seeding, 1),
		torrent("gamma", "C", rtapi.Complete, 3),
		torrent("delta", "D", rtapi.Hashing, 3),
	},
		torrentRule{Name: "enough", Action: bulkStop, Filter: "ratio>2"},
		torrentRule{Name: "poor", Action: bulkStart, Filter: "ratio<2", Thread: 7},
		torrentRule{Name: "tag", Action: bulkLabel, Label: "TV Shows", Filter: "alpha|gamma|delta"},
	)
	if sent := bench.check(); strings.Join(sent, "\n\n") != "🤖 Rule enough\nStopped 1 torrent.\n• alpha\n\n🤖 Rule tag\nLabelled 2 torrents: TV Shows.\n• alpha\n• gamma" {
		t.Fatalf("first check = %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents[0].State = rtapi.Complete // stopped, as the rule had it
		f.torrents[1].State = rtapi.Complete // stopped by hand
		if f.torrents[0].Label != "TV%20Shows" || f.torrents[3].Label != "" {
			t.Errorf("labels = %q and %q", f.torrents[0].Label, f.torrents[3].Label)
		}
	})
	if stopped := bench.called("d.stop"); stopped != "A" {
		t.Errorf("stopped %q", stopped)
	}
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule poor\nStarted 1 torrent.\n• beta" {
		t.Fatalf("second check = %q", sent)
	}
	if threads := bench.telegram.threadIDs; threads[len(threads)-1] != 7 {
		t.Errorf("told in topics %v, want the rule's", threads)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[1].State = rtapi.Seeding })
	bench.called("")
	if sent := bench.check(); len(sent) != 0 || bench.called("d.stop") != "" {
		t.Fatalf("with nothing to do = %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[3].State = rtapi.Seeding })
	if sent := bench.check(); strings.Join(sent, "\n\n") != "🤖 Rule enough\nStopped 1 torrent.\n• delta\n\n🤖 Rule tag\nLabelled 1 torrent: TV Shows.\n• delta" {
		t.Fatalf("once delta is checked = %q", sent)
	}
	if !strings.Contains(bench.logs.String(), "[INFO] rule enough: Stopped 1 torrent. • delta") {
		t.Errorf("log = %q", bench.logs)
	}
}

// tells checks the rules, and returns what a rule that tells of torrents says,
// with its buttons.
func (b *ruleBench) tells() string {
	b.Helper()
	b.now = b.now.Add(rulesInterval)
	b.app.checkRules(context.Background(), b.now)
	var said []string
	for len(b.telegram.sent) > 0 {
		message := <-b.telegram.sent
		said = append(said, strings.Join(append([]string{message.text}, buttonTexts(message.buttons)...), "|"))
	}
	return strings.Join(said, "\n\n")
}

// A rule can only tell of torrents. It leaves out those that match when it is
// turned on, and tells of each other one once, when two checks in a row found
// it, and again when it has not matched for a day.
func TestRulesThatTell(t *testing.T) {
	names := []string{"alpha", "beta", "gamma", "delta"}
	var torrents rtapi.Torrents
	for i, name := range names {
		torrents = append(torrents, &rtapi.Torrent{Name: name, Hash: strings.Repeat(string(rune('A'+i)), 40), State: rtapi.Seeding, Size: 100, Completed: 100, Ratio: 1})
	}
	torrents[0].Ratio = 3
	bench := newRuleBench(t, torrents)
	ratio := func(ratio float64, names ...string) {
		bench.rtorrent.set(func(f *fakeRtorrent) {
			for _, torrent := range f.torrents {
				if slices.Contains(names, torrent.Name) {
					torrent.Ratio = ratio
				}
			}
		})
	}
	groupCommand(bench.app, -5, 7, "/rules add rich tell ratio>2")
	draft := nextSent(t, bench.telegram)
	if draft.text != "Rule rich tells you of torrents matching ratio>2.\n\nIt matches 1 torrent now:\n• alpha\n\n"+
		"Once it is on, it tells you of each torrent that comes to match, once two checks in a row, 15 minutes apart, find it." {
		t.Fatalf("draft = %q", draft.text)
	}
	press(bench.app, master, draft.messageID, "ru:on") // in the chat of presses, 111
	if len(bench.rules()) != 0 {
		t.Fatal("another chat's draft was turned on")
	}
	if _, alert := bench.app.pressRules(context.Background(), screenKey{-5, draft.messageID}, bench.app.screenAt(screenKey{-5, draft.messageID}), "on"); alert {
		t.Fatal("the rule was not turned on")
	}
	if edit := lastEdit(t, bench.telegram); edit.text != "Rule rich is on: it tells you of torrents matching ratio>2." || edit.buttons != nil {
		t.Fatalf("turned on = %q", edit.text)
	}
	quiet := func(checks int, when string) {
		t.Helper()
		for range checks {
			if said := bench.tells(); said != "" {
				t.Fatalf("%s, it says %q", when, said)
			}
		}
	}
	quiet(3, "while only alpha matches")
	ratio(3, "beta")
	quiet(1, "when beta matches for the first time")
	if said := bench.tells(); said != "🤖 Rule rich\nbeta matches ratio>2.|ℹ️ Details=t:"+torrents[1].Hash {
		t.Fatalf("of beta, it says %q", said)
	}
	if chats, threads := bench.telegram.chatIDs, bench.telegram.threadIDs; chats[len(chats)-1] != -5 || threads[len(threads)-1] != 7 {
		t.Errorf("told in chat %d, topic %d", chats[len(chats)-1], threads[len(threads)-1])
	}
	quiet(3, "once it told of beta")

	// One that matches only now and then is not told of, nor again.
	ratio(1, "beta")
	ratio(3, "gamma")
	quiet(1, "when gamma matches for the first time")
	ratio(3, "beta")
	ratio(1, "gamma")
	quiet(1, "when gamma does not match any more")
	ratio(3, "gamma")
	quiet(1, "when gamma matches again")
	ratio(3, "delta")
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[3].State = rtapi.Hashing })
	if said := bench.tells(); said != "🤖 Rule rich\ngamma matches ratio>2.|ℹ️ Details=t:"+torrents[2].Hash {
		t.Fatalf("of gamma, it says %q", said)
	}
	quiet(1, "while delta is checked")

	// A restart forgets nothing it told of.
	bench.app.state.path = filepath.Join(t.TempDir(), "state.json")
	restart := func() {
		t.Helper()
		loaded, err := loadState(bench.app.state.path)
		if err != nil {
			t.Fatal(err)
		}
		bench.app.state, bench.app.ruleMemories, bench.app.rulesPID = loaded, nil, 0
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[3].State = rtapi.Seeding })
	quiet(1, "when delta is checked")
	if said := bench.tells(); said != "🤖 Rule rich\ndelta matches ratio>2.|ℹ️ Details=t:"+torrents[3].Hash {
		t.Fatalf("of delta, it says %q", said)
	}
	told := bench.now
	restart()
	quiet(3, "after a restart")
	restart()
	bench.now = told.Add(40 * oneDay)
	quiet(3, "after it did not run for long")

	// What has not matched for a day is news again, and not before.
	last := bench.now
	ratio(1, "beta", "gamma")
	bench.now = last.Add(oneDay - 3*rulesInterval)
	quiet(1, "when two do not match")
	ratio(3, "beta", "gamma")
	quiet(2, "when they match again within a day")
	last = bench.now
	ratio(1, "beta", "gamma")
	bench.now = last.Add(oneDay - rulesInterval)
	quiet(1, "when they did not match for a day")
	ratio(3, "beta", "gamma")
	quiet(1, "when they match again after a day")
	if said := bench.tells(); said != "🤖 Rule rich\n2 torrents match ratio>2:\n• beta\n• gamma|🔍 Show them=rs:rich" {
		t.Fatalf("of two, it says %q", said)
	}
	quiet(1, "once it told of both")
	if marks := bench.app.state.data.Told["rich"]; len(marks) != 4 {
		t.Errorf("it remembers %v", marks)
	}
	// rTorrent has restarted, so what a check found before it does not count.
	ratio(1, "alpha")
	bench.now = bench.now.Add(oneDay)
	quiet(1, "when alpha does not match")
	ratio(3, "alpha")
	quiet(1, "when alpha matches again")
	bench.rtorrent.set(func(f *fakeRtorrent) { f.pid++ })
	quiet(1, "after a restart of rTorrent")
	if said := bench.tells(); !strings.Contains(said, "alpha matches") {
		t.Errorf("after two checks since rTorrent's restart, it says %q", said)
	}

	// What it says is short, however long names and filters are.
	long := strings.Repeat("x", 3000)
	if got := foundText(torrentRule{Filter: long}, rtapi.Torrents{{Name: long}}); telegramLength(got) > maxCutName+maxCutMessage+10 {
		t.Errorf("of a long name and filter it says %d characters", telegramLength(got))
	}

	// A rule that was deleted meanwhile tells nothing, and leaves nothing behind.
	rule := bench.rules()[0]
	if _, found, err := bench.app.dropRule("RICH"); !found || err != nil || len(bench.app.state.data.Told) != 0 {
		t.Fatalf("deleted: %v, %v, and kept %v", found, err, bench.app.state.data.Told)
	}
	if found := bench.app.newMatches(bench.now, rule, torrents, ruleMatches{torrents[0].Hash: torrents[0].Age}); found != nil || len(bench.app.state.data.Told) != 0 {
		t.Errorf("a rule that was deleted finds %v, and keeps %v", found, bench.app.state.data.Told)
	}
}

// The card of a rule that tells has no button to mute it, since to tell is all
// it does.
func TestCardOfARuleThatTells(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(2), torrentRule{Name: "big", Action: ruleTell, Filter: "size>1T"})
	command(bench.app, "rules")
	list := nextSent(t, bench.telegram)
	press(bench.app, master, list.messageID, "ru:0")
	card := lastEdit(t, bench.telegram)
	if got := strings.Join(buttonTexts(card.buttons), ","); got != "⏸ Pause=ru:pause,🔍 Show matches=rs:big,🗑 Delete rule=ru:del,« Rules=ru:list" ||
		card.text != "Rule big tells you of torrents matching size>1T.\n\nNo torrent matches now." {
		t.Errorf("card = %q, %s", card.text, got)
	}
	press(bench.app, master, list.messageID, "ru:del")
	if got := lastSentText(t, bench.telegram, bench.app, "rules add big tell size>1T"); !strings.HasPrefix(got, "Deleted the rule big. This adds it again:\n/rules add big tell size>1T") {
		t.Errorf("deleted = %q", got)
	}
	if draft := nextSent(t, bench.telegram); !strings.HasPrefix(draft.text, "Rule big tells you of torrents matching size>1T.\n\nNo torrent matches now.\n\nOnce it is on, it tells you of each torrent") {
		t.Errorf("draft = %q", draft.text)
	}
}

// Whatever its filter asks for, a rule knows which torrents are as it would
// have them, and which are being checked.
func TestRulesKnowTheStateOfTorrents(t *testing.T) {
	torrent := func(hash, state string) *rtapi.Torrent {
		return &rtapi.Torrent{Name: hash, Hash: strings.Repeat(hash, 40), State: state, Size: 2 << 30, Completed: 2 << 30}
	}
	bench := newRuleBench(t, rtapi.Torrents{torrent("A", rtapi.Seeding), torrent("B", rtapi.Complete), torrent("C", rtapi.Hashing)},
		torrentRule{Name: "large", Action: bulkStop, Filter: "size>1G"})
	bench.check()
	if stopped := bench.called("d.stop"); stopped != "A" {
		t.Errorf("stopped %q", stopped)
	}
}

// A rule removes a torrent only when two checks in a row find it, with
// rTorrent running all the while.
func TestRulesRemoveOnlyWhatMatchesTwice(t *testing.T) {
	message := unregisteredMessage
	torrent := func(name, hash string) *rtapi.Torrent {
		return &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: rtapi.Error, Message: message, Private: true}
	}
	bench := newRuleBench(t, rtapi.Torrents{torrent("alpha", "A"), torrent("beta", "B")},
		torrentRule{Name: "gone", Action: bulkDel, Filter: "is:unregistered"})
	if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
		t.Fatalf("removed at first sight: %q", sent)
	}
	// The tracker was wrong about beta, and a third comes.
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents[1].State, f.torrents[1].Message = rtapi.Seeding, ""
		f.torrents = append(f.torrents, torrent("gamma", "C"))
	})
	if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule gone\nRemoved 1 torrent from rTorrent; their data stays on disk.\n• alpha" {
		t.Fatalf("second check = %q", sent)
	}
	if erased := bench.called("d.erase"); erased != "A" {
		t.Fatalf("removed %q", erased)
	}
	// beta is reported again, right as rTorrent restarts: both wait anew.
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents[0].State, f.torrents[0].Message = rtapi.Error, message
		f.pid++
	})
	if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
		t.Fatalf("removed right after rTorrent restarted: %q", sent)
	}
	// In a container the restarted rTorrent has the same process ID, but its
	// totals begin again.
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.totals = [2]uint64{1, 1}
		f.torrents[0].Age, f.torrents[1].Age = 10, 10
	})
	if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
		t.Fatalf("removed right after rTorrent restarted with the same ID: %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[0].Age, f.torrents[1].Age = 20, 20 })
	if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
		t.Fatalf("removed after a restart without traffic: %q", sent)
	}
	if sent := bench.check(); len(sent) != 1 || bench.called("d.erase") != "BC" {
		t.Fatalf("two checks after the restart = %q", sent)
	}
	// While rTorrent does not answer, nothing happens, and the log says so once.
	down, err := rtapi.NewClient("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	bench.app.rtorrent = down
	for range 3 {
		if sent := bench.check(); len(sent) != 0 {
			t.Fatalf("while rTorrent is down = %q", sent)
		}
	}
	if strings.Count(bench.logs.String(), "[ERROR] rules: ") != 1 {
		t.Errorf("log = %q", bench.logs)
	}
}

// A rule that would remove more torrents than it may in a day removes none,
// says so once, and offers to show them.
func TestRulesRemoveSoManyADay(t *testing.T) {
	var torrents rtapi.Torrents
	for i := range 6 {
		torrents = append(torrents, &rtapi.Torrent{Name: fmt.Sprintf("t%d", i), Hash: strings.Repeat(fmt.Sprintf("%X", 10+i), 40), State: rtapi.Seeding})
	}
	bench := newRuleBench(t, torrents, torrentRule{Name: "all", Action: bulkDel, Max: 4, Filter: "is:seeding -label:keep"})
	keep := func(count int) { // the first count torrents are to be kept
		bench.rtorrent.set(func(f *fakeRtorrent) {
			for i, torrent := range f.torrents {
				torrent.Label = map[bool]string{true: "keep"}[i < count]
			}
		})
	}
	sent := bench.check()
	if len(sent) != 1 || sent[0] != "🤖 Rule all\nIt matches 6 torrents, but may remove only 4 a day, so it leaves them. "+
		"Remove them yourself, or let it remove more: delete it, and add it with max=N after del." {
		t.Fatalf("too many = %q", sent)
	}
	for range 3 {
		if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
			t.Fatalf("too many, again = %q", sent)
		}
	}
	// The button of that message works after a restart of the bot, too.
	command(bench.app, "rules")
	message := nextSent(t, bench.telegram)
	bench.app.screens = screenStore{}
	press(bench.app, master, message.messageID, "rs:all")
	if list := nextSent(t, bench.telegram); !strings.Contains(list.text, "> t0\n") || !hasButton(list.buttons, "☰ All 6…") {
		t.Fatalf("what the rule matches = %q %v", list.text, buttonTexts(list.buttons))
	}

	keep(3)
	if sent := bench.check(); len(sent) != 1 || bench.called("d.erase") != "DEF" {
		t.Fatalf("few enough = %q", sent)
	}
	// Three went today, so two more are too many, until a day has passed.
	keep(1)
	if sent := bench.check(); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule all\nIt removed 3 torrents in the last day, and matches 2 more, but may remove only 4 a day, so it leaves them.") {
		t.Fatalf("too many for today = %q", sent)
	}
	if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
		t.Fatalf("too many for today, again = %q", sent)
	}
	bench.now = bench.now.Add(oneDay)
	if sent := bench.check(); len(sent) != 1 || bench.called("d.erase") != "BC" {
		t.Fatalf("a day later = %q", sent)
	}
}

// Rules delete data with deldata's safeguards, and say why data stays once,
// not at every check.
func TestRulesDeleteDataSafely(t *testing.T) {
	root := t.TempDir()
	torrents := rtapi.Torrents{
		dataTorrent(t, "old-a", "A", filepath.Join(root, "a"), false),
		dataTorrent(t, "old-b", "B", filepath.Join(root, "b"), false),
		dataTorrent(t, "new-c", "C", filepath.Join(root, "b"), false), // seeds old-b's data
		dataTorrent(t, "old-d", "D", filepath.Join(root, "missing"), true),
	}
	bench := newRuleBench(t, torrents, torrentRule{Name: "tidy", Action: bulkDelData, Filter: "old"})
	files := dataFiles(torrents)
	bench.rtorrent.set(func(f *fakeRtorrent) { f.files = files })
	bench.app.dataRoot = root

	if sent := bench.check(); len(sent) != 0 || !exists(t, filepath.Join(root, "a")) {
		t.Fatalf("first check = %q", sent)
	}
	sent := bench.check()
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule tidy\nRemoved 1 torrent and deleted their data, 1.0 MiB.\n• old-a\n\nKept 2 torrents loaded, with their data:\n"+
		"• old-b: its data overlaps that of new-c, which stays\n• old-d: it has no data where rTorrent says") {
		t.Fatalf("second check = %q", sent)
	}
	if exists(t, filepath.Join(root, "a")) || !exists(t, filepath.Join(root, "b", "old-b.bin")) || bench.called("d.erase") != "A" {
		t.Fatal("the wrong data was deleted")
	}
	for range 2 {
		if sent := bench.check(); len(sent) != 0 || bench.called("f.multicall") != "" {
			t.Fatalf("told again = %q", sent)
		}
	}
	// Once nothing shares its data, it goes.
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents = append(f.torrents[:1:1], f.torrents[2:]...) })
	if sent := bench.check(); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule tidy\nRemoved 1 torrent and deleted their data, 1.0 MiB.\n• old-b") || strings.Contains(sent[0], "old-d") {
		t.Fatalf("once nothing shares it = %q", sent)
	}
	// A torrent that stops matching, and matches again, is news again.
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[0].Name = "d" })
	bench.check()
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[0].Name = "old-d" })
	bench.check()
	if sent := bench.check(); len(sent) != 1 || !strings.Contains(sent[0], "• old-d: it has no data") {
		t.Fatalf("matching again = %q", sent)
	}

	// With -data-root off, it says so once.
	bench.app.dataRoot = ""
	if sent := bench.check(); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule tidy\nNothing was done: deleting data is off") {
		t.Fatalf("without -data-root = %q", sent)
	}
	if sent := bench.check(); len(sent) != 0 {
		t.Fatalf("without -data-root, again = %q", sent)
	}
}

// Data a rule deletes counts towards what it may remove in a day, and so do
// torrents that may be gone, when rTorrent did not say so afterwards.
func TestRulesCountDeletedData(t *testing.T) {
	root := t.TempDir()
	torrent := func(name, hash string) *rtapi.Torrent {
		return dataTorrent(t, name, hash, filepath.Join(root, name), false)
	}
	torrents := rtapi.Torrents{torrent("old-a", "A"), torrent("old-b", "B")}
	bench := newRuleBench(t, torrents, torrentRule{Name: "tidy", Action: bulkDelData, Max: 3, Filter: "old"})
	bench.app.dataRoot = root
	add := func(torrents ...*rtapi.Torrent) {
		bench.rtorrent.set(func(f *fakeRtorrent) {
			f.torrents = append(f.torrents, torrents...)
			f.files = dataFiles(f.torrents)
		})
	}
	add()
	bench.check()
	if sent := bench.check(); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule tidy\nRemoved 2 torrents and deleted their data") || bench.called("d.erase") != "AB" {
		t.Fatalf("within the limit = %q", sent)
	}
	add(torrent("old-c", "C"), torrent("old-d", "D"))
	for range 3 {
		bench.check()
	}
	if erased := bench.called("d.erase"); erased != "" {
		t.Fatalf("removed %s too, of 3 a day", erased)
	}

	// A day later rTorrent stops answering just after it is asked to remove
	// them, and is there again with one of them, and others.
	bench.now = bench.now.Add(oneDay)
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.erase" {
				f.faults = map[string]bool{"d.multicall2": true} // the fake's lock is held
			}
		}
	})
	if sent := bench.check(); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule tidy\nrTorrent was asked to remove 2 torrents, but they could not be listed afterwards (") {
		t.Fatalf("when it cannot check = %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.faults, f.onCall = nil, nil })
	bench.called("")
	add(torrent("old-e", "E"), torrent("old-f", "F"))
	if sent := bench.check(); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule tidy\nIt removed 2 torrents in the last day, and matches 2 more, but may remove only 3 a day") {
		t.Fatalf("after that = %q", sent)
	}
	if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
		t.Fatalf("after that, again = %q", sent)
	}
}

// What a rule removed counts for a day, whether or not rtelegram restarts
// meanwhile, and until the rule is deleted.
func TestRulesKeepTheirLimitAcrossRestarts(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(3), torrentRule{Name: "gone", Action: bulkDel, Max: 3, Filter: "seed"})
	bench.app.state.path = filepath.Join(t.TempDir(), "state.json")
	restart := func() {
		t.Helper()
		loaded, err := loadState(bench.app.state.path)
		if err != nil {
			t.Fatal(err)
		}
		bench.app.state, bench.app.ruleMemories, bench.app.rulesPID = loaded, nil, 0
	}
	bench.check()
	if sent := bench.check(); len(sent) != 1 || len(bench.called("d.erase")) != 3 {
		t.Fatalf("within the limit = %q", sent)
	}
	add := func() { bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents = seedingTorrents(1) }) }
	add()
	restart()
	if sent := bench.check(); len(sent) != 1 || !strings.Contains(sent[0], "It removed 3 torrents in the last day, and matches 1 more, but may remove only 3 a day") {
		t.Fatalf("after a restart = %q", sent)
	}
	if bench.check(); bench.called("d.erase") != "" {
		t.Fatal("a restart let it remove more")
	}
	// A clock that was set back does not hold it up for longer than a day.
	bench.now = bench.now.Add(-2 * oneDay)
	bench.check()
	if bench.check(); len(bench.called("d.erase")) != 1 {
		t.Fatal("what it removed at another time counts for ever")
	}
	if counts := bench.app.state.data.Removals["gone"]; len(counts) != 1 || counts[0].Torrents != 1 {
		t.Fatalf("counts = %v, with those of another time", counts)
	}
	// A rule that is made again starts over.
	rule := bench.rules()[0]
	if _, found, err := bench.app.dropRule("gone"); !found || err != nil {
		t.Fatal(found, err)
	}
	rule.Max = 1
	bench.app.state.change(func(data *stateData) { data.Rules = append(data.Rules, rule) })
	add()
	bench.check()
	if bench.check(); len(bench.called("d.erase")) != 1 {
		t.Fatal("what a deleted rule removed counts for the next of its name")
	}
	bench.app.dropRule("gone")
	bench.app.countRemoved(rule, 1, bench.now)
	if len(bench.app.state.data.Removals) != 0 {
		t.Fatalf("counts of no rule = %v", bench.app.state.data.Removals)
	}
}

// A paused rule does nothing, and once resumed starts over: what it matched
// before the pause does not count as seen.
func TestPausedRulesDoNothing(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(2),
		torrentRule{Name: "halt", Action: bulkStop, Filter: "is:seeding"},
		torrentRule{Name: "gone", Action: bulkDel, Filter: `"seed 2"`},
	)
	pause := func(paused bool) {
		bench.app.state.change(func(data *stateData) { data.Rules[0].Paused, data.Rules[1].Paused = paused, paused })
	}
	bench.check()
	bench.rtorrent.set(func(f *fakeRtorrent) { f.calls = nil })
	pause(true)
	for range 3 {
		if sent := bench.check(); len(sent) != 0 || bench.rtorrent.countCalls("d.stop")+bench.rtorrent.countCalls("d.erase")+len(bench.rtorrent.lists()) != 0 {
			t.Fatalf("paused rules acted: %q", sent)
		}
	}
	pause(false)
	bench.seed()
	if sent := bench.check(); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule halt\nStopped 2 torrents.") {
		t.Fatalf("resumed = %q", sent)
	}
	bench.seed()
	if sent := bench.check(); len(sent) != 2 || !strings.HasPrefix(sent[1], "🤖 Rule gone\nRemoved 1 torrent") {
		t.Fatalf("at the second check since = %q", sent)
	}
}

// There can be so many rules, and one that cannot be saved is not on, since a
// restart would end it without a word.
func TestRulesThatCannotBeAdded(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(1))
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	command(bench.app, "rules add halt stop is:seeding")
	draft := nextSent(t, bench.telegram)
	bench.app.state.path = filepath.Join(path, "state.json") // under a file
	press(bench.app, master, draft.messageID, "ru:on")
	if answer := lastAnswer(t, bench.telegram); !answer.alert || !strings.HasPrefix(answer.text, "The rule was not added, since it could not be saved: ") {
		t.Errorf("unsaved = %+v", answer)
	}
	bench.app.wg.Wait()
	if rules := bench.rules(); len(rules) != 0 || bench.called("d.stop") != "" {
		t.Errorf("a rule that was not saved is on: %+v", rules)
	}
	// Once it can be saved, the same button turns it on.
	bench.app.state.path = ""
	press(bench.app, master, draft.messageID, "ru:on")
	bench.app.wg.Wait()
	if rules := bench.rules(); len(rules) != 1 || bench.called("d.stop") != "A" {
		t.Errorf("rules = %+v", rules)
	}

	bench.app.state.change(func(data *stateData) {
		for i := range maxRules - 1 {
			data.Rules = append(data.Rules, torrentRule{Name: fmt.Sprint(i), Action: bulkStop, Filter: "x"})
		}
	})
	if got := lastSentText(t, bench.telegram, bench.app, "rules add more stop ratio>2"); got != "rules: there are 50 rules, which is all there can be" {
		t.Errorf("one rule too many = %q", got)
	}
}

// What rTorrent refuses is told once, and tried again at each check.
func TestRulesTellRefusalsOnce(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(2), torrentRule{Name: "halt", Action: bulkStop, Filter: "is:seeding", Muted: true})
	bench.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.stop " + f.torrents[0].Hash: true} })
	if sent := bench.check(); len(sent) != 1 || !strings.HasPrefix(sent[0], "🤖 Rule halt\nstop: done for 1 of 2 torrents.\n\nrTorrent refused 1:\n• seed 1: ") {
		t.Fatalf("refused = %q", sent)
	}
	bench.called("")
	bench.seed()
	if sent := bench.check(); len(sent) != 0 || bench.called("d.stop") != "AB" {
		t.Fatalf("refused again = %q", sent)
	}
	bench.seed()
	// It is muted, so what it does is not told.
	bench.rtorrent.set(func(f *fakeRtorrent) { f.faults = nil })
	if sent := bench.check(); len(sent) != 0 || bench.called("d.stop") != "AB" {
		t.Fatalf("done, while muted = %q", sent)
	}
	if !strings.Contains(bench.logs.String(), "[INFO] rule halt: Stopped 2 torrents.") {
		t.Errorf("log = %q", bench.logs)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.stop " + f.torrents[0].Hash: true} })
	bench.seed()
	if sent := bench.check(); len(sent) != 1 {
		t.Fatalf("refused after it worked = %q", sent)
	}
}

// A rule this version cannot read does nothing, and says so once; the others
// go on.
func TestRulesThatCannotBeReadDoNothing(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(1),
		torrentRule{Name: "future", Action: bulkDel, Filter: "mood:happy"},
		torrentRule{Name: "stranger", Action: "archive", Filter: "is:seeding"},
		torrentRule{Name: "halt", Action: bulkStop, Filter: "is:seeding"},
	)
	sent := bench.check()
	if len(sent) != 3 || !strings.HasPrefix(sent[0], `🤖 Rule future`+"\n"+`It does nothing, since this version cannot read its filter: "mood:happy" is not a term`) ||
		!strings.HasPrefix(sent[1], `🤖 Rule stranger`+"\n"+`archive: there is no action "archive"`) || !strings.HasPrefix(sent[2], "🤖 Rule halt\nStopped 1 torrent.") {
		t.Fatalf("first check = %q", sent)
	}
	bench.seed()
	if sent := bench.check(); len(sent) != 1 || bench.called("d.erase") != "" {
		t.Fatalf("second check = %q", sent)
	}
	if got := lastSentText(t, bench.telegram, bench.app, "rules"); !strings.Contains(got, "\nstranger does something this version does not know: archive\n") {
		t.Errorf("rules = %q", got)
	}
}

// /rules lists the rules, and a rule's card says what it would do now, and
// pauses, mutes, or deletes it.
func TestRuleCards(t *testing.T) {
	torrents := seedingTorrents(2)
	torrents[0].Completed, torrents[1].Completed = 1<<30, 2<<30
	bench := newRuleBench(t, torrents,
		torrentRule{Name: "halt", Action: bulkStop, Filter: "is:seeding"},
		torrentRule{Name: "tidy", Action: bulkDelData, Filter: "seed", Max: 9},
	)
	app, telegramFake := bench.app, bench.telegram
	command(app, "rules")
	list := nextSent(t, telegramFake)
	if list.text != "Rules, checked every 15 minutes:\nhalt stops torrents matching is:seeding\ntidy removes torrents matching seed, and deletes their data"+
		"\n\nTap a rule to see what it would do now, to pause it, or to delete it." {
		t.Fatalf("rules = %q", list.text)
	}
	if got := strings.Join(buttonTexts(list.buttons), ","); got != "halt=ru:0,tidy=ru:1" {
		t.Fatalf("buttons = %s", got)
	}
	for _, stale := range []string{"ru:2", "ru:-1", "ru:pause", "ru:del", "ru:on", "ru:cancel", "ru:"} {
		press(app, master, list.messageID, stale)
		if answer := lastAnswer(t, telegramFake); !answer.alert || len(bench.rules()) != 2 {
			t.Fatalf("%s = %+v", stale, answer)
		}
	}
	press(app, master, list.messageID, "ru:1")
	card := lastEdit(t, telegramFake)
	if card.text != "Rule tidy removes torrents matching seed, and deletes their data, at most 9 a day.\n\nIt would do this to 2 torrents now, with 3.0 GiB of data:\n• seed 1\n• seed 2" {
		t.Fatalf("card = %q", card.text)
	}
	if got := strings.Join(buttonTexts(card.buttons), ","); got != "⏸ Pause=ru:pause,🔕 Mute=ru:mute,🔍 Show matches=rs:tidy,🗑 Delete rule=ru:del,« Rules=ru:list" {
		t.Fatalf("card buttons = %s", got)
	}

	press(app, master, list.messageID, "ru:pause")
	if card := lastEdit(t, telegramFake); !strings.Contains(card.text, "9 a day. It is paused.\n") || !hasButton(card.buttons, "▶ Resume") || !bench.rules()[1].Paused {
		t.Fatalf("paused = %q %v", card.text, buttonTexts(card.buttons))
	}
	press(app, master, list.messageID, "ru:mute")
	if card := lastEdit(t, telegramFake); !strings.Contains(card.text, " It is paused. It says only what goes wrong.\n") || !hasButton(card.buttons, "🔔 Unmute") || !bench.rules()[1].Muted {
		t.Fatalf("muted = %q %v", card.text, buttonTexts(card.buttons))
	}
	press(app, master, list.messageID, "ru:pause")
	press(app, master, list.messageID, "ru:mute")
	if rule := bench.rules()[1]; rule.Paused || rule.Muted {
		t.Fatalf("resumed = %+v", rule)
	}

	press(app, master, list.messageID, "ru:list")
	if again := lastEdit(t, telegramFake); again.text != list.text {
		t.Fatalf("back to the rules = %q", again.text)
	}
	press(app, master, list.messageID, "ru:1")
	press(app, master, list.messageID, "ru:del")
	if note := nextSent(t, telegramFake); note.text != "Deleted the rule tidy. This adds it again:\n/rules add tidy deldata max=9 seed" {
		t.Fatalf("deleted = %q", note.text)
	}
	if left := lastEdit(t, telegramFake); strings.Contains(left.text, "tidy") || !strings.Contains(left.text, "halt") {
		t.Fatalf("rules left = %q", left.text)
	}
	press(app, master, list.messageID, "ru:0")
	command(app, "rules del halt")
	nextSent(t, telegramFake)
	press(app, master, list.messageID, "ru:pause")
	if answer := lastAnswer(t, telegramFake); !answer.alert || answer.text != "There is no rule halt any more." {
		t.Fatalf("a button of a deleted rule = %+v", answer)
	}
	press(app, master, list.messageID, "rs:halt")
	if answer := lastAnswer(t, telegramFake); !answer.alert || answer.text != "There is no rule halt any more." {
		t.Fatalf("the matches of a deleted rule = %+v", answer)
	}

	// Rules can be managed while rTorrent is down.
	bench = newRuleBench(t, nil, torrentRule{Name: "halt", Action: bulkStop, Filter: "is:seeding"})
	down, err := rtapi.NewClient("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	bench.app.rtorrent = down
	command(bench.app, "rules")
	list = nextSent(t, bench.telegram)
	press(bench.app, master, list.messageID, "ru:0")
	if card := lastEdit(t, bench.telegram); !strings.Contains(card.text, "\n\nWhat it would do now is not known: rTorrent is not answering: ") {
		t.Fatalf("card while rTorrent is down = %q", card.text)
	}
	press(bench.app, master, list.messageID, "ru:pause")
	if !bench.rules()[0].Paused {
		t.Fatal("a rule could not be paused while rTorrent is down")
	}
}

// Checking rules costs rTorrent one list, of what their filters and actions
// go by, and trackers only when one asks for them.
func TestRulesShareOneList(t *testing.T) {
	bench := newRuleBench(t, handlerTorrents(),
		torrentRule{Name: "a", Action: bulkStop, Filter: "ratio>9"},
		torrentRule{Name: "b", Action: bulkDel, Filter: "is:unregistered"},
	)
	costs := func() string {
		bench.rtorrent.set(func(f *fakeRtorrent) { f.calls, f.requests = nil, nil })
		bench.check()
		return fmt.Sprintf("%d lists, %d with labels, %d trackers", len(bench.rtorrent.lists()),
			len(bench.rtorrent.requestsContaining("d.custom1=")), len(bench.rtorrent.trackerCalls()))
	}
	if got := costs(); got != "1 lists, 0 with labels, 0 trackers" {
		t.Errorf("two rules cost %s", got)
	}
	bench.app.state.data.Rules[0] = torrentRule{Name: "a", Action: bulkLabel, Label: "x", Filter: "zzz"}
	if got := costs(); got != "1 lists, 1 with labels, 0 trackers" {
		t.Errorf("a rule that labels cost %s", got)
	}
	bench.app.state.data.Rules[0] = torrentRule{Name: "a", Action: bulkStop, Filter: "tracker:nowhere"}
	if got := costs(); got != "1 lists, 0 with labels, 5 trackers" {
		t.Errorf("a rule about trackers cost %s", got)
	}
	bench.app.state.data.Rules = nil
	if got := costs(); got != "0 lists, 0 with labels, 0 trackers" {
		t.Errorf("no rules cost %s", got)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.calls = nil })
	bench.check()
	if calls := bench.rtorrent.countCalls("system.pid"); calls != 0 {
		t.Errorf("no rules asked rTorrent %d times", calls)
	}
}

// A rule by tracker sees the trackers, and what one rule did shows in what
// the next one sees.
func TestRulesSeeWhatTheOnesBeforeDid(t *testing.T) {
	tracker, _ := url.Parse("https://tv.example/announce")
	bench := newRuleBench(t, rtapi.Torrents{
		{Name: "show", Hash: strings.Repeat("A", 40), State: rtapi.Seeding, Tracker: tracker},
		{Name: "other", Hash: strings.Repeat("B", 40), State: rtapi.Seeding},
	},
		torrentRule{Name: "tag", Action: bulkLabel, Label: "tv", Filter: "tracker:tv.example"},
		torrentRule{Name: "halt", Action: bulkStop, Filter: "label:tv"},
	)
	if sent := bench.check(); len(sent) != 2 || !strings.Contains(sent[0], "• show") || strings.Contains(sent[0], "• other") || sent[1] != "🤖 Rule halt\nStopped 1 torrent.\n• show" {
		t.Fatalf("one check = %q", sent)
	}
}

// Trackers hear of each start and stop, and chats of what rules did, so rules
// that undo each other do not go on with it all day.
func TestRulesThatUndoEachOther(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(2),
		torrentRule{Name: "run", Action: bulkStart, Filter: `"seed 1"`},
		torrentRule{Name: "halt", Action: bulkStop, Filter: `"seed 1"`, Muted: true},
		torrentRule{Name: "other", Action: bulkStart, Filter: `"seed 2"`}, // which seeds all along
	)
	const started = "🤖 Rule run\nStarted 1 torrent.\n• seed 1"
	const alone = "🤖 Rule halt\nIt leaves 1 torrent alone for a day, since the rule run undoes each time what it does. Change one of the two.\n• seed 1"
	fight := func(when string) {
		t.Helper()
		for _, want := range []string{"", started, started, started + "\n\n" + alone} {
			if sent := strings.Join(bench.check(), "\n\n"); sent != want {
				t.Fatalf("%s: %q, want %q", when, sent, want)
			}
		}
		if starts, stops := bench.rtorrent.countCalls("d.start"), bench.rtorrent.countCalls("d.stop"); starts != 3 || stops < 3 {
			t.Fatalf("%s: %d starts and %d stops", when, starts, stops)
		}
		bench.called("")
	}
	peace := func(checks int) {
		t.Helper()
		for range checks {
			if sent := bench.check(); len(sent) != 0 || bench.rtorrent.countCalls("d.start")+bench.rtorrent.countCalls("d.stop") != 0 {
				t.Fatalf("a rule that was undone goes on: %q", sent)
			}
		}
	}
	fight("at first")
	if text, _ := bench.app.renderRule(t.Context(), bench.rules()[1]); !strings.Contains(text, "\n\nIt leaves 1 torrent alone for a day, since something undoes each time what it does.") {
		t.Errorf("card = %q", text)
	}
	if text, _ := bench.app.renderRule(t.Context(), bench.rules()[0]); strings.Contains(text, "alone") {
		t.Errorf("card of the other = %q", text)
	}
	peace(int(oneDay/rulesInterval) - 1)
	fight("a day later")
	peace(2)

	// Changing one of the two settles it at once.
	settle := func(change func(*torrentRule)) {
		t.Helper()
		bench.app.state.change(func(data *stateData) { change(&data.Rules[0]) })
		if sent := bench.check(); len(sent) != 0 || bench.rtorrent.countCalls("d.stop") != 1 {
			t.Fatalf("with the other changed = %q, %d stops", sent, bench.rtorrent.countCalls("d.stop"))
		}
		bench.called("")
		peace(3)
	}
	settle(func(rule *torrentRule) { rule.Filter = "nothing" })

	// Changed back, they go on. Now the other one did it first.
	bench.app.state.change(func(data *stateData) { data.Rules[0].Filter = `"seed 1"` })
	const alone2 = "🤖 Rule run\nIt leaves 1 torrent alone for a day, since the rule halt undoes each time what it does. Change one of the two.\n• seed 1"
	for i, want := range []string{started, started, started, alone2} {
		if sent := strings.Join(bench.check(), "\n\n"); sent != want {
			t.Fatalf("check %d with it changed back: %q, want %q", i, sent, want)
		}
	}
	bench.called("")
	peace(3)
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[0].State = rtapi.Seeding })
	settle(func(rule *torrentRule) { rule.Paused = true })

	// While rules are at work, a card does not wait for them.
	bench.app.bulkMu.Lock()
	defer bench.app.bulkMu.Unlock()
	card := make(chan string, 1)
	go func() {
		text, _ := bench.app.renderRule(context.Background(), bench.rules()[1])
		card <- text
	}()
	select {
	case text := <-card:
		if !strings.Contains(text, "Rule halt") {
			t.Errorf("card = %q", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a card waits for the rules")
	}
}

// Rules cannot see what else undoes them.
func TestRulesThatAreUndone(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(3),
		torrentRule{Name: "run", Action: bulkStart, Filter: "is:complete"},
		torrentRule{Name: "tv", Action: bulkLabel, Label: "tv", Filter: `"seed 3"`},
		torrentRule{Name: "music", Action: bulkLabel, Label: "music", Filter: `"seed 3"`},
		torrentRule{Name: "books", Action: bulkLabel, Label: "books", Filter: `"seed 3"`},
	)
	halt := func(names ...string) {
		bench.rtorrent.set(func(f *fakeRtorrent) {
			for _, torrent := range f.torrents {
				if slices.Contains(names, torrent.Name) {
					torrent.State = rtapi.Complete
				}
			}
		})
	}
	of := func(rule string, sent []string) (own []string) {
		for _, text := range sent {
			if text, ok := strings.CutPrefix(text, "🤖 Rule "+rule+"\n"); ok {
				own = append(own, text)
			}
		}
		return own
	}
	var labels []string
	for range maxRedos {
		halt("seed 1", "seed 2")
		sent := bench.check()
		if got := of("run", sent); len(got) != 1 || got[0] != "Started 2 torrents.\n• seed 1\n• seed 2" {
			t.Fatalf("run = %q", got)
		}
		labels = append(labels, sent...)
	}
	if len(of("tv", labels)) != maxRedos || len(of("music", labels)) != maxRedos || len(of("books", labels)) != maxRedos {
		t.Fatalf("labels = %q", labels)
	}
	halt("seed 1", "seed 2")
	sent := bench.check()
	if got := of("run", sent); len(got) != 1 ||
		got[0] != "It leaves 2 torrents alone for a day, since something undoes each time what it does, such as a ratio group of rTorrent's or another program.\n• seed 1\n• seed 2" {
		t.Errorf("run = %q", got)
	}
	if got := of("tv", sent); len(got) != 1 || got[0] != "It leaves 1 torrent alone for a day, since the rules books, music undo each time what it does. Change one of them.\n• seed 3" {
		t.Errorf("tv = %q", got)
	}
	// Another torrent is another matter.
	halt("seed 3")
	if got := of("run", bench.check()); len(got) != 1 || got[0] != "Started 1 torrent.\n• seed 3" {
		t.Errorf("run = %q", got)
	}
}

// A torrent that somebody stops every other hour is started every time, and
// one that does not start is not undone.
func TestRulesGoOnWithWhatIsNotUndoneEachTime(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(2), torrentRule{Name: "run", Action: bulkStart, Filter: "is:complete"})
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents[1].State, f.torrents[1].Directory, f.torrents[1].Path = rtapi.Complete, "/gone/away", "/gone/away/seed 2"
		f.missing = map[string]bool{"/gone/away": true}
	})
	for hour := range 12 {
		if hour%2 == 0 {
			bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents[0].State = rtapi.Complete })
		}
		for quarter := range 4 {
			sent := strings.Join(bench.check(), "\n\n")
			if hour%2 != 0 || quarter != 0 {
				if sent != "" {
					t.Fatalf("hour %d, check %d = %q", hour, quarter, sent)
				}
			} else if !strings.Contains(sent, "Started 1 torrent.\n• seed 1") {
				t.Fatalf("hour %d = %q", hour, sent)
			}
		}
	}
}

// What a rule did waits while Telegram cannot be reached, and follows a chat
// that moves.
func TestRuleMessagesWaitAndFollowTheirChat(t *testing.T) {
	bench := newRuleBench(t, seedingTorrents(1),
		torrentRule{Name: "halt", Action: bulkStop, Filter: "is:seeding", ChatID: -5, Thread: 3})
	bench.app.retryDelay = time.Millisecond
	bench.telegram.serverErrors = 100
	if sent := bench.check(); len(sent) != 0 || len(bench.app.outbox.waiting) != 1 {
		t.Fatalf("while Telegram fails = %q", sent)
	}
	bench.telegram.serverErrors = 0
	bench.telegram.migrated = map[int64]int64{-5: -100005}
	bench.telegram.goneTopics = map[int]bool{3: true}
	bench.app.checkOutbox(context.Background(), bench.now.Add(2*time.Minute))
	message := nextSent(t, bench.telegram)
	if message.chatID != -100005 || message.threadID != 0 || !strings.HasPrefix(message.text, "🤖 Rule halt\n") {
		t.Fatalf("sent %+v", message)
	}
	if rule := bench.rules()[0]; rule.ChatID != -100005 || rule.Thread != 0 {
		t.Fatalf("rule = %+v, want it to follow the chat", rule)
	}
}

func TestCutWord(t *testing.T) {
	for text, want := range map[string][2]string{
		"":                       {"", ""},
		"  one":                  {"one", ""},
		"one  two three":         {"one", "  two three"},
		`label="a b" c "d e"`:    {"label=a b", ` c "d e"`},
		`label=“a b” c`:          {"label=a b", " c"},
		`"never closed one two`:  {"never closed one two", ""},
		"one\ntwo":               {"one", "\ntwo"},
		"label=\"тв шоу\" имя x": {"label=тв шоу", " имя x"},
	} {
		if word, rest := cutWord(text); word != want[0] || rest != want[1] {
			t.Errorf("cutWord(%q) = %q, %q, want %q", text, word, rest, want)
		}
	}
}
