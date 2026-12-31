package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// Retracking gives the trackers of torrents another address, as when a tracker
// moved to another domain, or gave its user another passkey: /retrack OLD NEW.
// rTorrent has no command for that; rtapi's ReplaceTrackers says what it takes.
//
// With a wrong address, torrents have no tracker, which private trackers hold
// against their users. So a running torrent tries the new address first, and
// the others follow only when the tracker there takes it.
//
// Addresses often have a passkey in them, so messages and the log only tell
// where trackers are.

const retrackUsage = "retrack: use /retrack OLD NEW when a tracker moved, or gave you another passkey. " +
	"OLD is its host, as /trackers shows it. NEW is its new host, as in /retrack tracker.old.org tracker.new.org, or its whole new address."

// maxFirstTries is how many torrents try a new address, while the tracker there
// says that it does not have them.
const maxFirstTries = 3

// A trackerChange says which addresses of trackers change, and to what.
type trackerChange struct {
	// from is where the trackers are whose addresses change: a host, with a
	// scheme or a port when only those with that do. to is where they are from
	// now on, likewise.
	from, to *url.URL
	// wholeFrom is the one address that changes, and wholeTo the one that takes
	// the place of any, when whole addresses were given.
	wholeFrom, wholeTo string
}

// A retracking is the question whether to change torrents' trackers.
type retracking struct {
	change *trackerChange
	hashes []string // the torrents it was asked about
	// refused says that the new tracker did not take the torrent that tried it,
	// so that the question is whether to change them anyway.
	refused bool
}

func parseTrackerChange(from, to string) (*trackerChange, error) {
	change := &trackerChange{}
	var err error
	if change.from, change.wholeFrom, err = parseTrackerPlace(from); err != nil {
		return nil, fmt.Errorf("OLD %w", err)
	}
	if change.to, change.wholeTo, err = parseTrackerPlace(to); err != nil {
		return nil, fmt.Errorf("NEW %w", err)
	}
	if change.to.Scheme == "udp" && change.to.Port() == "" {
		return nil, errors.New("NEW needs a port, as every udp:// address does")
	}
	return change, nil
}

// parseTrackerPlace reads where a tracker is: a host, which can have a scheme and
// a port, or a whole address, which it then also returns. The error does not
// quote what may have a passkey in it.
func parseTrackerPlace(text string) (place *url.URL, whole string, err error) {
	scheme, rest, hasScheme := strings.Cut(text, "://")
	if text = "//" + text; hasScheme {
		text = strings.ToLower(scheme) + "://" + rest
	}
	place, err = url.Parse(text)
	switch {
	case err != nil || place.Hostname() == "":
		return nil, "", errors.New("is neither a host, such as tracker.example.org, nor an address, such as https://tracker.example.org/announce")
	case hasScheme && !slices.Contains([]string{"http", "https", "udp"}, place.Scheme):
		return nil, "", errors.New("has to begin with http://, https://, or udp://, or with the host")
	case strings.Trim(place.Path, "/") == "" && place.RawQuery == "" && place.User == nil:
		return place, "", nil
	case !hasScheme:
		return nil, "", errors.New("is an address without the http://, https://, or udp:// that it begins with")
	}
	return place, text, nil
}

// changes reports whether a tracker's address is one that changes.
func (c *trackerChange) changes(address string) bool {
	if c.wholeFrom != "" {
		return address == c.wholeFrom
	}
	place := rtapi.Tracker{Address: address}.URL()
	return place != nil && strings.EqualFold(place.Hostname(), c.from.Hostname()) &&
		(c.from.Scheme == "" || c.from.Scheme == place.Scheme) && (c.from.Port() == "" || c.from.Port() == trackerPort(place))
}

// trackerPort is the port of a tracker's address, whether that names it or not.
func trackerPort(place *url.URL) string {
	return cmp.Or(place.Port(), map[string]string{"http": "80", "https": "443"}[place.Scheme])
}

// next returns the address to use instead of a tracker's, which is the same when
// it does not change. What follows the host stays as it is, to the letter.
func (c *trackerChange) next(address string) string {
	if !c.changes(address) {
		return address
	}
	if c.wholeTo != "" {
		return c.wholeTo
	}
	scheme, rest, _ := strings.Cut(address, "://")
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	host, path := rest[:end], rest[end:]
	user := host[:strings.LastIndexByte(host, '@')+1]
	port := ""
	if place := (rtapi.Tracker{Address: address}).URL(); c.to.Scheme == "" && c.to.Port() == "" && place.Port() != "" {
		port = ":" + place.Port()
	}
	return cmp.Or(c.to.Scheme, scheme) + "://" + user + c.to.Host + port + path
}

// A retrackPlan is which torrents a change of trackers is about.
type retrackPlan struct {
	change *trackerChange
	// torrents are those whose tracker changes, and alone those of them that
	// rTorrent announces to no other one.
	torrents rtapi.Torrents
	alone    map[*rtapi.Torrent]bool
	// early are magnet links whose details are still to come: once they are
	// there, rTorrent loads the torrent with the addresses the link had.
	early rtapi.Torrents
	// from is where the trackers are that change, and to where they are then.
	from, to []string
	// addresses is how many different addresses change, and same how many
	// torrents have the new one already.
	addresses, same int
	// others are the hosts of all trackers, and how many torrents each has.
	others map[string]int
}

// planRetrack finds the torrents that a change of trackers is about.
func (a *application) planRetrack(ctx context.Context, change *trackerChange) (*retrackPlan, error) {
	all, err := a.rtorrent.AllTrackersContext(ctx)
	if err != nil {
		return nil, err
	}
	torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: rtapi.FieldName | rtapi.FieldState})
	if err != nil {
		return nil, err
	}
	torrents.Sort(rtapi.ByName)
	plan := &retrackPlan{change: change, alone: make(map[*rtapi.Torrent]bool), others: make(map[string]int)}
	from, to, addresses := make(map[string]bool), make(map[string]bool), make(map[string]bool)
	for _, torrent := range torrents {
		changing, enabled, same := 0, 0, false
		hosts := make(map[string]bool)
		for _, tracker := range all[torrent.Hash] {
			place := tracker.URL()
			if !tracker.Enabled || place == nil || place.Hostname() == "" { // DHT has no host
				continue
			}
			enabled++
			hosts[place.Hostname()] = true
			next := change.next(tracker.Address)
			if next == tracker.Address {
				same = same || change.changes(tracker.Address)
				continue
			}
			changing++
			addresses[tracker.Address] = true
			from[trackerPlace(place)] = true
			to[trackerPlace(rtapi.Tracker{Address: next}.URL())] = true
		}
		for host := range hosts {
			plan.others[host]++
		}
		switch {
		case changing > 0 && strings.HasSuffix(torrent.Name, ".meta"):
			plan.early = append(plan.early, torrent)
		case changing > 0:
			plan.torrents = append(plan.torrents, torrent)
			plan.alone[torrent] = enabled == 1
		case same:
			plan.same++
		}
	}
	plan.from, plan.to, plan.addresses = slices.Sorted(maps.Keys(from)), slices.Sorted(maps.Keys(to)), len(addresses)
	return plan, nil
}

// trackerPlace is where a tracker is, without what may be secret.
func trackerPlace(place *url.URL) string {
	if place == nil {
		return "unknown"
	}
	return place.Scheme + "://" + place.Host
}

// where names where trackers are from now on.
func (p *retrackPlan) where() string { return strings.Join(p.to, " and ") }

// count names the torrents whose tracker changes, or says how many there are.
func (p *retrackPlan) count() string {
	if len(p.torrents) == 1 {
		return cutText(p.torrents[0].Name, maxCutName)
	}
	return plural(len(p.torrents), "torrent")
}

// names lists the torrents that count only counts.
func (p *retrackPlan) names() string {
	if len(p.torrents) == 1 {
		return ""
	}
	return namesOf(p.torrents)
}

// question asks whether to do what the plan says.
func (p *retrackPlan) question() string {
	var text strings.Builder
	if p.change.wholeTo == "" {
		fmt.Fprintf(&text, "Have %s use the tracker at %s instead of %s?", p.count(), p.where(), strings.Join(p.from, " and "))
	} else {
		fmt.Fprintf(&text, "Have %s use the address you gave, at %s, instead of the one at %s?", p.count(), p.where(), strings.Join(p.from, " and "))
	}
	text.WriteString(p.names())
	if p.change.wholeTo != "" && p.addresses > 1 {
		fmt.Fprintf(&text, "\n\n⚠️ They have %d different addresses there, and would all get the same one. That is wrong if each has a key of its own.", p.addresses)
	}
	if len(p.early) > 0 {
		text.WriteString("\n\nNot these magnet links, until rTorrent has their details:" + namesOf(p.early))
	}
	switch {
	case len(p.triers()) == 0:
		text.WriteString("\n\nNone of them can try it first, as none runs with only this tracker.")
	case len(p.torrents) == 1:
		text.WriteString("\n\nIt goes back to the old one if the tracker does not take it.")
	default:
		text.WriteString("\n\nOne of them tries it first. The others follow only if the tracker takes it.")
	}
	return cutText(text.String(), maxPageText)
}

// nothing says why there is nothing to change.
func (p *retrackPlan) nothing() string {
	host := p.change.from.Hostname()
	switch {
	case len(p.early) > 0:
		return "Only magnet links use it so far. Ask again once rTorrent has their details:" + namesOf(p.early)
	case p.same > 0:
		return fmt.Sprintf("Nothing to change: %s at %s already have that address.", plural(p.same, "torrent"), host)
	}
	text := "No torrent uses a tracker at " + host
	if p.change.wholeFrom != "" {
		text = "No torrent uses that address at " + host
	}
	alike := slices.DeleteFunc(slices.Sorted(maps.Keys(p.others)), func(other string) bool { return !sameDomain(other, host) })
	if len(alike) == 0 {
		return text + ". /trackers lists those there are."
	}
	text += ". Did you mean one of these?"
	for _, other := range alike[:min(len(alike), maxBulkNames)] {
		text += fmt.Sprintf("\n• %s: %s", other, plural(p.others[other], "torrent"))
	}
	return text
}

// sameDomain reports whether two hosts are of the same domain, as
// tracker.example.org and example.org are, going by the last two parts of their
// names.
func sameDomain(x, y string) bool {
	domain := func(host string) string {
		parts := strings.Split(strings.ToLower(host), ".")
		return strings.Join(parts[max(len(parts)-2, 0):], ".")
	}
	return domain(x) == domain(y)
}

// triers are the torrents that can try the new address, the best first: they run,
// and have no other tracker, which rTorrent might ask instead. One that the old
// tracker refused may be refused by the new one for the same reason.
func (p *retrackPlan) triers() rtapi.Torrents {
	able := filterTorrents(p.torrents, func(torrent *rtapi.Torrent) bool { return torrent.Active && p.alone[torrent] })
	rank := func(torrent *rtapi.Torrent) int {
		switch reason, refused := trackerRefusal(torrent.Message); {
		case !refused:
			return 0
		case !disowns(reason):
			return 1
		}
		return 2
	}
	slices.SortStableFunc(able, func(x, y *rtapi.Torrent) int { return cmp.Compare(rank(x), rank(y)) })
	return able
}

// retrackTorrents answers /retrack OLD NEW by asking whether to do it.
func (a *application) retrackTorrents(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) != 2 {
		a.send(ctx, chatID, retrackUsage)
		return
	}
	change, err := parseTrackerChange(arguments[0], arguments[1])
	if err != nil {
		a.send(ctx, chatID, "retrack: "+err.Error())
		return
	}
	plan, err := a.planRetrack(ctx, change)
	switch {
	case err != nil:
		a.send(ctx, chatID, "retrack: "+plainError(err))
	case len(plan.torrents) == 0:
		a.send(ctx, chatID, plan.nothing())
	default:
		a.sendScreen(ctx, chatID, plan.question(), retrackButtons("✅ Change", "Cancel"),
			&screen{retrack: &retracking{change: change, hashes: hashesOf(plan.torrents)}})
	}
}

func retrackButtons(yes, no string) *models.InlineKeyboardMarkup {
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{button(yes, "rt:go"), button(no, "rt:no")}}}
}

// pressRetrack answers the buttons under the question about changing trackers.
func (a *application) pressRetrack(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	switch {
	case scr.retrack == nil:
	case choice == "no":
		a.forget(key)
		a.editScreen(ctx, key, "No tracker was changed.", nil) // logs its own failure
		return "", false
	case choice == "go":
		return a.background(ctx, key, func(ctx context.Context) (string, *models.InlineKeyboardMarkup, *screen) {
			return a.retrack(ctx, key, scr.retrack)
		})
	}
	return "This button no longer applies.", true
}

// retrack changes the trackers of the torrents it was asked about, those that
// still use the old address, and returns what the message says then.
func (a *application) retrack(ctx context.Context, key screenKey, asked *retracking) (string, *models.InlineKeyboardMarkup, *screen) {
	done := func(text string) (string, *models.InlineKeyboardMarkup, *screen) {
		return cutText(text, maxPageText), nil, nil
	}
	plan, err := a.planRetrack(ctx, asked.change)
	if err != nil {
		return done("No tracker was changed: " + plainError(err))
	}
	if plan.torrents = bulkTargets(plan.torrents, asked.hashes); len(plan.torrents) == 0 {
		return done("No tracker was changed: none of those torrents uses the old address any more.")
	}
	const gone = "No tracker was changed: those torrents are gone."
	var tried *rtapi.Torrent
	if !asked.refused {
		var why string
		if tried, why, err = a.tryFirst(ctx, key, plan); err != nil {
			a.logger.Printf("[ERROR] retrack: %s", err)
			return done(why + plainError(err))
		}
		if len(plan.torrents) == 0 {
			return done(gone)
		}
		if why != "" {
			return cutText(why+"\n\nSo no tracker was changed. Look at the new address again, or change it anyway.", maxPageText),
				retrackButtons("Change anyway", "Leave it"), &screen{retrack: &retracking{asked.change, hashesOf(plan.torrents), true}}
		}
	}
	rules, err := a.followTracker(plan)
	if err != nil {
		a.logger.Printf("[ERROR] retrack: %s", err)
		return done(fmt.Sprintf("The other trackers were not changed, since rules that name the old one could not be saved: %s", err))
	}
	if rest := filterTorrents(plan.torrents, func(torrent *rtapi.Torrent) bool { return torrent != tried }); len(rest) > 0 {
		if tried != nil {
			a.editScreen(ctx, key, fmt.Sprintf("%s takes %s. Changing the others…", plan.where(), cutText(tried.Name, maxCutName)), nil)
		}
		if err := plan.withoutGone(a.changeTrackers(ctx, key, plan.change, rest)); err != nil {
			a.logger.Printf("[ERROR] retrack: %s", err)
			return done(mutationError("retrack", rest, err) + "\n\nOnce that is solved, the same command changes the rest.")
		}
		if len(plan.torrents) == 0 {
			return done(gone)
		}
	}
	return done(plan.report(tried, rules))
}

// withoutGone leaves out the torrents that, by the error of a change, rTorrent no
// longer has, and returns the error unless that is all that was wrong.
func (p *retrackPlan) withoutGone(err error) error {
	var batch *rtapi.BatchError
	if !errors.As(err, &batch) {
		return err
	}
	here := filterTorrents(p.torrents, func(torrent *rtapi.Torrent) bool { return !errors.Is(batch.Failed[torrent.Hash], rtapi.ErrNotFound) })
	gone := len(p.torrents) - len(here)
	if p.torrents = here; gone == len(batch.Failed) && len(batch.Unconfirmed) == 0 {
		return nil
	}
	return err
}

// changeTrackers changes the trackers of torrents, and has the message say how far
// that is: thousands take minutes.
func (a *application) changeTrackers(ctx context.Context, key screenKey, change *trackerChange, torrents rtapi.Torrents) error {
	var changed atomic.Int32
	defer a.keepTelling(ctx, key, nil, func() string {
		return fmt.Sprintf("Changing trackers: %d of %s…", min(int(changed.Load()), len(torrents)), plural(len(torrents), "torrent"))
	})()
	return a.rtorrent.ReplaceTrackersContext(ctx, func(address string) string {
		if change.changes(address) {
			changed.Add(1)
		}
		return change.next(address)
	}, torrents...)
}

// tryFirst has a torrent try the new address, and returns it, or nil when none
// can. why says what the tracker there has against it, or, with an error, what
// that led to.
func (a *application) tryFirst(ctx context.Context, key screenKey, plan *retrackPlan) (tried *rtapi.Torrent, why string, err error) {
	triers := plan.triers()
	refused := make(map[*rtapi.Torrent]string)
	for _, torrent := range triers[:min(len(triers), maxFirstTries)] {
		a.editScreen(ctx, key, fmt.Sprintf("Asking %s about %s first…", plan.where(), cutText(torrent.Name, maxCutName)), nil)
		answer, err := a.tryTracker(ctx, plan.change, torrent)
		if errors.Is(err, rtapi.ErrNotFound) {
			plan.torrents = filterTorrents(plan.torrents, func(other *rtapi.Torrent) bool { return other != torrent })
			continue
		}
		if err != nil {
			return nil, "No tracker was changed, except perhaps that of " + cutText(torrent.Name, maxCutName) + ": ", err
		}
		if answer == "" {
			return torrent, "", nil
		}
		refused[torrent] = answer
		if !disowns(answer) {
			break
		}
	}
	if len(refused) == 0 {
		return nil, "", nil
	}
	return nil, plan.where() + " does not take it:" + reasons(triers, refused), nil
}

// tryTracker has a torrent use the new address, and returns what is wrong with
// that, after which the torrent has its old address again, or "" when the
// tracker there takes it.
func (a *application) tryTracker(ctx context.Context, change *trackerChange, torrent *rtapi.Torrent) (answer string, err error) {
	before, err := a.rtorrent.GetTrackersContext(ctx, torrent.Hash)
	if err != nil {
		return "", err
	}
	old := make(map[string]string) // the address that each new one takes the place of
	known := make(map[string]rtapi.Tracker)
	for _, tracker := range before {
		known[tracker.Address] = tracker
		if tracker.Enabled && change.changes(tracker.Address) {
			old[change.next(tracker.Address)] = tracker.Address
		}
	}
	if err := a.rtorrent.ReplaceTrackersContext(ctx, change.next, torrent); err != nil {
		return "", err
	}
	if answer = a.askTracker(ctx, torrent, old, known); answer == "" {
		return "", nil
	}
	// Also when the bot is stopping.
	ctx, cancel := context.WithTimeout(toSay(context.WithoutCancel(ctx)), 10*time.Second)
	defer cancel()
	if err := a.rtorrent.ReplaceTrackersContext(ctx, func(address string) string { return cmp.Or(old[address], address) }, torrent); err != nil {
		return "", err
	}
	if err := a.rtorrent.AnnounceContext(ctx, torrent); err != nil {
		a.logger.Printf("[ERROR] retrack: announcing %s: %s", torrent.Name, err)
	}
	return answer, nil
}

// askTracker announces a torrent to its new trackers, those in fresh, and returns
// what is wrong, or "" when one takes it. before are the trackers it had, some of
// which may be the new ones, from an earlier try.
func (a *application) askTracker(ctx context.Context, torrent *rtapi.Torrent, fresh map[string]string, before map[string]rtapi.Tracker) string {
	patience := cmp.Or(a.trackerPatience, time.Minute)
	asking, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	if err := a.rtorrent.AnnounceContext(asking, torrent); err != nil {
		return plainError(err)
	}
	for pause := patience / 100; waitFor(asking, pause); pause = min(2*pause, patience/20) {
		trackers, err := a.rtorrent.GetTrackersContext(asking, torrent.Hash)
		if errors.Is(err, rtapi.ErrNotFound) {
			return plainError(err)
		}
		if err != nil {
			continue // until time is up
		}
		for _, tracker := range trackers {
			was := before[tracker.Address]
			switch {
			case fresh[tracker.Address] == "": // the old one may still answer
			case tracker.Answered > was.Answered:
				return ""
			case tracker.Failed > was.Failed:
				return a.trackerAnswer(ctx, torrent.Hash)
			}
		}
	}
	return "no answer within " + formatSpan(patience)
}

// trackerAnswer is what a tracker said about a torrent it did not take, or why it
// could not be asked.
func (a *application) trackerAnswer(ctx context.Context, hash string) string {
	torrent, err := a.rtorrent.GetTorrentContext(ctx, hash)
	if err != nil {
		return plainError(err)
	}
	if reason, ok := trackerRefusal(torrent.Message); ok {
		return cutText(reason, maxCutMessage)
	}
	text, _ := strings.CutPrefix(torrent.Message, "Tracker: [")
	return cutText(cmp.Or(strings.TrimSuffix(text, "]"), "it does not say why"), maxCutMessage)
}

// trackerTerm is a filter's term about trackers, up to its end.
var trackerTerm = regexp.MustCompile(`(?i)(?:^|\s)-?tracker:\S+`)

// renameTracker returns a rule's filter so that terms that find a tracker by its
// old host also find it by the new one.
func renameTracker(filter, from, to string) string {
	return trackerTerm.ReplaceAllStringFunc(filter, func(term string) string {
		_, hosts, _ := strings.Cut(strings.ToLower(strings.ReplaceAll(term, `"`, "")), ":")
		finds := func(host string) bool {
			return slices.ContainsFunc(strings.Split(hosts, "|"), func(part string) bool { return strings.Contains(strings.ToLower(host), part) })
		}
		if finds(from) && !finds(to) {
			return term + "|" + to
		}
		return term
	})
}

// followTracker has rules that name the old tracker name the new one too, and
// returns their names. A rule that removes torrents, but -tracker:old.org, would
// remove those of that tracker otherwise.
func (a *application) followTracker(plan *retrackPlan) ([]string, error) {
	renamed := func(rule torrentRule) string {
		return renameTracker(rule.Filter, plan.change.from.Hostname(), plan.change.to.Hostname())
	}
	var names []string
	a.state.read(func(data *stateData) {
		for _, rule := range data.Rules {
			if renamed(rule) != rule.Filter {
				names = append(names, rule.Name)
			}
		}
	})
	if len(names) == 0 {
		return nil, nil
	}
	return names, a.state.update(func(data *stateData) {
		data.Rules = slices.Clone(data.Rules)
		for i, rule := range data.Rules {
			data.Rules[i].Filter = renamed(rule)
		}
	})
}

// report says what was done.
func (p *retrackPlan) report(tried *rtapi.Torrent, rules []string) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Changed the tracker of %s to %s.%s", p.count(), p.where(), p.names())
	switch {
	case tried == nil:
		text.WriteString("\n\nrTorrent asks it when each is next due, mostly within the hour. /errors shows any that it refuses.")
	case len(p.torrents) == 1:
		text.WriteString("\n\nThe tracker takes it.")
	default:
		fmt.Fprintf(&text, "\n\nThe tracker takes %s. rTorrent asks it about each of the others when that is next due, mostly within the hour. /errors shows any that it refuses.",
			cutText(tried.Name, maxCutName))
	}
	if len(rules) > 0 {
		fmt.Fprintf(&text, "\n\nRules that name the old tracker name %s as well now: %s", p.change.to.Hostname(), strings.Join(rules, ", "))
	}
	if p.change.wholeTo == "" && len(p.from) == 1 && len(p.to) == 1 {
		fmt.Fprintf(&text, "\n\nTo go back: /retrack %s %s", p.to[0], p.from[0])
	}
	return text.String()
}
