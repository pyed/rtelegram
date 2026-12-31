package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// maxPassedOver is how many releases that a rule passes over are shown with
// those it looks for.
const maxPassedOver = 5

// renderWatches lists the watch rules, with a button for each. The keyboard is
// nil when there are none.
func (a *application) renderWatches() (string, *models.InlineKeyboardMarkup, *screen) {
	var rules []watchRule
	a.state.read(func(data *stateData) { rules = slices.Clone(data.Watch) })
	if len(rules) == 0 {
		return "No watch rules. Add one with watch add NAME QUERY.", nil, nil
	}
	now, cut := a.clock(), false
	var text strings.Builder
	text.WriteString("Watch rules:")
	names := make([]string, len(rules))
	var rows [][]models.InlineKeyboardButton
	for i, rule := range rules {
		names[i] = rule.Name
		mark := map[bool]string{true: "⏸ "}[rule.Paused]
		about := strings.Join(append([]string{"\n" + mark + rule.Name + ": " + cutText(rule.what()+rule.options(), maxCutTitle)}, rule.record(now)...), "\n    ")
		if telegramLength(text.String()+about) <= maxPageText-maxCutMessage {
			text.WriteString(about)
		} else {
			cut = true
		}
		if i >= maxGroupButtons {
			continue
		}
		if i%2 == 0 {
			rows = append(rows, nil)
		}
		last := &rows[len(rows)-1]
		*last = append(*last, button(mark+buttonName(rule.Name), "wa:"+strconv.Itoa(i)))
	}
	if cut {
		text.WriteString("\n…")
	}
	text.WriteString("\n\nTap a rule to see what it finds, or to pause, change, or delete it.")
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: rows}, &screen{watches: names}
}

// record says what a rule added, and whether its source fails, a line for each.
func (rule watchRule) record(now time.Time) []string {
	var lines []string
	since := func(unix int64) string { return formatSpan(now.Sub(time.Unix(unix, 0))) }
	if rule.Added > 0 {
		lines = append(lines, fmt.Sprintf("added %s, the last %s ago", plural(rule.Added, "release"), since(rule.Last)))
	}
	if rule.Down > 0 {
		lines = append(lines, fmt.Sprintf("⚠️ %s has failed for %s: %s", rule.sourceName(), since(rule.Down), rule.Why))
	}
	return lines
}

// renderWatch renders a watch rule's card.
func (a *application) renderWatch(rule watchRule) (string, *models.InlineKeyboardMarkup) {
	lines := []string{"Watch rule " + cutText(rule.Name+": "+rule.what()+rule.options(), maxCutRule)}
	pause := button("⏸ Pause", "wa:pause")
	if rule.Paused {
		lines, pause = append(lines, "⏸ paused"), button("▶ Resume", "wa:pause")
	}
	lines = append(lines, rule.record(a.clock())...)
	text := strings.Join(lines, "\n") + fmt.Sprintf("\n\nTo change it, send only what is to be different, as /watch edit %s max=8G, or other words. An option set to - goes.", rule.Name)
	return text, &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{button("🔍 What it finds now", "wa:now")},
		{pause, button("🗑 Delete", "wa:del")},
		{button("« Watch rules", "wa:list")},
	}}
}

// droppedWatch says that a rule was deleted, with a button to have it back: a
// feed's address is not shown, so it could not be typed again from there.
func droppedWatch(rule watchRule) (string, *models.InlineKeyboardMarkup, *screen) {
	return "Stopped watching " + rule.Name, &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{button("↩ Undo", "wa:undo"), button("« Watch rules", "wa:list")},
	}}, &screen{dropped: &rule}
}

// pressWatch answers the buttons of the watch rules, of one rule's card, and of
// one that was deleted.
func (a *application) pressWatch(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	const stale = "This button no longer applies."
	switch {
	case scr.watches == nil && scr.watch == "" && scr.dropped == nil:
		return stale, true
	case choice == "list":
		return a.redrawWatches(ctx, key, "")
	case choice == "undo" && scr.dropped != nil:
		rule, taken := *scr.dropped, false
		if err := a.state.update(func(data *stateData) {
			if taken = watchIndex(data.Watch, rule.Name) >= 0; !taken {
				data.Watch = append(slices.Clone(data.Watch), rule)
			}
		}); err != nil {
			return notSaved(err), true
		}
		if taken {
			return "There is another rule named " + rule.Name + " now.", true
		}
		return a.redrawWatch(ctx, key, rule.Name, "It is back")
	}
	if index, err := strconv.Atoi(choice); err == nil && index >= 0 && index < len(scr.watches) {
		return a.redrawWatch(ctx, key, scr.watches[index], "")
	}
	if scr.watch == "" {
		return stale, true
	}
	switch choice {
	case "now":
		rule, found := a.findWatch(scr.watch)
		if !found {
			break // which the card says
		}
		a.launch(ctx, func(ctx context.Context) { a.showFinds(ctx, key.chatID, rule) })
		return "Looking…", false
	case "pause":
		toast := ""
		if err := a.state.update(func(data *stateData) {
			at := watchIndex(data.Watch, scr.watch)
			if at < 0 {
				return
			}
			rule := &data.Watch[at]
			rule.Paused = !rule.Paused
			rule.Down, rule.Why, rule.Told = 0, "", false // nobody looks whether it still fails
			toast = map[bool]string{true: "Paused", false: "On again: what came meanwhile is added at the next check"}[rule.Paused]
		}); err != nil {
			return notSaved(err), true
		}
		return a.redrawWatch(ctx, key, scr.watch, toast)
	case "del":
		rule, found, err := a.dropWatch(scr.watch)
		if err != nil {
			return notSaved(err), true
		}
		if !found {
			break
		}
		text, keyboard, dropped := droppedWatch(rule)
		if err := a.editScreen(ctx, key, text, keyboard); err != nil {
			return plainError(err), true
		}
		a.remember(key, dropped)
		return text, false
	default:
		return stale, true
	}
	return a.redrawWatch(ctx, key, scr.watch, "")
}

// notSaved says that a change was made, but will not last.
func notSaved(err error) string {
	return "Changed, but not saved, so a restart will forget it: " + plainError(err)
}

func (a *application) redrawWatches(ctx context.Context, key screenKey, toast string) (string, bool) {
	text, keyboard, scr := a.renderWatches()
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	if scr == nil {
		a.forget(key)
	} else {
		a.remember(key, scr)
	}
	return toast, false
}

func (a *application) redrawWatch(ctx context.Context, key screenKey, name, toast string) (string, bool) {
	rule, found := a.findWatch(name)
	if !found {
		a.redrawWatches(ctx, key, "")
		return "There is no rule " + name + " any more.", true
	}
	text, keyboard := a.renderWatch(rule)
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	a.remember(key, &screen{watch: rule.Name})
	return toast, false
}

// showFinds sends the releases there are now that a rule looks for, with a
// button to add each, and some that it passes over, and why.
func (a *application) showFinds(ctx context.Context, chatID int64, rule watchRule) {
	done := a.typing(ctx, chatID)
	results, err := a.releases(ctx, rule)
	done()
	if err != nil {
		a.send(ctx, chatID, "watch "+rule.Name+": "+redact(a.token, plainError(err)))
		return
	}
	if len(results) == 0 {
		a.send(ctx, chatID, "There are no releases for "+rule.Name+" now.")
		return
	}
	wanted, fresh := rule.wanted(results), 0
	for i := range wanted {
		if wanted[i].fresh = !rule.knows(wanted[i]); wanted[i].fresh {
			fresh++
		}
	}
	slices.SortStableFunc(wanted, func(x, y searchResult) int {
		return cmp.Or(compareBools(y.fresh, x.fresh), cmp.Compare(y.Seeders, x.Seeders))
	})
	looksFor := strconv.Itoa(len(wanted))
	if len(wanted) == 0 {
		looksFor = "none"
	}
	text := fmt.Sprintf("Of the %s there now, %s looks for %s.", plural(len(results), "release"), rule.Name, looksFor)
	if fresh > 0 && !rule.Paused {
		text += " It adds the new ones at the next check."
	}
	if len(wanted) > maxFindResults {
		wanted = wanted[:maxFindResults]
		text += fmt.Sprintf(" These are %d of them.", len(wanted))
	}
	if len(wanted) > 0 {
		text += " Tap one to add it."
	}
	a.sendFound(ctx, chatID, rule, text, wanted, rule.passedOver(results))
}

func compareBools(x, y bool) int {
	switch {
	case x == y:
		return 0
	case x:
		return 1
	}
	return -1
}

// passedOver says of some releases with a rule's words why it does not want
// them.
func (rule watchRule) passedOver(results []searchResult) string {
	var lines []string
	for _, result := range results {
		if why := rule.refuses(result); errors.As(why, new(errUnwanted)) && len(lines) < maxPassedOver {
			lines = append(lines, "\n• "+cutText(result.Title, maxCutMessage)+": "+why.Error())
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\nIt passes over, for example:" + strings.Join(lines, "")
}

// sendFound sends releases a rule finds, with a button to add each, below a
// heading and above what is said at the end.
func (a *application) sendFound(ctx context.Context, chatID int64, rule watchRule, heading string, found []searchResult, end string) {
	if len(found) == 0 {
		a.send(ctx, chatID, heading+end)
		return
	}
	text, keyboard := renderResults(heading, found)
	if telegramLength(text+end) <= maxPageText {
		text += end
	}
	a.sendScreen(ctx, chatID, text, keyboard, &screen{results: found, addTo: rtapi.DotTorrentWithOptions{Dir: rule.Dir, Label: encodeLabel(rule.Label)}})
}
