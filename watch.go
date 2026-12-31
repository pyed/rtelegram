package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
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
	// Paused has the rule do nothing until it is resumed.
	Paused bool `json:"paused,omitempty"`
}

const watchUsage = "watch: use watch, watch add NAME QUERY, watch edit NAME CHANGES, or watch del NAME. QUERY is what to " +
	"search the indexer for, or the address of an RSS feed and words its releases must have. After it, add can take " +
	"l=LABEL, d=DIR, not=WORD|WORD, min=SIZE, max=SIZE, seeds=N, once=episode, and once. CHANGES are other words, " +
	"another address, or options, of which one set to - goes"

// unset is what an option is set to for a rule to have it no more.
const unset = "-"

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

// watch answers /watch: the rules, add NAME QUERY [OPTIONS], edit NAME CHANGES,
// or del NAME.
func (a *application) watch(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) == 0 {
		text, keyboard, scr := a.renderWatches()
		if keyboard == nil {
			a.send(ctx, chatID, text)
			return
		}
		a.sendScreen(ctx, chatID, text, keyboard, scr)
		return
	}
	switch action := strings.ToLower(arguments[0]); action {
	case "add", "edit":
		if len(arguments) < 3 {
			a.send(ctx, chatID, watchUsage)
			return
		}
		a.setWatch(ctx, chatID, arguments[1], arguments[2:], action == "edit")
	case "del", "rm", "remove":
		if len(arguments) != 2 {
			a.send(ctx, chatID, watchUsage)
			return
		}
		rule, found, err := a.dropWatch(arguments[1])
		switch {
		case err != nil:
			a.send(ctx, chatID, "watch: "+plainError(err))
		case !found:
			a.send(ctx, chatID, "watch: "+noWatch(arguments[1]).Error())
		default:
			text, keyboard, scr := droppedWatch(rule)
			a.sendScreen(ctx, chatID, text, keyboard, scr)
		}
	default:
		a.send(ctx, chatID, watchUsage)
	}
}

func watchIndex(rules []watchRule, name string) int {
	return slices.IndexFunc(rules, func(rule watchRule) bool { return strings.EqualFold(rule.Name, name) })
}

func (a *application) findWatch(name string) (rule watchRule, found bool) {
	a.state.read(func(data *stateData) {
		if at := watchIndex(data.Watch, name); at >= 0 {
			rule, found = data.Watch[at], true
		}
	})
	return rule, found
}

func noWatch(name string) error { return errors.New("no rule named " + name) }

// dropWatch removes the rule called name, and returns it.
func (a *application) dropWatch(name string) (rule watchRule, found bool, err error) {
	err = a.state.update(func(data *stateData) {
		if at := watchIndex(data.Watch, name); at >= 0 {
			rule, found = data.Watch[at], true
			data.Watch = slices.Delete(slices.Clone(data.Watch), at, at+1)
		}
	})
	return rule, found, err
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

// parseWatch reads a new rule's query and options.
func parseWatch(name string, terms []string) (watchRule, error) {
	if strings.Contains(name, "://") {
		// Names are shown, and the address of a feed is not.
		return watchRule{}, errors.New("give the rule a name first: watch add NAME https://… WORDS")
	}
	return watchRule{Name: name}.with(terms)
}

// with returns the rule with what terms say of it: a feed's address, words to
// look for, and options. What they leave out stays as it is.
func (rule watchRule) with(terms []string) (watchRule, error) {
	words, directory, label := addOptions(terms)
	for _, option := range []struct {
		value string
		field *string
	}{{directory, &rule.Dir}, {label, &rule.Label}} {
		switch option.value {
		case "":
		case unset:
			*option.field = ""
		default:
			*option.field = option.value
		}
	}
	feed, known := rule.source()
	var query, not []string
	address, exclude := "", false
	for _, word := range words {
		option, value, given := strings.Cut(word, "=")
		if !given {
			option = "" // a word such as max, as in Mad Max
		}
		amount := value
		if value == unset {
			amount = "0"
		}
		var err error
		switch strings.ToLower(option) {
		case "not":
			not, exclude = append(not, strings.FieldsFunc(value, func(r rune) bool { return r == '|' || r == ',' })...), true
		case "min":
			rule.Min, err = parseSize(amount)
		case "max":
			rule.Max, err = parseSize(amount)
		case "seeds":
			if rule.Seeds, err = strconv.Atoi(amount); err != nil || rule.Seeds < 0 {
				err = errors.New("give a number of seeders")
			}
		case "once":
			switch {
			case value == unset:
				rule.Once, rule.Episodes = false, false
			case strings.HasPrefix(strings.ToLower(value), "episode"):
				rule.Episodes = true
			default:
				err = errors.New("say once=episode, or once at the end")
			}
		default:
			// Phones write the first letter of what is pasted in capitals.
			scheme, rest, _ := strings.Cut(word, "://")
			pasted := strings.ToLower(scheme) + "://" + rest
			switch {
			case !isFeedAddress(pasted):
				query = append(query, word)
			case address != "":
				return rule, errors.New("a rule follows one feed; add a rule for each")
			default:
				if parsed, err := url.Parse(pasted); err != nil || parsed.Host == "" || strings.ContainsAny(pasted, " \t\n") {
					return rule, errors.New("that is not the address of a feed")
				}
				address = pasted
			}
		}
		if err != nil {
			return rule, fmt.Errorf("%s: %w", word, err)
		}
	}
	if exclude {
		rule.Not = slices.DeleteFunc(not, func(word string) bool { return word == unset })
	}
	// once is an option after the query, and a word within it.
	if last := len(query) - 1; last >= 0 && strings.EqualFold(query[last], "once") {
		rule.Once, query = true, query[:last]
	}
	if feed = cmp.Or(address, feed); feed != "" {
		query = feedWords(query)
	}
	rule.Query = strings.TrimSpace(feed + " " + cmp.Or(strings.Join(query, " "), known))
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
		return readFeed(ctx, a.network, feed)
	case a.indexer == nil:
		return nil, errNoIndexer
	}
	return a.indexer.search(ctx, words)
}

var errNoIndexer = errors.New("no indexer is configured; set -indexer-url and RT_INDEXER_KEY")

// setWatch creates a rule, or changes one. The releases there are now are
// marked seen, so only ones that appear later are added.
func (a *application) setWatch(ctx context.Context, chatID int64, name string, terms []string, change bool) {
	old, known := a.findWatch(name)
	var rule watchRule
	var err error
	switch {
	case change && !known:
		err = noWatch(name)
	case change:
		rule, err = old.with(terms)
	default:
		if rule, err = parseWatch(name, terms); err == nil && known {
			err = watchExists(name)
		}
		rule.ChatID = chatID
		rule.Thread, _ = ctx.Value(messageThreadIDKey{}).(int)
	}
	if err == nil {
		rule.Dir, err = a.downloadDirectory(ctx, rule.Dir)
	}
	if err != nil {
		a.send(ctx, chatID, "watch: "+plainError(err))
		return
	}
	var results []searchResult
	asked := !change || !rule.findsAs(old)
	if asked {
		results, err = a.releases(ctx, rule)
		if errors.Is(err, errNoIndexer) {
			a.send(ctx, chatID, "watch: "+err.Error()+", or give the address of a feed: watch add NAME https://… WORDS")
			return
		}
		if err == nil {
			err = rule.try(ctx, a.network, results)
		}
		if err != nil {
			a.send(ctx, chatID, "watch: "+plainError(err))
			return
		}
		rule.Indexer = ""
		if feed, _ := rule.source(); feed == "" {
			rule.Indexer = a.indexer.place()
		}
		rule.Down, rule.Why, rule.Told = 0, "", false
	}
	wanted := slices.DeleteFunc(rule.wanted(results), rule.knows)
	err = nil
	saveErr := a.state.update(func(data *stateData) {
		at := watchIndex(data.Watch, name)
		switch {
		case !change && at >= 0:
			err = watchExists(name)
		case !change:
			rule.skip(results)
			data.Watch = append(data.Watch, rule)
		case at < 0:
			err = noWatch(name)
		default:
			// A check may have gone on meanwhile.
			current := data.Watch[at]
			rule.Seen, rule.Tries, rule.Added, rule.Last = current.Seen, current.Tries, current.Added, current.Last
			rule.skip(results)
			data.Watch[at] = rule
		}
	})
	if err = cmp.Or(err, saveErr); err != nil {
		a.send(ctx, chatID, "watch: "+plainError(err))
		return
	}
	text := map[bool]string{false: "Watching ", true: "Changed "}[change] + cutText(rule.Name+": "+rule.what()+rule.options(), maxCutRule) + ". "
	if rule.Paused {
		text += "It is paused. "
	}
	switch {
	case !asked:
	case len(results) == 0:
		text += "There are no releases now; new ones are added as they appear."
	case len(wanted) == 0 && change:
		text += fmt.Sprintf("Of the %s there now, none is one that it newly looks for.", plural(len(results), "release"))
	case len(wanted) == 0:
		text += fmt.Sprintf("Of the %s there now, none is one it looks for; new ones that are will be added as they appear.", plural(len(results), "release"))
	default:
		// Seeing what the rule finds tells whether its words are right.
		text += fmt.Sprintf("New releases are added as they appear. What there is now is skipped: %d of %s would do. Tap one to add it anyway.",
			len(wanted), plural(len(results), "release"))
		a.sendFound(ctx, chatID, rule, text, wanted[:min(len(wanted), maxFindResults)], "")
		return
	}
	a.send(ctx, chatID, strings.TrimSpace(text))
}

func watchExists(name string) error {
	return fmt.Errorf("a rule named %s already exists; watch edit %s changes it", name, name)
}

// findsAs reports whether a rule looks for just what another does.
func (rule watchRule) findsAs(other watchRule) bool {
	return rule.Query == other.Query && slices.Equal(rule.Not, other.Not) && rule.Min == other.Min && rule.Max == other.Max &&
		rule.Seeds == other.Seeds && rule.Episodes == other.Episodes
}

// try returns why the releases of a rule's feed cannot be added, going by one
// of them: trackers also have feeds for people, whose links lead to web pages.
func (rule watchRule) try(ctx context.Context, network http.RoundTripper, results []searchResult) error {
	feed, _ := rule.source()
	if feed == "" || len(results) == 0 {
		return nil
	}
	one := results[0]
	if wanted := rule.wanted(results); len(wanted) > 0 {
		one = wanted[0]
	}
	magnet, data, err := one.fetch(ctx, network)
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

// accepts reports whether a rule wants a result.
func (rule watchRule) accepts(result searchResult) bool { return rule.refuses(result) == nil }

// errOtherRelease says that a release has not the words its rule looks for.
var errOtherRelease = errors.New("its title has not the words")

// refuses returns why a rule does not want a result, or nil. A size or a number
// of seeders that nobody says is not held against it: it cannot be judged by
// them.
func (rule watchRule) refuses(result searchResult) error {
	if feed, words := rule.source(); feed != "" && !titleWanted(result.Title, quotedFields(words)) {
		return errOtherRelease
	}
	for _, word := range rule.Not {
		if titleHas(result.Title, word) {
			return errUnwanted{"it has " + word}
		}
	}
	if err := rule.fits(result.Size); err != nil {
		return err
	}
	if result.Seeders != unknownSeeders && result.Seeders < rule.Seeds {
		return errUnwanted{"it has " + plural(result.Seeders, "seeder")}
	}
	return nil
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
	rules = slices.DeleteFunc(rules, func(rule watchRule) bool { return rule.Paused })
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
			if ctx.Err() == nil {
				a.logger.Printf("[ERROR] watch %s: %s found, but rTorrent is not answering: %s", rule.Name, plural(len(fresh), "release"), err)
			}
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
				if _, _, err := a.dropWatch(rule.Name); err != nil {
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
