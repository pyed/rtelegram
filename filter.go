package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pyed/rtapi"
)

// A filter chooses torrents by a line of terms, all of which must hold:
// words of the name, and terms such as label:tv, ratio>2, or seeded>30d. A
// term after - must not hold, and | separates alternatives. /search shows
// the torrents a filter chooses, and rules act on them.
type filter struct {
	text  string
	terms []filterTerm
	// words says that all of the terms are plain words of the name.
	words bool
	// fields are the parts of a torrent that the terms and the order read, and
	// trackers says that they read its tracker.
	fields   rtapi.Fields
	trackers bool
	// where is something rTorrent can tell that holds for every torrent the
	// filter chooses, so that it need not describe the others; nil if nothing
	// is.
	where *rtapi.Condition
	// sorting orders what the filter chooses, when sorted is set, and limit
	// keeps that many of them, when it is not 0.
	sorted  bool
	sorting rtapi.Sorting
	limit   int
}

// A filterTerm tells whether a torrent has some property at a time, and
// whether that is known. What is not known, as how long a torrent has seeded
// that never finished, chooses it neither way: a rule with -seeded<30d must
// not act on a torrent that is still downloading.
type filterTerm func(torrent *rtapi.Torrent, now time.Time) (holds, known bool)

// always is a term about something that is known of every torrent.
func always(holds func(*rtapi.Torrent) bool) filterTerm {
	return func(torrent *rtapi.Torrent, _ time.Time) (bool, bool) { return holds(torrent), true }
}

// textKeys are the terms written KEY:VALUE that look for text.
var textKeys = map[string]struct {
	fields   rtapi.Fields // what known and match read
	trackers bool
	where    *rtapi.Condition // what a torrent with any such text meets
	// known tells whether a torrent has something to compare; nil is always.
	known func(torrent *rtapi.Torrent) bool
	// match compares a torrent with value, which is in lower case.
	match func(torrent *rtapi.Torrent, value string) bool
}{
	"label": {fields: rtapi.FieldLabel, match: func(torrent *rtapi.Torrent, value string) bool {
		if value == noLabel || value == "none" {
			value = ""
		}
		return strings.ToLower(labelOf(torrent)) == value
	}},
	"tracker": {trackers: true, match: func(torrent *rtapi.Torrent, value string) bool {
		return strings.Contains(strings.ToLower(trackerHost(torrent.Tracker)), value)
	}},
	"folder": {fields: rtapi.FieldPath, known: func(torrent *rtapi.Torrent) bool { return torrent.Directory != "" }, match: func(torrent *rtapi.Torrent, value string) bool {
		return strings.Contains(strings.ToLower(torrentFolder(torrent)), value)
	}},
	"message": {fields: rtapi.FieldState, where: &rtapi.HasMessage, match: func(torrent *rtapi.Torrent, value string) bool {
		return strings.Contains(strings.ToLower(torrent.Message), value)
	}},
}

// A torrentState is a state or a kind of torrent.
type torrentState struct {
	fields rtapi.Fields     // what holds reads
	where  *rtapi.Condition // something rTorrent can tell of every torrent in the state
	holds  func(*rtapi.Torrent) bool
}

func stateIs(state string) func(*rtapi.Torrent) bool {
	return func(torrent *rtapi.Torrent) bool { return stateOf(torrent) == state }
}

// torrentStates are the values of is:.
var torrentStates = map[string]torrentState{
	"downloading": {rtapi.FieldState, &rtapi.IsDownloading, stateIs(rtapi.Leeching)},
	"seeding":     {rtapi.FieldState, nil, stateIs(rtapi.Seeding)},
	"complete":    {rtapi.FieldState, &rtapi.IsInactive, stateIs(rtapi.Complete)},
	"stopped": {rtapi.FieldState, &rtapi.IsInactive, func(t *rtapi.Torrent) bool {
		return stateOf(t) == rtapi.Stopped || stateOf(t) == rtapi.Complete
	}},
	"checking":     {rtapi.FieldState, &rtapi.IsChecking, stateIs(rtapi.Hashing)},
	"error":        {rtapi.FieldState, &rtapi.HasMessage, stateIs(rtapi.Error)},
	"active":       {rtapi.FieldSpeed, &rtapi.IsTransferring, func(t *rtapi.Torrent) bool { return t.DownRate > 0 || t.UpRate > 0 }},
	"unregistered": {rtapi.FieldState | rtapi.FieldPrivate, &rtapi.HasMessage, unregistered},
	"private":      {rtapi.FieldPrivate, nil, func(t *rtapi.Torrent) bool { return t.Private }},
	"finished":     {hasAllFields, nil, hasAll},
	"unfinished":   {hasAllFields, nil, func(t *rtapi.Torrent) bool { return !hasAll(t) }},
}

// torrentsIn returns the torrents in a state, a key of torrentStates, with
// fields.
func (a *application) torrentsIn(ctx context.Context, name string, fields rtapi.Fields) (rtapi.Torrents, error) {
	state := torrentStates[name]
	options := rtapi.ListOptions{Fields: fields | state.fields}
	if state.where != nil {
		options.Where = *state.where
	}
	torrents, err := a.rtorrent.ListContext(ctx, options)
	return filterTorrents(torrents, state.holds), err
}

// hasAllFields are what hasAll reads.
const hasAllFields = rtapi.FieldState | rtapi.FieldSize

// hasAll reports whether a torrent has everything it was told to download.
func hasAll(torrent *rtapi.Torrent) bool {
	return torrent.Partial || torrent.Size > 0 && torrent.Completed >= torrent.Size
}

// numberKeys are the terms that compare a number: ratio>2, size<=10G. value
// is a torrent's number, and false when it is not known.
var numberKeys = map[string]struct {
	fields rtapi.Fields // what value reads
	parse  func(string) (float64, error)
	value  func(torrent *rtapi.Torrent, now time.Time) (float64, bool)
}{
	"ratio":     {rtapi.FieldTotals | hasAllFields, parseNumber, func(t *rtapi.Torrent, _ time.Time) (float64, bool) { return seedRatio(t), true }},
	"size":      {rtapi.FieldSize, parseSizeNumber, func(t *rtapi.Torrent, _ time.Time) (float64, bool) { return float64(t.Size), t.Size > 0 }},
	"left":      {rtapi.FieldSize, parseSizeNumber, func(t *rtapi.Torrent, _ time.Time) (float64, bool) { return float64(t.Left), true }},
	"uploaded":  {rtapi.FieldTotals, parseSizeNumber, func(t *rtapi.Torrent, _ time.Time) (float64, bool) { return float64(t.UpTotal), true }},
	"upspeed":   {rtapi.FieldSpeed, parseSizeNumber, func(t *rtapi.Torrent, _ time.Time) (float64, bool) { return float64(t.UpRate), true }},
	"downspeed": {rtapi.FieldSpeed, parseSizeNumber, func(t *rtapi.Torrent, _ time.Time) (float64, bool) { return float64(t.DownRate), true }},
	"age":       {rtapi.FieldAdded, parseSpanNumber, func(t *rtapi.Torrent, now time.Time) (float64, bool) { return since(t.Added(), now) }},
	"seeded":    {rtapi.FieldFinished, parseSpanNumber, func(t *rtapi.Torrent, now time.Time) (float64, bool) { return since(t.Finished, now) }},
}

// seedRatio is a torrent's ratio. While data is missing, as when rTorrent
// checks a torrent it had finished, rTorrent divides by the little it has so
// far, which can make any ratio huge; it counts against the whole size then.
func seedRatio(torrent *rtapi.Torrent) float64 {
	if hasAll(torrent) || torrent.Size == 0 {
		return torrent.Ratio
	}
	return float64(torrent.UpTotal) / float64(torrent.Size)
}

// since is how many seconds before now a time in Unix seconds was, and false
// when the time is not known, or is still to come: a clock is wrong then,
// unless by so little that rTorrent's and this one just differ.
func since(seconds uint64, now time.Time) (float64, bool) {
	elapsed := float64(now.Unix()) - float64(seconds)
	return max(elapsed, 0), seconds > 0 && elapsed > -time.Hour.Seconds()
}

func parseNumber(text string) (float64, error) {
	number, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
		return 0, errors.New("not a number such as 1.5")
	}
	return number, nil
}

func parseSizeNumber(text string) (float64, error) {
	size, err := parseSize(text)
	return float64(size), err
}

func parseSpanNumber(text string) (float64, error) {
	span, err := parseSpan(text)
	return span.Seconds(), err
}

// parseSpan reads a length of time: 90m, 12h, 30d, 2w, or 1y.
func parseSpan(text string) (time.Duration, error) {
	units := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": oneDay, "w": 7 * oneDay, "y": 365 * oneDay}
	malformed := errors.New("lengths of time look like 12h, 30d, 2w, or 1y")
	if text == "" {
		return 0, malformed
	}
	unit, ok := units[strings.ToLower(text[len(text)-1:])]
	number, err := parseNumber(text[:len(text)-1])
	if !ok || err != nil || number*float64(unit) > math.MaxInt64/2 {
		return 0, malformed
	}
	return time.Duration(number * float64(unit)), nil
}

const filterUsage = "words of the name, label:NAME, tracker:HOST, folder:PATH, is:STATE, ratio>2, size>10G, uploaded>50G, age>30d, seeded>14d, sort:-size, limit:10; - before a term means not"

// parseFilter reads a filter. A term it does not know is an error, never a
// word to look for: a rule with -lable:keep must not act on what it was to
// spare. Quotes make any text a word of the name.
func parseFilter(text string) (*filter, error) {
	f := &filter{text: strings.TrimSpace(text), words: true}
	for _, word := range splitQuoted(text) {
		term, err := f.parseTerm(word)
		if err != nil {
			return nil, err
		}
		if term == nil {
			continue // sort: or limit:
		}
		f.terms = append(f.terms, term)
	}
	if len(f.terms) == 0 && !f.sorted && f.limit == 0 {
		return nil, errors.New("give something to look for: " + filterUsage)
	}
	return f, nil
}

func (f *filter) parseTerm(word quotedWord) (filterTerm, error) {
	text, negated, literal := word.text, false, word.quoted
	if rest, ok := strings.CutPrefix(text, "-"); ok && rest != "" && !word.quoted {
		text, negated, literal = rest, true, word.outside == 1
	}
	term, where, plain, err := f.parsePositive(text, literal)
	if err != nil || term == nil {
		return nil, err
	}
	f.words = f.words && plain && !negated
	if negated {
		return func(torrent *rtapi.Torrent, now time.Time) (holds, known bool) {
			holds, known = term(torrent, now)
			return !holds, known
		}, nil
	}
	f.where = cmp.Or(f.where, where) // every term must hold, so any one's will do
	return term, nil
}

// parsePositive reads a term without its -. literal says that text was in
// quotes, so that it is a word whatever it looks like. where is something
// rTorrent can tell of every torrent the term holds for, if anything is, and
// plain says that the term is a word.
func (f *filter) parsePositive(text string, literal bool) (term filterTerm, where *rtapi.Condition, plain bool, err error) {
	at := strings.IndexAny(text, ":<>=")
	if literal || at < 0 {
		f.fields |= rtapi.FieldName
		return anyOf(text, nil, func(torrent *rtapi.Torrent, value string) bool {
			return strings.Contains(strings.ToLower(torrent.Name), value)
		}), nil, true, nil
	}
	key, value := strings.ToLower(text[:at]), text[at+1:]
	unknown := fmt.Errorf("%q is not a term; put quotes around it to look for it in names, or use %s", text, filterUsage)
	if text[at] == ':' {
		if value == "" {
			return nil, nil, false, unknown
		}
		switch key {
		case "sort":
			name, reverse := strings.CutPrefix(strings.ToLower(value), "-")
			orders, ok := sortings[name]
			if !ok {
				return nil, nil, false, fmt.Errorf("sort:%s: sort by %s, with - before it for the largest first", value, strings.Join(slices.Sorted(maps.Keys(sortings)), ", "))
			}
			f.sorted, f.sorting = true, addedSorting(orders[0])
			if reverse {
				f.sorting = addedSorting(orders[1])
			}
			f.fields |= sortFields(f.sorting)
			return nil, nil, false, nil
		case "limit":
			if f.limit, err = strconv.Atoi(value); err != nil || f.limit < 1 {
				return nil, nil, false, fmt.Errorf("limit:%s: give a number of torrents", value)
			}
			return nil, nil, false, nil
		case "is", "state":
			for i, name := range strings.Split(strings.ToLower(value), "|") {
				state, ok := torrentStates[name]
				if !ok {
					return nil, nil, false, fmt.Errorf("is:%s: a torrent is %s", name, strings.Join(slices.Sorted(maps.Keys(torrentStates)), ", "))
				}
				f.fields |= state.fields
				if i == 0 {
					where = state.where
				} else if state.where != where {
					where = nil // the alternatives have nothing in common
				}
			}
			return anyOf(value, nil, func(torrent *rtapi.Torrent, name string) bool { return torrentStates[name].holds(torrent) }), where, false, nil
		}
		if found, ok := textKeys[key]; ok {
			f.fields, f.trackers = f.fields|found.fields, f.trackers || found.trackers
			if !slices.Contains(strings.Split(value, "|"), "") { // which any text contains, and none
				where = found.where
			}
			return anyOf(value, found.known, found.match), where, false, nil
		}
		return nil, nil, false, unknown
	}
	number, ok := numberKeys[key]
	if !ok {
		return nil, nil, false, unknown
	}
	operator := text[at : at+1]
	if rest, ok := strings.CutPrefix(value, "="); ok && operator != "=" {
		operator, value = operator+"=", rest
	}
	want, err := number.parse(value)
	if err != nil {
		return nil, nil, false, fmt.Errorf("%s: %w", text, err)
	}
	f.fields |= number.fields
	return func(torrent *rtapi.Torrent, now time.Time) (holds, known bool) {
		has, known := number.value(torrent, now)
		switch order := cmp.Compare(has, want); operator {
		case ">":
			return order > 0, known
		case ">=":
			return order >= 0, known
		case "<":
			return order < 0, known
		case "<=":
			return order <= 0, known
		}
		return has == want, known
	}, nil, false, nil
}

// anyOf is a term that holds when match does for any of the alternatives
// that | separates in text. known is as in textKeys.
func anyOf(text string, known func(*rtapi.Torrent) bool, match func(*rtapi.Torrent, string) bool) filterTerm {
	values := strings.Split(strings.ToLower(text), "|")
	return func(torrent *rtapi.Torrent, _ time.Time) (bool, bool) {
		if known != nil && !known(torrent) {
			return false, false
		}
		return slices.ContainsFunc(values, func(value string) bool { return match(torrent, value) }), true
	}
}

func (f *filter) matches(torrent *rtapi.Torrent, now time.Time) bool {
	for _, term := range f.terms {
		if holds, known := term(torrent, now); !holds || !known {
			return false
		}
	}
	return true
}

// apply returns those of torrents the filter chooses, in its order.
func (f *filter) apply(torrents rtapi.Torrents, now time.Time) rtapi.Torrents {
	chosen := filterTorrents(torrents, func(torrent *rtapi.Torrent) bool { return f.matches(torrent, now) })
	if f.sorted {
		chosen.Sort(f.sorting)
	}
	if f.limit > 0 {
		chosen = chosen[:min(len(chosen), f.limit)]
	}
	return chosen
}

// A quotedWord is a word of a line, or several in double quotes.
type quotedWord struct {
	text string
	// quoted says that the word began with a quote, and outside how much of
	// it was not in quotes.
	quoted  bool
	outside int
}

// splitQuoted splits text at spaces, except between double quotes, which
// phones may write as “ and ”.
func splitQuoted(text string) []quotedWord {
	var words []quotedWord
	var word strings.Builder
	var current quotedWord
	open, started := false, false
	flush := func() {
		if started {
			current.text = word.String()
			words = append(words, current)
		}
		word.Reset()
		current, started = quotedWord{}, false
	}
	for _, r := range text {
		switch {
		case r == '"' || r == '“' || r == '”':
			if !started {
				current.quoted = true
			}
			open, started = !open, true
		case !open && (r == ' ' || r == '\t' || r == '\n' || r == '\r'):
			flush()
		default:
			started = true
			if !open {
				current.outside++
			}
			word.WriteRune(r)
		}
	}
	flush()
	return words
}

// quotedFields is splitQuoted without the quotes.
func quotedFields(text string) []string {
	var fields []string
	for _, word := range splitQuoted(text) {
		fields = append(fields, word.text)
	}
	return fields
}
