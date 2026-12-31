package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// Bulk actions act on every torrent a list shows: start, stop, check, scrub,
// label, move, remove, or remove with data. Each asks first, saying how many torrents it
// acts on, and then acts only on those of the torrents the list showed when
// its menu opened that the list still shows, so it never touches a torrent
// the user did not see.

const (
	bulkMenu     = ""      // the menu of actions
	bulkPick     = "pick"  // choosing a label
	bulkStart    = "start" // the rest are actions awaiting confirmation
	bulkStop     = "stop"
	bulkCheck    = "check"
	bulkScrub    = "scrub"
	bulkAnnounce = "announce"
	bulkLabel    = "label"
	bulkMove     = "move" // which asks for a folder first
	bulkDel      = "del"
	bulkDelData  = "deldata"
	bulkDone     = "done" // the outcome, with a way back to the list
	// maxBulkNames is how many torrents a confirmation or outcome names.
	maxBulkNames = 10
)

// A bulkAction is a list's menu of actions on all its torrents, a label
// picker for them, or the action it asks to confirm.
type bulkAction struct {
	spec   listSpec // the list
	page   int      // the page to go back to
	hashes []string // the torrents the list showed when the menu opened
	action string   // what the screen shows: bulkMenu, bulkPick, an action, or bulkDone
	label  string   // the label to set, for bulkLabel; "" removes labels
}

// describe names count torrents of a list, as "25 torrents with errors".
func (spec listSpec) describe(count int) string {
	torrents, query := plural(count, "torrent"), cutText(spec.query, maxCutName)
	switch spec.kind {
	case "list":
		if spec.query == "" {
			return "all " + torrents
		}
		return fmt.Sprintf("%s whose tracker matches %q", torrents, query)
	case "down":
		return torrents + " downloading"
	case "seeding":
		return torrents + " seeding"
	case "checking":
		return torrents + " being checked"
	case "paused":
		return torrents + " stopped"
	case "errors":
		return torrents + " with errors"
	case "search":
		if filter, err := parseFilter(spec.query); err == nil && filter.words {
			words := quotedFields(query)
			for i, word := range words {
				words[i] = strconv.Quote(word)
			}
			return torrents + " whose name contains " + strings.Join(words, " and ")
		}
		return fmt.Sprintf("%s matching %s", torrents, query)
	case "latest":
		return "the " + torrents + " added last"
	case "label":
		if spec.query == "" {
			return torrents + " without a label"
		}
		return fmt.Sprintf("%s labelled %s", torrents, query)
	case "tracker":
		return fmt.Sprintf("%s of the tracker %s", torrents, query)
	case "unregistered":
		return fmt.Sprintf("%s their tracker no longer has", torrents)
	}
	return torrents
}

// plural counts things: "1 torrent", "2 torrents".
func plural(count int, thing string) string {
	if count == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", count, thing)
}

// bulkAllows reports whether a list offers an action. Removing and moving are
// not offered for the list of every torrent: a few taps must never remove the
// whole library, or put all of it in one folder. Nor is reading its data, which
// takes days: /scrub does that in the background.
func (a *application) bulkAllows(spec listSpec, action string) bool {
	switch action {
	case bulkStart, bulkStop, bulkCheck, bulkAnnounce, bulkLabel, bulkPick:
		return true
	case bulkDel, bulkMove:
		return spec.kind != "list" || spec.query != ""
	case bulkDelData, bulkScrub:
		return a.dataRootPath() != "" && (spec.kind != "list" || spec.query != "")
	}
	return false
}

// bulkFields returns what the bot has to know of torrents for an action and its
// question, besides what their list shows.
func bulkFields(action string) rtapi.Fields {
	switch action {
	case bulkStart:
		return rtapi.FieldState // the question says whose data is missing
	case bulkDelData:
		return rtapi.FieldSize // the question says how much there is
	case bulkScrub:
		return scrubFields
	}
	return 0
}

// bulkTargets returns the torrents of current whose hashes are in hashes,
// in the order of current.
func bulkTargets(current rtapi.Torrents, hashes []string) rtapi.Torrents {
	wanted := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		wanted[strings.ToUpper(hash)] = true
	}
	return filterTorrents(current, func(torrent *rtapi.Torrent) bool { return wanted[strings.ToUpper(torrent.Hash)] })
}

// namesOf lists torrents' names a line each, up to maxBulkNames.
func namesOf(torrents rtapi.Torrents) string {
	var text strings.Builder
	for i, torrent := range torrents {
		if i == maxBulkNames {
			fmt.Fprintf(&text, "\n• and %d more", len(torrents)-i)
			break
		}
		text.WriteString("\n• " + cutText(torrent.Name, maxCutName))
	}
	return text.String()
}

// pressBulk opens a list's menu of bulk actions, or, given an action, asks
// to confirm it straight away. It notes which torrents the list shows now.
func (a *application) pressBulk(ctx context.Context, key screenKey, scr *screen, action string) (string, bool) {
	if scr.list == nil || action != bulkMenu && !a.bulkAllows(*scr.list, action) {
		return "This button no longer applies.", true
	}
	torrents, _, err := a.listTorrents(ctx, key.chatID, *scr.list, 0)
	if err != nil {
		return plainError(err), true
	}
	return a.redrawBulk(ctx, key, &screen{bulk: &bulkAction{spec: *scr.list, page: scr.page, hashes: hashesOf(torrents), action: action}}, "")
}

// pressBulkAction chooses an action from a bulk menu: a label picker for
// labelling, and a confirmation for the rest.
func (a *application) pressBulkAction(ctx context.Context, key screenKey, scr *screen, action string) (string, bool) {
	if scr.bulk == nil || scr.bulk.action != bulkMenu || action == bulkLabel || !a.bulkAllows(scr.bulk.spec, action) {
		return "This button no longer applies.", true
	}
	next, bulk := *scr, *scr.bulk
	bulk.action = action
	next.bulk = &bulk
	return a.redrawBulk(ctx, key, &next, "")
}

// redrawBulk shows a bulk screen in an existing message: the menu, a label
// picker, or a confirmation, for those of the torrents noted that the list
// still shows.
func (a *application) redrawBulk(ctx context.Context, key screenKey, scr *screen, toast string) (string, bool) {
	bulk := scr.bulk
	current, _, err := a.listTorrents(ctx, key.chatID, bulk.spec, bulkFields(bulk.action))
	if err != nil {
		return plainError(err), true
	}
	targets := bulkTargets(current, bulk.hashes)
	if len(targets) == 0 {
		return a.redrawList(ctx, key, bulk.spec, bulk.page, "None of those torrents is in the list any more.")
	}
	next := *scr
	if bulk.action == bulkMove {
		next.move = &moving{hashes: hashesOf(targets)}
		return a.redrawMove(ctx, key, &next)
	}
	var text string
	var keyboard *models.InlineKeyboardMarkup
	if bulk.action == bulkPick {
		if next.picks, err = a.labelChoices(ctx); err != nil {
			return plainError(err), true
		}
		text = fmt.Sprintf("Label %s: choose a label, or reply to this message with a new one.%s", bulk.spec.describe(len(targets)), namesOf(targets))
		rows := append(renderLabelPicker(next.picks, true), []models.InlineKeyboardButton{button("« Back", "back")})
		keyboard = &models.InlineKeyboardMarkup{InlineKeyboard: rows}
	} else {
		text, keyboard = a.renderBulk(bulk, targets)
	}
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	a.remember(key, &next)
	return toast, false
}

// renderBulk renders a bulk menu or confirmation for targets.
func (a *application) renderBulk(bulk *bulkAction, targets rtapi.Torrents) (string, *models.InlineKeyboardMarkup) {
	count := len(targets)
	back := []models.InlineKeyboardButton{button("« Back", "back")}
	if bulk.action == bulkMenu {
		text := fmt.Sprintf("What should happen to %s?%s", bulk.spec.describe(count), namesOf(targets))
		start, stop, check := button("▶ Start", "ba:"+bulkStart), button("⏸ Stop", "ba:"+bulkStop), button("🔍 Check", "ba:"+bulkCheck)
		rows := [][]models.InlineKeyboardButton{{start, stop, check}}
		if a.bulkAllows(bulk.spec, bulkScrub) {
			rows = [][]models.InlineKeyboardButton{{start, stop}, {check, button("🧽 Scrub", "ba:"+bulkScrub)}}
		}
		changes := []models.InlineKeyboardButton{button("🏷 Label", "ba:"+bulkPick), button("📣 Announce", "ba:"+bulkAnnounce)}
		if a.bulkAllows(bulk.spec, bulkMove) {
			changes = slices.Insert(changes, 1, button("📁 Move", "ba:"+bulkMove))
		}
		rows = append(rows, changes)
		var removals []models.InlineKeyboardButton
		if a.bulkAllows(bulk.spec, bulkDel) {
			removals = append(removals, button("🗑 Remove", "ba:"+bulkDel))
		}
		if a.bulkAllows(bulk.spec, bulkDelData) {
			removals = append(removals, button("💣 Remove + data", "ba:"+bulkDelData))
		}
		if len(removals) > 0 {
			rows = append(rows, removals)
		}
		return text, &models.InlineKeyboardMarkup{InlineKeyboard: append(rows, back)}
	}
	described := bulk.spec.describe(count)
	var question, confirm string
	switch bulk.action {
	case bulkStart:
		question, confirm = "Start "+described+"?", fmt.Sprintf("▶ Start %d", count)
		if missing := filterTorrents(targets, dataMissing); len(missing) > 0 {
			question += fmt.Sprintf("\n\n⚠️ The data of %d was missing. rTorrent looks for it again, and downloads what it does not find: is the disk mounted?\n", len(missing))
		}
	case bulkStop:
		question, confirm = "Stop "+described+"?", fmt.Sprintf("⏸ Stop %d", count)
	case bulkCheck:
		question, confirm = "Verify the data of "+described+"?", fmt.Sprintf("🔍 Check %d", count)
	case bulkScrub:
		question = fmt.Sprintf("Read the data of %s now, %s, and compare it with their hashes?", described, formatBytes(sizeOf(targets)))
		confirm = fmt.Sprintf("🧽 Scrub %d", count)
	case bulkAnnounce:
		question, confirm = "Have "+described+" announce to their trackers now?", fmt.Sprintf("📣 Announce %d", count)
	case bulkLabel:
		if bulk.label == "" {
			question, confirm = "Remove the label of "+described+"?", fmt.Sprintf("✖ Unlabel %d", count)
		} else {
			question, confirm = fmt.Sprintf("Label %s: %s?", described, bulk.label), fmt.Sprintf("🏷 Label %d", count)
		}
	case bulkDel:
		question, confirm = "Remove "+described+" from rTorrent? Their data stays on disk.", fmt.Sprintf("🗑 Remove %d", count)
	case bulkDelData:
		var size uint64
		for _, torrent := range targets {
			size += torrent.Completed
		}
		question = fmt.Sprintf("Remove %s and delete their data, %s, from disk? This cannot be undone.", described, formatBytes(size))
		confirm = fmt.Sprintf("💣 Delete %d + data", count)
	}
	yes := button(confirm, "bc")
	if bulk.action == bulkDelData {
		yes = dangerButton(confirm, "bc")
	}
	return question + namesOf(targets), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{yes, button("Cancel", "back")}}}
}

// confirmBulk does a confirmed bulk action.
func (a *application) confirmBulk(ctx context.Context, key screenKey, scr *screen) (string, bool) {
	bulk := scr.bulk
	if bulk == nil || slices.Contains([]string{bulkMenu, bulkPick, bulkMove, bulkDone}, bulk.action) || !a.bulkAllows(bulk.spec, bulk.action) {
		return "This button no longer applies.", true
	}
	return a.inBackground(ctx, key, scr.bulkDone(), func(ctx context.Context) string { return a.runBulk(ctx, key.chatID, bulk) })
}

// bulkDone is the screen that shows what a bulk action did.
func (scr *screen) bulkDone() *screen {
	return &screen{bulk: &bulkAction{spec: scr.bulk.spec, page: scr.bulk.page, action: bulkDone}}
}

// inBackground is background for what ends with a text, under which a button
// goes back to the list or card of back, if any.
func (a *application) inBackground(ctx context.Context, key screenKey, back *screen, do func(context.Context) string) (string, bool) {
	return a.background(ctx, key, func(ctx context.Context) (string, *models.InlineKeyboardMarkup, *screen) {
		outcome := do(ctx)
		if back == nil {
			return outcome, nil, nil
		}
		leave := button("« Back to the list", "back")
		if back.hash != "" {
			leave = button("« Back to the torrent", "n")
		}
		return outcome, &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{leave}}}, back
	})
}

// background does what a message asked about in the background, since it can
// take minutes, one at a time, and then shows what came of it in the message:
// the text, buttons, and screen that do returns. The message loses its buttons
// first, so a second tap does nothing.
func (a *application) background(ctx context.Context, key screenKey, do func(context.Context) (string, *models.InlineKeyboardMarkup, *screen)) (string, bool) {
	a.forget(key)
	const working = "Working on it…"
	if err := a.editScreen(ctx, key, working, nil); err != nil {
		return plainError(err), true
	}
	a.launch(ctx, func(ctx context.Context) {
		a.bulkMu.Lock()
		defer a.bulkMu.Unlock()
		outcome, keyboard, scr := do(ctx)
		if err := a.editScreen(ctx, key, outcome, keyboard); err != nil {
			a.send(ctx, key.chatID, outcome)
			return
		}
		if scr != nil {
			a.remember(key, scr)
		}
	})
	return working, false
}

// keepTelling has a message say how far something is, until the function it
// returns is called.
func (a *application) keepTelling(ctx context.Context, key screenKey, keyboard *models.InlineKeyboardMarkup, progress func() string) (stop func()) {
	telling, done := context.WithCancel(ctx)
	ended := make(chan struct{})
	a.launch(ctx, func(ctx context.Context) {
		defer close(ended)
		// The longer it takes, the less often it is said.
		for wait := a.interval; !a.noLive && waitFor(telling, wait); wait += wait / 50 {
			a.editScreen(ctx, key, progress(), keyboard)
		}
	})
	return func() {
		done()
		<-ended // or it could come after what is said next
	}
}

// runBulk does a bulk action on those of the torrents noted that the list
// still shows, and says what happened.
func (a *application) runBulk(ctx context.Context, chatID int64, bulk *bulkAction) string {
	current, _, err := a.listTorrents(ctx, chatID, bulk.spec, bulkFields(bulk.action))
	if err != nil {
		return "Nothing was done: " + plainError(err)
	}
	targets := bulkTargets(current, bulk.hashes)
	if len(targets) == 0 {
		return "Nothing was done: none of those torrents is in the list any more."
	}
	var note string
	if left := len(bulk.hashes) - len(targets); left > 0 {
		note = fmt.Sprintf("\n\nNot touched: %s that left the list meanwhile.", plural(left, "torrent"))
	}
	switch bulk.action {
	case bulkDelData:
		return a.removeTorrentsWithData(ctx, hashesOf(targets)).report() + note
	case bulkScrub:
		if err := a.readNow(ctx, chatID, targets); err != nil {
			return "Nothing was read: " + plainError(err)
		}
		return "Reading the data of " + plural(len(targets), "torrent") + ". A message of its own says how far that is." + namesOf(targets) + note
	}
	done, err := a.act(ctx, bulk.action, bulk.label, targets)
	if err != nil {
		a.logger.Printf("[ERROR] %s %s: %s", bulk.action, plural(len(targets), "torrent"), err)
		return mutationError(bulk.action, targets, err) + note
	}
	return done + note
}

// act has rTorrent do something with targets, and returns what to say when it
// is done.
func (a *application) act(ctx context.Context, action, label string, targets rtapi.Torrents) (done string, err error) {
	count, names := plural(len(targets), "torrent"), namesOf(targets)
	switch action {
	case bulkStart:
		idle, err := a.startTorrents(ctx, targets)
		return startText(targets, idle), err
	case bulkStop:
		return "Stopped " + count + "." + names, a.rtorrent.StopContext(ctx, targets...)
	case bulkCheck:
		return "Checking " + count + "." + names, a.rtorrent.CheckContext(ctx, targets...)
	case bulkAnnounce:
		return "Announced " + count + "." + names, a.rtorrent.AnnounceContext(ctx, targets...)
	case bulkLabel:
		done = fmt.Sprintf("Labelled %s: %s.", count, label)
		if label == "" {
			done = "Removed the label of " + count + "."
		}
		return done + names, a.rtorrent.SetLabelContext(ctx, encodeLabel(label), targets...)
	case bulkDel:
		return "Removed " + count + " from rTorrent; their data stays on disk." + names, a.remove(ctx, targets...)
	}
	return "", fmt.Errorf("there is no action %q", action)
}

// remove has rTorrent forget torrents, and leaves their data where it is. That
// one is gone already, since somebody else removed it, is no failure.
func (a *application) remove(ctx context.Context, torrents ...*rtapi.Torrent) error {
	err := a.rtorrent.DeleteMetadataContext(ctx, torrents...)
	var batch *rtapi.BatchError
	if !errors.As(err, &batch) {
		return err
	}
	maps.DeleteFunc(batch.Failed, func(_ string, reason error) bool { return errors.Is(reason, rtapi.ErrNotFound) })
	if len(batch.Failed)+len(batch.Unconfirmed) == 0 {
		return nil
	}
	return err
}

// A removal is what removing torrents with their data did. deldata removes
// one torrent this way, and lists and rules remove many.
type removal struct {
	// refused says why nothing was done, when nothing was.
	refused string
	// targets are the torrents asked for that were loaded, as first listed;
	// kept are those of them that stay loaded, with their data, and why.
	targets rtapi.Torrents
	kept    map[*rtapi.Torrent]string
	// erased are the targets rTorrent removed, and dataKept those of them
	// whose data stays, and why.
	erased   rtapi.Torrents
	dataKept map[*rtapi.Torrent]string
	// leftovers are the deleted torrents whose folders held files that were
	// not theirs, which stay, and what stayed.
	leftovers map[*rtapi.Torrent]string
	// unchecked is why the torrents could not be listed after leaving many
	// were removed, so that no data was deleted.
	unchecked error
	leaving   int
}

// errDataOff is why no data is deleted without a data root.
var errDataOff = errors.New("deleting data is off; set -data-root to the directory on this machine where rTorrent keeps data")

// removeTorrentsWithData removes torrents, named by hash, from rTorrent and
// deletes their data, with deldata's safeguards: data is deleted only inside
// -data-root, never through a symbolic link, and never while another torrent
// may use it. A torrent whose data overlaps that of a torrent that stays
// loaded is kept, with its data, and nothing is removed while rTorrent has
// not said where some torrent's data is. Torrents are erased first, and data
// is deleted only once rTorrent has let go of every torrent that used it.
func (a *application) removeTorrentsWithData(ctx context.Context, hashes []string) removal {
	r := removal{kept: make(map[*rtapi.Torrent]string), dataKept: make(map[*rtapi.Torrent]string), leftovers: make(map[*rtapi.Torrent]string)}
	if a.dataRootPath() == "" {
		r.refused = errDataOff.Error()
		return r
	}
	all, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{})
	if err != nil {
		r.refused = plainError(err)
		return r
	}
	data := a.locate(all)
	if data.unknown != nil {
		r.refused = a.unlocated(data.unknown).Error() + ", and they may share it"
		return r
	}
	r.targets = bulkTargets(all, hashes)
	going := make(map[*rtapi.Torrent]bool)
	for _, torrent := range r.targets {
		if err := a.checkDeletable(torrent); err != nil {
			r.kept[torrent] = err.Error()
			continue
		}
		going[torrent] = true
	}
	// A torrent goes only when every torrent that shares its data goes too.
	overlaps := make(map[*rtapi.Torrent]rtapi.Torrents, len(going))
	for torrent := range going {
		overlaps[torrent] = filterTorrents(data.sharing(data.paths[torrent]), func(other *rtapi.Torrent) bool { return other != torrent })
	}
	settle := func() {
		for changed := true; changed; {
			changed = false
			for _, torrent := range r.targets {
				if !going[torrent] {
					continue
				}
				if stays := slices.IndexFunc(overlaps[torrent], func(other *rtapi.Torrent) bool { return !going[other] }); stays >= 0 {
					delete(going, torrent)
					r.kept[torrent] = "its data overlaps that of " + overlaps[torrent][stays].Name + ", which stays"
					changed = true
				}
			}
		}
	}
	settle()
	// rTorrent lists a torrent's files only while it has the torrent, so a
	// multi-file torrent's are listed before it goes: only they are deleted.
	// One whose files cannot be listed stays, and so do those it shares with.
	files := make(map[*rtapi.Torrent][]rtapi.File)
	for _, torrent := range r.targets {
		if !going[torrent] || !torrent.MultiFile {
			continue
		}
		list, err := a.rtorrent.FilesContext(ctx, torrent.Hash)
		if err != nil {
			delete(going, torrent)
			r.kept[torrent] = "its files could not be listed: " + plainError(err)
			continue
		}
		files[torrent] = list
	}
	settle()

	leaving := filterTorrents(r.targets, func(torrent *rtapi.Torrent) bool { return going[torrent] })
	if len(leaving) == 0 {
		return r
	}
	eraseErr := a.remove(ctx, leaving...)
	// Also when the bot was told to stop since: data that no torrent has any more
	// would stay for good.
	fresh, err := a.rtorrent.ListContext(toSay(ctx), rtapi.ListOptions{})
	if err != nil {
		// Which torrents went is unknown, so no data is deleted.
		a.logger.Printf("[ERROR] listing torrents after removing %d: %s", len(leaving), err)
		r.unchecked, r.leaving = err, len(leaving)
		return r
	}
	r.erased, r.dataKept, r.leftovers = a.deleteErasedData(leaving, data.paths, fresh, files)
	for _, torrent := range leaving {
		if slices.Contains(r.erased, torrent) {
			continue
		}
		r.kept[torrent] = "rTorrent did not remove it"
		var batch *rtapi.BatchError
		if errors.As(eraseErr, &batch) {
			r.kept[torrent] += ": " + refusal(cmp.Or(batch.Failed[torrent.Hash], batch.Err))
		}
	}
	if eraseErr != nil {
		a.logger.Printf("[ERROR] removing %d torrents with their data: %s", len(leaving), eraseErr)
	}
	return r
}

// add adds what a later removal did, of other torrents.
func (r *removal) add(later removal) {
	if r.targets == nil {
		*r = later
		return
	}
	r.targets, r.erased = append(r.targets, later.targets...), append(r.erased, later.erased...)
	maps.Copy(r.kept, later.kept)
	maps.Copy(r.dataKept, later.dataKept)
	maps.Copy(r.leftovers, later.leftovers)
	r.unchecked, r.leaving = later.unchecked, later.leaving
}

// deleted returns the torrents removed with their data.
func (r removal) deleted() rtapi.Torrents {
	return filterTorrents(r.erased, func(torrent *rtapi.Torrent) bool {
		_, kept := r.dataKept[torrent]
		return !kept
	})
}

// report says what a removal of many torrents did.
func (r removal) report() string {
	switch {
	case r.refused != "":
		return "Nothing was done: " + r.refused + "."
	case r.unchecked != nil:
		return fmt.Sprintf("rTorrent was asked to remove %s, but they could not be listed afterwards (%s), so no data was deleted. Check the list before trying again.",
			plural(r.leaving, "torrent"), plainError(r.unchecked)) + keptReport(r.targets, r.kept)
	}
	var report strings.Builder
	var size uint64
	deleted := r.deleted()
	for _, torrent := range deleted {
		size += torrent.Completed
	}
	switch {
	case len(deleted) > 0:
		fmt.Fprintf(&report, "Removed %s and deleted their data, %s.%s", plural(len(deleted), "torrent"), formatBytes(size), namesOf(deleted))
	case len(r.erased) == 0:
		report.WriteString("Nothing was removed.")
	}
	if len(r.leftovers) > 0 {
		fmt.Fprintf(&report, "\n\nFiles that were not the torrents' own stayed:%s", reasons(deleted, r.leftovers))
	}
	if len(r.dataKept) > 0 {
		fmt.Fprintf(&report, "\n\nRemoved %s from rTorrent, but kept their data:%s", plural(len(r.dataKept), "torrent"), reasons(r.erased, r.dataKept))
	}
	report.WriteString(keptReport(r.targets, r.kept))
	return strings.TrimLeft(report.String(), "\n")
}

// keptReport says which targets stayed loaded, with their data, and why.
func keptReport(targets rtapi.Torrents, kept map[*rtapi.Torrent]string) string {
	if len(kept) == 0 {
		return ""
	}
	return fmt.Sprintf("\n\nKept %s loaded, with their data:%s", plural(len(kept), "torrent"), reasons(targets, kept))
}

// deleteErasedData deletes the data of those of leaving that are not in
// fresh, the torrents rTorrent has once it erased leaving, and returns them,
// with why it kept the data of any: data that a torrent still loaded
// overlaps is kept. files are the multi-file torrents' files, as rTorrent
// listed them before they went. It also returns, for torrents whose folders
// held files that were not theirs, which stayed, what stayed.
func (a *application) deleteErasedData(leaving rtapi.Torrents, paths map[*rtapi.Torrent]string, fresh rtapi.Torrents,
	files map[*rtapi.Torrent][]rtapi.File) (erased rtapi.Torrents, dataKept, leftovers map[*rtapi.Torrent]string) {
	dataKept, leftovers = make(map[*rtapi.Torrent]string), make(map[*rtapi.Torrent]string)
	loaded := make(map[string]bool, len(fresh))
	for _, torrent := range fresh {
		loaded[strings.ToUpper(torrent.Hash)] = true
	}
	erased = filterTorrents(leaving, func(torrent *rtapi.Torrent) bool { return !loaded[strings.ToUpper(torrent.Hash)] })
	freshData := a.locate(fresh)
	// Data inside other data goes first, so that a folder holding another
	// torrent's folder is empty of it by the time the folder's own turn comes.
	order := slices.Clone(erased)
	slices.SortStableFunc(order, func(x, y *rtapi.Torrent) int { return cmp.Compare(pathDepth(paths[y]), pathDepth(paths[x])) })
	var removed rtapi.Torrents
	for _, torrent := range order {
		path := paths[torrent]
		if freshData.unknown != nil {
			dataKept[torrent] = a.unlocated(freshData.unknown).Error() + ", so it may share it"
			continue
		}
		if users := freshData.sharing(path); len(users) > 0 {
			dataKept[torrent] = "its data overlaps that of " + users[0].Name + ", which is loaded"
			continue
		}
		root, relative, err := validateTorrentData(a.dataRootPath(), a.dataPath(torrent))
		if errors.Is(err, fs.ErrNotExist) && slices.ContainsFunc(removed, func(other *rtapi.Torrent) bool { return containsPath(paths[other], path) }) {
			continue // it went with data deleted before, such as a cross-seed's
		}
		if err != nil {
			dataKept[torrent] = err.Error()
			continue
		}
		err = deleteData(root, relative, torrent.MultiFile, files[torrent])
		root.Close()
		if err != nil {
			a.logger.Printf("[ERROR] deleting the data of %s: %s", torrent.Name, err)
			dataKept[torrent] = "deleting it failed: " + err.Error()
			continue
		}
		removed = append(removed, torrent)
	}
	// Once every torrent's files are gone, what is left in their folders was
	// none of theirs.
	for _, torrent := range removed {
		if count := a.filesLeft(a.dataPath(torrent)); count > 0 {
			leftovers[torrent] = fmt.Sprintf("%s that %s not part of it %s in %s", plural(count, "file"),
				map[bool]string{true: "is", false: "are"}[count == 1], map[bool]string{true: "stays", false: "stay"}[count == 1], a.dataPath(torrent))
		}
	}
	return erased, dataKept, leftovers
}

// deleteData deletes a torrent's data at relative, inside root: the file of a
// single-file torrent, or the files a multi-file torrent lists, and then the
// folders they leave empty, the torrent's own included. Anything else in its
// folder stays, with the folder: the folder may be one the torrent shares,
// as when it was added without a folder of its own.
func deleteData(root *os.Root, relative string, multiFile bool, files []rtapi.File) error {
	if !multiFile {
		return root.Remove(relative)
	}
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = filepath.FromSlash(file.Path)
		if !filepath.IsLocal(names[i]) {
			return fmt.Errorf("rTorrent lists the file %q, which is not inside the torrent's folder", file.Path)
		}
	}
	data, err := root.OpenRoot(relative)
	if err != nil {
		return err
	}
	folders := make(map[string]bool)
	for _, name := range names {
		if err := data.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			data.Close()
			return err
		}
		for folder := filepath.Dir(name); folder != "."; folder = filepath.Dir(folder) {
			folders[folder] = true
		}
	}
	// Folders go deepest first; one that holds anything else stays.
	for _, folder := range slices.SortedFunc(maps.Keys(folders), func(x, y string) int {
		return cmp.Or(cmp.Compare(pathDepth(y), pathDepth(x)), cmp.Compare(x, y))
	}) {
		data.Remove(folder)
	}
	left, err := countFiles(data)
	data.Close() // Windows deletes no folder that is open
	if err != nil || left > 0 {
		return err
	}
	// Only empty folders are left, if any.
	return root.RemoveAll(relative)
}

// countFiles counts what a folder holds besides folders: files, and
// symbolic links, which it does not follow.
func countFiles(folder *os.Root) (int, error) {
	count := 0
	err := fs.WalkDir(folder.FS(), ".", func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			count++
		}
		return err
	})
	return count, err
}

// filesLeft counts the files left at path, a torrent's data inside the data
// root: none when it is gone or is a file, which deleting removed.
func (a *application) filesLeft(path string) int {
	relative, err := containedRelative(a.dataRootPath(), path)
	if err != nil {
		return 0
	}
	root, err := os.OpenRoot(a.dataRootPath())
	if err != nil {
		return 0
	}
	defer root.Close()
	folder, err := root.OpenRoot(relative)
	if err != nil {
		return 0
	}
	defer folder.Close()
	count, _ := countFiles(folder)
	return count
}

// reasons lists, in the order of torrents, each torrent in why with the
// reason, up to maxBulkNames.
func reasons(torrents rtapi.Torrents, why map[*rtapi.Torrent]string) string {
	var text strings.Builder
	listed := 0
	for _, torrent := range torrents {
		reason, ok := why[torrent]
		if !ok {
			continue
		}
		if listed == maxBulkNames {
			fmt.Fprintf(&text, "\n• and %d more", len(why)-listed)
			break
		}
		fmt.Fprintf(&text, "\n• %s: %s", cutText(torrent.Name, maxCutName), reason)
		listed++
	}
	return text.String()
}

// checkDeletable says why a torrent's data cannot be deleted, if it cannot:
// it must be inside -data-root, exist, and not be a symbolic link.
func (a *application) checkDeletable(torrent *rtapi.Torrent) error {
	root, _, err := validateTorrentData(a.dataRootPath(), a.dataPath(torrent))
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("it has no data where rTorrent says, so remove it without its data instead")
	}
	if err != nil {
		return err
	}
	return root.Close()
}
