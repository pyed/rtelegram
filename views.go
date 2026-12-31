package main

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

func renderTorrentListWithPrefixes(torrents rtapi.Torrents, prefixes map[string]string) string {
	var output strings.Builder
	for _, torrent := range torrents {
		fmt.Fprintf(&output, "<%s> %s\n", torrentRef(torrent, prefixes), torrent.Name)
	}
	return output.String()
}

func renderTorrentDetailsWithPrefixes(torrents rtapi.Torrents, prefixes map[string]string) string {
	var output strings.Builder
	for _, torrent := range torrents {
		output.WriteString(formatTorrent(torrent, torrentRef(torrent, prefixes)))
		output.WriteString("\n\n")
	}
	return output.String()
}

// renderDownloads lists downloads with how far along they are.
func renderDownloads(torrents rtapi.Torrents, prefixes map[string]string) string {
	var output strings.Builder
	for _, torrent := range torrents {
		fmt.Fprintf(&output, "<%s> %s\n%s\n\n", torrentRef(torrent, prefixes), torrent.Name, formatDownload(torrent))
	}
	return output.String()
}

func filterTorrents(torrents rtapi.Torrents, keep func(*rtapi.Torrent) bool) rtapi.Torrents {
	filtered := make(rtapi.Torrents, 0, len(torrents))
	for _, torrent := range torrents {
		if keep(torrent) {
			filtered = append(filtered, torrent)
		}
	}
	return filtered
}

func (a *application) list(ctx context.Context, chatID int64, arguments []string) {
	a.showList(ctx, chatID, listSpec{kind: "list", query: strings.ToLower(strings.Join(arguments, " "))})
}

// head answers /head [N] with the first torrents in the chat's order, live.
func (a *application) head(ctx context.Context, chatID int64, arguments []string) {
	a.liveEnd(ctx, chatID, "head", arguments, func(torrents rtapi.Torrents, n int) rtapi.Torrents { return torrents[:n] })
}

// tail answers /tail [N] with the last ones.
func (a *application) tail(ctx context.Context, chatID int64, arguments []string) {
	a.liveEnd(ctx, chatID, "tail", arguments, func(torrents rtapi.Torrents, n int) rtapi.Torrents { return torrents[len(torrents)-n:] })
}

// maxAskedOneByOne is up to how many torrents it is quicker to ask for each
// than for all there are.
const maxAskedOneByOne = 50

// liveEnd is a live list of the N torrents that cut keeps of all, which come
// in the chat's order.
func (a *application) liveEnd(ctx context.Context, chatID int64, label string, arguments []string, cut func(rtapi.Torrents, int) rtapi.Torrents) {
	n, err := parseCount(arguments, 5, math.MaxInt)
	if err != nil {
		a.send(ctx, chatID, label+": "+plainError(err))
		return
	}
	a.liveList(ctx, chatID, label, func(ctx context.Context) (rtapi.Torrents, error) {
		// Where each torrent is in the order comes first, and then what to
		// show of the few that are shown.
		fields := rtapi.FieldHash
		if n > maxAskedOneByOne {
			fields = detailFields
		}
		torrents, err := a.torrents(ctx, chatID, rtapi.ListOptions{Fields: fields})
		if err != nil {
			return nil, err
		}
		torrents = cut(torrents, min(n, len(torrents)))
		if n > maxAskedOneByOne {
			return torrents, nil
		}
		return a.rtorrent.GetTorrentsContext(ctx, hashesOf(torrents)...)
	})
}

func (a *application) active(ctx context.Context, chatID int64) {
	a.liveList(ctx, chatID, "active", func(ctx context.Context) (rtapi.Torrents, error) {
		return a.torrents(ctx, chatID, rtapi.ListOptions{Where: rtapi.IsTransferring, Fields: detailFields})
	})
}

// liveList answers with the torrents that look returns, and looks again for a
// while to keep the message up to date.
func (a *application) liveList(ctx context.Context, chatID int64, label string, look func(context.Context) (rtapi.Torrents, error)) {
	var prefixes map[string]string
	render := func(ctx context.Context) (string, error) {
		torrents, err := look(ctx)
		if err != nil {
			return "", err
		}
		if len(torrents) == 0 {
			return "No " + label + " torrents", nil
		}
		// Every torrent's hash takes longer to ask for than the few torrents
		// shown, and changes only when a torrent comes.
		if slices.ContainsFunc(torrents, func(torrent *rtapi.Torrent) bool { return prefixes[strings.ToLower(torrent.Hash)] == "" }) {
			if prefixes, err = a.prefixes(ctx); err != nil {
				return "", err
			}
		}
		return renderTorrentDetailsWithPrefixes(torrents, prefixes), nil
	}
	text, err := render(ctx)
	if err != nil {
		a.send(ctx, chatID, label+": "+plainError(err))
		return
	}
	messageID, err := a.send(ctx, chatID, text)
	if err != nil || messageID == 0 || a.noLive {
		return
	}
	a.launch(asOwn(ctx), func(liveCtx context.Context) {
		for range a.duration {
			if !a.wait(liveCtx) {
				return
			}
			next, err := render(liveCtx)
			if err != nil {
				if liveCtx.Err() == nil {
					a.logger.Printf("%s: %s", label, err)
				}
				continue
			}
			if err := a.editChanged(liveCtx, chatID, messageID, &text, next); err != nil && liveCtx.Err() == nil {
				return
			}
		}
	})
}

func (a *application) latest(ctx context.Context, chatID int64, arguments []string) {
	n, err := parseCount(arguments, 5, math.MaxInt)
	if err != nil {
		a.send(ctx, chatID, "latest: "+plainError(err))
		return
	}
	a.showList(ctx, chatID, listSpec{kind: "latest", count: n})
}

func (a *application) search(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) == 0 {
		a.searchHelp(ctx, chatID)
		return
	}
	a.showList(ctx, chatID, listSpec{kind: "search", query: strings.Join(arguments, " ")})
}

func (a *application) downs(ctx context.Context, chatID int64) {
	a.showList(ctx, chatID, listSpec{kind: "down"})
}

func (a *application) seeding(ctx context.Context, chatID int64) {
	a.showList(ctx, chatID, listSpec{kind: "seeding"})
}

func (a *application) hashing(ctx context.Context, chatID int64) {
	a.showList(ctx, chatID, listSpec{kind: "checking"})
}

func (a *application) errors(ctx context.Context, chatID int64) {
	a.showList(ctx, chatID, listSpec{kind: "errors"})
}

func (a *application) paused(ctx context.Context, chatID int64) {
	a.showList(ctx, chatID, listSpec{kind: "paused"})
}

// info sends a card with buttons for each torrent.
func (a *application) info(ctx context.Context, chatID int64, references []string) {
	torrents, err := a.selected(ctx, references, false)
	if err != nil {
		a.send(ctx, chatID, "info: "+plainError(err))
		return
	}
	for _, torrent := range torrents {
		a.sendCard(ctx, chatID, torrent, "")
	}
}

// trackerGroups renders what each tracker's torrents add up to, the trackers
// with the most torrents first, and buttons that list them.
func (a *application) trackerGroups(ctx context.Context) (string, *models.InlineKeyboardMarkup, *screen, error) {
	torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Trackers: true, Fields: rtapi.FieldState | rtapi.FieldSize | rtapi.FieldTotals})
	if err != nil {
		return "", nil, nil, err
	}
	if len(torrents) == 0 {
		return "trackers: No torrents", nil, nil, nil
	}
	totals := totalsBy(torrents, func(torrent *rtapi.Torrent) string { return trackerHost(torrent.Tracker) })
	hosts := slices.SortedFunc(maps.Keys(totals), func(x, y string) int {
		return cmp.Or(cmp.Compare(totals[y].count, totals[x].count), cmp.Compare(x, y))
	})
	groups := make([]group, len(hosts))
	for i, host := range hosts {
		sum := totals[host]
		line := fmt.Sprintf("%s: %s, %s, ↑ %s", host, plural(sum.count, "torrent"), formatBytes(sum.size), formatBytes(sum.up))
		if sum.errors > 0 {
			line += fmt.Sprintf(", %d with errors", sum.errors)
		}
		groups[i] = group{name: host, line: line, count: sum.count}
	}
	text, keyboard := renderGroups("Trackers", groups, "to", "Tap a tracker to list its torrents. When one has moved: /retrack")
	return text, keyboard, &screen{trackers: hosts}, nil
}

// groupTotal is what the torrents of one tracker or label add up to.
type groupTotal struct {
	count, errors int
	size, up      uint64 // the data they have, and what they uploaded
}

// totalsBy adds torrents up by what key says of each.
func totalsBy(torrents rtapi.Torrents, key func(*rtapi.Torrent) string) map[string]groupTotal {
	totals := make(map[string]groupTotal)
	for _, torrent := range torrents {
		total := totals[key(torrent)]
		total.count++
		if torrent.State == rtapi.Error {
			total.errors++
		}
		total.size += torrent.Completed
		total.up += torrent.UpTotal
		totals[key(torrent)] = total
	}
	return totals
}

// A group is the torrents of one tracker or label, as /trackers and /labels
// list them.
type group struct {
	name  string // on its button
	line  string // in the text
	count int
}

// maxGroupButtons is how many trackers or labels have buttons.
const maxGroupButtons = 50

// groups renders every label or tracker, by the kind of list each opens, with
// what its message shows; without any, it says so, and has no buttons.
func (a *application) groups(ctx context.Context, kind string) (string, *models.InlineKeyboardMarkup, *screen, error) {
	if kind == "label" {
		return a.labelGroups(ctx)
	}
	return a.trackerGroups(ctx)
}

// showGroups answers /labels and /trackers.
func (a *application) showGroups(ctx context.Context, chatID int64, kind string) {
	text, keyboard, scr, err := a.groups(ctx, kind)
	if err != nil {
		a.send(ctx, chatID, listKinds[kind].label+": "+plainError(err))
		return
	}
	a.sendScreen(ctx, chatID, text, keyboard, scr)
}

// redrawGroups goes back from the torrents of one label or tracker to all
// labels or trackers.
func (a *application) redrawGroups(ctx context.Context, key screenKey, kind string) (string, bool) {
	text, keyboard, scr, err := a.groups(ctx, kind)
	if err != nil {
		return plainError(err), true
	}
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	if scr == nil {
		a.forget(key)
	} else {
		a.remember(key, scr)
	}
	return "", false
}

// renderGroups renders a line for each of groups that a message has room for,
// and buttons for the first maxGroupButtons, which send verb and the group's
// index.
func renderGroups(heading string, groups []group, verb, footer string) (string, *models.InlineKeyboardMarkup) {
	var text strings.Builder
	text.WriteString(heading)
	for i, group := range groups {
		if telegramLength(text.String()+group.line) > maxPageText {
			fmt.Fprintf(&text, "\nand %d more", len(groups)-i)
			break
		}
		text.WriteString("\n" + group.line)
	}
	text.WriteString("\n\n" + footer)
	var rows [][]models.InlineKeyboardButton
	for i, group := range groups[:min(len(groups), maxGroupButtons)] {
		if i%2 == 0 {
			rows = append(rows, nil)
		}
		last := &rows[len(rows)-1]
		*last = append(*last, button(fmt.Sprintf("%s (%d)", buttonName(group.name), group.count), verb+":"+strconv.Itoa(i)))
	}
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// pressGroup lists the torrents of the tracker or label that a button names:
// one of names, by its index.
func (a *application) pressGroup(ctx context.Context, key screenKey, kind string, names []string, choice string) (string, bool) {
	index, err := strconv.Atoi(choice)
	if err != nil || index < 0 || index >= len(names) {
		return "This button no longer applies.", true
	}
	return a.redrawList(ctx, key, listSpec{kind: kind, query: names[index]}, 0, "")
}

func (a *application) stats(ctx context.Context, chatID int64) {
	statistics, err := a.rtorrent.StatsContext(ctx)
	if err != nil {
		a.send(ctx, chatID, "stats: "+plainError(err))
		return
	}
	torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: rtapi.FieldSize | rtapi.FieldTotals})
	if err != nil {
		a.send(ctx, chatID, "stats: "+plainError(err))
		return
	}
	var loadedUp, loadedDown uint64
	for _, torrent := range torrents {
		loadedUp += torrent.UpTotal
		loadedDown += torrent.Completed
	}
	ratio := 0.0
	if loadedDown != 0 {
		ratio = float64(loadedUp) / float64(loadedDown)
	}
	throttleUp, throttleDown := "off", "off"
	if statistics.ThrottleUp != 0 {
		throttleUp = formatBytes(statistics.ThrottleUp)
	}
	if statistics.ThrottleDown != 0 {
		throttleDown = formatBytes(statistics.ThrottleDown)
	}
	a.send(ctx, chatID, fmt.Sprintf("Throttle: %s / %s\nPort: %s\nDirectory: %s\nSession uploaded: %s\nSession downloaded: %s\nLoaded torrents uploaded: %s\nLoaded torrents downloaded: %s\nLoaded torrents ratio: %.2f",
		throttleUp, throttleDown, statistics.Port, statistics.Directory,
		formatBytes(statistics.TotalUp), formatBytes(statistics.TotalDown),
		formatBytes(loadedUp), formatBytes(loadedDown), ratio))
}

func (a *application) count(ctx context.Context, chatID int64) {
	torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: rtapi.FieldState})
	if err != nil {
		a.send(ctx, chatID, "count: "+plainError(err))
		return
	}
	counts := map[string]int{}
	for _, torrent := range torrents {
		counts[stateOf(torrent)]++
	}
	a.send(ctx, chatID, fmt.Sprintf("Leeching: %d\nSeeding: %d\nComplete: %d\nStopped: %d\nHashing: %d\nError: %d\n\nTotal: %d",
		counts[rtapi.Leeching], counts[rtapi.Seeding], counts[rtapi.Complete], counts[rtapi.Stopped], counts[rtapi.Hashing], counts[rtapi.Error], len(torrents)))
}

func (a *application) speed(ctx context.Context, chatID int64) {
	down, up, err := a.rtorrent.SpeedsContext(ctx)
	if err != nil {
		a.send(ctx, chatID, "speed: "+plainError(err))
		return
	}
	text := fmt.Sprintf("↓ %s ↑ %s", formatBytes(down), formatBytes(up))
	messageID, err := a.send(ctx, chatID, text)
	if err != nil || a.noLive || messageID == 0 {
		return
	}
	a.launch(asOwn(ctx), func(liveCtx context.Context) {
		for range a.duration {
			if !a.wait(liveCtx) {
				return
			}
			down, up, err := a.rtorrent.SpeedsContext(liveCtx)
			if err != nil {
				a.edit(liveCtx, chatID, messageID, "speed: "+plainError(err))
				return
			}
			next := fmt.Sprintf("↓ %s ↑ %s", formatBytes(down), formatBytes(up))
			if err := a.editChanged(liveCtx, chatID, messageID, &text, next); err != nil && liveCtx.Err() == nil {
				return
			}
		}
		a.edit(liveCtx, chatID, messageID, "↓ - ↑ -")
	})
}
