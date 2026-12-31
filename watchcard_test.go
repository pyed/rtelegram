package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// tapARule ends the list of watch rules.
const tapARule = "\n\nTap a rule to see what it finds, or to pause, change, or delete it."

// A word such as max is an option only with a value.
func TestWatchQueriesCanHaveTheWordsOfOptions(t *testing.T) {
	const query = "mad max min not seeds l d once fury"
	if rule, err := parseWatch("film", strings.Fields(query+" max=4G")); err != nil || rule.Query != query || rule.Max != 4<<30 || rule.Once {
		t.Fatalf("rule = %+v, %v", rule, err)
	}
}

func TestChangingAWatchRule(t *testing.T) {
	const feed = "https://t.example/rss?passkey=K"
	rule := watchRule{Name: "tv", Query: feed + ` show "web dl"`, Dir: "/downloads/tv", Label: "tv", Not: []string{"cam"}, Min: 1, Max: 9 << 30, Seeds: 3, Once: true, Episodes: true}
	for text, change := range map[string]func(*watchRule){
		"max=8G":                         func(r *watchRule) { r.Max = 8 << 30 },
		"other show":                     func(r *watchRule) { r.Query = feed + " other show" },
		"https://new.example/rss?k=v":    func(r *watchRule) { r.Query = `https://new.example/rss?k=v show "web dl"` },
		"https://new.example/rss?k=v s1": func(r *watchRule) { r.Query = "https://new.example/rss?k=v s1" },
		"not=ts|hdr not=dv":              func(r *watchRule) { r.Not = []string{"ts", "hdr", "dv"} },
		"l=films d=films":                func(r *watchRule) { r.Label, r.Dir = "films", "films" },
		"l=- d=- min=- max=- seeds=- not=- once=-": func(r *watchRule) {
			*r = watchRule{Name: r.Name, Query: r.Query}
		},
	} {
		want := rule
		change(&want)
		if got, err := rule.with(strings.Fields(text)); err != nil || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s = %+v, %v\nwant %+v", text, got, err, want)
		}
	}
	for text, same := range map[string]bool{
		"l=x d=x once=-": false, // which has each episode more than once
		"l=x d=x once":   true,
		"not=ts":         false,
		"min=2":          false,
		"max=8G":         false,
		"seeds=4":        false,
		"other":          false,
	} {
		if changed, err := rule.with(strings.Fields(text)); err != nil || changed.findsAs(rule) != same || rule.findsAs(changed) != same {
			t.Errorf("%s looks for the same = %v, %v", text, !same, err)
		}
	}
	if _, err := rule.with([]string{"min=10G"}); err == nil || err.Error() != "min is more than max" {
		t.Errorf("a size nothing has: %v", err)
	}
	if got, err := (watchRule{Query: "some words", Once: true}).with([]string{"l=x"}); err != nil || got.Query != "some words" || !got.Once {
		t.Errorf("a search = %+v, %v", got, err)
	}
}

func TestEditingAWatchRule(t *testing.T) {
	app, telegramFake, rtorrentFake, ix, _ := watchApp(t, "a", "b", "c", "d", "e")
	show := func(title, name string, size uint64) string { return torznabItem(title, magnetFor(name), size, 9) }
	ix.setItems("show", show("Show A", "a", 1<<30), show("Show B", "b", 5<<30))
	if got := lastSentText(t, telegramFake, app, "watch edit tv max=8G"); got != "watch: no rule named tv" {
		t.Fatalf("one that is not there = %q", got)
	}
	groupCommand(app, -100, 4, "/watch add tv show max=4G l=tv")
	nextSent(t, telegramFake)
	if got := lastSentText(t, telegramFake, app, "watch add TV other"); got != "watch: a rule named TV already exists; watch edit TV changes it" || len(ix.queries) != 1 {
		t.Fatalf("another by its name = %q, asked %q", got, ix.queries)
	}
	ix.setItems("show", show("Show A", "a", 1<<30), show("Show B", "b", 5<<30), show("Show C", "c", 1<<30))
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 1 {
		t.Fatalf("a new one: %q", sent)
	}
	before := onlyRule(t, app)

	// What there is now, and the rule newly looks for, is skipped and shown.
	command(app, "watch edit TV max=8G l=shows")
	sent := nextSent(t, telegramFake)
	if !strings.HasPrefix(sent.text, "Changed tv: show, at most 8.0 GiB, label shows. New releases are added as they appear. What there is now is skipped: 1 of 3 releases would do. Tap one to add it anyway.\n\n1. Show B\n") ||
		strings.Join(buttonTexts(sent.buttons), ",") != "1. Show B=fd:0" {
		t.Fatalf("a larger size = %+v", sent)
	}
	rule := onlyRule(t, app)
	if rule.ChatID != -100 || rule.Thread != 4 || rule.Added != 1 || rule.Last != before.Last || !slices.Equal(rule.Seen[:len(before.Seen)], before.Seen) || !rule.knows(searchResult{Title: "Show B", Link: magnetFor("b")}) {
		t.Errorf("rule = %+v\nbefore %+v", rule, before)
	}
	press(app, master, sent.messageID, "fd:0")
	app.wg.Wait()
	if got := nextSent(t, telegramFake).text; !strings.HasSuffix(got, "> b") {
		t.Errorf("added anyway = %q", got)
	}
	loads := rtorrentFake.loadCalls()
	if last := strings.Join(loads[len(loads)-1], " "); !strings.Contains(last, `d.custom1.set="shows"`) {
		t.Errorf("load = %s", last)
	}
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 {
		t.Errorf("what was skipped is added: %q", sent)
	}

	// A change of only what becomes of releases asks nobody.
	asked := len(ix.queries)
	if got := lastSentText(t, telegramFake, app, "watch edit tv l=- d=new once"); got != "Changed tv: show, at most 8.0 GiB, in /downloads/new, once." || len(ix.queries) != asked {
		t.Errorf("label and folder = %q after %d requests", got, len(ix.queries)-asked)
	}
	if got := lastSentText(t, telegramFake, app, "watch edit tv seeds=1 once=-"); got != "Changed tv: show, at most 8.0 GiB, with 1 seeder, in /downloads/new. Of the 3 releases there now, none is one that it newly looks for." {
		t.Errorf("nothing new = %q", got)
	}
	ix.setItems("other show")
	app.state.data.Watch[0].Down, app.state.data.Watch[0].Why, app.state.data.Watch[0].Told = 1, "HTTP 500", true
	if got := lastSentText(t, telegramFake, app, "watch edit tv other show"); !strings.HasSuffix(got, "There are no releases now; new ones are added as they appear.") || onlyRule(t, app).Query != "other show" {
		t.Errorf("other words = %q", got)
	}
	if rule := onlyRule(t, app); rule.Down != 0 || rule.Why != "" || rule.Told {
		t.Errorf("what was just asked still fails: %+v", rule)
	}

	// One that cannot be asked stays as it was.
	rule = onlyRule(t, app)
	for text, want := range map[string]string{
		"max=1G min=2G": "watch: min is more than max",
		"d=../etc":      "watch: ../etc is outside the download root /downloads",
		"fails":         "watch: indexer: HTTP 500",
	} {
		if text == "fails" {
			ix.server.Close()
			want = "watch: indexer: "
		}
		if got := lastSentText(t, telegramFake, app, "watch edit tv "+text); !strings.HasPrefix(got, want) || fmt.Sprintf("%+v", onlyRule(t, app)) != fmt.Sprintf("%+v", rule) {
			t.Errorf("%s = %q, rule %+v", text, got, onlyRule(t, app))
		}
	}
}

func TestWatchRulesHaveCards(t *testing.T) {
	app, telegramFake, _, tracker, _ := feedApp(t)
	now := day(1, 12, 0)
	app.now = func() time.Time { return now }
	tracker.list("Show.1")
	lastSentText(t, telegramFake, app, "watch add tv "+tracker.address()+" show 1 l=tv")
	lastSentText(t, telegramFake, app, "watch add rest "+tracker.address()+" -show")
	command(app, "watch")
	list := nextSent(t, telegramFake)
	first := "Watch rules:\ntv: feed " + tracker.host() + ": show 1, label tv\nrest: feed " + tracker.host() + ": -show"
	if list.text != first+tapARule || strings.Join(buttonTexts(list.buttons), ",") != "tv=wa:0,rest=wa:1" {
		t.Fatalf("list = %+v", list)
	}
	cardText := func(lines string) string {
		return "Watch rule tv: feed " + tracker.host() + ": show 1, label tv\n" + lines +
			"\nTo change it, send only what is to be different, as /watch edit tv max=8G, or other words. An option set to - goes."
	}
	tap2 := func(data string) (sentMessage, callbackAnswer) {
		t.Helper()
		press(app, master, list.messageID, data)
		return lastEdit(t, telegramFake), lastAnswer(t, telegramFake)
	}
	card, _ := tap2("wa:0")
	if card.text != cardText("") || strings.Join(buttonTexts(card.buttons), ",") != "🔍 What it finds now=wa:now,⏸ Pause=wa:pause,🗑 Delete=wa:del,« Watch rules=wa:list" {
		t.Fatalf("card = %+v", card)
	}

	// Paused, it is not asked for; what came meanwhile waits.
	app.state.data.Watch[0].Down, app.state.data.Watch[0].Why = now.Unix(), "HTTP 500"
	paused, answer := tap2("wa:pause")
	if paused.text != cardText("⏸ paused\n") || !slices.Contains(buttonTexts(paused.buttons), "▶ Resume=wa:pause") || answer.text != "Paused" || answer.alert {
		t.Fatalf("paused = %+v, %+v", paused, answer)
	}
	tap2("wa:list")
	tap2("wa:1")
	tap2("wa:pause")
	tracker.askedFor("/rss")
	tracker.list("Show.1", "Show.1.Two", "Other")
	if sent := checkWatchesOnce(app, telegramFake); len(sent) != 0 || tracker.askedFor("/rss") != 0 {
		t.Fatalf("paused rules asked for the feed, or added %q", sent)
	}
	back, _ := tap2("wa:list")
	if !strings.HasPrefix(back.text, "Watch rules:\n⏸ tv: feed ") || strings.Join(buttonTexts(back.buttons), ",") != "⏸ tv=wa:0,⏸ rest=wa:1" {
		t.Fatalf("back = %+v", back)
	}
	if got := lastSentText(t, telegramFake, app, "watch edit tv l=tv"); !strings.HasSuffix(got, ", label tv. It is paused.") {
		t.Errorf("edited while paused = %q", got)
	}
	tap2("wa:0")
	if _, answer = tap2("wa:pause"); answer.text != "On again: what came meanwhile is added at the next check" {
		t.Fatalf("resumed = %+v", answer)
	}
	if got := added(t, app, telegramFake); !slices.Equal(got, []string{"Show.1.Two"}) {
		t.Fatalf("once it goes on: %q", got)
	}
	now = now.Add(48 * time.Hour)
	if card, _ = tap2("wa:0"); card.text == "" {
		t.Fatal("no card")
	}
	tap2("wa:list")
	if card, _ = tap2("wa:0"); card.text != cardText("added 1 release, the last 2d ago\n") {
		t.Errorf("after one = %q", card.text)
	}

	// Deleted by mistake, it comes back as it was.
	before, _ := app.findWatch("tv")
	gone, answer := tap2("wa:del")
	if _, there := app.findWatch("tv"); there || gone.text != "Stopped watching tv" || answer.text != gone.text || strings.Join(buttonTexts(gone.buttons), ",") != "↩ Undo=wa:undo,« Watch rules=wa:list" {
		t.Fatalf("deleted = %+v, %+v", gone, answer)
	}
	if undone, answer := tap2("wa:undo"); undone.text != card.text || answer.text != "It is back" {
		t.Fatalf("undone = %+v, %+v", undone, answer)
	}
	if after, _ := app.findWatch("tv"); fmt.Sprintf("%+v", after) != fmt.Sprintf("%+v", before) {
		t.Errorf("it is back as %+v\nit was %+v", after, before)
	}
	command(app, "watch del tv")
	dropped := nextSent(t, telegramFake)
	if dropped.text != "Stopped watching tv" || !hasButton(dropped.buttons, "↩ Undo") {
		t.Fatalf("watch del = %+v", dropped)
	}
	lastSentText(t, telegramFake, app, "watch add TV "+tracker.address())
	press(app, master, dropped.messageID, "wa:undo")
	if answer := lastAnswer(t, telegramFake); !answer.alert || answer.text != "There is another rule named tv now." {
		t.Errorf("undone too late = %+v", answer)
	}

	// Buttons of rules that are gone say so, and those of other messages do
	// nothing.
	app.dropWatch("rest")
	tap2("wa:list")
	app.dropWatch("tv")
	if last, answer := tap2("wa:0"); last.text != "No watch rules. Add one with watch add NAME QUERY." || !answer.alert || answer.text != "There is no rule TV any more." {
		t.Errorf("gone = %+v, %+v", last, answer)
	}
	command(app, "list")
	other := nextSent(t, telegramFake)
	for _, data := range []string{"wa:0", "wa:now", "wa:pause", "wa:del", "wa:undo", "wa:list", "wa:x"} {
		press(app, master, other.messageID, data)
		if answer := lastAnswer(t, telegramFake); !answer.alert || !strings.Contains(answer.text, "o longer appl") && !strings.Contains(answer.text, "expired") {
			t.Errorf("%s = %+v", data, answer)
		}
	}
}

// The buttons of a card whose rule went say so, whichever is tapped.
func TestWatchCardOfARuleThatIsGone(t *testing.T) {
	for _, data := range []string{"wa:now", "wa:pause", "wa:del"} {
		app, telegramFake, _ := buttonApp(t, nil)
		app.state.data.Watch = []watchRule{{Name: "tv", Query: "show"}, {Name: "films", Query: "film"}}
		command(app, "watch")
		list := nextSent(t, telegramFake)
		press(app, master, list.messageID, "wa:0")
		lastEdit(t, telegramFake)
		lastAnswer(t, telegramFake)
		app.dropWatch("tv")
		press(app, master, list.messageID, data)
		if edit, answer := lastEdit(t, telegramFake), lastAnswer(t, telegramFake); !strings.HasPrefix(edit.text, "Watch rules:\nfilms: film\n") || !answer.alert || answer.text != "There is no rule tv any more." {
			t.Errorf("%s = %+v, %+v", data, edit, answer)
		}
		if _, there := app.findWatch("films"); !there {
			t.Errorf("%s: the other rule is gone, too", data)
		}
	}
}

func TestWhatAWatchRuleFindsNow(t *testing.T) {
	app, telegramFake, rtorrentFake, ix, _ := watchApp(t, "old", "new", "weak")
	item := func(title, name string, size uint64, seeders int) string {
		return torznabItem(title, magnetFor(name), size, seeders)
	}
	ix.setItems("show", item("Show old", "old", 1<<30, 90))
	lastSentText(t, telegramFake, app, "watch add tv show max=4G min=1G seeds=3 not=cam|ts l=tv")
	command(app, "watch")
	list := nextSent(t, telegramFake)
	press(app, master, list.messageID, "wa:0")
	finds := func() sentMessage {
		t.Helper()
		press(app, master, list.messageID, "wa:now")
		if answer := lastAnswer(t, telegramFake); answer.alert || answer.text != "Looking…" {
			t.Fatalf("answer = %+v", answer)
		}
		app.wg.Wait()
		return nextSent(t, telegramFake)
	}
	lastAnswer(t, telegramFake)
	ix.setItems("show",
		item("Show large", "large", 5<<30, 99), item("Show small", "small", 1<<20, 99), item("Show CAM", "cam", 2<<30, 99),
		item("Show weak", "weak", 2<<30, 3), item("Show old", "old", 1<<30, 90), item("Show few", "few", 2<<30, 1), item("Show new", "new", 2<<30, 50))
	now := finds()
	if want := `Of the 7 releases there now, tv looks for 3. It adds the new ones at the next check. Tap one to add it.

1. Show new
2.0 GiB, 50 seeders, TestIndexer, new
2. Show weak
2.0 GiB, 3 seeders, TestIndexer, new
3. Show old
1.0 GiB, 90 seeders, TestIndexer

It passes over, for example:
• Show large: its size, 5.0 GiB, is more than 4.0 GiB
• Show small: its size, 1.0 MiB, is less than 1.0 GiB
• Show CAM: it has cam
• Show few: it has 1 seeder`; now.text != want || strings.Join(buttonTexts(now.buttons), ",") != "1. Show new=fd:0,2. Show weak=fd:1,3. Show old=fd:2" {
		t.Fatalf("now = %s\nbuttons %q", now.text, buttonTexts(now.buttons))
	}
	press(app, master, now.messageID, "fd:2")
	app.wg.Wait()
	if got := nextSent(t, telegramFake).text; !strings.HasSuffix(got, "> old") {
		t.Errorf("added by hand = %q", got)
	}
	if loads := rtorrentFake.loadCalls(); len(loads) != 1 || !strings.Contains(strings.Join(loads[0], " "), `d.custom1.set="tv"`) {
		t.Errorf("loads = %q", loads)
	}

	// Of many, those shown fit a message.
	var many []string
	for i := range 40 {
		many = append(many, item(fmt.Sprintf("Show %s %d", strings.Repeat("long ", 80), i), fmt.Sprint("n", i), 2<<30, i+3), item(fmt.Sprintf("Show %s cam %d", strings.Repeat("long ", 80), i), fmt.Sprint("c", i), 2<<30, 9))
	}
	ix.setItems("show", many...)
	if now = finds(); !strings.HasPrefix(now.text, "Of the 80 releases there now, tv looks for 40. It adds the new ones at the next check. These are 8 of them. Tap one to add it.\n\n1. ") ||
		len(now.buttons) != maxFindResults || telegramLength(now.text) > maxTelegramMessage || strings.Count(now.text, "\n• ") != maxPassedOver {
		t.Errorf("many, in %d: %s", telegramLength(now.text), now.text)
	}

	ix.setItems("show", item("Show large", "large", 5<<30, 99))
	if now = finds(); now.text != "Of the 1 release there now, tv looks for none.\n\nIt passes over, for example:\n• Show large: its size, 5.0 GiB, is more than 4.0 GiB" || len(now.buttons) != 0 {
		t.Errorf("none it looks for = %+v", now)
	}
	ix.setItems("show")
	if now = finds(); now.text != "There are no releases for tv now." {
		t.Errorf("none at all = %q", now.text)
	}
	app.state.data.Watch[0].Paused = true
	ix.setItems("show", item("Show new", "new", 2<<30, 50))
	if now = finds(); !strings.HasPrefix(now.text, "Of the 1 release there now, tv looks for 1. Tap one to add it.") {
		t.Errorf("while paused = %q", now.text)
	}
	app.indexer = newIndexer(ix.server.URL+"/api", "wrong")
	if now = finds(); !strings.HasPrefix(now.text, "watch tv: indexer: ") || strings.Contains(now.text, "wrong") {
		t.Errorf("when it fails = %q", now.text)
	}
}

// Releases of a feed without the words of a rule are not ones it nearly wants.
func TestFeedsPassOverOnlyWhatHasTheWords(t *testing.T) {
	rule := watchRule{Query: "https://t.example/rss show", Not: []string{"cam"}}
	if got := rule.passedOver([]searchResult{{Title: "Film cam"}, {Title: "Show"}, {Title: "Show CAM"}}); got != "\n\nIt passes over, for example:\n• Show CAM: it has cam" {
		t.Errorf("passes over %q", got)
	}
}

// What a rule passes over is left out where it does not fit.
func TestReleasesAreShownFirst(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	found := []searchResult{{Title: "Show", Seeders: unknownSeeders}}
	for length, fits := range map[int]bool{3000: true, 4090: false} {
		app.sendFound(context.Background(), 111, watchRule{}, "Found.", found, strings.Repeat("e", length))
		if sent := nextSent(t, telegramFake); strings.HasSuffix(sent.text, "e") != fits || !strings.HasPrefix(sent.text, "Found.\n\n1. Show") || len(sent.buttons) != 1 {
			t.Errorf("with %d at the end: %d long, %q", length, telegramLength(sent.text), buttonTexts(sent.buttons))
		}
	}
}

func TestManyWatchRulesFitAMessage(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	for i := range maxGroupButtons + 3 {
		app.state.data.Watch = append(app.state.data.Watch, watchRule{Name: fmt.Sprintf("rule-%d", i), Query: strings.Repeat("word ", 800)})
	}
	command(app, "watch")
	list := nextSent(t, telegramFake)
	if buttons := buttonTexts(list.buttons); telegramLength(list.text) > maxTelegramMessage || len(buttons) != maxGroupButtons || !strings.Contains(list.text, "\nrule-5: word ") ||
		!strings.Contains(list.text, "…\n…\n\nTap a rule") || strings.Contains(list.text, "\nrule-52: ") {
		t.Fatalf("%d buttons, %d long: %s", len(buttons), telegramLength(list.text), list.text)
	}
	press(app, master, list.messageID, "wa:49")
	if card := lastEdit(t, telegramFake); telegramLength(card.text) > maxTelegramMessage || !strings.HasPrefix(card.text, "Watch rule rule-49: word ") {
		t.Errorf("card = %s", card.text)
	}
}

// A paused rule is none of the doctor's business.
func TestDoctorLeavesPausedWatchRules(t *testing.T) {
	app, _, _, _ := healthy(t)
	app.state.data.Watch = []watchRule{{Name: "tv", Query: "https://t.example/rss", Paused: true}}
	var found checkup
	if app.examineWatches(&found); len(found) != 0 {
		t.Errorf("found %+v", found)
	}
	app.state.data.Watch = append(app.state.data.Watch, watchRule{Name: "films", Query: "https://t.example/rss"})
	if app.examineWatches(&found); len(found) != 1 || !strings.HasSuffix(found[0].text, ", for 1 watch rule") {
		t.Errorf("found %+v", found)
	}
}

// What does not fit below the releases found is left out, and they are not.
func TestFoundReleasesComeFirst(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, nil)
	found := []searchResult{{Title: "Some.Show.S01E01", Link: "https://indexer.example/1.torrent"}}
	for _, test := range []struct {
		end  string
		fits bool
	}{{"\n\nIt adds one a day.", true}, {strings.Repeat("x", maxPageText), false}} {
		app.sendFound(context.Background(), 111, watchRule{Name: "shows"}, "It finds:", found, test.end)
		message := nextSent(t, telegramFake)
		if !strings.Contains(message.text, "Some.Show.S01E01") || strings.HasSuffix(message.text, test.end) != test.fits || len(message.buttons) == 0 {
			t.Errorf("with %d characters below: %.200q %v", len(test.end), message.text, buttonTexts(message.buttons))
		}
	}
}
