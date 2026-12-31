package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// /doctor looks at what the bot depends on, and says what is wrong and what to
// do about it. Much of what goes wrong is quiet: a socket the bot may not use,
// a port peers cannot reach, data that is elsewhere than rTorrent says, a clock
// that is off, an rTorrent that forgets its torrents. It only looks, and
// changes nothing. rtelegram -doctor does the same from the command line, for a
// bot that does not get as far as answering.

const (
	// slowAnswer is how long rTorrent may take to say its version, which costs
	// it nothing.
	slowAnswer = time.Second
	// maxClockError is how far apart two clocks may be.
	maxClockError = time.Minute
	// enoughPeers is how many peers rTorrent must be connected to before it is
	// telling that it made all of the connections.
	enoughPeers = 10
	// dataSample is how many torrents /doctor looks for the data of.
	dataSample = 30
	// examineTimeout bounds how long it waits for rTorrent, and the indexer, to
	// say anything at all.
	examineTimeout = 15 * time.Second
)

// How /doctor rates what it finds.
const (
	wrong    = "❌"
	doubtful = "⚠️"
	fine     = "✅"
	neutral  = "ℹ️" // it is off, or there is nothing to go by
)

// A finding is something /doctor looked at.
type finding struct {
	rating, text string
}

// A checkup is what /doctor found.
type checkup []finding

func (c *checkup) note(rating, format string, args ...any) {
	*c = append(*c, finding{rating, fmt.Sprintf(format, args...)})
}

// report renders what was found: first what is wrong, then what is doubtful,
// and then the rest.
func (c checkup) report() string {
	var problems, rest []string
	for _, rating := range []string{wrong, doubtful, ""} {
		for _, found := range c {
			switch line := found.rating + " " + found.text; {
			case found.rating == rating:
				problems = append(problems, line)
			case rating == "" && found.rating != wrong && found.rating != doubtful:
				rest = append(rest, line)
			}
		}
	}
	if len(problems) == 0 {
		return "🩺 Everything looks fine.\n\n" + strings.Join(rest, "\n")
	}
	return strings.TrimSpace(fmt.Sprintf("🩺 %s to look at:\n\n%s\n\n%s", plural(len(problems), "thing"), strings.Join(problems, "\n\n"), strings.Join(rest, "\n")))
}

// failed reports whether something is wrong, and not just worth a look.
func (c checkup) failed() bool {
	return slices.ContainsFunc(c, func(found finding) bool { return found.rating == wrong })
}

var doctorKeyboard = &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{button("🔄 Check again", "dr")}}}

// doctor answers /doctor.
func (a *application) doctor(ctx context.Context, chatID int64) {
	a.sendScreen(ctx, chatID, a.examine(ctx).report(), doctorKeyboard, nil)
}

// pressDoctor looks again, for the button under what /doctor found.
func (a *application) pressDoctor(ctx context.Context, key screenKey) (string, bool) {
	if err := a.editScreen(ctx, key, a.examine(ctx).report(), doctorKeyboard); err != nil {
		return plainError(err), true
	}
	return "Checked", false
}

// runDoctor does the work of -doctor: it writes what it finds to stdout, and
// fails when something is wrong.
func (a *application) runDoctor(ctx context.Context, cfg config, stdout io.Writer) error {
	var found checkup
	switch name, err := a.identify(ctx); {
	case err == nil:
		found.note(fine, "Telegram knows the bot as @%s", name)
	case tokenRefused(err):
		found.note(wrong, "Telegram refuses the token: %s. @BotFather has the right one, under /mybots", err)
	default:
		found.note(wrong, "Telegram is not answering: %s", err)
	}
	if a.masters.setup() {
		found.note(doubtful, "The only master is %d, a placeholder. Run the bot, send it a private message to learn your user ID, and set -masters to that", setupMaster)
	}
	quick, cancel := context.WithTimeout(ctx, examineTimeout)
	root, why, _ := chooseDataRoot(quick, cfg, a.rtorrent)
	cancel()
	a.setDataRoot(root, why)
	found = append(found, a.examine(ctx)...)
	fmt.Fprintln(stdout, found.report())
	if found.failed() {
		return errors.New("something is wrong, as said above")
	}
	return nil
}

// examine looks at everything.
func (a *application) examine(ctx context.Context) checkup {
	var found checkup
	if a.examineRTorrent(ctx, &found) {
		a.examineTorrents(ctx, &found)
		a.examineData(ctx, &found)
	}
	a.examineLinks(ctx, &found)
	a.examineIndexer(ctx, &found)
	a.examineWatches(&found)
	a.examineSelf(ctx, &found)
	for _, warning := range a.warnings {
		found.note(doubtful, "%s", sentence(warning))
	}
	return found
}

// sentence is text with a capital at its start, unless that is rTorrent.
func sentence(text string) string {
	if text == "" || strings.HasPrefix(text, "rTorrent") {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// examineRTorrent looks at rTorrent itself, and reports whether it answers.
func (a *application) examineRTorrent(ctx context.Context, found *checkup) bool {
	quick, cancel := context.WithTimeout(ctx, examineTimeout)
	defer cancel()
	began := time.Now()
	rtorrentVersion, err := a.rtorrent.GetVersionContext(quick)
	took := time.Since(began)
	var stats *rtapi.Stats
	if err == nil {
		stats, err = a.rtorrent.StatsContext(ctx)
	}
	now := a.clock()
	loaded := 0
	if err == nil {
		loaded, err = a.rtorrent.CountContext(ctx)
	}
	if err != nil {
		text := plainError(err)
		if !strings.HasPrefix(text, "rTorrent ") {
			text = "rTorrent does not answer as it should: " + text
		}
		found.note(wrong, "%s", strings.TrimSpace(text+". "+outageHint(err)))
		return false
	}
	*found = append(*found, answering(rtorrentVersion, loaded, took))
	if faults := knownFaults(rtorrentVersion); faults != "" {
		found.note(doubtful, "%s", faults)
	}
	if stats.Session == "" {
		found.note(wrong, "rTorrent has no session directory, so it forgets its torrents when it stops. Give it one in rtorrent.rc: session.path.set = /path/to/a/folder")
	} else {
		found.note(fine, "It keeps its torrents across restarts, in %s", path.Clean(stats.Session))
	}
	if ahead := stats.Time.Sub(now); ahead.Abs() > maxClockError {
		found.note(doubtful, "rTorrent's clock is %s this machine's, and the ages of torrents are off by as much", clockDifference(ahead))
	}
	if peers, err := a.rtorrent.ConnectionsContext(ctx); err == nil {
		*found = append(*found, reachable(stats.Port, peers))
	}
	if free, err := a.freeSpace(ctx, nil); err == nil {
		if free < a.lowDisk {
			found.note(doubtful, "Only %s is free where rTorrent saves data", formatBytes(free))
		} else {
			found.note(fine, "%s is free where rTorrent saves data", formatBytes(free))
		}
	}
	return true
}

// answering says how fast rTorrent answers.
func answering(rtorrentVersion string, loaded int, took time.Duration) finding {
	rating, text := fine, "rTorrent %s, with %s loaded, answers in %s"
	if took >= slowAnswer {
		rating, text = doubtful, "rTorrent %s, with %s loaded, took %s to answer. It is busy, as while it checks data, or waits for a slow disk"
	}
	return finding{rating, fmt.Sprintf(text, rtorrentVersion, plural(loaded, "torrent"), formatTook(took))}
}

// knownFaults says what is known to go wrong with an rTorrent of this version, as
// GetVersion gives it, or nothing.
func knownFaults(rtorrentVersion string) string {
	const crash = "crash when a torrent is removed, or starts again, while its tracker is told that it stopped. "
	switch {
	case canFreeze(rtorrentVersion):
		return "This version of rTorrent can freeze when a tracker answers, and then does nothing until it is restarted. It can also " + crash + "rTorrent 0.16.19 fixed both"
	case early016(rtorrentVersion, 19):
		// As another thread takes back an announcement that it just sends.
		return "This version of rTorrent can " + crash + "The bot takes care, but other programs may not. rTorrent 0.16.19 fixed it"
	}
	return ""
}

// canFreeze reports whether an rTorrent of this version can stop for good, as
// two of its threads wait for each other when a tracker answers just as another
// is told something.
func canFreeze(rtorrentVersion string) bool {
	return early016(rtorrentVersion, 13)
}

// early016 reports whether libtorrent, whose version comes second, is 0.16.0 or
// newer, and older than the release of 0.16 that fixed something.
func early016(rtorrentVersion string, fixed int) bool {
	_, library, _ := strings.Cut(rtorrentVersion, "/")
	var release int
	_, err := fmt.Sscanf(library, "0.16.%d", &release)
	return err == nil && release < fixed
}

// reachable says whether peers can connect to rTorrent, which only a port that
// is open to them allows, going by those that did.
func reachable(port string, peers rtapi.Connections) finding {
	switch {
	case port == "0":
		return finding{doubtful, "rTorrent does not listen for peers, so none can connect to it: see network.port_range in rtorrent.rc, which newer versions call network.listen.port.range"}
	case peers.Incoming > 0:
		return finding{fine, fmt.Sprintf("Peers can reach rTorrent on port %s: %d of %d connected to it themselves", port, peers.Incoming, peers.Incoming+peers.Outgoing)}
	case peers.Outgoing >= enoughPeers:
		return finding{doubtful, fmt.Sprintf("Port %s seems closed to peers: rTorrent connected to %d, and none to it. Forward it in the router, for TCP and UDP, and publish it if rTorrent runs in a container", port, peers.Outgoing)}
	}
	return finding{neutral, fmt.Sprintf("Whether peers can reach rTorrent on port %s shows once more are connected", port)}
}

// windowsRefused is Windows' error for an address where nothing listens, whose
// number no error has elsewhere.
const windowsRefused = syscall.Errno(10061)

// outageHint says what to do when rTorrent does not answer, as far as err
// tells.
func outageHint(err error) string {
	var web *rtapi.HTTPError
	var name *net.DNSError
	switch {
	case errors.As(err, &web):
		switch web.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "Check the user name and password in -url."
		case http.StatusNotFound:
			return "Check the path in -url, which often is /RPC2."
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return "The web server is there, and rTorrent behind it is not: is it running?"
		}
	case errors.As(err, &name):
		return "Is that the right name? In Docker, it is that of rTorrent's container, and the two need a network in common."
	case errors.Is(err, fs.ErrNotExist):
		return "Its socket is not there: is rTorrent running, and is -url the path that network.scgi.open_local in rtorrent.rc has? A container needs the folder the socket is in."
	case errors.Is(err, fs.ErrPermission):
		return "The bot may not use rTorrent's socket: run it as the user rTorrent runs as."
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, windowsRefused):
		return "Nothing listens there: is rTorrent running? In a container, localhost is the container itself."
	case errors.Is(err, context.DeadlineExceeded):
		return "It may be busy, as while it starts or checks data, or a firewall is in the way."
	}
	return ""
}

// examineTorrents looks for torrents that need someone.
func (a *application) examineTorrents(ctx context.Context, found *checkup) {
	damaged := 0
	a.state.read(func(data *stateData) { damaged = len(data.Damaged) })
	if damaged > 0 {
		found.note(wrong, "The data of %s is damaged: see /scrub", plural(damaged, "torrent"))
	}
	errored, err := a.torrentsIn(ctx, "error", errorFields)
	if err != nil {
		found.note(doubtful, "The torrents with errors could not be listed: %s", plainError(err))
		return
	}
	if len(errored) == 0 {
		found.note(fine, "No torrent has an error")
		return
	}
	missing, halted, deleted, others := 0, 0, 0, 0
	for _, torrent := range errored {
		_, own := errorText(torrent)
		switch {
		case dataMissing(torrent):
			missing++
		case own:
			halted++
		case unregistered(torrent):
			deleted++
		default:
			others++
		}
	}
	if missing > 0 {
		found.note(wrong, "The data of %s is missing: is its disk mounted? See /errors", plural(missing, "torrent"))
	}
	if halted > 0 {
		found.note(wrong, "rTorrent has trouble with %s: see /errors", plural(halted, "torrent"))
	}
	if deleted > 0 {
		found.note(doubtful, "Trackers deleted %s: see /unregistered", plural(deleted, "torrent"))
	}
	if others > 0 {
		found.note(doubtful, "Trackers have errors for %s: see /errors", plural(others, "torrent"))
	}
}

// examineData looks whether the data of some torrents is where rTorrent says,
// as this machine sees it, and whether the bot may read and delete it.
func (a *application) examineData(ctx context.Context, found *checkup) {
	a.dataRootMu.RLock()
	root, why := a.dataRoot, a.dataRootWhy
	a.dataRootMu.RUnlock()
	if root == "" {
		*found = append(*found, why)
		return
	}
	torrents, err := a.someWithData(ctx)
	if err != nil {
		found.note(doubtful, "The torrents' data could not be looked for: %s", plainError(err))
		return
	}
	directory, err := os.OpenRoot(root)
	if err != nil {
		found.note(wrong, "/get, /scrub, and deldata work beneath %s, which cannot be opened: %s", root, reason(err))
		return
	}
	defer directory.Close()
	if len(torrents) == 0 {
		found.note(neutral, "/get, /scrub, and deldata work beneath %s. Whether the data is there shows once a torrent has some", root)
		return
	}

	var outside, gone, closed []string // the data of those that is no use here
	locked := make(map[string]string)  // why the bot may not delete in folders
	for _, torrent := range torrents {
		local := a.dataPath(torrent)
		relative, err := containedRelative(root, local)
		if err != nil {
			outside = append(outside, filepath.ToSlash(dataPath(torrent)))
			continue
		}
		file, err := directory.Open(relative)
		if errors.Is(err, fs.ErrPermission) {
			closed = append(closed, local)
			continue
		}
		if err != nil {
			gone = append(gone, local)
			continue
		}
		file.Close()
		if err := mayChange(filepath.Dir(local)); err != nil {
			locked[filepath.Dir(local)] = reason(err)
		}
	}
	rating := doubtful
	if len(outside)+len(gone)+len(closed) == len(torrents) {
		rating = wrong // none is of use
	}
	of := func(some []string) string {
		return fmt.Sprintf("%d of the %s looked at", len(some), plural(len(torrents), "torrent"))
	}
	if len(outside) > 0 {
		found.note(rating, "/get, /scrub, and deldata work beneath %s, and the data of %s is elsewhere, such as %s. "+
			"Set -data-root to a folder that has all of it, and -path-map if this machine has it under another path", root, of(outside), outside[0])
	}
	if len(gone) > 0 {
		found.note(rating, "The data of %s is not there, such as %s. Is its disk mounted? If this machine has it under another path, set -path-map", of(gone), gone[0])
	}
	if len(closed) > 0 {
		found.note(rating, "The bot may not read the data of %s, such as %s. Run it as the user rTorrent runs as", of(closed), closed[0])
	}
	if len(outside)+len(gone)+len(closed) == 0 {
		found.note(fine, "The data of the %s looked at is there, beneath %s", plural(len(torrents), "torrent"), root)
	}
	if len(locked) > 0 {
		folder := slices.Min(slices.Collect(maps.Keys(locked)))
		found.note(doubtful, "deldata cannot delete in %s (%s). Run the bot as the user rTorrent runs as, and if it runs in a container, mount the data writable", folder, locked[folder])
	}
}

// someWithData returns up to dataSample torrents, from all over the list,
// without those that have no data, are being checked, or keep it where rTorrent
// has not said.
func (a *application) someWithData(ctx context.Context) (rtapi.Torrents, error) {
	hashes, err := a.rtorrent.HashesContext(ctx)
	if err != nil {
		return nil, err
	}
	step := max(1, (len(hashes)+dataSample-1)/dataSample)
	var some []string
	for i := 0; i < len(hashes); i += step {
		some = append(some, hashes[i])
	}
	torrents, err := a.rtorrent.GetTorrentsContext(ctx, some...)
	return filterTorrents(torrents, func(torrent *rtapi.Torrent) bool {
		return torrent.Completed > 0 && torrent.State != rtapi.Hashing && !dataMissing(torrent) && dataPath(torrent) != ""
	}), err
}

// examineIndexer looks whether the indexer answers, and takes the key.
func (a *application) examineIndexer(ctx context.Context, found *checkup) {
	if a.indexer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, examineTimeout)
	defer cancel()
	began := time.Now()
	if err := a.indexer.check(ctx); err != nil {
		found.note(wrong, "/find and /watch do not work: %s", err)
		return
	}
	found.note(fine, "The indexer answers in %s", formatTook(time.Since(began)))
}

// examineWatches looks at how the last check for new releases went. The indexer
// is looked at by itself.
func (a *application) examineWatches(found *checkup) {
	var rules []watchRule
	a.state.read(func(data *stateData) { rules = slices.Clone(data.Watch) })
	rules = slices.DeleteFunc(rules, func(rule watchRule) bool { return rule.Paused })
	if len(rules) == 0 {
		return
	}
	now, failing := a.clock(), make(map[string][]string)
	for _, rule := range rules {
		feed, _ := rule.source()
		if rule.Down == 0 || feed == "" && a.indexer != nil {
			continue
		}
		what := fmt.Sprintf("%s has failed for %s: %s", sentence(rule.sourceName()), formatSpan(now.Sub(time.Unix(rule.Down, 0))), rule.Why)
		failing[what] = append(failing[what], rule.Name)
	}
	for _, what := range slices.Sorted(maps.Keys(failing)) {
		found.note(doubtful, "%s. Until it works, nothing new comes for these watch rules: %s", strings.TrimSuffix(what, "."), strings.Join(failing[what], ", "))
	}
	if len(failing) == 0 {
		found.note(fine, "New releases are looked for every %s, for %s", formatMinutes(a.feedInterval), plural(len(rules), "watch rule"))
	}
}

// check asks the indexer what it is, or what it can do, which needs no search.
func (ix *indexer) check(ctx context.Context) error {
	if ix.prowlarr {
		var status struct{ AppName string }
		err := ix.askProwlarr(ctx, "/system/status", nil, &status)
		if err == nil && status.AppName != "Prowlarr" {
			err = ix.noProwlarr()
		}
		return err
	}
	answer, err := ix.ask(ctx, "caps", "")
	switch {
	case errors.Is(err, errNoFeed) || err == nil && answer.XMLName.Local != "caps" && answer.XMLName.Local != "error":
		return errors.New("what answers at " + indexerName(ix.endpoint) + " is not a Torznab indexer")
	case err != nil:
		return err
	case answer.XMLName.Local == "error":
		return errors.New("the indexer says " + redact(ix.key, answer.Description))
	}
	return nil
}

// examineSelf looks at the bot itself: whether its settings last, and what
// time it takes it to be.
func (a *application) examineSelf(ctx context.Context, found *checkup) {
	if err := a.state.check(); err != nil {
		found.note(wrong, "The bot cannot save its settings, so a restart loses what changes: %s", err)
	} else {
		found.note(fine, "The bot keeps its settings in %s", a.state.path)
	}
	waiting := 0
	a.state.read(func(data *stateData) { waiting = len(data.Outbox) })
	switch {
	case waiting == 1:
		found.note(doubtful, "1 message waits for Telegram to take it")
	case waiting > 1:
		found.note(doubtful, "%d messages wait for Telegram to take them", waiting)
	}
	if ahead, known := a.telegramClock.ahead(); known && ahead.Abs() > maxClockError {
		found.note(wrong, "This machine's clock is %s Telegram's, and digests and quiet hours are off by as much. Have it set its clock from the network (NTP)", clockDifference(-ahead))
	}
	now := a.clock()
	running := ""
	if !a.startedAt.IsZero() {
		running = ", running for " + formatSpan(now.Sub(a.startedAt))
	}
	found.note(neutral, "rtelegram %s for %s/%s%s", version, runtime.GOOS, runtime.GOARCH, running)
	if newer := a.newerRelease(ctx); newer != "" {
		found.note(neutral, "rtelegram %s is out: https://github.com/pyed/rtelegram/releases", newer)
	}
	zone, hint := zoneName(now)
	found.note(neutral, "It is %s here (%s), which digests and quiet hours go by%s", now.Format("15:04 on Mon 2 Jan"), zone, hint)
}

// latestRelease describes the newest release.
const latestRelease = "https://api.github.com/repos/pyed/rtelegram/releases/latest"

// newerRelease asks GitHub for the version of the newest release, and returns it
// if this one is older. One that was built from source has no version to compare.
func (a *application) newerRelease(ctx context.Context) string {
	own := releaseNumbers(version)
	if own == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, examineTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, latestRelease, nil)
	if err != nil {
		return ""
	}
	response, err := a.httpClient.Do(request)
	if err != nil {
		return "" // a machine that reaches Telegram need not reach GitHub
	}
	defer response.Body.Close()
	var release struct {
		Tag string `json:"tag_name"`
	}
	json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&release) // what is no release has no tag
	if slices.Compare(releaseNumbers(release.Tag), own) <= 0 {
		return ""
	}
	return strings.TrimPrefix(release.Tag, "v")
}

// releaseNumbers reads the version of a release, as 3.3.0 or v3.3.0, or returns
// nil if it is none.
func releaseNumbers(version string) []int {
	var numbers []int
	for part := range strings.SplitSeq(strings.TrimPrefix(version, "v"), ".") {
		number, err := strconv.ParseUint(part, 10, 16)
		if err != nil {
			return nil
		}
		numbers = append(numbers, int(number))
	}
	return numbers
}

// zoneName is a time's zone, as "CET, UTC+01:00", with a hint for UTC, which
// is what a machine or a container that was not told its zone goes by.
func zoneName(at time.Time) (name, hint string) {
	name, offset := at.Zone()
	utc := "UTC" + at.Format("-07:00")
	switch {
	case offset == 0 && name == "UTC":
		return "UTC", ". Set -timezone to go by yours"
	case name == "" || strings.ContainsAny(name[:1], "+-"):
		return utc, ""
	}
	return name + ", " + utc, ""
}

// clockDifference says how a clock that is ahead by that much compares, as
// "5m ahead of".
func clockDifference(ahead time.Duration) string {
	if ahead < 0 {
		return formatSpan(-ahead) + " behind"
	}
	return formatSpan(ahead) + " ahead of"
}

// formatTook is how long an answer took, as "12 ms" or "1.5 s".
func formatTook(took time.Duration) string {
	if took < time.Second {
		return fmt.Sprintf("%d ms", max(1, took.Milliseconds()))
	}
	return fmt.Sprintf("%.1f s", took.Seconds())
}

// reason is why a file operation failed, without the operation and the path.
func reason(err error) string {
	var failure *fs.PathError
	if errors.As(err, &failure) {
		err = failure.Err
	}
	return err.Error()
}

// A serverClock is how a server's clock compares with this machine's, by its
// last answer.
type serverClock struct {
	lead atomic.Pointer[time.Duration]
}

// read takes the server's time from an answer that came now.
func (c *serverClock) read(response *http.Response, now time.Time) {
	if at, err := http.ParseTime(response.Header.Get("Date")); err == nil {
		lead := at.Sub(now)
		c.lead.Store(&lead)
	}
}

// ahead returns how far the server's clock is ahead of this machine's, once it
// is known.
func (c *serverClock) ahead() (time.Duration, bool) {
	if c == nil {
		return 0, false
	}
	lead := c.lead.Load()
	if lead == nil {
		return 0, false
	}
	return *lead, true
}
