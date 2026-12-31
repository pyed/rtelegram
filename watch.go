package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pyed/rtapi"
)

const (
	defaultFeedInterval = 15 * time.Minute
	// firstFeedCheck is how long after the bot starts watch rules look for new
	// releases first: a feed lists only the latest, so not too late.
	firstFeedCheck       = time.Minute
	maxWatchAddsPerCheck = 5
	// maxWatchFetches is how many .torrent files a check fetches for a rule,
	// of releases it may turn out not to want.
	maxWatchFetches = 20
	// maxCutRule is how much of a rule the list of releases it finds shows, so
	// that they fit a message with it.
	maxCutRule = 1000
	// maxWatchSeen is how much a rule remembers of releases that are not
	// listed any more.
	maxWatchSeen = 1000
	// maxWatchTries is how many checks try to add a release that fails, as
	// while the tracker behind the indexer is down: two hours of them, with
	// the default interval.
	maxWatchTries = 8
	// watchSilence is how long a feed, or the indexer, may fail before the
	// chats whose rules follow it are told. Trackers are down for hours at
	// times.
	watchSilence = 24 * time.Hour
)

// A watchRule adds new releases that a search finds, or that a feed lists.
type watchRule struct {
	Name string `json:"name"`
	// Query is what the indexer is asked for, or a feed's address and then the
	// words its releases must have. The address can have the user's key in it,
	// so source takes them apart, and only the feed's host is shown.
	Query  string   `json:"query"`
	Dir    string   `json:"dir,omitempty"` // already confined to the download root
	Label  string   `json:"label,omitempty"`
	ChatID int64    `json:"chat"`
	Thread int      `json:"thread,omitempty"`
	Seen   []string `json:"seen,omitempty"` // marks of releases already handled, oldest first
	// Indexer is which one a search rule has seen the releases of.
	Indexer string `json:"indexer,omitempty"`
	// Not are words a release's title must not have, Min and Max bounds of
	// its size in bytes, and Seeds how many seeders it must have; 0 is any.
	Not   []string `json:"not,omitempty"`
	Min   uint64   `json:"min,omitempty"`
	Max   uint64   `json:"max,omitempty"`
	Seeds int      `json:"seeds,omitempty"`
	// Once ends the rule when it has added a release, and Episodes has it add
	// each episode once, whichever of its releases comes first.
	Once     bool `json:"once,omitempty"`
	Episodes bool `json:"episodes,omitempty"`
	// Tries counts, by result key, the checks that failed to add a release.
	Tries map[string]int `json:"tries,omitempty"`
	// Added is how many releases the rule added, and Last when the last one.
	Added int   `json:"added,omitempty"`
	Last  int64 `json:"last,omitempty"`
	// Down is since when the rule's feed, or the indexer, fails, and Why how.
	// Told says that the chat knows. Times are in Unix seconds.
	Down int64  `json:"down,omitempty"`
	Why  string `json:"why,omitempty"`
	Told bool   `json:"told,omitempty"`
}

const watchUsage = "watch: use watch, watch add NAME QUERY, or watch del NAME. QUERY is what to search the indexer for, or " +
	"the address of an RSS feed and words its releases must have. After it, add can take l=LABEL, d=DIR, " +
	"not=WORD|WORD, min=SIZE, max=SIZE, seeds=N, once=episode, and once"

// source takes a rule's query apart: a feed's address and the words its
// releases must have, or no address and what the indexer is asked for.
func (rule watchRule) source() (feed, words string) {
	if feed, words, _ = strings.Cut(rule.Query, " "); isFeedAddress(feed) {
		return feed, words
	}
	return "", rule.Query
}

// what is what a rule looks for, without the feed's address.
func (rule watchRule) what() string {
	feed, words := rule.source()
	if feed == "" {
		return words
	}
	return strings.TrimSuffix("feed "+hostOf(feed)+": "+words, ": ")
}

// sourceName names where a rule's releases come from.
func (rule watchRule) sourceName() string {
	if feed, _ := rule.source(); feed != "" {
		return "the feed at " + hostOf(feed)
	}
	return "the indexer"
}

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
	now := a.clock()
	since := func(unix int64) string { return formatSpan(now.Sub(time.Unix(unix, 0))) }
	var text strings.Builder
	text.WriteString("Watch rules:")
	for _, rule := range rules {
		fmt.Fprintf(&text, "\n%s: %s%s", rule.Name, rule.what(), rule.options())
		if rule.Added > 0 {
			fmt.Fprintf(&text, "\n    added %s, the last %s ago", plural(rule.Added, "release"), since(rule.Last))
		}
		if rule.Down > 0 {
			fmt.Fprintf(&text, "\n    ⚠️ %s has failed for %s: %s", rule.sourceName(), since(rule.Down), rule.Why)
		}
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
	if rule.Episodes {
		text.WriteString(", each episode once")
	}
	if rule.Once {
		text.WriteString(", once")
	}
	return text.String()
}

// parseWatch reads a rule's query and options.
func parseWatch(name string, terms []string) (watchRule, error) {
	if strings.Contains(name, "://") {
		// Names are shown, and the address of a feed is not.
		return watchRule{}, errors.New("give the rule a name first: watch add NAME https://… WORDS")
	}
	words, directory, label := addOptions(terms)
	rule := watchRule{Name: name, Dir: directory, Label: label}
	var query []string
	feed := ""
	for _, word := range words {
		option, value, given := strings.Cut(word, "=")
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
		case "once":
			switch {
			case !given:
				query = append(query, word)
			case strings.HasPrefix(strings.ToLower(value), "episode"):
				rule.Episodes = true
			default:
				err = errors.New("say once=episode, or once at the end")
			}
		default:
			// Phones write the first letter of what is pasted in capitals.
			scheme, rest, _ := strings.Cut(word, "://")
			address := strings.ToLower(scheme) + "://" + rest
			switch {
			case !isFeedAddress(address):
				query = append(query, word)
			case feed != "":
				return rule, errors.New("a rule follows one feed; add a rule for each")
			default:
				if parsed, err := url.Parse(address); err != nil || parsed.Host == "" || strings.ContainsAny(address, " \t\n") {
					return rule, errors.New("that is not the address of a feed")
				}
				feed = address
			}
		}
		if err != nil {
			return rule, fmt.Errorf("%s: %w", word, err)
		}
	}
	// once is an option after the query, and a word within it.
	if last := len(query) - 1; last >= 0 && strings.EqualFold(query[last], "once") {
		rule.Once, query = true, query[:last]
	}
	if feed != "" {
		query = append([]string{feed}, feedWords(query)...)
	}
	rule.Query = strings.Join(query, " ")
	switch {
	case rule.Query == "":
		return rule, errors.New("give a search query, or the address of a feed")
	case rule.Max > 0 && rule.Min > rule.Max:
		return rule, errors.New("min is more than max")
	}
	return rule, nil
}

// feedWords are the words of a rule that a feed's releases can be asked for:
// ones with a letter or a digit, those of several words in quotes.
func feedWords(words []string) []string {
	var kept []string
	for _, word := range words {
		if len(titleWords(word)) == 0 {
			continue
		}
		if strings.ContainsAny(word, " \t\n") {
			word = `"` + word + `"`
		}
		kept = append(kept, word)
	}
	return kept
}

// releases returns what a rule's feed lists now, or what the indexer finds.
func (a *application) releases(ctx context.Context, rule watchRule) ([]searchResult, error) {
	feed, words := rule.source()
	switch {
	case feed != "":
		return readFeed(ctx, feed)
	case a.indexer == nil:
		return nil, errNoIndexer
	}
	return a.indexer.search(ctx, words)
}

var errNoIndexer = errors.New("no indexer is configured; set -indexer-url and RT_INDEXER_KEY")

// addWatch creates a rule. The releases there are now are marked seen, so only
// ones that appear later are added.
func (a *application) addWatch(ctx context.Context, chatID int64, name string, terms []string) {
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
	results, err := a.releases(ctx, rule)
	switch {
	case errors.Is(err, errNoIndexer):
		a.send(ctx, chatID, "watch: "+err.Error()+", or give the address of a feed: watch add NAME https://… WORDS")
		return
	case err == nil:
		err = rule.try(ctx, results)
	}
	if err != nil {
		a.send(ctx, chatID, "watch: "+plainError(err))
		return
	}
	wanted := rule.wanted(results)
	rule.skip(results)
	if feed, _ := rule.source(); feed == "" {
		rule.Indexer = a.indexer.place()
	}
	var exists bool
	err = a.state.update(func(data *stateData) {
		exists = slices.ContainsFunc(data.Watch, func(other watchRule) bool { return strings.EqualFold(other.Name, name) })
		if !exists {
			data.Watch = append(data.Watch, rule)
		}
	})
	if err != nil {
		a.send(ctx, chatID, "watch: "+plainError(err))
		return
	}
	if exists {
		a.send(ctx, chatID, "watch: a rule named "+name+" already exists")
		return
	}
	text := "Watching " + cutText(name+": "+rule.what()+rule.options(), maxCutRule) + ". "
	switch {
	case len(results) == 0:
		text += "There are no releases now; new ones are added as they appear."
	case len(wanted) == 0:
		text += fmt.Sprintf("Of the %s there now, none is one it looks for; new ones that are will be added as they appear.", plural(len(results), "release"))
	default:
		// Seeing what the rule finds tells whether its words are right.
		text += fmt.Sprintf("New releases are added as they appear. What there is now is skipped: %d of %s would do. Tap one to add it anyway.",
			len(wanted), plural(len(results), "release"))
		wanted = wanted[:min(len(wanted), maxFindResults)]
		list, keyboard := renderResults(text, wanted)
		a.sendScreen(ctx, chatID, list, keyboard, &screen{results: wanted, addTo: rtapi.DotTorrentWithOptions{Dir: rule.Dir, Label: encodeLabel(rule.Label)}})
		return
	}
	a.send(ctx, chatID, text)
}

// try returns why the releases of a rule's feed cannot be added, going by one
// of them: trackers also have feeds for people, whose links lead to web pages.
func (rule watchRule) try(ctx context.Context, results []searchResult) error {
	feed, _ := rule.source()
	if feed == "" || len(results) == 0 {
		return nil
	}
	one := results[0]
	if wanted := rule.wanted(results); len(wanted) > 0 {
		one = wanted[0]
	}
	magnet, data, err := one.fetch(ctx)
	if err == nil && magnet == "" {
		_, err = torrentInfoHash(data)
	}
	if err != nil {
		return fmt.Errorf("the feed's releases cannot be added: the link of %s does not lead to a .torrent file (%w). "+
			"Many trackers have another feed for programs, with links to the files", cutText(one.Title, maxCutTitle), err)
	}
	return nil
}

// titleWords are the words of a release's title, in lower case: "Some.Show"
// and "Some Show" have the same.
func titleWords(title string) []string {
	return strings.FieldsFunc(strings.ToLower(title), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

var (
	episodeWord = regexp.MustCompile(`^(?:s0*(\d{1,4})e0*(\d{1,4})|0*(\d{1,2})x0*(\d{1,3})$)`)
	yearWord    = regexp.MustCompile(`^(?:19|20)\d\d$`)
	dayWord     = regexp.MustCompile(`^\d\d$`)
)

// titleHas reports whether a title has the words of phrase, whole and next to
// each other: ts is in "Movie TS x264", not in "Beasts". A season is in the
// titles of its episodes: s03 is in "Show S03E05".
func titleHas(title, phrase string) bool {
	words, wanted := titleWords(title), titleWords(phrase)
	if len(wanted) == 0 {
		return false
	}
	for i := 0; i+len(wanted) <= len(words); i++ {
		if slices.EqualFunc(words[i:i+len(wanted)], wanted, func(word, wanted string) bool {
			return word == wanted || strings.HasPrefix(word, wanted+"e") && episodeWord.MatchString(word)
		}) {
			return true
		}
	}
	return false
}

// titleWanted reports whether a title has each of words, of which one can be
// several to choose from, as 1080p|2160p, or one it must not have, as -hdr.
func titleWanted(title string, words []string) bool {
	return !slices.ContainsFunc(words, func(word string) bool {
		word, unwanted := strings.CutPrefix(word, "-")
		return slices.ContainsFunc(strings.Split(word, "|"), func(phrase string) bool { return titleHas(title, phrase) }) == unwanted
	})
}

// episodeOf names the episode a release has, by its show and s3e5, 3x5, or its
// date, or is "" when the title does not tell, as that of a whole season does
// not. A show is what is before the episode, without a year.
func episodeOf(title string) string {
	words := titleWords(title)
	for i, word := range words {
		episode := ""
		if match := episodeWord.FindStringSubmatch(word); match != nil {
			episode = "s" + match[1] + match[3] + "e" + match[2] + match[4]
		} else if yearWord.MatchString(word) && i+2 < len(words) && dayWord.MatchString(words[i+1]) && dayWord.MatchString(words[i+2]) {
			episode = strings.Join(words[i:i+3], "-")
		} else {
			continue
		}
		show := words[:i]
		if len(show) > 1 && yearWord.MatchString(show[len(show)-1]) {
			show = show[:len(show)-1]
		}
		if len(show) == 0 {
			return ""
		}
		return strings.Join(show, " ") + " " + episode
	}
	return ""
}

// marks are what a rule remembers of a release it has dealt with: the release
// itself, its episode when the rule adds each once, and its name with the
// indexer that has it.
func (rule watchRule) marks(result searchResult) []string {
	marks := []string{result.key()}
	if rule.Episodes {
		if episode := episodeOf(result.Title); episode != "" {
			marks = append(marks, "episode:"+episode)
		}
	}
	if result.Indexer != "" {
		marks = append(marks, nameMark(result)+result.Indexer)
	}
	return marks
}

func nameMark(result searchResult) string {
	return "name:" + strings.Join(titleWords(result.Title), " ") + "|"
}

// knows reports whether a rule has dealt with a release, or with another of its
// episode when it adds each once. A release by the same name from another
// indexer is the same one, while one indexer can have several by one name, as
// of what is made anew each day.
func (rule watchRule) knows(result searchResult) bool {
	marks, name := rule.marks(result), nameMark(result)
	return slices.ContainsFunc(rule.Seen, func(seen string) bool {
		if indexer, same := strings.CutPrefix(seen, name); same {
			return indexer != result.Indexer
		}
		return slices.Contains(marks, seen)
	})
}

// skip has a rule remember the releases there are, so that it adds only others.
// Their seeders do not matter: those come and go.
func (rule *watchRule) skip(results []searchResult) {
	any, listed := *rule, make(map[string]bool)
	any.Seeds = 0
	seen := slices.Clone(rule.Seen)
	for _, result := range any.wanted(results) {
		for _, mark := range rule.marks(result) {
			if !listed[mark] {
				listed[mark], seen = true, append(seen, mark)
			}
		}
	}
	rule.Seen = keepSeen(seen, listed)
}

// accepts reports whether a rule wants a result. A size or a number of seeders
// that nobody says is not held against it: it cannot be judged by them.
func (rule watchRule) accepts(result searchResult) bool {
	feed, words := rule.source()
	return !slices.ContainsFunc(rule.Not, func(word string) bool { return titleHas(result.Title, word) }) &&
		rule.fits(result.Size) == nil &&
		(result.Seeders == unknownSeeders || result.Seeders >= rule.Seeds) &&
		(feed == "" || titleWanted(result.Title, quotedFields(words)))
}

// wanted returns the results a rule accepts.
func (rule watchRule) wanted(results []searchResult) []searchResult {
	return slices.DeleteFunc(slices.Clone(results), func(result searchResult) bool { return !rule.accepts(result) })
}

// fits returns why a rule does not want a release of this size, or nil. A size
// of 0 is one that nobody says.
func (rule watchRule) fits(size uint64) error {
	switch {
	case size > 0 && size < rule.Min:
		return errUnwanted{fmt.Sprintf("its size, %s, is less than %s", formatBytes(size), formatBytes(rule.Min))}
	case rule.Max > 0 && size > rule.Max:
		return errUnwanted{fmt.Sprintf("its size, %s, is more than %s", formatBytes(size), formatBytes(rule.Max))}
	}
	return nil
}

// errUnwanted says why a release is not one its rule wants.
type errUnwanted struct{ why string }

func (e errUnwanted) Error() string { return e.why }

// watchFeeds checks every watch rule each feed interval until ctx ends.
func (a *application) watchFeeds(ctx context.Context) {
	if waitFor(ctx, min(firstFeedCheck, a.feedInterval)) {
		a.every(ctx, a.feedInterval, "the watch rules", a.checkWatches)
	}
}

// An answer is what a feed, or a search, gave.
type answer struct {
	results []searchResult
	err     error
}

// askSources returns what each rule's feed lists, or the indexer finds, by the
// rule's name. Rules that follow the same feed share one request: trackers do
// not like being asked the same over and over.
func (a *application) askSources(ctx context.Context, rules []watchRule) map[string]answer {
	bySource, byRule := make(map[string]answer), make(map[string]answer)
	for _, rule := range rules {
		feed, words := rule.source()
		asked := cmp.Or(feed, "search "+words)
		got, known := bySource[asked]
		if !known {
			got.results, got.err = a.releases(ctx, rule)
			if ctx.Err() != nil {
				return byRule // shutting down
			}
			bySource[asked] = got
			if got.err != nil {
				if line := a.watchErrors.line(fmt.Sprintf("watch %s: %s", rule.Name, got.err), a.clock()); line != "" {
					a.logger.Printf("[ERROR] %s", line)
				}
			}
		}
		byRule[rule.Name] = got
	}
	return byRule
}

// noteFailures keeps since when the feeds of rules, or the indexer, fail, and
// tells the chats of the rules once that is for watchSilence, and when they
// work again. Rules of one chat that share a feed share the message.
func (a *application) noteFailures(ctx context.Context, answers map[string]answer) {
	type place struct {
		chat   int64
		thread int
		source string
		works  bool
	}
	now := a.clock()
	var order []place
	rules, texts := make(map[place][]string), make(map[place]string)
	changed := false
	note := func(data *stateData) {
		for i := range data.Watch {
			rule := &data.Watch[i]
			got, asked := answers[rule.Name]
			if !asked {
				continue
			}
			at := place{rule.ChatID, rule.Thread, rule.sourceName(), got.err == nil}
			switch down := now.Sub(time.Unix(rule.Down, 0)); {
			case got.err == nil && rule.Down == 0:
				continue
			case got.err == nil:
				tell := rule.Told
				rule.Down, rule.Why, rule.Told, changed = 0, "", false, true
				if !tell {
					continue
				}
				texts[at] = fmt.Sprintf("✅ %s works again, after %s.", sentence(at.source), formatSpan(down))
			default:
				if rule.Down == 0 {
					rule.Down, down, changed = now.Unix(), 0, true
				}
				feed, _ := rule.source()
				rule.Why = strings.TrimPrefix(strings.TrimPrefix(got.err.Error(), hostOf(feed)+": "), "indexer: ")
				if rule.Told || down < watchSilence {
					continue
				}
				rule.Told, changed = true, true
				texts[at] = fmt.Sprintf("⚠️ %s has failed for %s: %s.", sentence(at.source), formatSpan(down), strings.TrimSuffix(rule.Why, "."))
			}
			if rules[at] == nil {
				order = append(order, at)
			}
			rules[at] = append(rules[at], rule.Name)
		}
	}
	a.state.change(note)
	if !changed {
		return
	}
	if err := a.state.update(func(*stateData) {}); err != nil {
		a.logger.Printf("[ERROR] saving which feeds fail: %s", err)
	}
	for _, at := range order {
		follow := " Until it works, nothing new comes for these watch rules: "
		if at.works {
			follow = " New releases come again for these watch rules: "
		}
		a.tell(ctx, now, notice{ChatID: at.chat, Thread: at.thread, Text: texts[at] + follow + strings.Join(rules[at], ", ")})
	}
}

// checkWatches adds new results for each rule, at most a few per check so a
// misbehaving indexer cannot flood rTorrent, and remembers them as seen.
func (a *application) checkWatches(ctx context.Context) {
	var rules []watchRule
	a.state.read(func(data *stateData) { rules = slices.Clone(data.Watch) })
	answers := a.askSources(ctx, rules)
	a.noteFailures(ctx, answers)
	for _, rule := range rules {
		got := answers[rule.Name]
		if got.err != nil || a.otherIndexer(rule, got.results) {
			continue
		}
		var fresh []searchResult
		listed := make(map[string]bool)
		for _, result := range got.results {
			if !listed[result.key()] && rule.accepts(result) && !rule.knows(result) {
				fresh = append(fresh, result)
			}
			for _, mark := range rule.marks(result) {
				listed[mark] = true
			}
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
		// Ones that failed before let new ones go first, and of several that
		// would do, the one with the most seeders is best.
		slices.SortStableFunc(fresh, func(x, y searchResult) int {
			return cmp.Or(cmp.Compare(rule.Tries[x.key()], rule.Tries[y.key()]), cmp.Compare(y.Seeders, x.Seeders))
		})
		tried := 0
		for _, result := range fresh[:min(len(fresh), maxWatchFetches)] {
			if rule.knows(result) {
				continue // the same was just added
			}
			found := a.watchFound(ruleCtx, rule, result, listed)
			if found.gaveUp != "" {
				a.logger.Print(found.gaveUp)
				tell(found.gaveUp)
			}
			if found.taken && rule.Once {
				if _, err := a.dropWatch(rule.Name); err != nil {
					a.logger.Printf("[ERROR] saving that watch %s is over: %s", rule.Name, err)
				}
				tell("Stopped watching " + rule.Name + ", which has found its release.")
				break
			}
			if ctx.Err() != nil {
				return
			}
			if found.taken {
				rule.Seen = append(slices.Clip(rule.Seen), rule.marks(result)...)
			}
			if !found.unwanted {
				tried++
			}
			if tried == maxWatchAddsPerCheck {
				break
			}
		}
	}
}

// otherIndexer has a search rule skip what the indexer has now when that is
// another one than before, as after -indexer-url changed: all it has would look
// new. It reports whether it did.
func (a *application) otherIndexer(rule watchRule, results []searchResult) bool {
	if feed, _ := rule.source(); feed != "" || rule.Indexer == a.indexer.place() {
		return false
	}
	// Rules from before 3.3.0 do not say which, and Prowlarr itself it was not.
	other := rule.Indexer != "" || a.indexer.prowlarr
	if err := a.state.update(func(data *stateData) {
		at := slices.IndexFunc(data.Watch, func(current watchRule) bool { return current.Name == rule.Name })
		if at < 0 {
			return
		}
		data.Watch[at].Indexer = a.indexer.place()
		if other {
			data.Watch[at].skip(results)
		}
	}); err != nil {
		a.logger.Printf("[ERROR] saving which indexer watch %s has seen: %s", rule.Name, err)
	}
	if other {
		a.logger.Printf("[INFO] watch %s: the indexer is another one now, so what it has already is skipped", rule.Name)
	}
	return other
}

// What became of a release that a rule found: rTorrent took it, or had it, the
// rule turned out not to want it, or it was given up, which gaveUp says.
type watchOutcome struct {
	taken, unwanted bool
	gaveUp          string
}

// watchFound adds a release a rule found. One that fails is tried again at the
// next checks, and given up after maxWatchTries.
func (a *application) watchFound(ctx context.Context, rule watchRule, result searchResult, listed map[string]bool) watchOutcome {
	key, label := result.key(), "watch "+rule.Name
	err := a.grab(ctx, rule.ChatID, label, result, rtapi.DotTorrentWithOptions{Dir: rule.Dir, Label: encodeLabel(rule.Label)}, rule.fits)
	if err != nil && ctx.Err() != nil {
		return watchOutcome{} // shutting down; the next start finds it again
	}
	loaded, unwanted := errors.As(err, new(alreadyLoaded)), errors.As(err, new(errUnwanted))
	tries := 0
	if saveErr := a.state.update(func(data *stateData) {
		at := slices.IndexFunc(data.Watch, func(other watchRule) bool { return other.Name == rule.Name })
		if at < 0 {
			return
		}
		current := &data.Watch[at]
		if err != nil && !loaded && !unwanted {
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
			marks := rule.marks(result)
			if err != nil && !loaded {
				marks = marks[:1] // another release of the same may do
			}
			current.Seen = keepSeen(append(slices.Clone(current.Seen), marks...), listed)
		}
		current.Tries = kept
		if err == nil {
			current.Added, current.Last = current.Added+1, a.clock().Unix()
		}
	}); saveErr != nil {
		a.logger.Printf("[ERROR] saving what %s has seen: %s", label, saveErr)
	}
	switch {
	case err == nil:
		return watchOutcome{taken: true}
	case loaded:
		a.logger.Printf("[INFO] %s: %s", label, err)
		return watchOutcome{taken: true}
	case unwanted:
		a.logger.Printf("[INFO] %s: %s is not one it wants: %s", label, result.Title, err)
		return watchOutcome{unwanted: true}
	case tries < maxWatchTries:
		a.logger.Printf("[WARN] %s: adding %s failed, try %d of %d: %s", label, result.Title, tries, maxWatchTries, redact(a.token, err.Error()))
		return watchOutcome{}
	}
	return watchOutcome{gaveUp: fmt.Sprintf("%s: gave up on %s after %d tries: %s", label, result.Title, tries, redact(a.token, plainError(err)))}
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
