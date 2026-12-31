package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pyed/rtapi"
)

// A rule that deletes data can do so only to keep space free: deldata keep=200G
// removes torrents while less than that is free on the disk with their data,
// the oldest first or in the order its filter gives, and no more of them than
// it takes.
//
// Deleting must free space, or a rule that is short of it would remove one
// torrent after the other in vain. So torrents that share their data go
// together, or not at all, and what has other names on the disk, as hard links
// in a media library or of a cross-seed, goes only with all of them. After it
// has deleted a little, the rule looks whether that made room. When it did not,
// as where snapshots keep what is deleted, it is paused, and says so.

const (
	// spaceTrial is how much a rule deletes before it looks whether that made
	// room.
	spaceTrial = 2 << 30
	// spaceWait is how long that may take to show, looking every spacePoll:
	// some file systems free what is deleted in the background.
	spaceWait = time.Minute
	spacePoll = 2 * time.Second
	// maxSpaceReads is how many torrents a check looks at the files of, besides
	// those it did in the last day: rTorrent lists files a torrent at a time.
	maxSpaceReads = 200
)

// Why torrents stay that a rule would remove for their space.
const (
	leftShared  = "whose data is also that of torrents that stay"
	leftLinked  = "whose data has other names on the disk, such as hard links in a media library, so that deleting it frees little"
	leftOutside = "whose data is not beneath -data-root"
	leftAbsent  = "whose data is not there"
	leftSmall   = "on a disk smaller than what it keeps free"
	leftFailed  = "that it could not remove in the last day"
)

// A fileID tells a file from every other, whatever its names.
type fileID struct{ disk, file uint64 }

// A fileLink is a name of a file that has others.
type fileLink struct {
	file  fileID
	name  uint64 // its hash
	names uint64 // how many the file has
	size  uint64 // on disk
}

// A reading is what the files of a unit were on disk.
type reading struct {
	at    time.Time
	why   string     // that it is no use to delete them, when it is none
	own   uint64     // the size of those that have no other names
	links []fileLink // those that do
}

// A spaceUnit is torrents that share their data, which go together.
type spaceUnit struct {
	torrents rtapi.Torrents
	turn     int    // its place among those that may go
	key      string // what a rule's readings know them by
	reading
	goes bool
}

// A linkedFile is a file with several names, and what is known of them.
type linkedFile struct {
	at    time.Time
	names uint64
	size  uint64
	found map[uint64]bool // the hashes of those that are torrents' data
	units []*spaceUnit    // the torrents
}

// A spaceStep is units to remove together, and what that frees.
type spaceStep struct {
	units []*spaceUnit
	frees uint64
}

func (s spaceStep) torrents() rtapi.Torrents {
	var going rtapi.Torrents
	for _, unit := range s.units {
		going = append(going, unit.torrents...)
	}
	return going
}

// A spacePlan is what a rule does to keep space free.
type spacePlan struct {
	// free is the least that is free on a disk with data the rule may delete,
	// and short says that it is less than the rule keeps.
	free  uint64
	short bool
	steps []spaceStep
	frees uint64
	// capped says that more torrents would go, but for the day's limit, and
	// unread that more may, once their files were looked at.
	capped, unread bool
	// left counts the torrents that stay though they match, by why.
	left map[string]int
}

func (p *spacePlan) torrents() rtapi.Torrents {
	var going rtapi.Torrents
	for _, step := range p.steps {
		going = append(going, step.torrents()...)
	}
	return going
}

func (p *spacePlan) leave(unit *spaceUnit, why string) {
	if p.left == nil {
		p.left = make(map[string]int)
	}
	p.left[why] += len(unit.torrents)
}

// because says why no more torrents go, a line for each reason.
func (p *spacePlan) because(rule torrentRule) string {
	var text strings.Builder
	if p.capped {
		fmt.Fprintf(&text, "\n• It may remove only %d a day. To let it remove more, delete it, and add it with max=N.", rule.limit())
	}
	for _, why := range []string{leftShared, leftLinked, leftOutside, leftAbsent, leftSmall, leftFailed} {
		if count := p.left[why]; count > 0 {
			fmt.Fprintf(&text, "\n• It leaves %s %s.", plural(count, "torrent"), why)
		}
	}
	return text.String()
}

// tooLittle says that nothing goes for the space a rule is to keep free, and
// why.
func (p *spacePlan) tooLittle(rule torrentRule) string {
	return fmt.Sprintf("Only %s is free, less than the %s it keeps, and it finds nothing to remove.", formatBytes(p.free), formatBytes(rule.Keep)) + p.because(rule)
}

// now says what a rule would do now that it is on, or would be. matching are
// the torrents that may go, in their order.
func (p *spacePlan) now(rule torrentRule, matching rtapi.Torrents) string {
	switch going := p.torrents(); {
	case !p.short && len(matching) == 0:
		return fmt.Sprintf("%s is free, and it matches no torrents now.", formatBytes(p.free))
	case !p.short:
		return fmt.Sprintf("%s is free, so it has nothing to do now. It matches %s, to go in this order:%s", formatBytes(p.free), plural(len(matching), "torrent"), namesOf(matching))
	case len(going) > 0:
		text := fmt.Sprintf("Only %s is free, so it would remove %s now, which frees %s:%s", formatBytes(p.free), plural(len(going), "torrent"), formatBytes(p.frees), namesOf(going))
		if p.free+p.frees < rule.Keep {
			text += "\n\nThat is not enough." + p.because(rule)
		}
		return text
	case p.unread:
		return fmt.Sprintf("Only %s is free, less than the %s it keeps. It finds nothing to remove among the first torrents, and looks at %d more at each check.", formatBytes(p.free), formatBytes(rule.Keep), maxSpaceReads) + p.because(rule)
	}
	return p.tooLittle(rule)
}

// A disk is how much is free on one, and its size. known is false for that of
// a folder that is not there.
type disk struct {
	free, total uint64
	known       bool
}

// space returns how much is free on the disk that holds dir, and its size.
func (a *application) space(dir string) (free, total uint64, err error) {
	if a.diskSpace != nil {
		return a.diskSpace(dir)
	}
	return diskSpace(dir)
}

// dataFolder is the folder a torrent's data is in, or "" while that is not
// known.
func (a *application) dataFolder(torrent *rtapi.Torrent) string {
	if path := a.dataPath(torrent); path != "" {
		return filepath.Dir(path)
	}
	return ""
}

// disksOf returns the disks that hold torrents' data, by the folder it is in.
func (a *application) disksOf(torrents rtapi.Torrents) map[string]disk {
	disks := make(map[string]disk)
	for _, torrent := range torrents {
		folder := a.dataFolder(torrent)
		if _, asked := disks[folder]; asked || folder == "" {
			continue
		}
		free, total, err := a.space(folder)
		disks[folder] = disk{free, total, err == nil}
	}
	return disks
}

// planSpace works out what a rule removes to keep space free: of candidates, in
// their order, at most most. all are the torrents that are loaded. It uses the
// readings that readings has, and adds those of the torrents that stay.
func (a *application) planSpace(ctx context.Context, now time.Time, rule torrentRule, candidates, all rtapi.Torrents, most int, readings map[string]reading) (*spacePlan, error) {
	root := a.dataRootPath()
	if root == "" {
		return nil, errDataOff
	}
	free, total, err := a.space(root)
	switch {
	case errors.Is(err, errors.ErrUnsupported):
		return nil, errors.New("keep= does not work on this system, which does not say how much space is free")
	case err != nil:
		return nil, fmt.Errorf("how much space is free is not known: %s", reason(err))
	}
	// The data root may be on a small disk, with those that hold the data
	// mounted beneath it.
	largest, disks := disk{free, total, true}, a.disksOf(all)
	for _, disk := range disks {
		if disk.total > largest.total {
			largest = disk
		}
	}
	if rule.Keep >= largest.total {
		return nil, fmt.Errorf("the disk holds %s, so there can never be %s free", formatBytes(largest.total), formatBytes(rule.Keep))
	}
	plan := &spacePlan{free: math.MaxUint64}
	for _, torrent := range candidates {
		if disk := disks[a.dataFolder(torrent)]; disk.known && disk.total > rule.Keep {
			plan.free = min(plan.free, disk.free)
		}
	}
	if plan.free == math.MaxUint64 {
		plan.free = largest.free
	}
	if plan.short = plan.free < rule.Keep; !plan.short {
		return plan, nil
	}
	if most <= 0 {
		plan.capped = true
		return plan, nil
	}

	data := a.locate(all)
	if data.unknown != nil {
		return nil, fmt.Errorf("%w, and others may share it", a.unlocated(data.unknown))
	}
	directory, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("-data-root cannot be opened: %s", reason(err))
	}
	defer directory.Close()
	may := make(map[*rtapi.Torrent]bool, len(candidates))
	for _, torrent := range candidates {
		may[torrent] = true
	}
	seen, reads := make(map[*rtapi.Torrent]bool), 0
	files := make(map[fileID]*linkedFile)
	var stay []*spaceUnit // that free too little without others
	for i, torrent := range candidates {
		disk := disks[a.dataFolder(torrent)]
		if seen[torrent] {
			continue
		}
		unit := &spaceUnit{torrents: rtapi.Torrents{torrent}, turn: i}
		switch {
		case !disk.known:
			plan.leave(unit, leftAbsent)
			continue
		case disk.total <= rule.Keep:
			plan.leave(unit, leftSmall)
			continue
		case disk.free+plan.frees >= rule.Keep:
			// What goes counts for every disk: the next check sees which it was.
			continue
		}
		unit.torrents = sharers(data, torrent)
		hashes := hashesOf(unit.torrents)
		slices.Sort(hashes)
		unit.key = strings.Join(hashes, "")
		for _, member := range unit.torrents {
			seen[member] = true
		}
		if slices.ContainsFunc(unit.torrents, func(member *rtapi.Torrent) bool { return !may[member] }) {
			plan.leave(unit, leftShared)
			continue
		}
		known := false
		if unit.reading, known = readings[unit.key]; !known {
			if reads == maxSpaceReads {
				plan.unread = true
				break
			}
			reads++
			if unit.reading, err = a.readUnit(ctx, directory, data, unit.torrents, now); err != nil {
				return nil, err
			}
		}
		if unit.why != "" {
			readings[unit.key] = unit.reading
			plan.leave(unit, unit.why)
			continue
		}
		unit.link(files)
		group := unit.group(files)
		step := spaceStep{units: group}
		frees, holds := weigh(group, files)
		switch step.frees = frees; {
		case 2*frees < holds:
			stay = append(stay, unit) // unless a later one has its other names
		case len(step.torrents()) > most:
			plan.capped = true
		default:
			for _, member := range group {
				member.goes = true
			}
			most -= len(step.torrents())
			plan.frees += frees
			plan.steps = append(plan.steps, step)
		}
	}
	for _, unit := range stay {
		if !unit.goes {
			readings[unit.key] = unit.reading
			plan.leave(unit, leftLinked)
		}
	}
	return plan, nil
}

// sharers returns torrent, and the torrents that share its data, or share
// theirs with one that does.
func sharers(data *dataMap, torrent *rtapi.Torrent) rtapi.Torrents {
	unit := rtapi.Torrents{torrent}
	for i := 0; i < len(unit); i++ {
		for _, other := range data.sharing(data.paths[unit[i]]) {
			if !slices.Contains(unit, other) {
				unit = append(unit, other)
			}
		}
	}
	return unit
}

// nameHashes makes the hashes that stand for the names of files.
var nameHashes = maphash.MakeSeed()

// readUnit looks at the files that a unit's torrents have on disk, beneath
// root. data has where they are, with symbolic links resolved, so that no name
// counts twice.
func (a *application) readUnit(ctx context.Context, root *os.Root, data *dataMap, unit rtapi.Torrents, now time.Time) (reading, error) {
	found := reading{at: now}
	seen, own := make(map[fileLink]bool), make(map[fileID]bool)
	for _, torrent := range unit {
		base, err := containedRelative(root.Name(), a.dataPath(torrent))
		if err != nil {
			return reading{at: now, why: leftOutside}, nil
		}
		names := []string{"."}
		if torrent.MultiFile {
			list, err := a.rtorrent.FilesContext(ctx, torrent.Hash)
			if err != nil && !errors.Is(err, rtapi.ErrNotFound) {
				return reading{}, err
			}
			names = names[:0]
			for _, file := range list {
				names = append(names, filepath.FromSlash(file.Path))
			}
		}
		for _, name := range names {
			info, err := root.Lstat(filepath.Join(base, name))
			if err != nil || !info.Mode().IsRegular() {
				continue // it was not to be downloaded, or is gone
			}
			id, count, size, err := linksOf(root, filepath.Join(base, name), info)
			if err != nil {
				return reading{}, fmt.Errorf("how many names the files of %s have is not known: %s", torrent.Name, reason(err))
			}
			if count < 2 {
				if !own[id] {
					own[id] = true
					found.own += size
				}
				continue
			}
			link := fileLink{file: id, names: count, size: size,
				name: maphash.String(nameHashes, foldPath(filepath.Join(data.paths[torrent], name)))}
			if !seen[link] {
				seen[link] = true
				found.links = append(found.links, link)
			}
		}
	}
	if found.own == 0 && len(found.links) == 0 {
		found.why = leftAbsent
	}
	return found, nil
}

// link notes a unit's files that have other names in files.
func (u *spaceUnit) link(files map[fileID]*linkedFile) {
	for _, link := range u.links {
		file := files[link.file]
		if file == nil {
			file = &linkedFile{found: make(map[uint64]bool)}
			files[link.file] = file
		}
		if !u.at.Before(file.at) {
			file.at, file.names, file.size = u.at, link.names, link.size
		}
		file.found[link.name] = true
		if !slices.Contains(file.units, u) {
			file.units = append(file.units, u)
		}
	}
}

// group returns a unit with those that have the same files under other names,
// or share some with one that does, but for those that go already, in turn.
func (u *spaceUnit) group(files map[fileID]*linkedFile) []*spaceUnit {
	group := []*spaceUnit{u}
	for i := 0; i < len(group); i++ {
		for _, link := range group[i].links {
			for _, other := range files[link.file].units {
				if !other.goes && !slices.Contains(group, other) {
					group = append(group, other)
				}
			}
		}
	}
	slices.SortFunc(group, func(x, y *spaceUnit) int { return cmp.Compare(x.turn, y.turn) })
	return group
}

// weigh returns what deleting the data of units frees, which is the files all
// of whose names are theirs, or go already, and how much data that is.
func weigh(units []*spaceUnit, files map[fileID]*linkedFile) (frees, holds uint64) {
	counted := make(map[fileID]bool)
	for _, unit := range units {
		frees, holds = frees+unit.own, holds+unit.own
		for _, link := range unit.links {
			if counted[link.file] {
				continue
			}
			counted[link.file] = true
			file := files[link.file]
			holds += file.size
			if uint64(len(file.found)) >= file.names {
				frees += file.size
			}
		}
	}
	return frees, holds
}

// keepSpace has a rule remove what it must for the space it keeps, of targets,
// the torrents it matches now, and only those that before has, too. It says
// what came of it, or "" when that is nothing new, and whether something went
// wrong. acted says that torrents may have been removed.
func (a *application) keepSpace(ctx context.Context, now time.Time, rule torrentRule, memory *ruleMemory, targets, all rtapi.Torrents, eligible func(*rtapi.Torrent) bool) (text string, problem, acted bool) {
	if memory.readings == nil {
		memory.readings = make(map[string]reading)
	}
	maps.DeleteFunc(memory.readings, func(_ string, reading reading) bool { return !recent(reading.at, now) })
	due := filterTorrents(targets, eligible)
	plan, err := a.planSpace(ctx, now, rule, due, all, rule.limit()-a.removedLately(rule, now), memory.readings)
	if err != nil {
		if text = "Nothing was done: " + plainError(err) + "."; !memory.news("error", text) {
			text = ""
		}
		return text, true, false
	}
	switch {
	case !plan.short:
		delete(memory.told, "error")
		delete(memory.told, "short")
		return "", false, false
	case len(plan.steps) > 0:
		return a.makeRoom(ctx, now, rule, memory, plan)
	case plan.unread || len(due) < len(targets):
		return "", false, false // the next check knows more
	}
	if memory.news("short", "told") {
		text = plan.tooLittle(rule)
	}
	return text, true, false
}

// makeRoom removes the torrents a plan names, with their data. Until it knows
// that this makes room, it removes a few of them, and looks.
func (a *application) makeRoom(ctx context.Context, now time.Time, rule torrentRule, memory *ruleMemory, plan *spacePlan) (text string, problem, acted bool) {
	trial, folders := cmp.Or(a.spaceTrial, spaceTrial), []string(nil)
	for _, torrent := range plan.torrents() {
		if folder := a.dataFolder(torrent); !slices.Contains(folders, folder) {
			folders = append(folders, folder)
		}
	}
	var done removal
	var stopped string // why it did not go on
	for steps, proven := plan.steps, false; len(steps) > 0 && stopped == ""; {
		batch, expected := spacePlan{}, uint64(0)
		for len(steps) > 0 && (proven || len(batch.steps) == 0 || memory.unproven+expected < trial) {
			batch.steps, expected = append(batch.steps, steps[0]), expected+steps[0].frees
			steps = steps[1:]
		}
		free, downloaded := a.freeIn(folders), a.downloaded(ctx)
		removal := a.removeTorrentsWithData(ctx, hashesOf(batch.torrents()))
		if removal.refused != "" {
			stopped = removal.refused
			break
		}
		acted = true
		a.countRemoved(rule, len(removal.erased)+removal.leaving, now)
		done.add(removal)
		if removal.unchecked != nil || len(removal.dataKept) > 0 {
			// More of them would leave rTorrent, and their data would stay.
			stopped = a.pauseRule(rule, "Torrents went, but not their data")
			break
		}
		deleted, freed := hashSet(hashesOf(removal.deleted())), uint64(0)
		for _, step := range batch.steps {
			if slices.ContainsFunc(step.torrents(), func(torrent *rtapi.Torrent) bool { return !deleted[torrent.Hash] }) {
				for _, unit := range step.units {
					memory.readings[unit.key] = reading{at: now, why: leftFailed}
				}
				continue
			}
			freed += step.frees
		}
		if freed == 0 {
			continue
		}
		if a.madeRoom(ctx, folders, free+freed/4, downloaded) {
			proven, memory.unproven = true, 0
		} else if memory.unproven += freed; ctx.Err() != nil {
			stopped = "rtelegram is shutting down"
		} else if memory.unproven >= trial {
			stopped = a.pauseRule(rule, "Deleting "+formatBytes(memory.unproven)+" made no room. Snapshots keep what is deleted, and so do programs that have it open, or something else fills the disk as fast")
		}
	}
	if !acted {
		if text = "Nothing was done: " + stopped + "."; !memory.news("error", text) {
			text = ""
		}
		return text, true, false
	}
	delete(memory.told, "error")
	text = fmt.Sprintf("Only %s was free, less than the %s it keeps.\n\n%s", formatBytes(plan.free), formatBytes(rule.Keep), done.report())
	if stopped != "" {
		return text + "\n\n⚠️ " + stopped + ".", true, true
	}
	least := uint64(math.MaxUint64)
	for _, folder := range folders {
		if free, _, err := a.space(folder); err == nil {
			least = min(least, free)
		}
	}
	if len(done.erased) > 0 && least != math.MaxUint64 {
		text += "\n\nNow " + formatBytes(least) + " is free"
		if least < rule.Keep {
			text += ", still less than it keeps"
		}
		text += "."
	}
	return text, len(done.kept)+len(done.leftovers) > 0, true
}

// freeIn returns what is free on the disks that folders are on, together, with
// a disk counted for each folder on it.
func (a *application) freeIn(folders []string) (sum uint64) {
	for _, folder := range folders {
		if free, _, err := a.space(folder); err == nil {
			sum += free
		}
	}
	return sum
}

// downloaded returns how much rTorrent downloaded since it started, or 0 when
// it does not say.
func (a *application) downloaded(ctx context.Context) uint64 {
	stats, err := a.rtorrent.StatsContext(ctx)
	if err != nil {
		return 0
	}
	return stats.TotalDown
}

// madeRoom waits until want is free on the disks folders are on, together, and
// reports whether it came to that. What rTorrent downloaded meanwhile, since it
// had downloaded before, counts as free.
func (a *application) madeRoom(ctx context.Context, folders []string, want, before uint64) bool {
	for range spaceWait / spacePoll {
		free := a.freeIn(folders)
		if after := a.downloaded(ctx); after > before {
			free += after - before
		}
		if free >= want {
			return true
		}
		if !waitFor(ctx, cmp.Or(a.spacePoll, spacePoll)) {
			return false
		}
	}
	return false
}

// pauseRule pauses a rule that does no good, and says so, with why.
func (a *application) pauseRule(rule torrentRule, why string) string {
	if err := a.state.update(func(data *stateData) {
		if at := ruleIndex(data.Rules, rule.Name); at >= 0 {
			data.Rules[at].Paused = true
		}
	}); err != nil {
		a.logger.Printf("[ERROR] pausing the rule %s: %s", rule.Name, err)
	}
	return why + ", so the rule is paused. /rules turns it on again"
}

// keepNow has a rule that was just turned on make the room that is missing now,
// of the torrents it showed. The caller holds bulkMu.
func (a *application) keepNow(ctx context.Context, rule torrentRule, hashes []string) string {
	filter, err := rule.parseFilter()
	if err != nil {
		return "Nothing was done: " + plainError(err)
	}
	torrents, err := a.ruleTorrents(ctx, []torrentRule{rule})
	if err != nil {
		return "Nothing was done: " + plainError(err)
	}
	now := a.clock()
	shown := hashSet(hashes)
	text, _, _ := a.keepSpace(ctx, now, rule, &ruleMemory{}, rule.targets(filter, torrents, now), torrents, func(t *rtapi.Torrent) bool { return shown[t.Hash] })
	return cmp.Or(text, "There is nothing to remove any more.")
}

// readingsOf returns a copy of what a rule knows of torrents' files, or none
// while it is at work.
func (a *application) readingsOf(rule torrentRule) map[string]reading {
	readings := make(map[string]reading)
	if a.bulkMu.TryLock() {
		defer a.bulkMu.Unlock()
		if memory := a.ruleMemories[rule]; memory != nil {
			maps.Copy(readings, memory.readings)
		}
	}
	return readings
}
