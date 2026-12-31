package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// Disks lose data without saying so, and programs that tag or sort files change
// what is being seeded. Neither shows until a peer gets a wrong piece. With
// /scrub, the bot reads the data of every finished torrent once in so many
// days, a share each night, and compares it with the hashes of its pieces.

const (
	// scrubInterval is how often the bot looks whether more is to be read.
	scrubInterval = 10 * time.Minute
	// scrubHour is when the share of a day is due, and morning when a message
	// about what it read makes a sound again.
	scrubHour    = 3
	morning      = 8
	maxScrubDays = 2 * 365
	// After it has read for a while, the bot rests this many times as long, or
	// that many when it is to be done soon.
	scrubPace   = 3
	hurriedPace = 1
	// scrubFields are what the bot has to know of a torrent to read its data.
	scrubFields = rtapi.FieldName | hasAllFields | rtapi.FieldPath
)

// scrubChoices are the days of a round that buttons offer.
var scrubChoices = []int{30, 90, 180}

// A scrubbing says how often all data is read, and how far that is.
type scrubbing struct {
	Days   int   `json:"days"` // in which the data of every finished torrent is read once, a round
	ChatID int64 `json:"chat"` // where to tell what it finds
	Thread int   `json:"thread,omitempty"`
	// Start is the day from which the round's shares count, and Last the hash
	// of the torrent read last: they are read in the order of their hashes.
	Start time.Time `json:"start"`
	Last  string    `json:"last,omitempty"`
	// Hurry has the rest of the round read without waiting for its day.
	Hurry    bool        `json:"hurry,omitempty"`
	Round    scrubRound  `json:"round"`
	Previous *scrubRound `json:"previous,omitempty"`
}

// A scrubRound is what came of a round, so far or in all.
type scrubRound struct {
	From     time.Time `json:"from"`
	To       time.Time `json:"to,omitzero"`
	Torrents int       `json:"torrents,omitempty"` // that were read
	Size     uint64    `json:"size,omitempty"`     // of what was read
	Damaged  int       `json:"damaged,omitempty"`
	Unsteady int       `json:"unsteady,omitempty"` // pieces that were right only when read again
	// Unread is how many torrents could not be read, and Why the last one, and
	// why.
	Unread int    `json:"unread,omitempty"`
	Why    string `json:"why,omitempty"`
}

// scrubDay numbers the days, which begin at scrubHour.
func scrubDay(at time.Time) int {
	year, month, day := at.Local().Add(-scrubHour * time.Hour).Date()
	return int(time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Unix() / int64(oneDay/time.Second))
}

// due returns how much of the total is to have been read by now.
func (s *scrubbing) due(now time.Time, total uint64) float64 {
	return float64(total) * min(float64(scrubDay(now)-scrubDay(s.Start))/float64(s.Days), 1)
}

// notice is a message about what was read. By night it comes without a sound.
func (s *scrubbing) notice(now time.Time, text string, buttons ...[]models.InlineKeyboardButton) notice {
	return notice{ChatID: s.ChatID, Thread: s.Thread, Text: text, Buttons: buttons, Silent: now.Local().Hour() < morning}
}

func (a *application) scrubbing() (settings *scrubbing) {
	a.state.read(func(data *stateData) {
		if data.Scrub != nil {
			copied := *data.Scrub
			settings = &copied
		}
	})
	return settings
}

// A readingNow is the torrent whose data is being read, and how far that is.
type readingNow struct {
	mu          sync.Mutex
	name        string // "" when none is
	began       time.Time
	read, total int64
}

func (r *readingNow) set(name string, began time.Time, read, total int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.name, r.began, r.read, r.total = name, began, read, total
}

// String says how far the reading is, or is "" when nothing is being read.
func (r *readingNow) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.name == "":
		return ""
	case r.total == 0:
		return cutText(r.name, maxCutName)
	}
	return fmt.Sprintf("%s, %d%% of %s", cutText(r.name, maxCutName), 100*r.read/r.total, formatBytes(uint64(r.total)))
}

// toRead returns the torrents whose data a round reads, in its order: those
// that are finished, and one of those that have the same data. It also returns
// every torrent's hash.
func (a *application) toRead(ctx context.Context) (torrents rtapi.Torrents, loaded map[string]bool, err error) {
	all, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: scrubFields})
	if err != nil {
		return nil, nil, err
	}
	loaded = hashSet(hashesOf(all))
	slices.SortFunc(all, func(x, y *rtapi.Torrent) int { return strings.Compare(x.Hash, y.Hash) })
	seen := make(map[string]bool)
	return filterTorrents(all, func(torrent *rtapi.Torrent) bool {
		data := dataPath(torrent)
		if !hasAll(torrent) || torrent.State == rtapi.Hashing || seen[data] {
			return false
		}
		seen[data] = data != ""
		return true
	}), loaded, nil
}

// watchScrub reads what is due of the torrents' data, until ctx ends.
func (a *application) watchScrub(ctx context.Context) {
	a.every(ctx, scrubInterval, "reading torrents' data", a.checkScrub)
}

// A readList is what a check reads from.
type readList struct {
	torrents rtapi.Torrents // in the order of a round
	at       time.Time      // when they were listed
	unsaved  bool           // whether the state has something that is not saved yet
	savedAt  time.Time
}

// A dayShare is the part of a round that is due on a day.
type dayShare struct{ day, start, days int }

// checkScrub reads the data of torrents until no more is due.
func (a *application) checkScrub(ctx context.Context) {
	a.scrubMu.Lock()
	defer a.scrubMu.Unlock()
	var list readList
	for ctx.Err() == nil && a.scrubNext(ctx, &list) {
	}
	a.scrubNow.set("", time.Time{}, 0, 0)
	if list.unsaved {
		a.saveScrub(func(*stateData) {})
	}
}

func (a *application) saveScrub(change func(*stateData)) {
	if err := a.state.update(change); err != nil {
		a.logger.Printf("[ERROR] saving how far reading the torrents' data is: %s", err)
	}
}

// scrubNext reads the data of the next torrent, if that is due, and reports
// whether to go on with another.
func (a *application) scrubNext(ctx context.Context, list *readList) bool {
	settings, now := a.scrubbing(), a.clock()
	if settings == nil || a.dataRootPath() == "" {
		return false
	}
	a.tellDamage(ctx, now, settings)
	share := dayShare{scrubDay(now), scrubDay(settings.Start), settings.Days}
	if share == a.shareRead && !settings.Hurry {
		return false
	}
	if list.torrents == nil || now.Sub(list.at).Abs() >= scrubInterval {
		torrents, loaded, err := a.toRead(ctx)
		if err != nil {
			a.scrubFailed(ctx, now, err)
			return false
		}
		list.torrents, list.at = torrents, now
		a.state.change(func(data *stateData) {
			maps.DeleteFunc(data.Damaged, func(hash string, _ damage) bool { return !loaded[hash] })
		})
	}
	total, next := sizeOf(list.torrents), nextToRead(list.torrents, settings.Last)
	switch {
	case total > 0 && next == len(list.torrents):
		a.endRound(ctx, now, settings)
		return false
	case total == 0, !settings.Hurry && float64(sizeOf(list.torrents[:next])) >= settings.due(now, total):
		a.shareRead = share
		return false
	}

	torrent := list.torrents[next]
	report, err := a.inspect(ctx, torrent, a.pace, func(read, total int64) bool {
		a.scrubNow.set(torrent.Name, now, read, total)
		return a.sameRound(settings)
	})
	var unmounted notMounted
	switch {
	case ctx.Err() != nil:
		return false
	case errors.Is(err, errStopped):
		return true // to look at what changed
	case unanswered(err) && a.scrubStuck != torrent.Hash:
		// rTorrent listed its torrents a moment ago. When it does not answer
		// about this one the next time either, that is not to hold up the rest.
		a.scrubStuck = torrent.Hash
		a.scrubFailed(ctx, now, err)
		return false
	case errors.As(err, &unmounted):
		a.tellUnmounted(ctx, now, settings, torrent, unmounted)
		if unmounted.all {
			return false // it may be back later
		}
	case err == nil:
		delete(a.scrubTold, "")
		if !report.fine() {
			a.logger.Printf("[WARN] damaged data: %s: %s", torrent.Name, report)
		}
	}
	note := func(data *stateData) {
		if data.Scrub == nil || !data.Scrub.Round.From.Equal(settings.Round.From) {
			return
		}
		data.Scrub.Last = torrent.Hash
		data.Scrub.Round.note(torrent, report, err)
		if err == nil {
			data.noteDamage(torrent, report, false)
		}
	}
	// A small torrent takes no time, so not each is saved at once.
	if now = a.clock(); now.Sub(list.savedAt).Abs() < time.Minute {
		a.state.change(note)
		list.unsaved = true
	} else {
		a.saveScrub(note)
		list.unsaved, list.savedAt = false, now
	}
	return true
}

// nextToRead returns the index of the torrent that comes after the one with
// hash last.
func nextToRead(torrents rtapi.Torrents, last string) int {
	return sort.Search(len(torrents), func(i int) bool { return torrents[i].Hash > last })
}

func sizeOf(torrents rtapi.Torrents) (size uint64) {
	for _, torrent := range torrents {
		size += torrent.Size
	}
	return size
}

// pace is how much longer the bot rests than it reads.
func (a *application) pace() float64 {
	if settings := a.scrubbing(); settings != nil && settings.Hurry {
		return hurriedPace
	}
	return scrubPace
}

// sameRound reports whether the round that settings are of still goes on.
func (a *application) sameRound(settings *scrubbing) (same bool) {
	a.state.read(func(data *stateData) {
		same = data.Scrub != nil && data.Scrub.Round.From.Equal(settings.Round.From)
	})
	return same
}

func (a *application) scrubFailed(ctx context.Context, now time.Time, err error) {
	if ctx.Err() != nil {
		return
	}
	if line := a.scrubErrors.line("reading torrents' data: "+err.Error(), now); line != "" {
		a.logger.Printf("[ERROR] %s", line)
	}
}

// note counts a torrent whose data was read, or could not be.
func (r *scrubRound) note(torrent *rtapi.Torrent, report *dataReport, err error) {
	switch {
	case errors.Is(err, rtapi.ErrNotFound): // it was removed meanwhile
	case err != nil:
		r.Unread++
		r.Why = cutText(torrent.Name, maxCutName) + ": " + plainError(err)
	default:
		r.Torrents++
		r.Size += uint64(report.size)
		r.Unsteady += report.unsteady
		if !report.fine() {
			r.Damaged++
		}
	}
}

// endRound begins the next round, and says what came of the one that is done.
func (a *application) endRound(ctx context.Context, now time.Time, settings *scrubbing) {
	round := settings.Round
	round.To = now
	a.saveScrub(func(data *stateData) {
		if data.Scrub != nil && data.Scrub.Round.From.Equal(round.From) {
			data.Scrub.Previous, data.Scrub.Round = &round, scrubRound{From: now}
			data.Scrub.Start, data.Scrub.Last, data.Scrub.Hurry = now, "", false
		}
	})
	a.scrubTold = nil
	a.logger.Printf("[INFO] %s", strings.ReplaceAll(round.report(), "\n", " "))
	a.tell(ctx, now, settings.notice(now, round.report()))
}

// report says what came of a round.
func (r scrubRound) report() string {
	text := fmt.Sprintf("🧽 Read the data of all finished torrents since %s: %s, %s.", r.From.Local().Format("2 Jan"), plural(r.Torrents, "torrent"), formatBytes(r.Size))
	if r.Damaged == 0 && r.Unread == 0 {
		text += " All of it is right."
	}
	if r.Damaged > 0 {
		text += fmt.Sprintf("\n🩹 %s had damaged data. /scrub lists what still is damaged.", plural(r.Damaged, "torrent"))
	}
	if r.Unread > 0 {
		text += "\n❔ " + r.unread()
	}
	if r.Unsteady > 0 {
		text += "\n⚠️ " + unsteadyText(r.Unsteady)
	}
	return text
}

func (r scrubRound) unread() string {
	last := ""
	if r.Unread > 1 {
		last = "the last one "
	}
	return fmt.Sprintf("%s could not be read, %s%s", plural(r.Unread, "torrent"), last, r.Why)
}

func unsteadyText(pieces int) string {
	return fmt.Sprintf("%s came out wrong at first, and right when read again. Bad memory, a cable, or a failing disk can do that.", plural(pieces, "piece"))
}

// tellUnmounted says that a disk may not be mounted, once for each folder in a
// round, and for the data root each time it happens.
func (a *application) tellUnmounted(ctx context.Context, now time.Time, settings *scrubbing, torrent *rtapi.Torrent, problem notMounted) {
	folder := problem.folder
	if problem.all {
		folder = ""
	}
	if a.scrubTold[folder] {
		return
	}
	if a.scrubTold == nil {
		a.scrubTold = make(map[string]bool)
	}
	a.scrubTold[folder] = true
	text := fmt.Sprintf("🧽 The data of %s is not there: %s", cutText(torrent.Name, maxCutName), problem)
	a.logger.Printf("[WARN] %s", text)
	a.tell(ctx, now, settings.notice(now, text))
}

const scrubUsage = `scrub: use scrub HASH... to compare the data of torrents with their hashes now
scrub every 90d reads that of all finished torrents in the background, once in 90 days
scrub now reads what is left of a round without waiting
scrub off ends that`

// scrub shows how reading the torrents' data goes, turns it on or off, or reads
// some torrents' data now.
func (a *application) scrub(ctx context.Context, chatID int64, arguments []string) {
	word := ""
	if len(arguments) > 0 {
		word = strings.ToLower(arguments[0])
	}
	var err error
	switch {
	case word == "":
	case word == "every" && len(arguments) == 2:
		span, malformed := parseSpan(arguments[1])
		if malformed != nil || span < oneDay || span > maxScrubDays*oneDay {
			a.send(ctx, chatID, fmt.Sprintf("scrub: %s is not between 1d and %dd", arguments[1], maxScrubDays))
			return
		}
		err = a.scrubEvery(ctx, chatID, int(span/oneDay))
	case word == "now" && len(arguments) == 1:
		err = a.scrubRest(ctx)
	case word == "off" && len(arguments) == 1:
		err = a.scrubOff()
	case word == "every" || word == "now" || word == "off":
		a.send(ctx, chatID, scrubUsage)
		return
	default:
		torrents, err := a.selected(ctx, arguments, false)
		if err == nil {
			err = a.readNow(ctx, chatID, torrents)
		}
		if err != nil {
			a.send(ctx, chatID, "scrub: "+plainError(err))
		}
		return
	}
	if err != nil {
		a.send(ctx, chatID, "scrub: "+plainError(err))
		return
	}
	a.showScrub(ctx, chatID)
}

func (a *application) showScrub(ctx context.Context, chatID int64) {
	text, keyboard := a.renderScrub(ctx)
	a.sendScreen(ctx, chatID, text, keyboard, nil)
}

var errNoDataRoot = errors.New("this needs -data-root, the folder on this machine where rTorrent keeps data")

// scrubEvery has the data of every finished torrent read once in so many days.
// It first tries to read some, so that what is in the way shows at once.
func (a *application) scrubEvery(ctx context.Context, chatID int64, days int) error {
	if err := a.tryReading(ctx); err != nil {
		return err
	}
	now := a.clock()
	thread, _ := ctx.Value(messageThreadIDKey{}).(int)
	if err := a.state.update(func(data *stateData) {
		if data.Scrub == nil {
			// A day has gone by, so its first share is due now.
			data.Scrub = &scrubbing{Days: days, Start: now.AddDate(0, 0, -1), Round: scrubRound{From: now}}
		}
		if before := data.Scrub.Days; before != days {
			// The round goes on, with as much of its time gone as before.
			gone := (scrubDay(now) - scrubDay(data.Scrub.Start)) * days / before
			data.Scrub.Days, data.Scrub.Start = days, now.AddDate(0, 0, -gone)
		}
		data.Scrub.ChatID, data.Scrub.Thread = chatID, thread
	}); err != nil {
		return err
	}
	a.launch(ctx, a.checkScrub)
	return nil
}

// tryReading returns why the bot cannot read the torrents' data, if it can read
// that of none of a few.
func (a *application) tryReading(ctx context.Context) error {
	if a.dataRootPath() == "" {
		return errNoDataRoot
	}
	torrents, _, err := a.toRead(ctx)
	if err != nil || len(torrents) == 0 {
		return err
	}
	for _, i := range []int{0, len(torrents) / 2, len(torrents) - 1} {
		if err = a.tryPiece(ctx, torrents[i]); err == nil {
			return nil
		}
		err = fmt.Errorf("the data of %s cannot be read: %s", torrents[i].Name, plainError(err))
	}
	return err
}

// tryPiece reads one piece of a torrent, whatever is in it.
func (a *application) tryPiece(ctx context.Context, torrent *rtapi.Torrent) error {
	reader, err := a.openPieces(ctx, torrent)
	if err != nil {
		return err
	}
	defer reader.close()
	pieces, _ := reader.owned()
	_, _, err = reader.right(pieces[0])
	return err
}

// scrubRest has the rest of the round read now.
func (a *application) scrubRest(ctx context.Context) error {
	on := false
	if err := a.state.update(func(data *stateData) {
		if on = data.Scrub != nil; on {
			data.Scrub.Hurry = true
		}
	}); err != nil {
		return err
	}
	if !on {
		return errors.New("reading all data is off. Turn it on with scrub every 90d, or name the torrents to read now")
	}
	a.launch(ctx, a.checkScrub)
	return nil
}

func (a *application) scrubOff() error {
	return a.state.update(func(data *stateData) { data.Scrub = nil })
}

// renderScrub writes what /scrub shows.
func (a *application) renderScrub(ctx context.Context) (string, *models.InlineKeyboardMarkup) {
	settings := a.scrubbing()
	torrents, loaded, err := a.toRead(ctx)
	damaged := make(map[string]damage)
	a.state.read(func(data *stateData) {
		for hash, found := range data.Damaged {
			if loaded == nil || loaded[hash] {
				damaged[hash] = found
			}
		}
	})
	var text strings.Builder
	if settings == nil {
		text.WriteString("🧽 rtelegram can read the data of all finished torrents every so often, and compare it with their hashes. " +
			"That finds what a disk lost without saying so, and files that a program changed.")
	} else {
		fmt.Fprintf(&text, "🧽 The data of all finished torrents is read once in %s, a share each night from %d:00, and compared with their hashes.",
			plural(settings.Days, "day"), scrubHour)
	}
	total := sizeOf(torrents)
	nightly := func(days int) string { return formatBytes(total/uint64(days)) + " a night" }
	switch {
	case a.dataRootPath() == "":
		text.WriteString("\n\n⚠️ " + sentence(errNoDataRoot.Error()) + ".")
	case err != nil:
		text.WriteString("\n\n⚠️ " + sentence(plainError(err)))
	case settings == nil:
		fmt.Fprintf(&text, "\n\nIt reads a share each night from %d:00, slowly, and tells you what is damaged, and when it has read everything. "+
			"You have %s with %s. How often should it read all that?\n", scrubHour, plural(len(torrents), "finished torrent"), formatBytes(total))
		for _, days := range scrubChoices {
			fmt.Fprintf(&text, "\nEvery %d days: %s", days, nightly(days))
		}
	default:
		next, percent := nextToRead(torrents, settings.Last), 0
		if total > 0 {
			percent = int(100 * float64(sizeOf(torrents[:next])) / float64(total))
		}
		fmt.Fprintf(&text, "\n\nThis round, since %s: %d%%, %d of %s, about %s", settings.Round.From.Local().Format("2 Jan"), percent,
			next, plural(len(torrents), "torrent"), nightly(settings.Days))
		if settings.Hurry {
			text.WriteString(". The rest is read now")
		}
		if current := a.scrubNow.String(); current != "" {
			text.WriteString("\nReading now: " + current)
		}
		if settings.Round.Unread > 0 {
			text.WriteString("\n❔ " + settings.Round.unread())
		}
		if last := settings.Previous; last != nil {
			fmt.Fprintf(&text, "\nLast round: %s, %s, %s to %s", plural(last.Torrents, "torrent"), formatBytes(last.Size),
				last.From.Local().Format("2 Jan"), last.To.Local().Format("2 Jan 2006"))
		}
	}
	if len(damaged) > 0 {
		text.WriteString("\n\n🩹 Damaged data:" + damageLines(damaged))
	} else if settings != nil {
		text.WriteString("\n\nNo damage is known.")
	}

	rows := repairButtons(damaged)
	var last []models.InlineKeyboardButton
	if settings == nil {
		for _, days := range scrubChoices {
			last = append(last, button(fmt.Sprintf("Every %d days", days), "sb:"+strconv.Itoa(days)))
		}
	} else {
		fmt.Fprintf(&text, "\nUpdated %s", a.clock().Format("15:04"))
		last = append(last, button("🔄 Refresh", "sb:r"))
		if !settings.Hurry {
			last = append(last, button("⏩ Read the rest now", "sb:now"))
		}
		last = append(last, button("✖ Turn off", "sb:off"))
	}
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: append(rows, last)}
}

// pressScrub does what a button of /scrub says, and shows how things are then.
func (a *application) pressScrub(ctx context.Context, key screenKey, scr *screen, arg string) (string, bool) {
	var err error
	switch days, _ := strconv.Atoi(arg); {
	case arg == "r":
	case arg == "show":
		a.showScrub(ctx, key.chatID)
		return "", false
	case arg == "stop" && scr.stop != nil:
		scr.stop.Store(true)
		return "Stopping…", false
	case arg == "now":
		err = a.scrubRest(ctx)
	case arg == "off":
		err = a.scrubOff()
	case days >= 1 && days <= maxScrubDays:
		err = a.scrubEvery(ctx, key.chatID, days)
	default:
		return "This button no longer applies.", true
	}
	if err != nil {
		return cutText(sentence(plainError(err)), maxToastLength), true
	}
	text, keyboard := a.renderScrub(ctx)
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	return "", false
}

// A readJob reads the data of torrents because someone asked.
type readJob struct {
	torrents rtapi.Torrents
	at       atomic.Int32 // the index of the one it reads
	current  readingNow
	stop     *atomic.Bool // whether to stop
}

// progress says how far a job is.
func (job *readJob) progress(now time.Time) string {
	text := "🧽 Reading " + job.current.String()
	if len(job.torrents) > 1 {
		text += fmt.Sprintf("\nTorrent %d of %d", job.at.Load()+1, len(job.torrents))
	}
	job.current.mu.Lock()
	defer job.current.mu.Unlock()
	if read, total := job.current.read, job.current.total; read > 0 {
		text += "\n" + trafficBar(uint64(read), uint64(total))
		if took := now.Sub(job.current.began); took >= 3*time.Second && read < total {
			text += " " + formatSpan(time.Duration(float64(took)*float64(total-read)/float64(read))) + " left"
		}
	}
	return text
}

// readNow compares the data of torrents with their hashes in the background,
// and shows how far that is, and what came of it.
func (a *application) readNow(ctx context.Context, chatID int64, torrents rtapi.Torrents) error {
	if a.dataRootPath() == "" {
		return errNoDataRoot
	}
	job := &readJob{torrents: torrents, stop: new(atomic.Bool)}
	job.current.set(torrents[0].Name, a.clock(), 0, 0)
	keyboard := &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{button("✖ Stop", "sb:stop")}}}
	key, err := a.postScreen(ctx, chatID, job.progress(a.clock()), keyboard, &screen{stop: job.stop})
	if err != nil {
		return nil // which was logged, and would go for another message, too
	}
	a.launch(ctx, func(ctx context.Context) {
		text, repairs := a.showReading(ctx, key, job, keyboard)
		a.forget(key)
		if ctx.Err() != nil {
			// The bot is about to end. The message is not to say that it reads.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
		}
		var keyboard *models.InlineKeyboardMarkup
		if len(repairs) > 0 {
			keyboard = &models.InlineKeyboardMarkup{InlineKeyboard: repairs}
		}
		if a.editScreen(ctx, key, text, keyboard) != nil {
			a.sendScreen(ctx, key.chatID, text, keyboard, nil)
		}
	})
	return nil
}

// showReading reads the data of a job's torrents, and has the message key say
// how far that is until it is done.
func (a *application) showReading(ctx context.Context, key screenKey, job *readJob, keyboard *models.InlineKeyboardMarkup) (string, [][]models.InlineKeyboardButton) {
	reading, done := context.WithCancel(ctx)
	shown := make(chan struct{})
	a.launch(ctx, func(ctx context.Context) {
		defer close(shown)
		// The longer it takes, the less often it is said.
		for wait := a.interval; !a.noLive && waitFor(reading, wait); wait += wait / 50 {
			a.editScreen(ctx, key, job.progress(a.clock()), keyboard)
		}
	})
	defer func() {
		done()
		<-shown // or it could come after what is said next
	}()
	return a.readEach(ctx, job)
}

// maxReadLine is how long a line about a torrent is, so that maxBulkNames of
// them fit a message, with advice.
const maxReadLine = 330

// readEach reads the data of a job's torrents in turn, and returns what came of
// it, with buttons to repair what is damaged.
func (a *application) readEach(ctx context.Context, job *readJob) (string, [][]models.InlineKeyboardButton) {
	var lines []string
	untold := 0 // how many torrents have no line
	say := func(line string) {
		if len(lines) == maxBulkNames {
			untold++
			return
		}
		lines = append(lines, cutText(line, maxReadLine))
	}
	damaged := make(map[string]damage)
	right, unsteady, stopped := 0, 0, false
	for i, torrent := range job.torrents {
		job.at.Store(int32(i))
		began := a.clock()
		job.current.set(torrent.Name, began, 0, 0)
		report, err := a.inspect(ctx, torrent, func() float64 { return 0 }, func(read, total int64) bool {
			job.current.set(torrent.Name, began, read, total)
			return !job.stop.Load()
		})
		if stopped = ctx.Err() != nil || errors.Is(err, errStopped); stopped {
			break
		}
		name := cutText(torrent.Name, maxCutName)
		if err != nil {
			say("❔ " + name + " could not be read: " + plainError(err))
			continue
		}
		unsteady += report.unsteady
		a.saveScrub(func(data *stateData) {
			data.noteDamage(torrent, report, true)
			if !report.fine() {
				damaged[torrent.Hash] = data.Damaged[torrent.Hash]
			}
		})
		switch {
		case !report.fine():
			a.logger.Printf("[WARN] damaged data: %s: %s", torrent.Name, report)
			say("🩹 " + name + ": " + report.String())
		case len(job.torrents) > maxBulkNames:
			right++
		default:
			say(fmt.Sprintf("✅ %s: %s, %s in %s", name, report, formatBytes(uint64(report.size)), formatSpan(a.clock().Sub(began))))
		}
	}
	if untold > 0 {
		lines = append(lines, fmt.Sprintf("And %d more. /scrub lists what is damaged.", untold))
	}
	if right > 0 {
		lines = append([]string{fmt.Sprintf("✅ The data of %s is right.", plural(right, "torrent"))}, lines...)
	}
	switch {
	case stopped && len(job.torrents) > 1:
		lines = append(lines, fmt.Sprintf("Stopped at torrent %d of %d.", job.at.Load()+1, len(job.torrents)))
	case stopped:
		lines = append(lines, "Stopped reading "+job.current.String())
	}
	if unsteady > 0 {
		lines = append(lines, "⚠️ "+unsteadyText(unsteady))
	}
	advice := make(map[string]bool)
	for _, found := range damaged {
		advice[found.advice()] = true
	}
	for _, text := range slices.Sorted(maps.Keys(advice)) {
		lines = append(lines, "", text)
	}
	return strings.Join(lines, "\n"), repairButtons(damaged)
}
