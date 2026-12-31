package main

import (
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

// Damaged data is repaired by rTorrent: told to check the torrent, it finds the
// pieces that are wrong, and once it runs it downloads them again. The bot
// starts it, and reads the data again in the end.

const (
	// repairInterval is how often the bot looks how far repairs are.
	repairInterval = 30 * time.Second
	// damageInterval is the shortest time between messages about damage: when
	// a disk dies, a lot of it comes at once.
	damageInterval = 10 * time.Minute
	// maxRepairButtons is how many torrents a screen offers to repair.
	maxRepairButtons = 5
)

// A damage is what is wrong with a torrent's data, until it is right again or
// the torrent is gone.
type damage struct {
	Name string `json:"name"`
	What string `json:"what"`
	// Unreadable data is not repaired: rTorrent would have to read it, too.
	Unreadable bool `json:"unreadable,omitempty"`
	Told       bool `json:"told,omitempty"`
	// Repair is how far the repair is, when one was asked for, which was in
	// this chat. Idle is whether the torrent did not run before.
	Repair string `json:"repair,omitempty"`
	ChatID int64  `json:"chat,omitempty"`
	Thread int    `json:"thread,omitempty"`
	Idle   bool   `json:"idle,omitempty"`
}

// The steps of a repair.
const (
	repairChecks    = "checks"
	repairDownloads = "downloads"
)

// What to do about damage.
const (
	repairAdvice = "The disk lost data, or a program changed the files. " +
		"Repair has rTorrent check the torrent and download again what is wrong, which undoes changes of your own."
	unreadableAdvice = "The disk may be failing: copy what you need from it, and look at its SMART values. " +
		"Do not have rTorrent check this torrent, since rTorrent ends when it cannot read a disk."
)

func (d damage) advice() string {
	if d.Unreadable {
		return unreadableAdvice
	}
	return repairAdvice
}

// message says that a torrent is damaged, and offers what can be done.
func (d damage) message(hash, title string) (string, []models.InlineKeyboardButton) {
	var buttons []models.InlineKeyboardButton
	if !d.Unreadable {
		buttons = append(buttons, button("🔧 Repair", "sf:"+hash))
	}
	return fmt.Sprintf("🩹 %s: %s\n%s\n\n%s", title, cutText(d.Name, maxCutName), sentence(d.What), d.advice()), append(buttons, button("ℹ️ Details", "t:"+hash))
}

// noteDamage notes what is wrong with a torrent's data, or that nothing is any
// more. told means that this was said already, as is what was known before.
func (data *stateData) noteDamage(torrent *rtapi.Torrent, report *dataReport, told bool) {
	found := data.Damaged[torrent.Hash]
	if report.fine() {
		if found.Repair == "" { // or the repair ends it, and says so
			delete(data.Damaged, torrent.Hash)
		}
		return
	}
	if data.Damaged == nil {
		data.Damaged = make(map[string]damage)
	}
	found.Told = told || found.Told && found.What == report.String()
	found.Name, found.What, found.Unreadable = torrent.Name, report.String(), report.unreadable
	data.Damaged[torrent.Hash] = found
}

// tellDamage tells of the damage that was found and not told of yet, unless it
// told of some a moment ago.
func (a *application) tellDamage(ctx context.Context, now time.Time, settings *scrubbing) {
	untold := make(map[string]damage)
	a.state.read(func(data *stateData) {
		for hash, found := range data.Damaged {
			if !found.Told {
				untold[hash] = found
			}
		}
	})
	if len(untold) == 0 || now.Sub(a.damageTold).Abs() < damageInterval {
		return
	}
	a.damageTold = now
	var notices []notice
	if len(untold) > maxSingleEvents {
		text := fmt.Sprintf("🩹 %d torrents have damaged data:%s", len(untold), damageLines(untold))
		notices = append(notices, settings.notice(now, text, []models.InlineKeyboardButton{button("🧽 Show", "sb:show")}))
	} else {
		for _, hash := range byName(untold) {
			text, buttons := untold[hash].message(hash, "Damaged data")
			notices = append(notices, settings.notice(now, text, buttons))
		}
	}
	a.tell(ctx, now, notices...)
	a.saveScrub(func(data *stateData) {
		for hash, told := range untold {
			if found, ok := data.Damaged[hash]; ok && found.What == told.What {
				found.Told = true
				data.Damaged[hash] = found
			}
		}
	})
}

// byName returns the hashes of damaged torrents in the order of their names.
func byName(damaged map[string]damage) []string {
	return slices.SortedFunc(maps.Keys(damaged), func(x, y string) int {
		if order := strings.Compare(damaged[x].Name, damaged[y].Name); order != 0 {
			return order
		}
		return strings.Compare(x, y)
	})
}

// damageLines lists damaged torrents, and what is wrong with each.
func damageLines(damaged map[string]damage) string {
	var text strings.Builder
	for i, hash := range byName(damaged) {
		if i == maxListedEvents {
			fmt.Fprintf(&text, "\n• and %d more", len(damaged)-i)
			break
		}
		found := damaged[hash]
		fmt.Fprintf(&text, "\n• %s: %s", cutText(found.Name, maxCutName), cutText(found.What, 2*maxCutName))
		if found.Repair != "" {
			text.WriteString(" (being repaired)")
		}
	}
	return text.String()
}

// repairButtons offer to repair damaged torrents.
func repairButtons(damaged map[string]damage) (rows [][]models.InlineKeyboardButton) {
	for _, hash := range byName(damaged) {
		if found := damaged[hash]; !found.Unreadable && found.Repair == "" && len(rows) < maxRepairButtons {
			rows = append(rows, []models.InlineKeyboardButton{button("🔧 Repair "+buttonName(found.Name), "sf:"+hash)})
		}
	}
	return rows
}

// pressRepair has rTorrent check a damaged torrent. checkRepairs goes on from
// there.
func (a *application) pressRepair(ctx context.Context, key screenKey, hash string) (string, bool) {
	var found damage
	var known bool
	a.state.read(func(data *stateData) { found, known = data.Damaged[hash] })
	switch {
	case !known:
		return "Its data was right when it was last read, or it was not read at all. /scrub HASH reads it now.", true
	case found.Unreadable:
		return "rTorrent ends when it cannot read a disk, so it is not to check this torrent.", true
	case found.Repair != "":
		return "It is being repaired.", true
	}
	torrent, err := a.rtorrent.GetTorrentContext(ctx, hash)
	if err == nil {
		err = a.rtorrent.CheckContext(ctx, torrent)
	}
	if err != nil {
		return cutText(sentence(plainError(err)), maxToastLength), true
	}
	// One that rTorrent is checking already may have run before, and then goes on.
	found.Repair, found.Idle, found.ChatID = repairChecks, stopped(torrent), key.chatID
	found.Thread, _ = ctx.Value(messageThreadIDKey{}).(int)
	if err := a.state.update(func(data *stateData) {
		if data.Damaged == nil {
			data.Damaged = make(map[string]damage)
		}
		data.Damaged[hash] = found
	}); err != nil {
		a.logger.Printf("[ERROR] saving that a torrent is being repaired: %s", err)
	}
	return "rTorrent checks it now, and then downloads again what is wrong. You will hear how that goes.", true
}

// watchRepairs goes on with repairs, until ctx ends.
func (a *application) watchRepairs(ctx context.Context) {
	a.every(ctx, repairInterval, "repairs", a.checkRepairs)
}

// repairs returns the repairs that are not over, by the torrent's hash.
func (a *application) repairs() map[string]damage {
	repairs := make(map[string]damage)
	a.state.read(func(data *stateData) {
		for hash, found := range data.Damaged {
			if found.Repair != "" {
				repairs[hash] = found
			}
		}
	})
	return repairs
}

// checkRepairs looks how far repairs are, and does what comes next.
func (a *application) checkRepairs(ctx context.Context) {
	repairs := a.repairs()
	torrents, err := a.rtorrent.GetTorrentsContext(ctx, slices.Sorted(maps.Keys(repairs))...)
	if err != nil {
		return // health events tell when rTorrent does not answer
	}
	for _, torrent := range torrents {
		repair := repairs[torrent.Hash]
		delete(repairs, torrent.Hash)
		switch {
		case torrent.State == rtapi.Hashing:
		case hasAll(torrent):
			a.endRepair(ctx, torrent, repair)
		case repair.Repair == repairChecks:
			a.downloadAgain(ctx, torrent, repair)
		}
	}
	if len(repairs) > 0 { // torrents that are gone
		a.saveScrub(func(data *stateData) {
			for hash := range repairs {
				delete(data.Damaged, hash)
			}
		})
	}
}

// downloadAgain starts a torrent in which rTorrent has found what is wrong.
func (a *application) downloadAgain(ctx context.Context, torrent *rtapi.Torrent, repair damage) {
	why, err := a.startTorrents(ctx, rtapi.Torrents{torrent})
	if err != nil {
		if ctx.Err() == nil {
			a.logger.Printf("[ERROR] starting %s to repair it: %s", torrent.Name, err)
		}
		return // the next look tries again
	}
	repair.Repair = repairDownloads
	text := fmt.Sprintf("🔧 %s of %s is wrong or missing, and rTorrent downloads it again.", formatBytes(torrent.Left), cutText(torrent.Name, maxCutName))
	if reason, idle := why[torrent]; idle {
		repair.Repair = "" // it does not get further
		text = fmt.Sprintf("🔧 %s of %s is wrong or missing, but rTorrent does not start it: %s", formatBytes(torrent.Left), cutText(torrent.Name, maxCutName), reason)
	}
	a.saveScrub(func(data *stateData) { data.Damaged[torrent.Hash] = repair })
	a.tellRepair(ctx, repair, text)
}

// endRepair reads the data of a torrent once rTorrent has all of it, and says
// whether it is right now. A disk that lost data may do so again, and rTorrent
// may have been restarted before it was done checking.
func (a *application) endRepair(ctx context.Context, torrent *rtapi.Torrent, repair damage) {
	if repair.Idle && torrent.Active {
		if err := a.rtorrent.StopContext(ctx, torrent); err != nil {
			if ctx.Err() == nil {
				a.logger.Printf("[ERROR] stopping %s, which was stopped before its repair: %s", torrent.Name, err)
			}
			return // the next look tries again
		}
	}
	report, err := a.inspect(ctx, torrent, func() float64 { return hurriedPace }, func(int64, int64) bool { return true })
	if ctx.Err() != nil || unanswered(err) || errors.Is(err, rtapi.ErrNotFound) {
		return // the next look goes on from here
	}
	checked := repair.Repair == repairChecks // which found nothing wrong, or rTorrent would not have all
	repair.Repair = ""
	name := cutText(torrent.Name, maxCutName)
	var text string
	var buttons []models.InlineKeyboardButton
	switch {
	case err != nil:
		text = fmt.Sprintf("❔ rTorrent has all of %s now, but rtelegram could not read it again: %s", name, plainError(err))
	case !report.fine():
		repair.What, repair.Unreadable, repair.Told = report.String(), report.unreadable, true
		text, buttons = repair.message(torrent.Hash, "Still damaged after its repair")
	case checked:
		text = fmt.Sprintf("✅ Nothing is wrong with %s any more: rTorrent checked it, and rtelegram read it again. "+
			"If nobody changed its files, bad memory, a cable, or a failing disk may be behind that.", name)
	default:
		text = fmt.Sprintf("✅ Repaired: %s\n%s", name, sentence(report.String()))
	}
	a.saveScrub(func(data *stateData) {
		if err == nil && report.fine() {
			delete(data.Damaged, torrent.Hash)
		} else {
			data.Damaged[torrent.Hash] = repair
		}
	})
	a.tellRepair(ctx, repair, text, buttons)
}

// tellRepair says how a repair goes where it was asked for.
func (a *application) tellRepair(ctx context.Context, repair damage, text string, buttons ...[]models.InlineKeyboardButton) {
	a.logger.Printf("[INFO] %s", strings.ReplaceAll(text, "\n", " "))
	now := a.clock()
	asked := scrubbing{ChatID: repair.ChatID, Thread: repair.Thread}
	a.tell(ctx, now, asked.notice(now, text, slices.DeleteFunc(buttons, func(row []models.InlineKeyboardButton) bool { return len(row) == 0 })...))
}
