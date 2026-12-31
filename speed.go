package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
)

// rTorrent's two speed limits come in layers. At the bottom is the one set for
// good, which rTorrent keeps itself; over it is that of quiet hours, and over
// both one that was set for a while. A limit of the upper layers takes the place
// of what was there, which the bot remembers, and puts back when the layer ends.
// Each direction is on its own: quiet hours that lower only downloads leave
// uploads alone. Pairs are of downloads and uploads, in this order.

// quietHours lowers the limits between two times of day.
type quietHours struct {
	Start string  `json:"start"` // "23:00", in the bot's time zone
	End   string  `json:"end"`
	Down  *uint64 `json:"down,omitempty"` // nil leaves the limit as it is
	Up    *uint64 `json:"up,omitempty"`
	// Versions before 3.3.0 kept here what heldLimits has now.
	Saved  *[2]uint64 `json:"saved,omitempty"`
	PID    int        `json:"pid,omitempty"`
	Totals *[2]uint64 `json:"totals,omitempty"`
}

// on reports whether it is quiet hours at now.
func (q *quietHours) on(now time.Time) bool {
	return q != nil && inWindow(q.Start, q.End, now)
}

// briefLimit is a limit set for a while.
type briefLimit struct {
	Rate  uint64    `json:"rate"` // 0 is unlimited
	Until time.Time `json:"until"`
}

// heldLimits is what the upper layers took the place of.
type heldLimits struct {
	Limits [2]*heldLimit `json:"limits,omitzero"`
	// Spared are the directions quiet hours leave alone until they end, since a
	// limit was set for good during them.
	Spared [2]bool `json:"spared,omitzero"`
	// PID is rTorrent's process ID when the limits were applied, and Totals its
	// session totals at the last look. Loads helps tell a restart when both
	// stay the same.
	PID    int        `json:"pid,omitempty"`
	Totals [2]uint64  `json:"totals,omitzero"`
	Loads  loadSample `json:"loads,omitzero"`
}

// heldLimit is a limit that another took the place of.
type heldLimit struct {
	Base    uint64 `json:"base"`    // what comes back
	Applied uint64 `json:"applied"` // what took its place
}

// limitLayers are the upper layers and what they hold, as the state has them.
// What its pointers lead to is never changed, only replaced.
type limitLayers struct {
	quiet *quietHours
	brief [2]*briefLimit
	held  heldLimits
}

func (a *application) limitLayers() (layers limitLayers) {
	a.state.read(func(data *stateData) {
		layers = limitLayers{data.Quiet, data.Brief, data.Held}
	})
	return layers
}

// keepLayers saves layers. When that fails they hold all the same, until the bot
// restarts.
func (a *application) keepLayers(layers limitLayers) error {
	return a.state.update(func(data *stateData) {
		data.Quiet, data.Brief, data.Held = layers.quiet, layers.brief, layers.held
	})
}

// adoptQuietHours moves what versions before 3.3.0 kept of quiet hours that were
// on to where it is now.
func (d *stateData) adoptQuietHours() {
	if d.Quiet == nil || d.Quiet.Saved == nil {
		return
	}
	quiet := *d.Quiet
	held := heldLimits{PID: quiet.PID}
	if quiet.Totals != nil {
		held.Totals = *quiet.Totals
	}
	for i, limit := range [2]*uint64{quiet.Down, quiet.Up} {
		if limit != nil {
			held.Limits[i] = &heldLimit{Base: quiet.Saved[i], Applied: *limit}
		}
	}
	quiet.Saved, quiet.PID, quiet.Totals = nil, 0, nil
	d.Quiet, d.Held = &quiet, held
}

// over returns the limit that takes the place of the one set for good in a
// direction at now, or nil when none does. Limits for a while that have ended
// must be gone from the layers.
func (l limitLayers) over(direction int, now time.Time) *uint64 {
	if brief := l.brief[direction]; brief != nil {
		return &brief.Rate
	}
	if l.quiet.on(now) && !l.held.Spared[direction] {
		return [2]*uint64{l.quiet.Down, l.quiet.Up}[direction]
	}
	return nil
}

var (
	downPresets = []uint64{1 << 20, 5 << 20, 10 << 20, 0}
	upPresets   = []uint64{256 << 10, 1 << 20, 5 << 20, 0}
)

func formatRate(bytes uint64) string {
	if bytes == 0 {
		return "unlimited"
	}
	return formatBytes(bytes) + "/s"
}

func shortRate(bytes uint64) string {
	if bytes == 0 {
		return "∞"
	}
	return strings.TrimSuffix(strings.ReplaceAll(formatBytes(bytes), ".0 ", ""), "iB")
}

// parseLimit reads a rate such as 5M, or 0, off, or unlimited for no limit.
func parseLimit(text string) (uint64, error) {
	switch strings.ToLower(text) {
	case "off", "none", "unlimited", "∞":
		return 0, nil
	}
	return parseSize(text)
}

// parseLimits reads "down 5M up 1M", with either half optional.
func parseLimits(arguments []string) (down, up *uint64, err error) {
	if len(arguments) == 0 || len(arguments)%2 != 0 {
		return nil, nil, errors.New("use down RATE and/or up RATE, such as down 5M up 1M")
	}
	for i := 0; i < len(arguments); i += 2 {
		rate, err := parseLimit(arguments[i+1])
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", arguments[i+1], err)
		}
		switch strings.ToLower(arguments[i]) {
		case "down", "d", "↓":
			down = &rate
		case "up", "u", "↑":
			up = &rate
		default:
			return nil, nil, fmt.Errorf("%s is not down or up", arguments[i])
		}
	}
	return down, up, nil
}

// maxBrief is the longest while a limit can be set for.
const maxBrief = 30 * oneDay

// parseWhile takes the end off /limit's arguments, for 2h or until 18:00, and
// returns when that is: zero when they have none, for good.
func parseWhile(arguments []string, now time.Time) (rest []string, until time.Time, err error) {
	if len(arguments) < 2 {
		return arguments, time.Time{}, nil
	}
	rest, word, value := arguments[:len(arguments)-2], strings.ToLower(arguments[len(arguments)-2]), arguments[len(arguments)-1]
	switch word {
	case "for":
		span, err := parseSpan(value)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("for %s: %w", value, err)
		}
		if span < time.Minute || span > maxBrief {
			return nil, time.Time{}, fmt.Errorf("for %s: limits can be set for a minute up to %s", value, plural(int(maxBrief/oneDay), "day"))
		}
		return rest, now.Add(span), nil
	case "until":
		clock, err := time.Parse("15:04", value)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("until %s: that is not a time such as 18:00", value)
		}
		until = time.Date(now.Year(), now.Month(), now.Day(), clock.Hour(), clock.Minute(), 0, 0, now.Location())
		if !until.After(now) {
			until = time.Date(now.Year(), now.Month(), now.Day()+1, clock.Hour(), clock.Minute(), 0, 0, now.Location())
		}
		return rest, until, nil
	}
	return arguments, time.Time{}, nil
}

// formatUntil is a time to come, with its day when that is not today.
func formatUntil(until, now time.Time) string {
	if until = until.In(now.Location()); until.Format(time.DateOnly) == now.Format(time.DateOnly) {
		return until.Format("15:04")
	}
	return until.Format("15:04 on Mon 2 Jan")
}

// limit answers /limit: on its own it shows the limits with presets, and
// with arguments it sets them, for good or for a while.
func (a *application) limit(ctx context.Context, chatID int64, arguments []string) {
	err := error(nil)
	if len(arguments) == 1 && strings.EqualFold(arguments[0], "back") {
		err = a.endBriefLimits(ctx)
	} else if len(arguments) > 0 {
		var until time.Time
		var down, up *uint64
		arguments, until, err = parseWhile(arguments, a.clock())
		if err == nil && len(arguments) == 1 && strings.EqualFold(arguments[0], "off") {
			arguments = []string{"down", "0", "up", "0"}
		}
		if err == nil {
			down, up, err = parseLimits(arguments)
		}
		if err == nil {
			err = a.setLimits(ctx, down, up, until)
		}
	}
	if err != nil {
		a.send(ctx, chatID, "limit: "+plainError(err))
		return
	}
	text, keyboard, err := a.renderLimits(ctx, "")
	if err != nil {
		a.send(ctx, chatID, "limit: "+plainError(err))
		return
	}
	a.sendScreen(ctx, chatID, text, keyboard, nil)
}

// setLimits changes the limits, until a time or, when that is zero, for good;
// nil leaves one as it is. One set for good ends what was set for a while in its
// direction, and during quiet hours it stands in place of theirs.
func (a *application) setLimits(ctx context.Context, down, up *uint64, until time.Time) error {
	return a.settleLimits(ctx, a.clock(), func(layers *limitLayers) (good [2]*uint64) {
		for i, rate := range [2]*uint64{down, up} {
			switch {
			case rate == nil:
			case until.IsZero():
				good[i], layers.brief[i], layers.held.Spared[i] = rate, nil, true
			default:
				layers.brief[i] = &briefLimit{Rate: *rate, Until: until}
			}
		}
		return good
	})
}

// endBriefLimits ends the limits set for a while before their time.
func (a *application) endBriefLimits(ctx context.Context) error {
	return a.settleLimits(ctx, a.clock(), func(layers *limitLayers) (good [2]*uint64) {
		layers.brief = [2]*briefLimit{}
		return good
	})
}

// settleLimits has rTorrent keep to what the layers say at now, once change,
// which may be nil, has changed them; change returns limits to set for good.
// When rTorrent does not take them, nothing has changed.
func (a *application) settleLimits(ctx context.Context, now time.Time, change func(*limitLayers) [2]*uint64) error {
	a.limitMu.Lock()
	defer a.limitMu.Unlock()
	none := [2]*uint64{}
	before := a.limitLayers()
	after, set := before, none
	if change != nil {
		set = change(&after)
	}
	if !after.quiet.on(now) {
		after.held.Spared = [2]bool{}
	}
	over := none
	for i, brief := range after.brief {
		if brief != nil && !now.Before(brief.Until) {
			after.brief[i] = nil
		}
		over[i] = after.over(i, now)
	}
	if set == none && over == none && after.held.holdsNothing() {
		after.held = heldLimits{}
		return a.keepChanged(before, after)
	}

	stats, err := a.rtorrent.StatsContext(ctx)
	if err != nil {
		return err
	}
	reloaded := a.reloaded(ctx, &after.held.Loads)
	restarted := before.held.PID != 0 && (reloaded || !sameRun(before.held.PID, before.held.Totals, stats))
	if restarted {
		// What was set for good during quiet hours is gone, and they are not over.
		for i, rate := range set {
			after.held.Spared[i] = after.held.Spared[i] && rate != nil
			over[i] = after.over(i, now)
		}
	}
	limits := [2]uint64{stats.ThrottleDown, stats.ThrottleUp}
	during := before // while rTorrent has not taken them
	for i, held := range after.held.Limits {
		switch {
		case set[i] != nil:
			after.held.Limits[i] = nil
		case over[i] == nil && held != nil:
			set[i], after.held.Limits[i] = &held.Base, nil
		case over[i] != nil && held == nil:
			set[i], after.held.Limits[i] = over[i], &heldLimit{Base: limits[i], Applied: *over[i]}
			// Should the bot end before rTorrent took it, the next check sees
			// that this is not what is to be applied.
			during.held.Limits[i] = &heldLimit{Base: limits[i], Applied: limits[i]}
		case over[i] != nil && (held.Applied != *over[i] || restarted):
			set[i], after.held.Limits[i] = over[i], &heldLimit{Base: held.Base, Applied: *over[i]}
		}
	}
	if after.held.PID, after.held.Totals = stats.PID, sessionTotals(stats); after.held.holdsNothing() {
		after.held = heldLimits{}
	}
	if set == none {
		return a.keepChanged(before, after)
	}

	// What comes back is saved before anything changes, and forgotten only once
	// it is back.
	if during != before {
		if err := a.keepLayers(during); err != nil {
			a.logger.Printf("[ERROR] speed limits: saving what to go back to: %s", err)
		}
	}
	for i, rate := range set {
		if rate != nil {
			limits[i] = *rate
		}
	}
	if err := a.rtorrent.SetGlobalLimitsContext(ctx, limits[0], limits[1]); err != nil {
		if during != before {
			a.keepLayers(before)
		}
		return err
	}
	if restarted {
		a.logger.Printf("[INFO] rTorrent restarted, so the speed limits of now are applied again")
	}
	return a.keepLayers(after)
}

// holdsNothing reports whether there is nothing to go back to, and nothing that
// quiet hours spare.
func (h heldLimits) holdsNothing() bool {
	return h.Limits == [2]*heldLimit{} && h.Spared == [2]bool{}
}

// keepChanged saves layers if more of them changed than rTorrent's totals, which
// move on in memory, and are saved with the next change.
func (a *application) keepChanged(before, after limitLayers) error {
	before.held.Totals = after.held.Totals
	if before != after {
		return a.keepLayers(after)
	}
	a.state.change(func(data *stateData) { data.Held.Totals = after.held.Totals })
	return nil
}

// limitArrows show the directions.
var limitArrows = [2]string{"↓", "↑"}

// briefLines has a line for each limit that was set for a while, with when it
// ends and what comes then.
func (l limitLayers) briefLines(now time.Time) string {
	var text strings.Builder
	for i, brief := range l.brief {
		if brief == nil || !now.Before(brief.Until) {
			continue
		}
		var then uint64
		if held := l.held.Limits[i]; held != nil {
			then = held.Base
		}
		beneath := l
		beneath.brief[i] = nil
		if quiet := beneath.over(i, brief.Until); quiet != nil {
			then = *quiet
		}
		fmt.Fprintf(&text, "\n⏳ %s %s until %s, then %s", limitArrows[i], formatRate(brief.Rate), formatUntil(brief.Until, now), formatRate(then))
	}
	return text.String()
}

// limitSpans are how long the buttons under /limit can set a limit for.
var limitSpans = []string{"", "1h", "3h", "8h"}

// renderLimits shows the limits, with buttons that set others for span, one of
// limitSpans, or for good when that is empty.
func (a *application) renderLimits(ctx context.Context, span string) (string, *models.InlineKeyboardMarkup, error) {
	down, up, err := a.rtorrent.GlobalLimitsContext(ctx)
	if err != nil {
		return "", nil, err
	}
	brief := a.limitLayers().briefLines(a.clock())
	text := fmt.Sprintf("Speed limits\n↓ %s ↑ %s%s", formatRate(down), formatRate(up), brief)
	if quiet := a.quietSummary(); quiet != "" {
		text += "\n\n" + quiet
	}
	suffix := ""
	if span != "" {
		suffix = ":" + span
		text += "\n\nTap a limit to set it for " + span + "; what is there now comes back then."
	}
	var downRow, upRow, spanRow []models.InlineKeyboardButton
	for _, rate := range downPresets {
		downRow = append(downRow, button("↓ "+shortRate(rate), "lm:d:"+strconv.FormatUint(rate, 10)+suffix))
	}
	for _, rate := range upPresets {
		upRow = append(upRow, button("↑ "+shortRate(rate), "lm:u:"+strconv.FormatUint(rate, 10)+suffix))
	}
	for _, choice := range limitSpans {
		label := "for " + choice
		if choice == "" {
			label = "for good"
		}
		if choice == span {
			label = "• " + label
		}
		spanRow = append(spanRow, button(label, "lm:t:"+choice))
	}
	last := []models.InlineKeyboardButton{button("Remove limits", "lm:off"+suffix)}
	if brief != "" {
		last = append(last, button("↩ Go back now", "lm:back"))
	}
	return text, &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{downRow, upRow, spanRow, last}}, nil
}

// pressLimit does what a button under /limit says: t:SPAN chooses how long the
// others set a limit for, d:RATE and u:RATE set one, off removes both, each with
// :SPAN at its end for a while, and back ends those set for a while.
func (a *application) pressLimit(ctx context.Context, key screenKey, choice string) (string, bool) {
	const unknown = "This button no longer applies."
	what, rest, _ := strings.Cut(choice, ":")
	var span, toast string
	var err error
	switch what {
	case "t":
		if span = rest; !slices.Contains(limitSpans, span) {
			return unknown, true
		}
	case "back":
		toast, err = "The limits from before are back", a.endBriefLimits(ctx)
	case "d", "u", "off":
		var rate uint64
		if span = rest; what != "off" {
			rest, span, _ = strings.Cut(rest, ":")
			if rate, err = strconv.ParseUint(rest, 10, 64); err != nil {
				return unknown, true
			}
		}
		var until time.Time
		if toast = "Limits changed"; span != "" {
			length, err := parseSpan(span)
			if err != nil {
				return unknown, true
			}
			until = a.clock().Add(length)
			toast += " until " + formatUntil(until, a.clock())
		}
		var down, up *uint64
		if what != "u" {
			down = &rate
		}
		if what != "d" {
			up = &rate
		}
		err = a.setLimits(ctx, down, up, until)
	default:
		return unknown, true
	}
	if err != nil {
		return plainError(err), true
	}
	text, keyboard, err := a.renderLimits(ctx, span)
	if err != nil {
		return plainError(err), true
	}
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	return toast, false
}

// quietNow returns when quiet hours that are on end, or "" when none are.
func (a *application) quietNow() string {
	if layers := a.limitLayers(); layers.quiet.on(a.clock()) && layers.held != (heldLimits{}) {
		return layers.quiet.End
	}
	return ""
}

// quietSummary says when quiet hours are and what they do, or nothing when there
// are none.
func (a *application) quietSummary() string {
	quiet := a.limitLayers().quiet
	if quiet == nil {
		return ""
	}
	var rates []string
	for i, rate := range [2]*uint64{quiet.Down, quiet.Up} {
		if rate != nil {
			rates = append(rates, limitArrows[i]+" "+formatRate(*rate))
		}
	}
	summary := fmt.Sprintf("Quiet hours %s–%s: %s", quiet.Start, quiet.End, strings.Join(rates, " "))
	if a.quietNow() != "" {
		summary += " (on now)"
	}
	return summary
}

// parseWindow reads "23:00-07:00".
func parseWindow(text string) (start, end string, err error) {
	start, end, ok := strings.Cut(text, "-")
	if !ok {
		return "", "", errors.New("give the hours as HH:MM-HH:MM, such as 23:00-07:00")
	}
	for _, clock := range []string{start, end} {
		if _, err := time.Parse("15:04", clock); err != nil {
			return "", "", fmt.Errorf("%s is not a time such as 23:00", clock)
		}
	}
	if start == end {
		return "", "", errors.New("quiet hours must start and end at different times")
	}
	return start, end, nil
}

// inWindow reports whether now's time of day is from start up to end, where a
// window can cross midnight.
func inWindow(start, end string, now time.Time) bool {
	minutes := func(clock string) int {
		parsed, _ := time.Parse("15:04", clock)
		return parsed.Hour()*60 + parsed.Minute()
	}
	from, to, current := minutes(start), minutes(end), now.Hour()*60+now.Minute()
	if from < to {
		return from <= current && current < to
	}
	return current >= from || current < to
}

// quiet answers /quiet: it shows, sets, or turns off quiet hours.
func (a *application) quiet(ctx context.Context, chatID int64, arguments []string) {
	a.send(ctx, chatID, a.changeQuiet(ctx, arguments))
}

// changeQuiet does what /quiet asks and returns the reply.
func (a *application) changeQuiet(ctx context.Context, arguments []string) string {
	zone := "\nTimes are in the bot's time zone, " + a.clock().Format("MST") + "."
	replace := func(quiet *quietHours) error {
		return a.settleLimits(ctx, a.clock(), func(layers *limitLayers) (good [2]*uint64) {
			layers.quiet, layers.held.Spared = quiet, [2]bool{}
			return good
		})
	}
	switch {
	case len(arguments) == 0:
		if summary := a.quietSummary(); summary != "" {
			return summary + zone
		}
		return "No quiet hours. Set them with quiet 23:00-07:00 down 2M [up 512K]."
	case len(arguments) == 1 && strings.EqualFold(arguments[0], "off"):
		if err := replace(nil); err != nil {
			if a.limitLayers().quiet != nil {
				return "quiet: quiet hours stay on, since the normal limits could not be restored: " + plainError(err)
			}
			return "quiet: " + plainError(err)
		}
		return "Quiet hours are off."
	}
	start, end, err := parseWindow(arguments[0])
	if err != nil {
		return "quiet: " + plainError(err)
	}
	down, up, err := parseLimits(arguments[1:])
	if err != nil {
		return "quiet: " + plainError(err)
	}
	if err := replace(&quietHours{Start: start, End: end, Down: down, Up: up}); err != nil {
		return "quiet: " + plainError(err)
	}
	return a.quietSummary() + zone
}

// watchLimits starts and ends quiet hours, and ends the limits set for a while,
// checking every minute.
func (a *application) watchLimits(ctx context.Context) {
	a.every(ctx, time.Minute, "the speed limits", func(ctx context.Context) { a.checkLimits(ctx, a.clock()) })
}

// checkLimits applies the limits of now. What they are, and what to go back to,
// is in the state, so a restart of the bot changes nothing; after one of
// rTorrent, which puts back the limits in rtorrent.rc, they are applied again.
func (a *application) checkLimits(ctx context.Context, now time.Time) {
	text := ""
	if err := a.settleLimits(ctx, now, nil); err != nil && ctx.Err() == nil {
		if text = err.Error(); text != a.limitError {
			a.logger.Printf("[ERROR] speed limits: %s", text)
		}
	}
	a.limitError = text
}
