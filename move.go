package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// Moving puts torrents' data into another folder, where rTorrent goes on with
// it: with /move, with 📁 on a card or in a list's menu, or by a rule. rTorrent
// does it itself (rtapi's MoveData), by renaming, so it takes as long for much
// data as for little, and the disk need not be reachable from here.
//
// Torrents with the same data, as cross-seeds have, move together. Data stays
// where it is while another torrent has a part of it, or may have, and so does
// a folder that may hold more than the torrent's own data.

const (
	// maxFolderChoices is how many folders a picker offers, the most used first.
	maxFolderChoices = 20
	// moveFields are what tells which data can move.
	moveFields = rtapi.FieldName | rtapi.FieldState | rtapi.FieldPath
	moveUsage  = "move: use move HASH... FOLDER, with a folder inside the download folder, or move HASH to choose one"
)

// A moving is a question about torrents' data: into which folder, while folder
// is "", and then whether to move it there.
type moving struct {
	hashes []string // the torrents
	folder string
}

// A movePlan is what it takes to have torrents' data in a folder.
type movePlan struct {
	root, folder string // the download root, and the folder, inside it
	// groups are the torrents to move, those with the same data together, and
	// along those of them that nobody asked for.
	groups []rtapi.Torrents
	along  rtapi.Torrents
	// there are the torrents whose data is in the folder already, and stays are
	// those whose data cannot move, in order, and why.
	there rtapi.Torrents
	asked rtapi.Torrents
	stays map[*rtapi.Torrent]string
	// unused says that no torrent has data in the folder yet.
	unused bool
}

// remotePath is where a torrent's data is on rTorrent's machine, or "" when
// that is not known.
func remotePath(torrent *rtapi.Torrent) string {
	if place := filepath.ToSlash(dataPath(torrent)); path.IsAbs(place) {
		return path.Clean(place)
	}
	return ""
}

// seenHere is a path of rTorrent's machine as this one has it, where symbolic
// links can be followed, or the same path when this one does not have it.
func (a *application) seenHere(remote string) string {
	remote = filepath.FromSlash(remote)
	return cmp.Or(a.paths.local(remote), remote)
}

// planMove works out what it takes to have the data of torrents, named by
// hash, in a folder, which it checks like that of a download.
func (a *application) planMove(ctx context.Context, hashes []string, folder string) (*movePlan, error) {
	root, err := a.downloadRootPath(ctx)
	if err != nil {
		return nil, err
	}
	if folder, err = confineDirectory(root, folder); err != nil {
		return nil, err
	}
	all, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: moveFields})
	if err != nil {
		return nil, err
	}
	data := mapData(all, func(torrent *rtapi.Torrent) string {
		if place := remotePath(torrent); place != "" {
			return a.seenHere(place)
		}
		return ""
	})
	if data.unknown != nil {
		return nil, errors.New("rTorrent did not report where " + data.unknown.Name + " keeps its data, and they may share it")
	}
	plan := &movePlan{root: path.Clean(root), folder: folder, asked: bulkTargets(all, hashes), stays: make(map[*rtapi.Torrent]string), unused: true}
	same := make(map[string]rtapi.Torrents, len(all))
	for _, torrent := range all {
		place := remotePath(torrent)
		same[place] = append(same[place], torrent)
		plan.unused = plan.unused && !isInside(folder, place)
	}
	reasons := make(map[string]string)     // why data does not move, by where it is
	taken := make(map[string]string)       // what will be called something in the folder
	asked := make(map[*rtapi.Torrent]bool) // which torrents were asked for
	for _, torrent := range plan.asked {
		asked[torrent] = true
	}
	for _, torrent := range plan.asked {
		place := remotePath(torrent)
		if path.Dir(place) == folder {
			plan.there = append(plan.there, torrent)
			continue
		}
		reason, known := reasons[place]
		if !known {
			group := same[place]
			reason = a.immovable(data, group, folder)
			if other, ok := taken[path.Base(place)]; ok {
				reason = cutText(other, maxCutName) + ", which moves there too, has the same name"
			}
			reasons[place] = reason
			if reason == "" {
				taken[path.Base(place)] = torrent.Name
				plan.groups = append(plan.groups, group)
				plan.along = append(plan.along, filterTorrents(group, func(other *rtapi.Torrent) bool { return !asked[other] })...)
			}
		}
		if reason != "" {
			plan.stays[torrent] = reason
		}
	}
	return plan, nil
}

// isInside reports whether a slash-separated path is inside a folder.
func isInside(folder, place string) bool {
	return strings.HasPrefix(place, strings.TrimSuffix(folder, "/")+"/")
}

// immovable says why the data of a group, which its torrents share, cannot
// move into a folder, or "" when nothing here speaks against it: rTorrent looks
// at the disk before it moves anything.
func (a *application) immovable(data *dataMap, group rtapi.Torrents, folder string) string {
	place := remotePath(group[0])
	named := false
	for _, torrent := range group {
		switch {
		case strings.EqualFold(torrent.Name, torrent.Hash+".meta"):
			return "it is a magnet link that has no metadata yet"
		case torrent.State == rtapi.Hashing:
			return "rTorrent is checking its data"
		}
		named = named || strings.ReplaceAll(torrent.Name, "/", "_") == path.Base(place)
	}
	for _, other := range data.sharing(data.paths[group[0]]) {
		if !slices.Contains(group, other) {
			return "its data overlaps that of " + cutText(other.Name, maxCutName)
		}
	}
	to := path.Join(folder, path.Base(place))
	switch {
	case group[0].MultiFile && !named:
		return "its folder, " + place + ", is not named after it, and may hold other files"
	case isInside(place, to):
		return "that folder is part of its data"
	}
	there := make(linkResolver).resolve(a.seenHere(to))
	for _, other := range data.sharing(there) {
		if containsPath(there, data.paths[other]) {
			return cutText(other.Name, maxCutName) + " has its data at " + to
		}
	}
	return ""
}

// nameOf is what a folder of the download root is called in messages.
func (p *movePlan) nameOf(folder string) string { return folderName(p.root, folder) }

func folderName(root, folder string) string {
	if folder == root {
		return "the download folder"
	}
	return strings.TrimPrefix(folder, strings.TrimSuffix(root, "/")+"/")
}

// question asks whether to do what a plan says, or says why there is nothing to
// do.
func (p *movePlan) question() string {
	var text strings.Builder
	to := p.nameOf(p.folder)
	from := make(map[*rtapi.Torrent]string)
	var going rtapi.Torrents
	for _, group := range p.groups {
		for _, torrent := range group {
			if !slices.Contains(p.along, torrent) {
				from[torrent] = "from " + p.nameOf(path.Dir(remotePath(torrent)))
				going = append(going, torrent)
			}
		}
	}
	switch {
	case len(going) == 1:
		fmt.Fprintf(&text, "Move %s %s to %s?", cutText(going[0].Name, maxCutName), from[going[0]], to)
	case len(going) > 1:
		fmt.Fprintf(&text, "Move %s to %s?%s", plural(len(going), "torrent"), to, reasons(going, from))
	case len(p.asked) == 0:
		return "None of those torrents is loaded any more."
	case len(p.asked) == 1 && len(p.there) == 1:
		return "The data of " + cutText(p.there[0].Name, maxCutName) + " is in " + to + " already."
	default:
		fmt.Fprintf(&text, "Nothing can move to %s.", to)
	}
	if len(p.along) > 0 {
		text.WriteString("\n\nWith the same data, and so moving along:" + namesOf(p.along))
	}
	if len(going) > 0 && p.unused {
		fmt.Fprintf(&text, "\n\nNo torrent has data in %s yet.", to)
	}
	text.WriteString(p.others("Not moving:", p.stays))
	return cutText(text.String(), maxPageText)
}

// others says which torrents asked for are in the folder already, and, under a
// title, which stay where they are, and why.
func (p *movePlan) others(title string, stays map[*rtapi.Torrent]string) string {
	var text string
	if len(p.there) > 0 {
		text += "\n\nThere already:" + namesOf(p.there)
	}
	if len(stays) > 0 {
		text += "\n\n" + title + reasons(p.asked, stays)
	}
	return text
}

// A moved is what became of a plan.
type moved struct {
	plan *movePlan
	// done are the torrents whose data moved, and idle those of them that ran
	// before, and do not now, and why.
	done rtapi.Torrents
	idle map[*rtapi.Torrent]string
	// stays are the torrents asked for whose data did not move, and why.
	stays map[*rtapi.Torrent]string
}

// move does what a plan says, one group of torrents after another.
func (a *application) move(ctx context.Context, plan *movePlan) moved {
	result := moved{plan: plan, stays: plan.stays}
	// The folder as a path inside the download root, which is "." itself.
	inside := cmp.Or(strings.TrimPrefix(strings.TrimPrefix(plan.folder, strings.TrimSuffix(plan.root, "/")), "/"), ".")
	down := ""
	for _, group := range plan.groups {
		reason := down
		if reason == "" {
			reason, down = a.moveGroup(ctx, plan, group, inside)
		}
		if reason == "" {
			result.done = append(result.done, group...)
			continue
		}
		for _, torrent := range group {
			if !slices.Contains(plan.along, torrent) {
				result.stays[torrent] = reason
			}
		}
	}
	ran := filterTorrents(result.done, func(torrent *rtapi.Torrent) bool { return torrent.Active })
	if len(ran) > 0 {
		result.idle = a.notRunning(ctx, ran)
	}
	return result
}

// moveGroup moves the data that the torrents of a group share, and says why it
// did not, if it did not. down is why no other group is to be tried, if so.
func (a *application) moveGroup(ctx context.Context, plan *movePlan, group rtapi.Torrents, inside string) (reason, down string) {
	err := a.rtorrent.MoveDataContext(ctx, plan.root, inside, group...)
	if err == nil {
		return "", ""
	}
	a.logger.Printf("[ERROR] moving the data of %s to %s: %s", group[0].Name, plan.folder, err)
	reason = strings.TrimPrefix(plainError(err), "move data: ")
	if !unanswered(err) {
		return reason, ""
	}
	// rTorrent may have done it. Once it answers again, it is done with that.
	current, err := a.rtorrent.GetTorrentsContext(ctx, hashesOf(group)...)
	switch {
	case err != nil || len(current) == 0:
		return reason + ", so look where it is before trying again", "it was not tried, since " + reason
	case path.Dir(remotePath(current[0])) == plan.folder:
		return "", ""
	}
	return reason, ""
}

// report says what became of a plan.
func (m moved) report() string {
	var text strings.Builder
	to := m.plan.nameOf(m.plan.folder)
	switch len(m.done) {
	case 0:
		text.WriteString("Nothing moved to " + to + ".")
	case 1:
		fmt.Fprintf(&text, "Moved %s to %s.", cutText(m.done[0].Name, maxCutName), to)
	default:
		fmt.Fprintf(&text, "Moved %s to %s.%s", plural(len(m.done), "torrent"), to, namesOf(m.done))
	}
	if len(m.idle) > 0 {
		text.WriteString("\n\n⚠️ Running before, and not now:" + reasons(m.done, m.idle))
	}
	text.WriteString(m.plan.others("Not moved:", m.stays))
	return cutText(text.String(), maxPageText)
}

// moveNow moves torrents, named by hash, into a folder, and says what came of
// it.
func (a *application) moveNow(ctx context.Context, hashes []string, folder string) string {
	plan, err := a.planMove(ctx, hashes, folder)
	switch {
	case err != nil:
		return "Nothing was moved: " + plainError(err)
	case len(plan.groups) == 0:
		return plan.question()
	}
	return a.move(ctx, plan).report()
}

// moveTorrents answers /move HASH... FOLDER by asking whether to, and /move
// HASH by asking for the folder.
func (a *application) moveTorrents(ctx context.Context, chatID int64, arguments []string) {
	words := quotedFields(strings.Join(arguments, " "))
	if len(words) == 0 {
		a.send(ctx, chatID, moveUsage)
		return
	}
	folder := ""
	if last := len(words) - 1; last > 0 {
		words, folder = words[:last], words[last]
	}
	torrents, err := a.selected(ctx, words, false)
	if err != nil {
		a.send(ctx, chatID, "move: "+plainError(err))
		return
	}
	scr := &screen{move: &moving{hashes: hashesOf(torrents), folder: folder}}
	text, keyboard, err := a.renderMove(ctx, scr)
	switch {
	case err != nil:
		a.send(ctx, chatID, "move: "+plainError(err))
	case keyboard == nil:
		a.send(ctx, chatID, text)
	default:
		a.sendScreen(ctx, chatID, text, keyboard, scr)
	}
}

// renderMove renders the question a screen asks about moving torrents, and
// notes the folders it offers. The keyboard is nil when there is nothing to
// choose, nor anywhere to go back to.
func (a *application) renderMove(ctx context.Context, scr *screen) (string, *models.InlineKeyboardMarkup, error) {
	if scr.move.folder == "" {
		return a.renderFolderPicker(ctx, scr)
	}
	plan, err := a.planMove(ctx, scr.move.hashes, scr.move.folder)
	if err != nil {
		return "", nil, err
	}
	scr.move.folder = plan.folder
	if len(plan.groups) == 0 {
		if scr.bulk == nil && scr.hash == "" {
			return plan.question(), nil, nil
		}
		return plan.question(), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{scr.leave("« Back")}}}, nil
	}
	return plan.question(), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{button("📁 Move", "mv:go"), scr.leave("Cancel")},
	}}, nil
}

// leave is the button that leaves a question about moving, for the card or the
// list it was asked on.
func (scr *screen) leave(text string) models.InlineKeyboardButton {
	switch {
	case scr.bulk != nil:
		return button(text, "back")
	case scr.hash != "":
		return button(text, "n")
	}
	return button("Cancel", "mv:no")
}

// renderFolderPicker offers the folders that hold torrents' data, the most used
// first, but for one that all of the torrents to move are in already.
func (a *application) renderFolderPicker(ctx context.Context, scr *screen) (string, *models.InlineKeyboardMarkup, error) {
	root, err := a.downloadRootPath(ctx)
	if err != nil {
		return "", nil, err
	}
	if root, err = confineDirectory(root, "."); err != nil {
		return "", nil, err
	}
	all, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: moveFields})
	if err != nil {
		return "", nil, err
	}
	torrents := bulkTargets(all, scr.move.hashes)
	if len(torrents) == 0 {
		return "", nil, rtapi.ErrNotFound
	}
	counts, now := make(map[string]int), make(map[string]int)
	for _, torrent := range all {
		if folder := path.Dir(remotePath(torrent)); folder == root || isInside(root, folder) {
			counts[folder]++
		}
	}
	for _, torrent := range torrents {
		now[path.Dir(remotePath(torrent))]++
	}
	var text strings.Builder
	if len(torrents) == 1 {
		fmt.Fprintf(&text, "Move %s", cutText(torrents[0].Name, maxCutName))
	} else {
		fmt.Fprintf(&text, "Move %s", plural(len(torrents), "torrent"))
	}
	if len(now) == 1 {
		for folder := range now {
			fmt.Fprintf(&text, " from %s", folderName(root, folder))
			delete(counts, folder)
		}
	}
	text.WriteString(" to which folder? ")
	scr.picks = slices.SortedFunc(maps.Keys(counts), func(x, y string) int {
		return cmp.Or(cmp.Compare(counts[y], counts[x]), cmp.Compare(x, y))
	})
	scr.picks = scr.picks[:min(len(scr.picks), maxFolderChoices)]
	if len(scr.picks) > 0 {
		text.WriteString("Choose one, or reply to this message with another, such as movies/new.")
	} else {
		text.WriteString("Reply to this message with one, such as movies/new.")
	}
	if len(torrents) > 1 {
		text.WriteString(namesOf(torrents))
	}
	var rows [][]models.InlineKeyboardButton
	for i, folder := range scr.picks {
		if i%2 == 0 {
			rows = append(rows, nil)
		}
		last := &rows[len(rows)-1]
		*last = append(*last, button("📁 "+folderButton(folderName(root, folder)), "mv:"+strconv.Itoa(i)))
	}
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: append(rows, []models.InlineKeyboardButton{scr.leave("« Back")})}, nil
}

// folderButton cuts a folder's name for a button, keeping its end, which tells
// it from others.
func folderButton(name string) string {
	if utf8.RuneCountInString(name) <= maxButtonRunes {
		return name
	}
	runes := []rune(name)
	return "…" + string(runes[len(runes)-maxButtonRunes+1:])
}

// redrawMove shows the question about moving that scr asks in an existing
// message.
func (a *application) redrawMove(ctx context.Context, key screenKey, scr *screen) (string, bool) {
	text, keyboard, err := a.renderMove(ctx, scr)
	if err != nil {
		return plainError(err), true
	}
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	if keyboard == nil {
		a.forget(key)
	} else {
		a.remember(key, scr)
	}
	return "", false
}

// chooseFolder asks whether to move into a folder that was chosen.
func (a *application) chooseFolder(ctx context.Context, key screenKey, scr *screen, folder string) (string, bool) {
	next := *scr
	next.move, next.picks = &moving{hashes: scr.move.hashes, folder: folder}, nil
	return a.redrawMove(ctx, key, &next)
}

// typedFolder takes a folder typed in reply to a picker.
func (a *application) typedFolder(ctx context.Context, chatID int64, key screenKey, scr *screen, text string) {
	folder := strings.Join(quotedFields(text), " ")
	if folder == "" {
		return
	}
	if problem, failed := a.chooseFolder(ctx, key, scr, folder); failed {
		a.send(ctx, chatID, "move: "+problem)
		return
	}
	a.send(ctx, chatID, "See the message you replied to.")
}

// pressMove answers the buttons of a question about moving.
func (a *application) pressMove(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	const stale = "This button no longer applies."
	switch {
	case scr.move == nil:
		return stale, true
	case choice == "no":
		a.forget(key)
		a.editScreen(ctx, key, "Nothing was moved.", nil) // logs its own failure
		return "", false
	case choice == "go" && scr.move.folder != "":
		var back *screen
		switch {
		case scr.bulk != nil:
			back = scr.bulkDone()
		case scr.hash != "":
			back = &screen{hash: scr.hash, parent: scr.parent}
		}
		return a.inBackground(ctx, key, back, func(ctx context.Context) string { return a.moveNow(ctx, scr.move.hashes, scr.move.folder) })
	}
	index, err := strconv.Atoi(choice)
	if err != nil || index < 0 || index >= len(scr.picks) {
		return stale, true
	}
	return a.chooseFolder(ctx, key, scr, scr.picks[index])
}

// checkFolder says why a rule cannot move data into a folder, if it cannot.
func (a *application) checkFolder(ctx context.Context, folder string) error {
	root, err := a.downloadDirectory(ctx, ".")
	if err != nil {
		return err
	}
	directory, err := confineDirectory(root, folder)
	if err == nil && directory == root {
		err = errors.New("name a folder inside the download folder, where all data is already")
	}
	return err
}

// movesAgain is how long a rule waits before it tries again to move data that
// did not move, which doubles each time, up to a day.
const movesAgain = time.Hour

// A retry is when to try again what failed, and how long to wait after that.
type retry struct {
	at   time.Time
	wait time.Duration
}

// hashMark is what the state keeps of a torrent that a rule moved, or told of.
func hashMark(hash string) string { return strings.ToUpper(hash[:min(len(hash), 16)]) }

// movedBefore returns the marks of the torrents that a rule moved.
func (a *application) movedBefore(rule torrentRule) map[string]bool {
	before := make(map[string]bool)
	a.state.read(func(data *stateData) {
		for _, mark := range data.Moved[rule.Name] {
			before[mark] = true
		}
	})
	return before
}

// toMove returns those of targets that a rule which moves data is to move now.
// Data inside its folder is there, however deep. A torrent that the rule moved
// before, and that is elsewhere, was moved since by a person or another rule,
// and stays: two rules must not pass it back and forth.
func (a *application) toMove(ctx context.Context, now time.Time, rule torrentRule, memory *ruleMemory, targets rtapi.Torrents) (rtapi.Torrents, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	folder, err := a.downloadDirectory(ctx, rule.Folder)
	if err != nil {
		return nil, err
	}
	before := a.movedBefore(rule)
	return filterTorrents(targets, func(torrent *rtapi.Torrent) bool {
		place := remotePath(torrent)
		return place != "" && !isInside(folder, place) && !before[hashMark(torrent.Hash)] && !now.Before(memory.retries[torrent.Hash].at)
	}), nil
}

// moveByRule moves the data of targets into a rule's folder, and says what came
// of it, or "" when it is nothing new. problem says that something went wrong.
func (a *application) moveByRule(ctx context.Context, now time.Time, rule torrentRule, memory *ruleMemory, targets rtapi.Torrents) (text string, problem bool) {
	plan, err := a.planMove(ctx, hashesOf(targets), rule.Folder)
	if err != nil {
		if text = "Nothing was moved: " + plainError(err); !memory.news("error", text) {
			return "", true
		}
		return text, true
	}
	delete(memory.told, "error")
	// Data that the rule moved before, for another torrent that has it, stays
	// where it was taken since.
	before := a.movedBefore(rule)
	var settled rtapi.Torrents
	plan.groups = slices.DeleteFunc(plan.groups, func(group rtapi.Torrents) bool {
		moved := slices.ContainsFunc(group, func(torrent *rtapi.Torrent) bool { return before[hashMark(torrent.Hash)] })
		if moved {
			settled = append(settled, group...)
		}
		return moved
	})
	result := a.move(ctx, plan)
	a.noteMoved(ctx, rule, slices.Concat(settled, result.done))
	for torrent, reason := range result.stays {
		if memory.retries == nil {
			memory.retries = make(map[string]retry)
		}
		wait := cmp.Or(memory.retries[torrent.Hash].wait, movesAgain)
		memory.retries[torrent.Hash] = retry{at: now.Add(wait), wait: min(2*wait, oneDay)}
		// What stays for the reason it stayed before is no news.
		if !memory.news(torrent.Hash, reason) {
			delete(result.stays, torrent)
		}
	}
	if len(result.done) == 0 && len(result.stays) == 0 {
		return "", false
	}
	return result.report(), len(result.stays)+len(result.idle) > 0
}

// noteMoved notes which torrents a rule is not to move again, and forgets those
// that rTorrent no longer has.
func (a *application) noteMoved(ctx context.Context, rule torrentRule, torrents rtapi.Torrents) {
	if len(torrents) == 0 {
		return
	}
	loaded := make(map[string]bool)
	hashes, err := a.rtorrent.HashesContext(ctx)
	for _, hash := range hashes {
		loaded[hashMark(hash)] = true
	}
	if err := a.state.update(func(data *stateData) {
		if ruleIndex(data.Rules, rule.Name) < 0 {
			return // it was deleted meanwhile
		}
		marks := slices.Clone(data.Moved[rule.Name])
		if err == nil {
			marks = slices.DeleteFunc(marks, func(mark string) bool { return !loaded[mark] })
		}
		for _, torrent := range torrents {
			if mark := hashMark(torrent.Hash); !slices.Contains(marks, mark) {
				marks = append(marks, mark)
			}
		}
		if data.Moved == nil {
			data.Moved = make(map[string][]string)
		}
		data.Moved[rule.Name] = marks
	}); err != nil {
		a.logger.Printf("[ERROR] saving what the rule %s moved: %s", rule.Name, err)
	}
}

// moveMatching has a rule that was just turned on move the data of the torrents
// it showed that still match. The caller holds bulkMu.
func (a *application) moveMatching(ctx context.Context, rule torrentRule, hashes []string) string {
	filter, err := rule.parseFilter()
	if err != nil {
		return "Nothing was moved: " + plainError(err)
	}
	torrents, err := a.ruleTorrents(ctx, []torrentRule{rule})
	if err != nil {
		return "Nothing was moved: " + plainError(err)
	}
	now := a.clock()
	targets, memory := bulkTargets(rule.targets(filter, torrents, now), hashes), &ruleMemory{}
	if targets, err = a.toMove(ctx, now, rule, memory, targets); err != nil {
		return "Nothing was moved: " + plainError(err)
	}
	if len(targets) == 0 {
		return "There is nothing to move any more."
	}
	text, _ := a.moveByRule(ctx, now, rule, memory, targets)
	return text
}
