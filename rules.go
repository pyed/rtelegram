package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// Rules act on the torrents a filter chooses, as they come to match it: they
// stop, start, label, move, or remove them, or only tell of them. /rules add
// shows what a rule would do now, and turning it on does that; from then on it is
// checked every rulesInterval.
//
// A rule that removes torrents takes more care, since nobody looks on. It
// removes a torrent only when the check before found it too, and rTorrent has
// kept running since: a tracker or a clock can be wrong for a moment, and an
// rTorrent that is starting may not have loaded yet the torrents that share
// the data. When more torrents match than it may remove in a day, it removes
// none, and says so. Data goes the way of deldata, with its safeguards.
//
// No rule touches a torrent that rTorrent is checking, whose numbers say
// little until it is done.

const (
	// ruleTell is what a rule does that only tells of torrents. The rest of what
	// rules do is what lists do, such as bulkStop.
	ruleTell      = "tell"
	rulesInterval = 15 * time.Minute
	// maxRuleRemovals is how many torrents a rule removes in a day, unless it
	// says otherwise.
	maxRuleRemovals = 25
	maxRules        = 50
	// A rule that did the same to a torrent maxRedos times in redoSpan, and is to
	// do it again, is undone each time: by a rule that does the opposite, by one
	// of rTorrent's ratio groups, or by another program. It leaves the torrent
	// alone for a day then, since trackers hear of each start and stop.
	maxRedos = 3
	redoSpan = 3 * time.Hour
	// maxRuleName leaves room for a rule's name in a button's data, which
	// takes 64 bytes.
	maxRuleName = 60
)

// A torrentRule acts on the torrents its filter chooses.
type torrentRule struct {
	Name   string `json:"name"`
	Action string `json:"action"`           // bulkStart, bulkStop, bulkLabel, bulkMove, bulkDel, bulkDelData, or ruleTell
	Label  string `json:"label,omitempty"`  // the label bulkLabel sets; "" removes labels
	Folder string `json:"folder,omitempty"` // where bulkMove moves data, inside the download root
	Filter string `json:"filter"`
	Max    int    `json:"max,omitempty"`  // how many torrents it may remove in a day; 0 is maxRuleRemovals
	Keep   uint64 `json:"keep,omitempty"` // it deletes data only while less than this is free
	ChatID int64  `json:"chat"`           // where it says what it did
	Thread int    `json:"thread,omitempty"`
	Paused bool   `json:"paused,omitempty"`
	Muted  bool   `json:"muted,omitempty"` // it says only what went wrong
}

// A ruleMemory is what the checks keep of a rule from one to the next.
type ruleMemory struct {
	// matched are the torrents that a rule which removes them found at the
	// last check.
	matched ruleMatches
	// told are the problems it told of, by torrent's hash or by kind, so that
	// each is told once.
	told map[string]string
	// readings are what a rule that keeps space free found, in the last day, of
	// the torrents that stay since deleting their data is no use, and unproven
	// is how much it deleted since that last made room.
	readings map[string]reading
	unproven uint64
	// retries are when a rule that moves data tries again with torrents, by
	// hash, whose data did not move.
	retries map[string]retry
	// deeds are when the rule started, stopped, or labelled torrents lately, by
	// hash, and undone is since when it leaves torrents alone because something
	// undoes that each time.
	deeds  map[string][]time.Time
	undone map[string]time.Time
}

// news reports whether a problem has not been told yet, and notes that it is
// told now.
func (m *ruleMemory) news(key, problem string) bool {
	if m.told == nil {
		m.told = make(map[string]string)
	}
	before, told := m.told[key]
	m.told[key] = problem
	return !told || before != problem
}

const ruleUsage = "rules: use rules, rules add NAME ACTION FILTER, or rules del NAME. ACTION is tell, stop, start, label=NAME, move=FOLDER, " +
	"del, or deldata, which removes torrents with their data, and with keep=200G does so only while less is free; " +
	"FILTER is as search takes it, such as is:seeding ratio>2 seeded>30d"

// removes reports whether a rule removes torrents.
func (r torrentRule) removes() bool {
	return r.Action == bulkDel || r.Action == bulkDelData
}

// limit is how many torrents a rule may remove in a day.
func (r torrentRule) limit() int {
	return cmp.Or(r.Max, maxRuleRemovals)
}

// does says what a rule does, as "stops torrents matching ratio>2".
func (r torrentRule) does() string {
	torrents := "torrents matching " + r.Filter
	switch r.Action {
	case ruleTell:
		return "tells you of " + torrents
	case bulkStart:
		return "starts " + torrents
	case bulkStop:
		return "stops " + torrents
	case bulkLabel:
		if r.Label == "" {
			return "removes the label of " + torrents
		}
		return fmt.Sprintf("gives the label %s to %s", r.Label, torrents)
	case bulkMove:
		return fmt.Sprintf("moves %s to %s", torrents, r.Folder)
	case bulkDel:
		return "removes " + torrents + ", and leaves their data on disk"
	case bulkDelData:
		text := "removes " + torrents + ", and deletes their data"
		if r.Keep == 0 {
			return text
		}
		if filter, err := r.parseFilter(); err == nil && !filter.sorted {
			text += ", the oldest first"
		}
		return text + ", while less than " + formatBytes(r.Keep) + " is free"
	}
	return "does something this version does not know: " + r.Action
}

// command is the command that adds the rule.
func (r torrentRule) command() string {
	action := r.Action
	switch {
	case action == bulkLabel || action == bulkMove:
		value := cmp.Or(r.Label, r.Folder, noLabel)
		if strings.ContainsAny(value, " \t") {
			value = `"` + value + `"`
		}
		action += "=" + value
	case r.removes():
		if r.Keep > 0 {
			action += " keep=" + compactSize(r.Keep)
		}
		if r.Max > 0 {
			action += fmt.Sprintf(" max=%d", r.Max)
		}
	}
	return fmt.Sprintf("/rules add %s %s %s", r.Name, action, r.Filter)
}

// errorState finds is:error in a filter.
var errorState = regexp.MustCompile(`(?i)(^|\s)(is|state):(\S*\|)?error(\||\s|$)`)

// parseRule reads a rule: text is ACTION FILTER.
func parseRule(name, text string) (torrentRule, error) {
	rule := torrentRule{Name: name}
	if len(name) > maxRuleName {
		return rule, errors.New("the rule's name is too long")
	}
	word, rest := cutWord(text)
	action, value, valued := strings.Cut(word, "=")
	rule.Action = strings.ToLower(action)
	switch rule.Action {
	case bulkLabel:
		if !valued || value == "" {
			return rule, errors.New("say which label, as label=tv, or label=- to remove labels")
		}
		if value != noLabel {
			label, err := checkLabel(value)
			if err != nil {
				return rule, err
			}
			rule.Label = label
		}
	case bulkMove:
		if value == "" {
			return rule, errors.New("say to which folder, as move=movies")
		}
		rule.Folder = path.Clean(value)
	case ruleTell, bulkStart, bulkStop, bulkDel, bulkDelData:
		if valued {
			return rule, fmt.Errorf("%s takes no value", rule.Action)
		}
	default:
		return rule, fmt.Errorf("%q is not something a rule does: use tell, stop, start, label=NAME, move=FOLDER, del, or deldata", word)
	}
	for rule.removes() {
		word, after := cutWord(rest)
		option, value, valued := strings.Cut(word, "=")
		if option = strings.ToLower(option); !valued || option != "max" && option != "keep" {
			break
		}
		var err error
		if option == "max" {
			if rule.Max, err = strconv.Atoi(value); err != nil || rule.Max < 1 {
				return rule, fmt.Errorf("%s: give the most torrents the rule may remove in a day", word)
			}
		} else {
			if rule.Action != bulkDelData {
				return rule, errors.New("keep= is for deldata, as del frees no space")
			}
			if rule.Keep, err = parseSize(value); err != nil || rule.Keep == 0 {
				return rule, fmt.Errorf("%s: give how much space to keep free, as keep=200G", word)
			}
		}
		rest = after
	}
	rule.Filter = strings.TrimSpace(rest)
	_, err := rule.parseFilter()
	return rule, err
}

// parseFilter reads a rule's filter, which must have terms: a rule acts on
// all that match, every time, so a number of them has no meaning, and an order
// only for one that keeps space free.
func (r torrentRule) parseFilter() (*filter, error) {
	filter, err := parseFilter(r.Filter)
	switch {
	case err != nil:
		return nil, err
	case r.Keep > 0 && len(filter.terms) == 0:
		return nil, errors.New("say which torrents may go, such as is:seeding seeded>30d")
	case r.Keep > 0 && filter.limit > 0:
		return nil, errors.New("limit: has no place in a rule's filter: max=N before it is how many torrents may go in a day")
	case r.Keep == 0 && (filter.sorted || filter.limit > 0):
		return nil, errors.New("a rule acts on every torrent that matches, so sort: and limit: have no place in its filter")
	}
	return filter, nil
}

// targets returns the torrents a rule would act on now: those its filter
// chooses, without ones that rTorrent is checking, or that are already as the
// rule would have them. Of a rule that keeps space free, they are those that
// may go, in the order they do.
func (r torrentRule) targets(filter *filter, torrents rtapi.Torrents, now time.Time) rtapi.Torrents {
	targets := filterTorrents(torrents, func(torrent *rtapi.Torrent) bool {
		state := stateOf(torrent)
		if state == rtapi.Hashing || !filter.matches(torrent, now) {
			return false
		}
		switch r.Action {
		case bulkStart:
			// Not one that an error stopped: rTorrent would download data that is
			// missing again, or go on filling a disk that is nearly full.
			return state == rtapi.Stopped || state == rtapi.Complete
		case bulkStop:
			return torrent.Active
		case bulkLabel:
			return labelOf(torrent) != r.Label
		case bulkDelData:
			// To make room for downloads is not to delete them.
			return r.Keep == 0 || !torrent.Active || hasAll(torrent)
		}
		return true
	})
	if r.Keep > 0 {
		order := rtapi.ByAdded
		if filter.sorted {
			order = filter.sorting
		}
		targets.Sort(order)
	}
	return targets
}

// ruleTorrents lists the torrents with what the rules' filters and actions
// read, and what they are told with.
func (a *application) ruleTorrents(ctx context.Context, rules []torrentRule) (rtapi.Torrents, error) {
	options := rtapi.ListOptions{Fields: rtapi.FieldName | rtapi.FieldState}
	for _, rule := range rules {
		if rule.removes() {
			options.Fields |= rtapi.FieldAdded // match the same load twice
		}
		switch rule.Action {
		case bulkLabel:
			options.Fields |= rtapi.FieldLabel
		case bulkMove:
			options.Fields |= moveFields
		case bulkDelData:
			options.Fields |= rtapi.FieldSize
			if rule.Keep > 0 {
				options.Fields |= rtapi.FieldPath
			}
		}
		if filter, err := rule.parseFilter(); err == nil {
			options.Fields |= filter.fields
			options.Trackers = options.Trackers || filter.trackers
		}
	}
	return a.listed(ctx, options)
}

// watchRules checks the rules every rulesInterval until ctx ends.
func (a *application) watchRules(ctx context.Context) {
	a.every(ctx, rulesInterval, "the rules", func(ctx context.Context) { a.checkRules(ctx, a.clock()) })
}

// checkRules has each rule that is on act on what it matches now.
func (a *application) checkRules(ctx context.Context, now time.Time) {
	var rules []torrentRule
	a.state.read(func(data *stateData) { rules = slices.Clone(data.Rules) })
	rules = slices.DeleteFunc(rules, func(rule torrentRule) bool { return rule.Paused })
	// One at a time with what is removed by hand.
	a.bulkMu.Lock()
	notices := a.applyRules(ctx, now, rules)
	a.bulkMu.Unlock()
	a.tell(ctx, now, notices...)
}

// applyRules applies rules in turn, and returns what to tell of it. bulkMu,
// which the caller holds, also guards what is kept of the rules.
func (a *application) applyRules(ctx context.Context, now time.Time, rules []torrentRule) []notice {
	// A rule that was changed, paused, or deleted is forgotten.
	memories := make(map[torrentRule]*ruleMemory, len(rules))
	changed := len(rules) != len(a.ruleMemories)
	for _, rule := range rules {
		if memories[rule] = a.ruleMemories[rule]; memories[rule] == nil {
			memories[rule], changed = &ruleMemory{}, true
		}
	}
	a.ruleMemories = memories
	if changed {
		// The one that undid what others do may be gone.
		for _, memory := range memories {
			memory.deeds, memory.undone = nil, nil
		}
	}
	if len(rules) == 0 {
		return nil
	}
	failed := func(err error) {
		if line := a.ruleErrors.line("rules: "+err.Error(), now); line != "" && ctx.Err() == nil {
			a.logger.Printf("[ERROR] %s", line)
		}
	}
	stats, err := a.rtorrent.StatsContext(ctx)
	if err != nil {
		failed(err)
		return nil
	}
	if !sameRun(a.rulesPID, a.rulesTotals, stats) {
		for _, memory := range memories {
			memory.matched = nil
		}
	}
	a.rulesPID, a.rulesTotals = stats.PID, sessionTotals(stats)

	var notices []notice
	var torrents rtapi.Torrents
	listed := false // whether torrents are as rTorrent has them now
	for _, rule := range rules {
		memory := memories[rule]
		say := func(problem bool, text string, buttons ...[]models.InlineKeyboardButton) {
			a.logger.Printf("[INFO] rule %s: %s", rule.Name, strings.ReplaceAll(text, "\n", " "))
			if problem || !rule.Muted {
				notices = append(notices, notice{ChatID: rule.ChatID, Thread: rule.Thread, Text: "🤖 Rule " + rule.Name + "\n" + text, Buttons: buttons})
			}
		}
		filter, err := rule.parseFilter()
		if err != nil {
			// A later version added it, and knew more terms.
			if memory.news("filter", err.Error()) {
				say(true, "It does nothing, since this version cannot read its filter: "+err.Error())
			}
			continue
		}
		if !listed {
			if torrents, err = a.ruleTorrents(ctx, rules); err != nil {
				failed(err)
				return notices
			}
			listed = true
		}
		targets := rule.targets(filter, torrents, now)
		before := memory.match(targets)
		if rule.Action == ruleTell {
			if found := a.newMatches(now, rule, targets, before); len(found) > 0 {
				say(false, foundText(rule, found), []models.InlineKeyboardButton{foundButton(rule, found)})
			}
			continue
		}
		if rule.Keep > 0 {
			text, problem, acted := a.keepSpace(ctx, now, rule, memory, targets, torrents, before.contains)
			if text != "" {
				say(problem, text)
			}
			listed = !acted
			continue
		}
		if rule.Action == bulkMove {
			if targets, err = a.toMove(ctx, now, rule, memory, targets); err != nil {
				if memory.news("error", err.Error()) {
					say(true, "It moves nothing: "+plainError(err))
				}
				continue
			}
		}
		if rule.removes() {
			var tooMany string
			if targets, tooMany = memory.due(rule, targets, before, a.removedLately(rule, now)); tooMany != "" && memory.news("max", "told") {
				say(true, tooMany, []models.InlineKeyboardButton{button("🔍 Show them", "rs:"+rule.Name)})
			}
		}
		var vain rtapi.Torrents
		if targets, vain = memory.inVain(now, targets); len(vain) > 0 {
			say(true, a.inVainText(rule, vain))
		}
		if len(targets) == 0 {
			continue
		}
		listed = false
		if text, problem := a.applyRule(ctx, now, rule, memory, targets); text != "" {
			say(problem, text)
		}
	}
	return notices
}

// match notes the torrents a rule matches now, and returns the hashes of those
// it matched at the last check.
func (m *ruleMemory) match(matching rtapi.Torrents) (before ruleMatches) {
	before = m.matched
	m.matched = make(ruleMatches, len(matching))
	for _, torrent := range matching {
		m.matched[torrent.Hash] = torrent.Age
	}
	for hash := range m.told {
		_, was := before[hash]
		if _, still := m.matched[hash]; was && !still {
			delete(m.told, hash) // it is news again if it comes back
		}
	}
	return before
}

// A removal requires the same load at both checks. This also protects a
// torrent someone removed and added again between checks.
type ruleMatches map[string]uint64

func (matches ruleMatches) contains(torrent *rtapi.Torrent) bool {
	date, ok := matches[torrent.Hash]
	return ok && date == torrent.Age
}

// due returns those of matching, the torrents a rule that removes them
// matches now, that it is to remove: the ones it matched at the last check
// too. When they, and those it removed in the last day, are more than it may
// remove, it is none, and tooMany says so.
func (m *ruleMemory) due(rule torrentRule, matching rtapi.Torrents, before ruleMatches, removed int) (due rtapi.Torrents, tooMany string) {
	if len(matching)+removed <= rule.limit() {
		delete(m.told, "max")
		return filterTorrents(matching, before.contains), ""
	}
	matches := "It matches " + plural(len(matching), "torrent")
	if removed > 0 {
		matches = fmt.Sprintf("It removed %s in the last day, and matches %d more", plural(removed, "torrent"), len(matching))
	}
	return nil, fmt.Sprintf("%s, but may remove only %d a day, so it leaves them. Remove them yourself, or let it remove more: delete it, and add it with max=N after %s.",
		matches, rule.limit(), rule.Action)
}

// did notes that the rule did what it does to torrents.
func (m *ruleMemory) did(now time.Time, torrents rtapi.Torrents) {
	if m.deeds == nil {
		m.deeds = make(map[string][]time.Time)
	}
	for _, torrent := range torrents {
		m.deeds[torrent.Hash] = append(m.deeds[torrent.Hash], now)
	}
}

// inVain takes out of targets the torrents that the rule leaves alone because
// something undoes each time what it does to them, and returns those that it
// did not know that of before.
func (m *ruleMemory) inVain(now time.Time, targets rtapi.Torrents) (rest, found rtapi.Torrents) {
	maps.DeleteFunc(m.undone, func(_ string, since time.Time) bool { return !recent(since, now) })
	for hash, deeds := range m.deeds {
		deeds = slices.DeleteFunc(deeds, func(at time.Time) bool { return now.Sub(at).Abs() >= redoSpan })
		if m.deeds[hash] = deeds; len(deeds) == 0 {
			delete(m.deeds, hash)
		}
	}
	rest = filterTorrents(targets, func(torrent *rtapi.Torrent) bool {
		if _, known := m.undone[torrent.Hash]; known {
			return false
		}
		if len(m.deeds[torrent.Hash]) < maxRedos {
			return true
		}
		if m.undone == nil {
			m.undone = make(map[string]time.Time)
		}
		m.undone[torrent.Hash] = now
		found = append(found, torrent)
		return false
	})
	return rest, found
}

// opposes reports whether a rule undoes what another does.
func (r torrentRule) opposes(other torrentRule) bool {
	switch r.Action {
	case bulkStart:
		return other.Action == bulkStop
	case bulkStop:
		return other.Action == bulkStart
	case bulkLabel:
		return other.Action == bulkLabel && other.Label != r.Label
	}
	return false
}

// inVainText says that a rule leaves torrents alone, since something undoes
// each time what it does to them: other rules, if those did so lately.
func (a *application) inVainText(rule torrentRule, torrents rtapi.Torrents) string {
	var others []string
	for other, memory := range a.ruleMemories {
		if other.opposes(rule) && slices.ContainsFunc(torrents, func(torrent *rtapi.Torrent) bool { return memory.deeds[torrent.Hash] != nil }) {
			others = append(others, other.Name)
		}
	}
	slices.Sort(others)
	text := "It leaves " + plural(len(torrents), "torrent") + " alone for a day, since "
	switch len(others) {
	case 0:
		text += "something undoes each time what it does, such as a ratio group of rTorrent's or another program."
	case 1:
		text += "the rule " + others[0] + " undoes each time what it does. Change one of the two."
	default:
		text += "the rules " + strings.Join(others, ", ") + " undo each time what it does. Change one of them."
	}
	return text + namesOf(torrents)
}

// newMatches returns those of matching, the torrents that a rule which tells of
// them matches now, that it has not told of: the ones it matched at the last
// check too, as a speed is what it is for a moment. One it told of is news again
// once it has not matched for a day.
func (a *application) newMatches(now time.Time, rule torrentRule, matching rtapi.Torrents, before ruleMatches) (found rtapi.Torrents) {
	a.state.change(func(data *stateData) {
		if ruleIndex(data.Rules, rule.Name) < 0 {
			return // it was deleted meanwhile
		}
		told, kept := data.Told[rule.Name], make(map[string]int64, len(matching))
		for mark, at := range told {
			if recent(time.Unix(at, 0), now) {
				kept[mark] = at
			}
		}
		for _, torrent := range matching {
			mark := hashMark(torrent.Hash)
			if _, known := told[mark]; !known {
				if _, matched := before[torrent.Hash]; !matched {
					continue
				}
				found = append(found, torrent)
			}
			kept[mark] = now.Unix()
		}
		data.setTold(rule, kept)
	})
	if len(found) > 0 {
		if err := a.state.update(func(*stateData) {}); err != nil {
			a.logger.Printf("[ERROR] saving what the rule %s told of: %s", rule.Name, err)
		}
	}
	return found
}

// setTold notes which torrents a rule told of, by hashMark, and when each
// matched last.
func (data *stateData) setTold(rule torrentRule, told map[string]int64) {
	if data.Told == nil {
		data.Told = make(map[string]map[string]int64)
	}
	data.Told[rule.Name] = told
}

// foundText tells of the torrents that came to match a rule.
func foundText(rule torrentRule, found rtapi.Torrents) string {
	filter := cutText(rule.Filter, maxCutMessage)
	if len(found) == 1 {
		return fmt.Sprintf("%s matches %s.", cutText(found[0].Name, maxCutName), filter)
	}
	return fmt.Sprintf("%s match %s:%s", plural(len(found), "torrent"), filter, namesOf(found))
}

func foundButton(rule torrentRule, found rtapi.Torrents) models.InlineKeyboardButton {
	if len(found) == 1 {
		return button("ℹ️ Details", "t:"+found[0].Hash)
	}
	return button("🔍 Show them", "rs:"+rule.Name)
}

// A removalCount is how many torrents a rule removed, and when.
type removalCount struct {
	At       time.Time `json:"at"`
	Torrents int       `json:"torrents"`
}

// recent tells whether something was in the last day.
func recent(at, now time.Time) bool { return now.Sub(at).Abs() < oneDay }

// removedLately returns how many torrents a rule removed in the last day.
func (a *application) removedLately(rule torrentRule, now time.Time) (count int) {
	a.state.read(func(data *stateData) {
		for _, removal := range data.Removals[rule.Name] {
			if recent(removal.At, now) {
				count += removal.Torrents
			}
		}
	})
	return count
}

// countRemoved notes that a rule removed torrents, or may have. It is saved,
// so that a rule may not remove more in a day when rtelegram restarts.
func (a *application) countRemoved(rule torrentRule, count int, now time.Time) {
	if count == 0 {
		return
	}
	if err := a.state.update(func(data *stateData) {
		if ruleIndex(data.Rules, rule.Name) < 0 {
			return // it was deleted meanwhile
		}
		counts := slices.DeleteFunc(slices.Clone(data.Removals[rule.Name]), func(removal removalCount) bool { return !recent(removal.At, now) })
		if data.Removals == nil {
			data.Removals = make(map[string][]removalCount)
		}
		data.Removals[rule.Name] = append(counts, removalCount{now, count})
	}); err != nil {
		a.logger.Printf("[ERROR] saving what the rule %s removed: %s", rule.Name, err)
	}
}

// applyRule does what a rule does to targets, and says what came of it, or ""
// when it is nothing new. problem says that something went wrong.
func (a *application) applyRule(ctx context.Context, now time.Time, rule torrentRule, memory *ruleMemory, targets rtapi.Torrents) (text string, problem bool) {
	if rule.Action == bulkMove {
		return a.moveByRule(ctx, now, rule, memory, targets)
	}
	if rule.Action != bulkDelData {
		var done string
		var idle map[*rtapi.Torrent]string
		var err error
		if rule.Action == bulkStart {
			if idle, err = a.startTorrents(ctx, targets); err == nil {
				// What does not start for the reason it did not before is no news.
				targets = filterTorrents(targets, func(torrent *rtapi.Torrent) bool {
					if reason, ok := idle[torrent]; ok && !memory.news(torrent.Hash, reason) {
						delete(idle, torrent)
						return false
					}
					return true
				})
				done = startText(targets, idle)
			}
		} else {
			done, err = a.act(ctx, rule.Action, rule.Label, targets)
		}
		if rule.removes() {
			a.countRemoved(rule, len(targets), now) // or fewer, when err says so
		}
		if err == nil {
			delete(memory.told, "error")
			memory.did(now, filterTorrents(targets, func(torrent *rtapi.Torrent) bool { _, stays := idle[torrent]; return !stays }))
			return done, len(idle) > 0
		}
		if text = mutationError(rule.Action, targets, err); !memory.news("error", text) {
			return "", true
		}
		return text, true
	}
	removal := a.removeTorrentsWithData(ctx, hashesOf(targets))
	a.countRemoved(rule, len(removal.erased)+removal.leaving, now)
	if removal.unchecked != nil {
		return removal.report(), true
	}
	if removal.refused != "" {
		if !memory.news("error", removal.refused) {
			return "", true
		}
		return removal.report(), true
	}
	delete(memory.told, "error")
	// What stays for the reason it stayed before is no news.
	for torrent, reason := range removal.kept {
		if !memory.news(torrent.Hash, reason) {
			delete(removal.kept, torrent)
		}
	}
	if len(removal.erased) == 0 && len(removal.kept) == 0 {
		return "", true
	}
	return removal.report(), len(removal.kept)+len(removal.dataKept)+len(removal.leftovers) > 0
}

// findRule returns the rule called name, whatever its case.
func (a *application) findRule(name string) (rule torrentRule, ok bool) {
	a.state.read(func(data *stateData) {
		if at := ruleIndex(data.Rules, name); at >= 0 {
			rule, ok = data.Rules[at], true
		}
	})
	return rule, ok
}

func ruleIndex(rules []torrentRule, name string) int {
	return slices.IndexFunc(rules, func(rule torrentRule) bool { return strings.EqualFold(rule.Name, name) })
}

// dropRule deletes the rule called name, and returns it.
func (a *application) dropRule(name string) (rule torrentRule, found bool, err error) {
	err = a.state.update(func(data *stateData) {
		if at := ruleIndex(data.Rules, name); at >= 0 {
			rule, found = data.Rules[at], true
			data.Rules = slices.Delete(data.Rules, at, at+1)
			delete(data.Removals, rule.Name)
			delete(data.Moved, rule.Name)
			delete(data.Told, rule.Name)
		}
	})
	return rule, found, err
}

// rules answers /rules: the rules, add NAME ACTION FILTER, or del NAME.
func (a *application) rules(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) == 0 {
		text, keyboard, scr := a.renderRules()
		if keyboard == nil {
			a.send(ctx, chatID, text)
			return
		}
		a.sendScreen(ctx, chatID, text, keyboard, scr)
		return
	}
	switch strings.ToLower(arguments[0]) {
	case "add":
		if len(arguments) < 4 {
			a.send(ctx, chatID, ruleUsage)
			return
		}
		a.draftRule(ctx, chatID, arguments[1], strings.Join(arguments[2:], " "))
	case "del", "rm", "remove":
		if len(arguments) != 2 {
			a.send(ctx, chatID, ruleUsage)
			return
		}
		rule, found, err := a.dropRule(arguments[1])
		switch {
		case err != nil:
			a.send(ctx, chatID, "rules: "+plainError(err))
		case !found:
			a.send(ctx, chatID, "rules: no rule named "+arguments[1])
		default:
			a.send(ctx, chatID, deletedRule(rule))
		}
	default:
		a.send(ctx, chatID, ruleUsage)
	}
}

func deletedRule(rule torrentRule) string {
	return fmt.Sprintf("Deleted the rule %s. This adds it again:\n%s", rule.Name, rule.command())
}

// A ruleDraft is a rule that is not on yet, and the torrents it would act on
// when it is turned on.
type ruleDraft struct {
	rule   torrentRule
	hashes []string
}

// checkRule says why a rule cannot be added, if it cannot.
func (a *application) checkRule(rule torrentRule) error {
	count, taken := 0, false
	a.state.read(func(data *stateData) { count, taken = len(data.Rules), ruleIndex(data.Rules, rule.Name) >= 0 })
	switch {
	case taken:
		return fmt.Errorf("a rule named %s already exists", rule.Name)
	case count >= maxRules:
		return fmt.Errorf("there are %d rules, which is all there can be", count)
	case rule.Action == bulkDelData && a.dataRootPath() == "":
		return errDataOff
	}
	return nil
}

// draftRule answers /rules add with what the rule would do now, and a button
// that turns it on.
func (a *application) draftRule(ctx context.Context, chatID int64, name, text string) {
	rule, err := parseRule(name, text)
	if err == nil {
		err = a.checkRule(rule)
	}
	if err == nil && rule.Action == bulkMove {
		err = a.checkFolder(ctx, rule.Folder)
	}
	if err != nil {
		a.send(ctx, chatID, "rules: "+plainError(err))
		return
	}
	rule.ChatID = chatID
	rule.Thread, _ = ctx.Value(messageThreadIDKey{}).(int)
	doing, targets, err := a.whatNow(ctx, rule)
	if err != nil {
		a.send(ctx, chatID, "rules: "+plainError(err))
		return
	}
	var preview strings.Builder
	fmt.Fprintf(&preview, "Rule %s %s", rule.Name, rule.does())
	if rule.removes() {
		fmt.Fprintf(&preview, ", at most %d a day", rule.limit())
	}
	preview.WriteString(".\n\n" + doing)
	soon := "it checks every 15 minutes"
	switch {
	case rule.Action == ruleTell:
		soon = "it tells you of each torrent that comes to match, once two checks in a row, 15 minutes apart, find it"
	case rule.removes():
		soon = "others go once two checks in a row, 15 minutes apart, find them"
	}
	if len(targets) == 0 || rule.Action == ruleTell {
		fmt.Fprintf(&preview, "\n\nOnce it is on, %s.", soon)
	} else {
		fmt.Fprintf(&preview, "\n\nTurning it on does this to them now; after that, %s.", soon)
	}
	if rule.removes() && errorState.MatchString(rule.Filter) {
		preview.WriteString("\n\n⚠️ Errors come and go with tracker outages. is:unregistered finds only torrents that their tracker deleted.")
	}
	yes := button("✅ Turn on", "ru:on")
	if rule.Action == bulkDelData {
		yes = dangerButton("✅ Turn on", "ru:on")
	}
	a.sendScreen(ctx, chatID, preview.String(), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{yes, button("Cancel", "ru:cancel")}}},
		&screen{draft: &ruleDraft{rule: rule, hashes: hashesOf(targets)}})
}

// whatNow says what a rule would do now, and returns the torrents it would do
// it to.
func (a *application) whatNow(ctx context.Context, rule torrentRule) (string, rtapi.Torrents, error) {
	filter, err := rule.parseFilter()
	if err != nil {
		return "", nil, err
	}
	torrents, err := a.ruleTorrents(ctx, []torrentRule{rule})
	if err != nil {
		return "", nil, err
	}
	targets := rule.targets(filter, torrents, a.clock())
	if rule.Action == bulkMove {
		if targets, err = a.toMove(ctx, a.clock(), rule, &ruleMemory{}, targets); err != nil {
			return "", nil, err
		}
	}
	if rule.Keep == 0 {
		return matchesNow(rule, targets), targets, nil
	}
	plan, err := a.planSpace(ctx, a.clock(), rule, targets, torrents, rule.limit(), a.readingsOf(rule))
	if err != nil {
		return "", nil, err
	}
	return plan.now(rule, targets), plan.torrents(), nil
}

// matchesNow says which torrents a rule would act on now.
func matchesNow(rule torrentRule, targets rtapi.Torrents) string {
	switch {
	case rule.Action == ruleTell && len(targets) == 0:
		return "No torrent matches now."
	case rule.Action == ruleTell:
		return "It matches " + plural(len(targets), "torrent") + " now:" + namesOf(targets)
	case len(targets) == 0:
		return "It has nothing to do now."
	}
	text := "It would do this to " + plural(len(targets), "torrent") + " now"
	if rule.Action == bulkDelData {
		var size uint64
		for _, torrent := range targets {
			size += torrent.Completed
		}
		text += ", with " + formatBytes(size) + " of data"
	}
	return text + ":" + namesOf(targets)
}

// renderRules lists the rules, with a button for each. The keyboard is nil
// when there are none.
func (a *application) renderRules() (string, *models.InlineKeyboardMarkup, *screen) {
	var rules []torrentRule
	a.state.read(func(data *stateData) { rules = slices.Clone(data.Rules) })
	if len(rules) == 0 {
		return "No rules. A rule acts by itself on torrents that match a filter: for example, rules add old stop is:seeding ratio>2 seeded>30d.\n\n" + ruleUsage, nil, nil
	}
	var text strings.Builder
	text.WriteString("Rules, checked every 15 minutes:")
	names := make([]string, len(rules))
	var rows [][]models.InlineKeyboardButton
	for i, rule := range rules {
		names[i] = rule.Name
		mark := map[bool]string{true: "⏸ ", false: ""}[rule.Paused]
		line := fmt.Sprintf("\n%s%s %s", mark, rule.Name, cutText(rule.does(), maxCutMessage))
		if telegramLength(text.String()+line) <= maxPageText {
			text.WriteString(line)
		}
		if i%2 == 0 {
			rows = append(rows, nil)
		}
		last := &rows[len(rows)-1]
		*last = append(*last, button(mark+buttonName(rule.Name), "ru:"+strconv.Itoa(i)))
	}
	text.WriteString("\n\nTap a rule to see what it would do now, to pause it, or to delete it.")
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: rows}, &screen{rules: names}
}

// renderRule renders a rule's card.
func (a *application) renderRule(ctx context.Context, rule torrentRule) (string, *models.InlineKeyboardMarkup) {
	var text strings.Builder
	fmt.Fprintf(&text, "Rule %s %s", rule.Name, rule.does())
	if rule.removes() {
		fmt.Fprintf(&text, ", at most %d a day", rule.limit())
	}
	text.WriteString(".")
	if rule.Paused {
		text.WriteString(" It is paused.")
	}
	if rule.Muted {
		text.WriteString(" It says only what goes wrong.")
	}
	if doing, _, err := a.whatNow(ctx, rule); err != nil {
		text.WriteString("\n\nWhat it would do now is not known: " + plainError(err))
	} else {
		text.WriteString("\n\n" + doing)
	}
	if alone := a.leftAlone(rule); alone > 0 {
		fmt.Fprintf(&text, "\n\nIt leaves %s alone for a day, since something undoes each time what it does.", plural(alone, "torrent"))
	}
	pause, mute := button("⏸ Pause", "ru:pause"), button("🔕 Mute", "ru:mute")
	if rule.Paused {
		pause = button("▶ Resume", "ru:pause")
	}
	if rule.Muted {
		mute = button("🔔 Unmute", "ru:mute")
	}
	first := []models.InlineKeyboardButton{pause, mute}
	if rule.Action == ruleTell {
		first = first[:1] // to tell is all it does
	}
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		first,
		{button("🔍 Show matches", "rs:"+rule.Name), button("🗑 Delete rule", "ru:del")},
		{button("« Rules", "ru:list")},
	}}
}

// leftAlone returns how many torrents a rule leaves alone because something
// undoes each time what it does to them, or 0 while rules are at work.
func (a *application) leftAlone(rule torrentRule) (count int) {
	if a.bulkMu.TryLock() {
		defer a.bulkMu.Unlock()
		if memory := a.ruleMemories[rule]; memory != nil {
			count = len(memory.undone)
		}
	}
	return count
}

// pressRules answers the buttons of the rules, of one rule's card, and of a
// draft.
func (a *application) pressRules(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	const stale = "This button no longer applies."
	switch {
	case scr.draft != nil && choice == "on":
		return a.turnOnRule(ctx, key, scr.draft)
	case scr.draft != nil && choice == "cancel":
		a.forget(key)
		note := "The rule " + scr.draft.rule.Name + " was not added."
		a.editScreen(ctx, key, note, nil) // logs its own failure
		return note, false
	case scr.rule == "" && scr.rules == nil:
		return stale, true
	case choice == "list":
		return a.redrawRules(ctx, key, "")
	}
	if index, err := strconv.Atoi(choice); err == nil && index >= 0 && index < len(scr.rules) {
		return a.redrawRule(ctx, key, scr.rules[index], "")
	}
	if scr.rule == "" {
		return stale, true
	}
	toast := ""
	var err error
	switch choice {
	case "pause", "mute":
		err = a.state.update(func(data *stateData) {
			at := ruleIndex(data.Rules, scr.rule)
			if at < 0 {
				return
			}
			rule := &data.Rules[at]
			if choice == "pause" {
				rule.Paused = !rule.Paused
				toast = map[bool]string{true: "Paused", false: "On again"}[rule.Paused]
			} else {
				rule.Muted = !rule.Muted
				toast = map[bool]string{true: "It says only what goes wrong", false: "It says what it does"}[rule.Muted]
			}
		})
	case "del":
		var rule torrentRule
		var found bool
		if rule, found, err = a.dropRule(scr.rule); err == nil && found {
			a.send(ctx, key.chatID, deletedRule(rule))
			return a.redrawRules(ctx, key, "Deleted "+rule.Name)
		}
	default:
		return stale, true
	}
	if err != nil {
		return "Changed, but not saved, so a restart will forget it: " + plainError(err), true
	}
	return a.redrawRule(ctx, key, scr.rule, toast)
}

func (a *application) redrawRules(ctx context.Context, key screenKey, toast string) (string, bool) {
	text, keyboard, scr := a.renderRules()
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

func (a *application) redrawRule(ctx context.Context, key screenKey, name, toast string) (string, bool) {
	rule, ok := a.findRule(name)
	if !ok {
		a.redrawRules(ctx, key, "")
		return "There is no rule " + name + " any more.", true
	}
	text, keyboard := a.renderRule(ctx, rule)
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	a.remember(key, &screen{rule: rule.Name})
	return toast, false
}

// showMatches lists the torrents that match a rule's filter, whose buttons
// can act on all of them.
func (a *application) showMatches(ctx context.Context, chatID int64, name string) (string, bool) {
	rule, ok := a.findRule(name)
	if !ok {
		return "There is no rule " + name + " any more.", true
	}
	a.showList(ctx, chatID, listSpec{kind: "search", query: rule.Filter})
	return "", false
}

// turnOnRule adds a drafted rule, and does what it does to those of the
// torrents its draft showed that still match, in the background.
func (a *application) turnOnRule(ctx context.Context, key screenKey, draft *ruleDraft) (string, bool) {
	rule := draft.rule
	if err := a.checkRule(rule); err != nil {
		return plainError(err), true
	}
	if err := a.state.update(func(data *stateData) {
		if ruleIndex(data.Rules, rule.Name) >= 0 {
			return
		}
		data.Rules = append(data.Rules, rule)
		if rule.Action == ruleTell {
			// The draft told of these.
			told := make(map[string]int64, len(draft.hashes))
			for _, hash := range draft.hashes {
				told[hashMark(hash)] = a.clock().Unix()
			}
			data.setTold(rule, told)
		}
	}); err != nil {
		a.logger.Printf("[ERROR] saving the rule %s: %s", rule.Name, err)
		a.dropRule(rule.Name) // a rule that a restart forgets is worse than none
		return "The rule was not added, since it could not be saved: " + plainError(err), true
	}
	a.logger.Printf("[INFO] rule %s was added: it %s", rule.Name, rule.does())
	a.forget(key)
	on := fmt.Sprintf("Rule %s is on: it %s.", rule.Name, rule.does())
	if len(draft.hashes) == 0 || rule.Action == ruleTell {
		a.editScreen(ctx, key, on, nil) // logs its own failure
		return "It is on", false
	}
	a.editScreen(ctx, key, on+"\n\nWorking on it…", nil)
	a.launch(ctx, func(ctx context.Context) {
		a.bulkMu.Lock()
		defer a.bulkMu.Unlock()
		outcome := on + "\n\n"
		switch {
		case rule.Keep > 0:
			outcome += a.keepNow(ctx, rule, draft.hashes)
		case rule.Action == bulkMove:
			outcome += a.moveMatching(ctx, rule, draft.hashes)
		default:
			outcome += a.runBulk(ctx, key.chatID, &bulkAction{
				spec: listSpec{kind: "search", query: rule.Filter}, hashes: draft.hashes, action: rule.Action, label: rule.Label})
		}
		if err := a.editScreen(ctx, key, outcome, nil); err != nil {
			a.send(ctx, key.chatID, outcome)
		}
	})
	return "It is on", false
}

// cutWord cuts text after its first word, in which quotes may hold spaces,
// as in label="tv shows" is:seeding. The word is without its quotes, and the
// rest with those it has.
func cutWord(text string) (word, rest string) {
	text = strings.TrimSpace(text)
	open := false
	for i, r := range text {
		switch {
		case r == '"' || r == '“' || r == '”':
			open = !open
		case !open && (r == ' ' || r == '\t' || r == '\n' || r == '\r'):
			return strings.Join(quotedFields(text[:i]), " "), text[i:]
		}
	}
	return strings.Join(quotedFields(text), " "), ""
}
