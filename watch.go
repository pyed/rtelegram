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
	"unicode"

	"github.com/pyed/rtapi"
)

const (
	defaultFeedInterval  = 15 * time.Minute
	maxWatchAddsPerCheck = 5
	maxWatchSeen         = 500
	// maxWatchTries is how many checks try to add a release that fails, as
	// while the tracker behind the indexer is down: two hours of them, with
	// the default interval.
	maxWatchTries = 8
)

// A watchRule adds new results for a search as they appear.
type watchRule struct {
	Name   string   `json:"name"`
	Query  string   `json:"query"`
	Dir    string   `json:"dir,omitempty"` // already confined to the download root
	Label  string   `json:"label,omitempty"`
	ChatID int64    `json:"chat"`
	Thread int      `json:"thread,omitempty"`
	Seen   []string `json:"seen,omitempty"` // result keys already handled, oldest first
	// Not are words a release's title must not have, Min and Max bounds of
	// its size in bytes, and Seeds how many seeders it must have; 0 is any.
	Not   []string `json:"not,omitempty"`
	Min   uint64   `json:"min,omitempty"`
	Max   uint64   `json:"max,omitempty"`
	Seeds int      `json:"seeds,omitempty"`
	// Once ends the rule when it has added a release.
	Once bool `json:"once,omitempty"`
	// Tries counts, by result key, the checks that failed to add a release.
	Tries map[string]int `json:"tries,omitempty"`
}

const watchUsage = "watch: use watch, watch add NAME QUERY, or watch del NAME. After the query, add can take " +
	"l=LABEL, d=DIR, not=WORD|WORD, min=SIZE, max=SIZE, seeds=N, and once"

// watch answers /watch: list, add NAME QUERY [OPTIONS], del NAME.
func (a *application) watch(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) == 0 {
		a.send(ctx, chatID, a.watchList())
		return
	}
	switch strings.ToLower(arguments[0]) {
	case "add":
		if len(arguments) < 3 {
			a.send(ctx, chatID, watchUsage)
			return
		}
		a.addWatch(ctx, chatID, arguments[1], arguments[2:])
	case "del", "rm", "remove":
		if len(arguments) != 2 {
			a.send(ctx, chatID, watchUsage)
			return
		}
		found, err := a.dropWatch(arguments[1])
		switch {
		case err != nil:
			a.send(ctx, chatID, "watch: "+plainError(err))
		case !found:
			a.send(ctx, chatID, "watch: no rule named "+arguments[1])
		default:
			a.send(ctx, chatID, "Stopped watching "+arguments[1])
		}
	default:
		a.send(ctx, chatID, watchUsage)
	}
}

// dropWatch removes the rule called name, and reports whether there was one.
func (a *application) dropWatch(name string) (found bool, err error) {
	err = a.state.update(func(data *stateData) {
		data.Watch = slices.DeleteFunc(data.Watch, func(rule watchRule) bool {
			matches := strings.EqualFold(rule.Name, name)
			found = found || matches
			return matches
		})
	})
	return found, err
}

func (a *application) watchList() string {
	var rules []watchRule
	a.state.read(func(data *stateData) { rules = slices.Clone(data.Watch) })
	if len(rules) == 0 {
		return "No watch rules. Add one with watch add NAME QUERY."
	}
	var text strings.Builder
	text.WriteString("Watch rules:")
	for _, rule := range rules {
		fmt.Fprintf(&text, "\n%s: %s%s", rule.Name, rule.Query, rule.options())
	}
	return text.String()
}

// options describes what a rule asks besides its query, as ", label tv".
func (rule watchRule) options() string {
	var text strings.Builder
	if len(rule.Not) > 0 {
		fmt.Fprintf(&text, ", not %s", strings.Join(rule.Not, " or "))
	}
	if rule.Min > 0 {
		fmt.Fprintf(&text, ", at least %s", formatBytes(rule.Min))
	}
	if rule.Max > 0 {
		fmt.Fprintf(&text, ", at most %s", formatBytes(rule.Max))
	}
	if rule.Seeds > 0 {
		fmt.Fprintf(&text, ", with %s", plural(rule.Seeds, "seeder"))
	}
	if rule.Label != "" {
		fmt.Fprintf(&text, ", label %s", rule.Label)
	}
	if rule.Dir != "" {
		fmt.Fprintf(&text, ", in %s", rule.Dir)
	}
	if rule.Once {
		text.WriteString(", once")
	}
	return text.String()
}

// parseWatch reads a rule's query and options.
func parseWatch(name string, terms []string) (watchRule, error) {
	words, directory, label := addOptions(terms)
	rule := watchRule{Name: name, Dir: directory, Label: label}
	var query []string
	for _, word := range words {
		option, value, _ := strings.Cut(word, "=")
		var err error
		switch strings.ToLower(option) {
		case "not":
			rule.Not = append(rule.Not, strings.FieldsFunc(value, func(r rune) bool { return r == '|' || r == ',' })...)
		case "min":
			rule.Min, err = parseSize(value)
		case "max":
			rule.Max, err = parseSize(value)
		case "seeds":
			if rule.Seeds, err = strconv.Atoi(value); err != nil || rule.Seeds < 0 {
				err = errors.New("give a number of seeders")
			}
		default:
			query = append(query, word)
		}
		if err != nil {
			return rule, fmt.Errorf("%s: %w", word, err)
		}
	}
	// once is an option after the query, and a word within it.
	if last := len(query) - 1; last >= 0 && strings.EqualFold(query[last], "once") {
		rule.Once, query = true, query[:last]
	}
	rule.Query = strings.Join(query, " ")
	switch {
	case rule.Query == "":
		return rule, errors.New("give a search query")
	case rule.Max > 0 && rule.Min > rule.Max:
		return rule, errors.New("min is more than max")
	}
	return rule, nil
}

// addWatch creates a rule. Results the indexer has now are marked seen, so
// only releases that appear later are added.
func (a *application) addWatch(ctx context.Context, chatID int64, name string, terms []string) {
	if a.indexer == nil {
		a.send(ctx, chatID, "watch: no indexer is configured; set -indexer-url and RT_INDEXER_KEY")
		return
	}
	rule, err := parseWatch(name, terms)
	if err == nil {
		rule.Dir, err = a.downloadDirectory(ctx, rule.Dir)
	}
	if err != nil {
		a.send(ctx, chatID, "watch: "+plainError(err))
		return
	}
	rule.ChatID = chatID
	rule.Thread, _ = ctx.Value(messageThreadIDKey{}).(int)
	results, err := a.indexer.search(ctx, rule.Query)
	if err != nil {
		a.send(ctx, chatID, "watch: "+plainError(err))
		return
	}
	for _, result := range results {
		rule.Seen = append(rule.Seen, result.key())
	}
	var exists bool
	err = a.state.update(func(data *stateData) {
		exists = slices.ContainsFunc(data.Watch, func(other watchRule) bool { return strings.EqualFold(other.Name, name) })
		if !exists {
			data.Watch = append(data.Watch, rule)
		}
	})
	switch {
	case err != nil:
		a.send(ctx, chatID, "watch: "+plainError(err))
	case exists:
		a.send(ctx, chatID, "watch: a rule named "+name+" already exists")
	default:
		a.send(ctx, chatID, fmt.Sprintf("Watching %s: %s%s. What there is now, %s, is skipped; new releases are added as they appear.",
			name, rule.Query, rule.options(), plural(len(results), "result")))
	}
}

// titleWords are the words of a release's title, in lower case: "Some.Show"
// and "Some Show" have the same.
func titleWords(title string) []string {
	return strings.FieldsFunc(strings.ToLower(title), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// titleHas reports whether a title has the words of phrase, whole and next to
// each other: ts is in "Movie TS x264", not in "Beasts".
func titleHas(title, phrase string) bool {
	words, wanted := titleWords(title), titleWords(phrase)
	if len(wanted) == 0 {
		return false
	}
	for i := 0; i+len(wanted) <= len(words); i++ {
		if slices.Equal(words[i:i+len(wanted)], wanted) {
			return true
		}
	}
	return false
}

// accepts reports whether a rule wants a result. A result whose size the
// indexer does not say passes min and max: it cannot be judged by them.
func (rule watchRule) accepts(result searchResult) bool {
	return !slices.ContainsFunc(rule.Not, func(word string) bool { return titleHas(result.Title, word) }) &&
		(result.Size == 0 || result.Size >= rule.Min && (rule.Max == 0 || result.Size <= rule.Max)) &&
		result.Seeders >= rule.Seeds
}

// watchFeeds checks every watch rule each feed interval until ctx ends.
func (a *application) watchFeeds(ctx context.Context) {
	if a.indexer == nil {
		return
	}
	if waitFor(ctx, a.feedInterval) {
		a.every(ctx, a.feedInterval, "the watch rules", a.checkWatches)
	}
}

// checkWatches adds new results for each rule, at most a few per check so a
// misbehaving indexer cannot flood rTorrent, and remembers them as seen.
func (a *application) checkWatches(ctx context.Context) {
	var rules []watchRule
	a.state.read(func(data *stateData) { rules = slices.Clone(data.Watch) })
	for _, rule := range rules {
		results, err := a.indexer.search(ctx, rule.Query)
		if err != nil {
			if line := a.watchErrors.line(fmt.Sprintf("watch %s: %s", rule.Name, err), a.clock()); line != "" && ctx.Err() == nil {
				a.logger.Printf("[ERROR] %s", line)
			}
			continue
		}
		var fresh []searchResult
		listed := make(map[string]bool, len(results))
		for _, result := range results {
			if key := result.key(); !listed[key] && !slices.Contains(rule.Seen, key) && rule.accepts(result) {
				fresh = append(fresh, result)
			}
			listed[result.key()] = true
		}
		if len(fresh) == 0 {
			continue
		}
		// While rTorrent is down the releases wait, rather than use up their
		// tries.
		if _, err := a.rtorrent.GetVersionContext(ctx); err != nil {
			a.logger.Printf("[ERROR] watch %s: %s found, but rTorrent is not answering: %s", rule.Name, plural(len(fresh), "release"), err)
			return
		}
		ruleCtx := ctx
		if rule.Thread != 0 {
			ruleCtx = context.WithValue(ctx, messageThreadIDKey{}, rule.Thread)
		}
		tell := func(text string) {
			a.tell(ctx, a.clock(), notice{ChatID: rule.ChatID, Thread: rule.Thread, Text: text})
		}
		// Ones that failed before let new ones go first.
		slices.SortStableFunc(fresh, func(x, y searchResult) int { return cmp.Compare(rule.Tries[x.key()], rule.Tries[y.key()]) })
		for _, result := range fresh[:min(len(fresh), maxWatchAddsPerCheck)] {
			taken, gaveUp := a.watchFound(ruleCtx, rule, result, listed)
			if gaveUp != "" {
				a.logger.Print(gaveUp)
				tell(gaveUp)
			}
			if taken && rule.Once {
				if _, err := a.dropWatch(rule.Name); err != nil {
					a.logger.Printf("[ERROR] saving that watch %s is over: %s", rule.Name, err)
				}
				tell("Stopped watching " + rule.Name + ", which has found its release.")
				break
			}
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// watchFound adds a release a rule found, and reports whether rTorrent took
// it, or had it. One that fails is tried again at the next checks, and given
// up after maxWatchTries, which gaveUp says.
func (a *application) watchFound(ctx context.Context, rule watchRule, result searchResult, listed map[string]bool) (taken bool, gaveUp string) {
	key, label := result.key(), "watch "+rule.Name
	err := a.grab(ctx, rule.ChatID, label, result, rtapi.DotTorrentWithOptions{Dir: rule.Dir, Label: encodeLabel(rule.Label)})
	if err != nil && ctx.Err() != nil {
		return false, "" // shutting down; the next start finds it again
	}
	loaded := errors.As(err, new(alreadyLoaded))
	tries := 0
	if saveErr := a.state.update(func(data *stateData) {
		at := slices.IndexFunc(data.Watch, func(other watchRule) bool { return other.Name == rule.Name })
		if at < 0 {
			return
		}
		current := &data.Watch[at]
		if err != nil && !loaded {
			tries = current.Tries[key] + 1
		}
		// The rules are shared with readers, so what they hold is replaced.
		kept := make(map[string]int)
		for other, count := range current.Tries {
			if other != key && listed[other] {
				kept[other] = count
			}
		}
		if tries > 0 && tries < maxWatchTries {
			kept[key] = tries
		} else {
			current.Seen = keepSeen(append(slices.Clone(current.Seen), key), listed)
		}
		current.Tries = kept
	}); saveErr != nil {
		a.logger.Printf("[ERROR] saving what %s has seen: %s", label, saveErr)
	}
	switch {
	case err == nil:
		return true, ""
	case loaded:
		a.logger.Printf("[INFO] %s: %s", label, err)
		return true, ""
	case tries < maxWatchTries:
		a.logger.Printf("[WARN] %s: adding %s failed, try %d of %d: %s", label, result.Title, tries, maxWatchTries, redact(a.token, err.Error()))
		return false, ""
	}
	return false, fmt.Sprintf("%s: gave up on %s after %d tries: %s", label, result.Title, tries, redact(a.token, plainError(err)))
}

// keepSeen trims a rule's seen keys, oldest first, to maxWatchSeen, but keeps
// every key the indexer still lists: dropping one would make its release
// look new, and add it. A search with more results than that keeps them all.
func keepSeen(seen []string, listed map[string]bool) []string {
	extra := len(seen) - maxWatchSeen
	if extra <= 0 {
		return seen
	}
	kept := make([]string, 0, len(seen))
	for _, key := range seen {
		if extra > 0 && !listed[key] {
			extra--
			continue
		}
		kept = append(kept, key)
	}
	return kept
}
