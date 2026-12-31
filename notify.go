package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

const (
	eventCompleted = "completed"
	eventErrors    = "errors"
	eventStalled   = "stalled"
	eventDisk      = "disk"
	eventRtorrent  = "rtorrent"

	defaultWatchInterval = 30 * time.Second
	defaultStallAfter    = 30 * time.Minute
	// Free space is checked where at most this many downloads land.
	maxDiskChecks = 10
	// maxSingleEvents is how many events of a kind one check announces in
	// messages of their own; more come in one message, which lists up to
	// maxListedEvents of them.
	maxSingleEvents = 3
	maxListedEvents = 10
	// maxErrorKinds is how many groups of errors a message lists.
	maxErrorKinds = 10
	// errorHold is how long new errors wait after others with the same
	// tracker and message were announced, so that a tracker failing for
	// every torrent is announced once rather than for each. It doubles while
	// such errors keep coming, up to maxErrorHold.
	errorHold    = time.Hour
	maxErrorHold = 24 * time.Hour
	// downAfter is how long rTorrent must fail to answer before chats are
	// told, so that a busy moment is not an outage.
	downAfter = time.Minute
	// clockSlack is how far ahead of this machine's clock rTorrent's may be. A
	// time beyond that is one that a wrong clock gave.
	clockSlack = time.Hour
)

// notifyEvents are the events a chat can subscribe to, as /notify lists them.
var notifyEvents = []struct{ name, label string }{
	{eventCompleted, "Completed downloads"},
	{eventErrors, "New errors"},
	{eventStalled, "Stalled downloads"},
	{eventDisk, "Low disk space"},
	{eventRtorrent, "rTorrent down or restarted"},
}

// An event is something the watcher noticed.
type event struct {
	kind string
	text string // the message announcing the event on its own
	line string // the event's line in a message announcing several
	hash string // the torrent, for a details button; empty for disk events
	// unregistered counts the unregistered torrents among those the event
	// names, for a button that lists every unregistered torrent.
	unregistered int
	// outOfSpace offers to start what rTorrent stopped for lack of space.
	outOfSpace bool
}

// watcher remembers the previous check, so changes are reported once. It
// knows nothing about the kinds of events that no chat wants, and about none
// before the first check.
type watcher struct {
	health health
	// downloads are the torrents that were downloading, by hash, each with its
	// finish time then: one that is checked again may have one already.
	downloads map[string]uint64
	errored   map[string]bool
	// notices hold back new errors like ones announced lately.
	notices   map[errorKey]*errorNotice
	progress  map[string]progressMark
	lowDisk   bool
	lastError string
}

// health is what tells whether rTorrent runs, and has run since the last look.
type health struct {
	// pid and totals are rTorrent's process ID and session totals at the last
	// look, 0 before the first.
	pid    int
	totals [2]uint64
	loads  loadSample
	// version is rTorrent's, as GetVersion gives it, or "" when it is not known.
	version string
	// downSince is when rTorrent stopped answering, and downTold whether chats
	// were told.
	downSince time.Time
	downTold  bool
}

// sessionTotals are what rTorrent has uploaded and downloaded since it
// started, which only grow while it runs.
func sessionTotals(stats *rtapi.Stats) [2]uint64 {
	return [2]uint64{stats.TotalUp, stats.TotalDown}
}

// sameRun reports whether the PID and session totals allow this to be the
// same run. A container may reuse a PID, even with no traffic between runs.
func sameRun(pid int, totals [2]uint64, stats *rtapi.Stats) bool {
	now := sessionTotals(stats)
	return stats.PID == pid && now[0] >= totals[0] && now[1] >= totals[1]
}

// A loadSample remembers when this run of rTorrent loaded a couple of torrents.
// A restart loads both anew. Someone removing and adding just one leaves the
// other's date alone.
type loadSample [2]struct {
	Hash string `json:"hash"`
	Date uint64 `json:"date"`
}

// reloaded updates sample and reports whether every torrent still there was
// loaded later. A missing torrent or a failed lookup alone proves nothing.
func (a *application) reloaded(ctx context.Context, sample *loadSample) bool {
	var hashes []string
	for _, old := range sample {
		if old.Hash != "" {
			hashes = append(hashes, old.Hash)
		}
	}
	if len(hashes) == 0 {
		all, err := a.rtorrent.HashesContext(ctx)
		if err != nil || len(all) == 0 {
			return false
		}
		hashes = all[:min(len(all), len(sample))]
	}
	dates, err := a.rtorrent.LoadDatesContext(ctx, hashes...)
	if err != nil {
		return false
	}
	var next loadSample
	n := 0
	later := len(dates) > 0
	for i, hash := range hashes {
		date, ok := dates[hash]
		if !ok {
			continue
		}
		old := sample[i]
		later = later && old.Hash == hash && old.Date != 0 && date > old.Date
		next[n].Hash, next[n].Date = hash, date
		n++
	}
	*sample = next
	return later
}

// An errorNotice holds back new errors with the tracker and message of ones
// just announced.
type errorNotice struct {
	until time.Time                 // new errors wait until then
	hold  time.Duration             // the wait after the next announcement
	held  map[string]*rtapi.Torrent // the errors waiting, by hash
}

type progressMark struct {
	completed uint64
	since     time.Time
	announced bool
}

// watchEvents checks rTorrent for events every watch interval until ctx ends.
func (a *application) watchEvents(ctx context.Context) {
	w := &watcher{}
	a.every(ctx, a.watchInterval, "the check for notifications", func(ctx context.Context) { a.checkEvents(ctx, w, time.Now()) })
}

// checkEvents compares rTorrent with the previous check and notifies
// subscribed chats of what changed.
func (a *application) checkEvents(ctx context.Context, w *watcher, now time.Time) {
	wanted := a.wantedEvents()
	a.forgetUnwanted(w, wanted)
	if wanted[eventRtorrent] {
		events, up := a.healthEvents(ctx, &w.health, now)
		a.deliver(ctx, now, events)
		if !up {
			return
		}
	}
	events, err := a.findEvents(ctx, w, wanted, now)
	a.deliver(ctx, now, events) // after an error, too: they do not come again
	switch {
	case err == nil:
		w.lastError = ""
	case ctx.Err() == nil:
		if err.Error() != w.lastError {
			a.logger.Printf("[ERROR] watching rTorrent: %s", err)
		}
		w.lastError = err.Error()
	}
}

// wantedEvents returns the kinds of events that some chat wants.
func (a *application) wantedEvents() map[string]bool {
	wanted := make(map[string]bool)
	a.state.read(func(data *stateData) {
		for _, settings := range data.Notify {
			for _, kind := range settings.Events {
				wanted[kind] = true
			}
		}
	})
	return wanted
}

// forgetUnwanted forgets what the watcher knew about the kinds of events that
// no chat wants. The first look once a chat does want one is then a first
// look, and the chat is not told what happened meanwhile.
func (a *application) forgetUnwanted(w *watcher, wanted map[string]bool) {
	if !wanted[eventCompleted] {
		w.downloads = nil
		a.saveCompleted(0, nil)
	}
	if !wanted[eventErrors] {
		w.errored, w.notices = nil, nil
	}
	if !wanted[eventStalled] {
		w.progress = nil
	}
	if !wanted[eventDisk] {
		w.lowDisk = false
	}
	if !wanted[eventRtorrent] {
		w.health = health{}
	}
}

// findEvents returns the wanted events since the last look. This comes round
// every half a minute, so it has rTorrent describe only the torrents that
// events can be about, which are few, rather than all there are. An error
// ends the look, and the events found by then count.
func (a *application) findEvents(ctx context.Context, w *watcher, wanted map[string]bool, now time.Time) (events []event, err error) {
	var downloads rtapi.Torrents
	if wanted[eventCompleted] || wanted[eventStalled] || wanted[eventDisk] {
		downloads, err = a.rtorrent.ListContext(ctx, rtapi.ListOptions{Where: rtapi.IsDownloading,
			Fields: rtapi.FieldName | rtapi.FieldSize | rtapi.FieldFinished})
		if err != nil {
			return nil, err
		}
	}
	if wanted[eventCompleted] {
		completed, err := a.completedEvents(ctx, w, downloads, now)
		if err != nil {
			return nil, err
		}
		events = together(completed, "✅ Completed: %d downloads")
	}
	if wanted[eventErrors] {
		errored, err := a.torrentsIn(ctx, "error", errorFields)
		if err != nil {
			return events, err
		}
		// A repair begins with rTorrent finding that data is missing.
		repairs := a.repairs()
		errored = filterTorrents(errored, func(torrent *rtapi.Torrent) bool {
			return repairs[torrent.Hash].Repair == "" || !dataMissing(torrent)
		})
		events = append(events, a.errorEvents(ctx, w, errored, now)...)
	}
	if wanted[eventStalled] && a.stallAfter > 0 {
		events = append(events, together(w.stalledEvents(downloads, now, a.stallAfter), "🐢 Stalled: %d downloads")...)
	}
	if wanted[eventDisk] && a.lowDisk > 0 {
		events = append(events, a.diskEvents(ctx, w, downloads)...)
	}
	return events, nil
}

// healthEvents tells when rTorrent has not answered for downAfter, when it
// answers again, and when it has restarted.
// It reports whether rTorrent answered.
func (a *application) healthEvents(ctx context.Context, h *health, now time.Time) ([]event, bool) {
	stats, err := a.rtorrent.StatsContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false
		}
		if h.downSince.IsZero() {
			h.downSince = now
		}
		if h.downTold || now.Sub(h.downSince) < downAfter {
			return nil, false
		}
		h.downTold = true
		a.logger.Printf("[ERROR] rTorrent is not answering: %s", err)
		text := "🔴 rTorrent is not answering: " + outage(err)
		if errors.Is(err, context.DeadlineExceeded) && canFreeze(h.version) {
			number, _, _ := strings.Cut(h.version, "/")
			text += ".\nrTorrent " + number + " is known to freeze. If it does not come back, restart it, and update it to 0.16.19 or newer."
		}
		return []event{{kind: eventRtorrent, text: text}}, false
	}
	loads := h.loads
	reloaded := a.reloaded(ctx, &loads)
	restarted := h.pid != 0 && (reloaded || !sameRun(h.pid, h.totals, stats))
	var events []event
	switch {
	case h.downTold:
		text := fmt.Sprintf("🟢 rTorrent is answering again, after %s.", formatMinutes(now.Sub(h.downSince)))
		if restarted {
			text += " It restarted."
		}
		a.logger.Printf("[INFO] rTorrent is answering again")
		events = append(events, event{kind: eventRtorrent, text: text})
	case restarted:
		events = append(events, event{kind: eventRtorrent, text: "🔄 rTorrent restarted."})
	}
	version := h.version
	if version == "" || restarted {
		version, _ = a.rtorrent.GetVersionContext(ctx) // an outage says less without it
	}
	*h = health{pid: stats.PID, totals: sessionTotals(stats), loads: loads, version: version}
	return events, true
}

// together returns events of one kind as they are, or, when there are more
// than maxSingleEvents, as one event that lists them under heading, which
// says how many there are.
func together(events []event, heading string) []event {
	if len(events) <= maxSingleEvents {
		return events
	}
	var text strings.Builder
	fmt.Fprintf(&text, heading, len(events))
	for i, e := range events {
		if i == maxListedEvents {
			fmt.Fprintf(&text, "\n• and %d more", len(events)-i)
			break
		}
		text.WriteString("\n• " + cutText(e.line, 2*maxCutName))
	}
	return []event{{kind: events[0].kind, text: text.String()}}
}

// completedEvents announces the torrents that finished since the last look.
// The state keeps the watermark, a time that is not in the future and by which
// all that finished was announced, and the torrents that finished then or
// later and were announced, too: what finished while the bot was offline is so
// announced, and once. downloads are the torrents that download now.
func (a *application) completedEvents(ctx context.Context, w *watcher, downloads rtapi.Torrents, now time.Time) ([]event, error) {
	var watermark uint64
	announced := make(map[string]bool)
	note := func(torrents rtapi.Torrents) {
		for _, torrent := range torrents {
			announced[torrent.Hash] = true
		}
	}
	a.state.read(func(data *stateData) {
		watermark = data.CompletedWatermark
		for _, hash := range data.CompletedAt {
			announced[hash] = true
		}
	})
	latest := uint64(max(now.Add(clockSlack).Unix(), 0))
	if watermark == 0 || watermark > latest {
		// There is no watermark yet, or it came from a clock that was wrong.
		// All that has finished by now is taken as announced.
		all, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: rtapi.FieldFinished})
		if err != nil {
			return nil, err
		}
		if newest := newestFinish(all, latest); newest > 0 || watermark == 0 {
			watermark = max(newest, 1)
			note(finishedSince(all, watermark))
		}
		// Otherwise every time is in the future, so it is this machine's clock
		// that is wrong, as a NAS's may be until it has asked for the time, and
		// the watermark is right.
	}
	finished, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Where: rtapi.FinishedSince(watermark),
		Fields: rtapi.FieldName | rtapi.FieldFinished | rtapi.FieldSize | rtapi.FieldTotals})
	if err != nil {
		return nil, err
	}
	next := max(watermark, newestFinish(finished, latest))
	atNext := hashesOf(finishedSince(finished, next))

	// A torrent that no longer downloads finished before the watermark if
	// rTorrent's clock was behind.
	known := make(map[string]bool, len(downloads)+len(finished))
	for _, torrent := range slices.Concat(downloads, finished) {
		known[torrent.Hash] = true
	}
	var gone []string
	for hash := range w.downloads {
		if !known[hash] {
			gone = append(gone, hash)
		}
	}
	if len(gone) > 0 {
		slices.Sort(gone)
		torrents, err := a.rtorrent.GetTorrentsContext(ctx, gone...)
		if err != nil {
			return nil, err
		}
		finished = append(finished, torrents...)
	}

	slices.SortStableFunc(finished, func(x, y *rtapi.Torrent) int { return cmp.Compare(x.Finished, y.Finished) })
	var events []event
	for _, torrent := range finished {
		fresh := !announced[torrent.Hash]
		if before, downloading := w.downloads[torrent.Hash]; downloading {
			fresh = torrent.Finished != before
		}
		if fresh {
			events = append(events, event{kind: eventCompleted,
				text: fmt.Sprintf("✅ Completed: %s\n%s, ratio %.2f", torrent.Name, formatBytes(torrent.Size), torrent.Ratio),
				line: fmt.Sprintf("%s, %s", torrent.Name, formatBytes(torrent.Size)), hash: torrent.Hash})
		}
	}
	w.downloads = make(map[string]uint64, len(downloads))
	for _, torrent := range downloads {
		w.downloads[torrent.Hash] = torrent.Finished
	}
	for _, torrent := range finished {
		if _, ok := w.downloads[torrent.Hash]; ok { // it finished between the two lists
			w.downloads[torrent.Hash] = torrent.Finished
		}
	}
	a.saveCompleted(next, atNext)
	return events, nil
}

// finishedSince returns the torrents that finished at time or later.
func finishedSince(torrents rtapi.Torrents, time uint64) rtapi.Torrents {
	return filterTorrents(torrents, func(torrent *rtapi.Torrent) bool { return torrent.Finished >= time })
}

// newestFinish returns the latest time up to latest that one of torrents
// finished at, or 0 when none did.
func newestFinish(torrents rtapi.Torrents, latest uint64) uint64 {
	var newest uint64
	for _, torrent := range torrents {
		if torrent.Finished <= latest {
			newest = max(newest, torrent.Finished)
		}
	}
	return newest
}

// saveCompleted keeps the watermark of completedEvents, and the torrents
// announced that finished then or later, if they changed.
func (a *application) saveCompleted(watermark uint64, announced []string) {
	slices.Sort(announced)
	changed := false
	a.state.read(func(data *stateData) {
		changed = data.CompletedWatermark != watermark || !slices.Equal(data.CompletedAt, announced)
	})
	if !changed {
		return
	}
	if err := a.state.update(func(data *stateData) { data.CompletedWatermark, data.CompletedAt = watermark, announced }); err != nil {
		a.logger.Printf("[ERROR] saving completed torrents: %s", err)
	}
}

// stalledEvents announces downloads that have made no progress for stallAfter,
// whatever their trackers say meanwhile.
func (w *watcher) stalledEvents(downloads rtapi.Torrents, now time.Time, stallAfter time.Duration) []event {
	var events []event
	progress := make(map[string]progressMark)
	for _, torrent := range downloads {
		mark, seen := w.progress[torrent.Hash]
		switch {
		case !seen || mark.completed != torrent.Completed:
			mark = progressMark{completed: torrent.Completed, since: now}
		case !mark.announced && now.Sub(mark.since) >= stallAfter:
			mark.announced = true
			stalled := formatMinutes(now.Sub(mark.since))
			events = append(events, event{kind: eventStalled,
				text: fmt.Sprintf("🐢 Stalled: %s\nNo progress for %s, at %s", torrent.Name, stalled, torrent.Percent),
				line: fmt.Sprintf("%s, at %s, no progress for %s", torrent.Name, torrent.Percent, stalled), hash: torrent.Hash})
		}
		progress[torrent.Hash] = mark
	}
	w.progress = progress
	return events
}

// errorEvents announces the errors that are new among errored, the torrents
// that have one. An error whose tracker and message were announced lately
// waits until the hold ends, and then comes with the others that came
// meanwhile, unless it has cleared. A tracker that fails for every torrent is
// so announced once rather than for each torrent, however slowly they report
// the failure.
func (a *application) errorEvents(ctx context.Context, w *watcher, errored rtapi.Torrents, now time.Time) []event {
	var fresh rtapi.Torrents
	current := make(map[string]*rtapi.Torrent, len(errored))
	has := make(map[string]bool, len(errored))
	for _, torrent := range errored {
		current[torrent.Hash], has[torrent.Hash] = torrent, true
		if w.errored != nil && !w.errored[torrent.Hash] {
			fresh = append(fresh, torrent)
		}
	}
	w.errored = has
	if len(fresh) > 0 {
		if err := a.rtorrent.TrackersContext(ctx, fresh); err != nil && ctx.Err() == nil {
			a.logger.Printf("[ERROR] trackers of torrents with new errors: %s", err)
		}
	}
	if w.notices == nil {
		w.notices = make(map[errorKey]*errorNotice)
	}
	var due rtapi.Torrents
	announced := make(map[string]bool)
	announce := func(torrent *rtapi.Torrent) {
		if !announced[torrent.Hash] {
			announced[torrent.Hash] = true
			due = append(due, torrent)
		}
	}
	for _, torrent := range fresh {
		// It has cleared since any hold it was waiting in.
		for _, notice := range w.notices {
			delete(notice.held, torrent.Hash)
		}
		if notice := w.notices[errorKeyOf(torrent)]; notice != nil && now.Before(notice.until) {
			notice.held[torrent.Hash] = torrent
			continue
		}
		announce(torrent)
	}
	// When a hold ends, the errors it held come, unless they have cleared.
	for _, key := range slices.SortedFunc(maps.Keys(w.notices), compareErrorKeys) {
		notice := w.notices[key]
		if now.Before(notice.until) {
			continue
		}
		waiting := false
		for _, hash := range slices.Sorted(maps.Keys(notice.held)) {
			if torrent := current[hash]; torrent != nil {
				torrent.Tracker = notice.held[hash].Tracker
				announce(torrent)
				waiting = true
			}
		}
		notice.held = make(map[string]*rtapi.Torrent)
		if !waiting {
			delete(w.notices, key) // calm again: the next such error comes at once
		}
	}
	// What is announced now holds back more of the same, longer each time.
	for _, torrent := range due {
		key := errorKeyOf(torrent)
		notice := w.notices[key]
		if notice == nil {
			notice = &errorNotice{hold: errorHold}
			w.notices[key] = notice
		}
		if notice.until.After(now) {
			continue // already renewed for another torrent
		}
		notice.until, notice.hold = now.Add(notice.hold), min(2*notice.hold, maxErrorHold)
		notice.held = make(map[string]*rtapi.Torrent)
	}

	if len(due) > maxSingleEvents {
		return []event{{kind: eventErrors, text: fmt.Sprintf("⚠️ Errors: %d torrents", len(due)) + errorGroups(due) +
			"\n\n/errors lists every torrent with an error.", unregistered: countUnregistered(due)}}
	}
	events := make([]event, len(due))
	for i, torrent := range due {
		text, _ := errorText(torrent)
		events[i] = event{kind: eventErrors, text: fmt.Sprintf("⚠️ Error: %s\n%s", torrent.Name, withHint(cutText(text, maxCardMessage))), hash: torrent.Hash}
	}
	return events
}

// diskEvents warns once when free space where downloads land drops below
// lowDisk, and again only after it recovers by a tenth. It tells of that when
// rTorrent stopped torrents meanwhile, which it does not start again.
func (a *application) diskEvents(ctx context.Context, w *watcher, downloads rtapi.Torrents) []event {
	free, err := a.freeSpace(ctx, downloads)
	switch {
	case err != nil:
	case free < a.lowDisk && !w.lowDisk:
		w.lowDisk = true
		return []event{{kind: eventDisk, text: fmt.Sprintf("💾 Low disk space: %s free where rTorrent saves data.", formatBytes(free))}}
	case free >= a.lowDisk+a.lowDisk/10 && w.lowDisk:
		errored, err := a.torrentsIn(ctx, "error", rtapi.FieldName|rtapi.FieldSize|rtapi.FieldPath)
		if err != nil {
			return nil // the next check asks again
		}
		stopped := filterTorrents(errored, outOfSpace)
		// Once they are stopped, only the torrents on other disks say how much
		// is free.
		ready := filterTorrents(stopped, func(torrent *rtapi.Torrent) bool {
			if a.dataRootPath() == "" {
				return true
			}
			free, _, err := a.space(a.dataFolder(torrent))
			return err != nil || free >= a.lowDisk
		})
		if len(ready) == 0 && len(stopped) > 0 {
			return nil // it is full still
		}
		w.lowDisk = false
		if len(ready) > 0 {
			return []event{{kind: eventDisk, outOfSpace: true, text: fmt.Sprintf("💾 Space again: %s free where rTorrent saves data. While there was too little, it stopped %s:%s",
				formatBytes(free), plural(len(ready), "torrent"), namesOf(ready))}}
		}
	}
	return nil
}

// freeSpace returns the free disk space where rTorrent saves data: the least
// it reports where up to maxDiskChecks torrents keep theirs. It learns where a
// torrent's data is only when it opens the torrent, and reports 0 until then;
// active torrents are always open. The torrents that download now come first,
// as they are what fills the disk, and then those that upload.
func (a *application) freeSpace(ctx context.Context, downloads rtapi.Torrents) (uint64, error) {
	hashes := hashesOf(downloads)
	for _, where := range []rtapi.Condition{rtapi.IsTransferring, rtapi.IsActive} {
		if len(hashes) > 0 {
			break
		}
		torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Where: where, Fields: rtapi.FieldHash})
		if err != nil {
			return 0, err
		}
		hashes = hashesOf(torrents)
	}
	if len(hashes) == 0 {
		// As when it stopped them all for lack of space.
		if root := a.dataRootPath(); root != "" {
			if free, _, err := a.space(root); err == nil {
				return free, nil
			}
		}
		return 0, errors.New("no active torrent to ask through")
	}
	spaces, err := a.rtorrent.FreeDiskSpacesContext(ctx, hashes[:min(len(hashes), maxDiskChecks)]...)
	if err != nil {
		return 0, err
	}
	if len(downloads) == 0 && slices.Max(spaces) > 0 {
		// A torrent whose folder is gone, as when its files were deleted by
		// hand, reports 0, too. One that downloads would have stopped.
		spaces = slices.DeleteFunc(spaces, func(free uint64) bool { return free == 0 })
	}
	return slices.Min(spaces), nil
}

// deliver sends each event to the chats subscribed to it.
func (a *application) deliver(ctx context.Context, now time.Time, events []event) {
	if len(events) == 0 {
		return
	}
	var subscribers map[int64]notifySettings
	a.state.read(func(data *stateData) { subscribers = maps.Clone(data.Notify) })
	var notices []notice
	for _, chatID := range slices.Sorted(maps.Keys(subscribers)) {
		for _, e := range events {
			if slices.Contains(subscribers[chatID].Events, e.kind) {
				notices = append(notices, notice{ChatID: chatID, Event: e.kind, Text: e.text, Buttons: e.buttons()})
			}
		}
	}
	a.tell(ctx, now, notices...)
}

// buttons are what the message announcing an event offers.
func (e event) buttons() [][]models.InlineKeyboardButton {
	var rows [][]models.InlineKeyboardButton
	if e.hash != "" {
		rows = append(rows, []models.InlineKeyboardButton{button("ℹ Details", "t:"+e.hash)})
	}
	if e.unregistered > 0 {
		rows = append(rows, []models.InlineKeyboardButton{button(fmt.Sprintf("🧹 %d unregistered: clean up", e.unregistered), "un")})
	}
	if e.outOfSpace {
		rows = append(rows, []models.InlineKeyboardButton{button("▶ Start again", "sa")})
	}
	return rows
}

// notify shows or changes which events this chat is told about.
func (a *application) notify(ctx context.Context, chatID int64, arguments []string) {
	switch strings.ToLower(strings.Join(arguments, " ")) {
	case "":
	case "on", "all":
		a.setNotify(ctx, chatID, func(map[string]bool) map[string]bool { return allEvents() })
	case "off", "none":
		a.setNotify(ctx, chatID, func(map[string]bool) map[string]bool { return nil })
	default:
		a.send(ctx, chatID, "notify: use notify, notify on, or notify off")
		return
	}
	text, keyboard := a.renderNotify(chatID)
	a.sendScreen(ctx, chatID, text, keyboard, nil)
}

func allEvents() map[string]bool {
	all := make(map[string]bool)
	for _, e := range notifyEvents {
		all[e.name] = true
	}
	return all
}

// setNotify changes this chat's subscriptions and saves them, posting in the
// forum topic the change was made from.
func (a *application) setNotify(ctx context.Context, chatID int64, change func(map[string]bool) map[string]bool) error {
	thread, _ := ctx.Value(messageThreadIDKey{}).(int)
	return a.state.update(func(data *stateData) {
		current := make(map[string]bool)
		for _, name := range data.Notify[chatID].Events {
			current[name] = true
		}
		next := change(current)
		var events []string
		for _, e := range notifyEvents {
			if next[e.name] {
				events = append(events, e.name)
			}
		}
		if len(events) == 0 {
			delete(data.Notify, chatID)
			return
		}
		if data.Notify == nil {
			data.Notify = make(map[int64]notifySettings)
		}
		data.Notify[chatID] = notifySettings{Events: events, Thread: thread}
	})
}

func (a *application) renderNotify(chatID int64) (string, *models.InlineKeyboardMarkup) {
	var subscribed []string
	a.state.read(func(data *stateData) { subscribed = slices.Clone(data.Notify[chatID].Events) })
	var rows [][]models.InlineKeyboardButton
	for _, e := range notifyEvents {
		mark := "⬜ "
		if slices.Contains(subscribed, e.name) {
			mark = "✅ "
		}
		rows = append(rows, []models.InlineKeyboardButton{button(mark+e.label, "nt:"+e.name)})
	}
	rows = append(rows, []models.InlineKeyboardButton{button("All on", "nt:on"), button("All off", "nt:off")})
	return "Notifications for this chat. Tap one to turn it on or off.", &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// pressNotify toggles a subscription from the /notify screen.
func (a *application) pressNotify(ctx context.Context, key screenKey, choice string) (string, bool) {
	err := a.setNotify(ctx, key.chatID, func(current map[string]bool) map[string]bool {
		switch choice {
		case "on":
			return allEvents()
		case "off":
			return nil
		}
		current[choice] = !current[choice]
		return current
	})
	text, keyboard := a.renderNotify(key.chatID)
	if editErr := a.editScreen(ctx, key, text, keyboard); editErr != nil {
		return plainError(editErr), true
	}
	if err != nil {
		return "Changed, but not saved, so a restart will forget it: " + plainError(err), true
	}
	return "", false
}
