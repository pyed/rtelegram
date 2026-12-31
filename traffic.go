package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pyed/rtapi"
)

const (
	// trafficSaveInterval is how often the traffic count is saved between
	// digests; a restart of rtelegram loses at most this much counting.
	trafficSaveInterval = 10 * time.Minute
	// trafficInterval is how often traffic is counted when no digest wants
	// it counted each minute, and no recent list has it at hand.
	trafficInterval = 10 * time.Minute
	// maxTrafficDays is how many days the bot remembers the traffic of, and
	// maxTrafficMonths how many months /traffic adds up.
	maxTrafficDays   = 400
	maxTrafficMonths = 12
	// defaultTrafficDays is how many days /traffic shows unless told.
	defaultTrafficDays = 7
)

// traffic adds up the torrent data rTorrent transfers, for digests. It goes
// by each torrent's own totals, which leave out the protocol messages
// exchanged with peers: rTorrent's global totals include those, and a
// library that only seeds receives hundreds of megabytes of them a day.
type traffic struct {
	Up   uint64 `json:"up"`
	Down uint64 `json:"down"`
	// SeenUp and SeenDown are the torrents' totals at the last look, and Seen
	// tells which torrents those were, so that after rtelegram restarts it
	// counts what the same torrents transferred meanwhile.
	SeenUp   uint64 `json:"seenUp"`
	SeenDown uint64 `json:"seenDown"`
	Seen     string `json:"seen,omitempty"`
	// Since is when counting began, in Unix seconds.
	Since int64 `json:"since"`
}

// dayTraffic is what torrents transferred on a day. A day without one was not
// counted, as when rtelegram did not run.
type dayTraffic struct {
	Day  string `json:"day"` // 2006-01-02, in the bot's time zone
	Up   uint64 `json:"up"`
	Down uint64 `json:"down"`
}

// addTraffic adds what was transferred on a day to days, which are in order,
// and forgets days beyond maxTrafficDays.
func addTraffic(days []dayTraffic, day string, up, down uint64) []dayTraffic {
	at, found := slices.BinarySearchFunc(days, day, func(d dayTraffic, day string) int { return cmp.Compare(d.Day, day) })
	if !found {
		days = slices.Insert(days, at, dayTraffic{Day: day})
	}
	days[at].Up += up
	days[at].Down += down
	return days[max(len(days)-maxTrafficDays, 0):]
}

// growth is how much a total grew. One that shrank, as rTorrent's totals do
// when it loses some to a crash, grew by nothing.
func growth(before, now uint64) uint64 {
	return now - min(before, now)
}

// countTraffic adds what the torrents transferred since the last look to the
// traffic count and to the day's, and returns the count. It is kept in
// memory, and saved every trafficSaveInterval if there was anything to count.
func (a *application) countTraffic(ctx context.Context, now time.Time) (traffic, error) {
	// One look at a time, so that each is newer than the one before it.
	a.trafficMu.Lock()
	defer a.trafficMu.Unlock()
	transfers, err := a.lookAtTransfers(ctx)
	if err != nil {
		return traffic{}, err
	}
	looked := make(map[string]rtapi.Transfer, len(transfers))
	var up, down uint64
	for _, transfer := range transfers {
		looked[strings.ToUpper(transfer.Hash)] = transfer
		up, down = up+transfer.Up, down+transfer.Down
	}
	seen := fingerprint(slices.Collect(maps.Keys(looked)))

	var counted traffic
	a.state.change(func(data *stateData) {
		if data.Traffic == nil {
			data.Traffic = &traffic{Since: now.Unix()}
		}
		count := data.Traffic
		before := *count
		switch {
		case a.transfers != nil:
			// A torrent's totals count from the second look at it, so that
			// neither a new torrent nor one that rTorrent is still loading
			// after a restart brings in all it ever transferred.
			for hash, transfer := range looked {
				if before, ok := a.transfers[hash]; ok {
					count.Up += growth(before.Up, transfer.Up)
					count.Down += growth(before.Down, transfer.Down)
				}
			}
		case count.Seen == seen:
			// rtelegram restarted, and rTorrent has the same torrents as at
			// the last look, so what they transferred meanwhile counts.
			count.Up += growth(count.SeenUp, up)
			count.Down += growth(count.SeenDown, down)
		}
		count.SeenUp, count.SeenDown, count.Seen = up, down, seen
		data.Days = addTraffic(data.Days, now.Format(time.DateOnly), count.Up-before.Up, count.Down-before.Down)
		counted = *count
		a.trafficUnsaved = a.trafficUnsaved || counted != before
	})
	a.transfers, a.trafficCounted = looked, now
	// Saving when nothing changed would only keep a NAS's disks awake.
	if a.trafficUnsaved && now.Sub(a.trafficSaved).Abs() >= trafficSaveInterval {
		if err := a.state.update(func(*stateData) {}); err != nil {
			a.logger.Printf("[ERROR] save the traffic count: %s", err)
		} else {
			a.trafficSaved, a.trafficUnsaved = now, false
		}
	}
	return counted, nil
}

// lookAtTransfers returns each torrent's totals: those of the watcher's list
// when it is recent, which rTorrent has written already, or else asks for
// them. A list from before the last look is no use: going back to its totals
// would count what came between the two again.
func (a *application) lookAtTransfers(ctx context.Context) ([]rtapi.Transfer, error) {
	if list, ok := a.recentList(); ok && list.at.After(a.transfersAt) {
		transfers := make([]rtapi.Transfer, len(list.torrents))
		for i, torrent := range list.torrents {
			transfers[i] = rtapi.Transfer{Hash: torrent.Hash, Up: torrent.UpTotal, Down: torrent.DownTotal}
		}
		a.transfersAt = list.at
		return transfers, nil
	}
	transfers, err := a.rtorrent.TransfersContext(ctx)
	a.transfersAt = time.Now()
	return transfers, err
}

// trafficDue reports whether traffic is to be counted now for its history
// alone: whenever the watcher has a new list to count it from, and otherwise
// every trafficInterval.
func (a *application) trafficDue(now time.Time) bool {
	a.trafficMu.Lock()
	defer a.trafficMu.Unlock()
	if list, ok := a.recentList(); ok && list.at.After(a.transfersAt) {
		return true
	}
	return now.Sub(a.trafficCounted).Abs() >= trafficInterval
}

// fingerprint names a set of hashes in a few characters.
func fingerprint(hashes []string) string {
	slices.Sort(hashes)
	sum := sha256.Sum256([]byte(strings.Join(hashes, ",")))
	return hex.EncodeToString(sum[:16])
}

// traffic answers /traffic [DAYS] with what torrents transferred on each of
// the last days, and in each month.
func (a *application) traffic(ctx context.Context, chatID int64, arguments []string) {
	count := defaultTrafficDays
	if len(arguments) > 0 {
		var err error
		if count, err = strconv.Atoi(arguments[0]); err != nil || count < 1 || len(arguments) > 1 {
			a.send(ctx, chatID, fmt.Sprintf("traffic: use traffic, or traffic DAYS, up to %d", maxTrafficDays))
			return
		}
	}
	now, note := a.clock(), ""
	if _, err := a.countTraffic(ctx, now); err != nil {
		note = "\n\nThis does not include the last few minutes: " + plainError(err)
	}
	var days []dayTraffic
	a.state.read(func(data *stateData) { days = slices.Clone(data.Days) })
	if len(days) == 0 {
		a.send(ctx, chatID, "traffic: nothing is counted yet"+note)
		return
	}
	a.send(ctx, chatID, renderTraffic(days, now, count)+note)
}

// renderTraffic describes days, which are in order, the last count of them
// day by day, today first.
func renderTraffic(days []dayTraffic, now time.Time, count int) string {
	var text strings.Builder
	since, _ := time.ParseInLocation(time.DateOnly, days[0].Day, now.Location())
	fmt.Fprintf(&text, "📈 Traffic, counted since %s", since.Format("2 Jan 2006"))
	byDay := make(map[string]dayTraffic, len(days))
	for _, day := range days {
		byDay[day.Day] = day
	}

	// Noon, because a day may not have a midnight where clocks change.
	noon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, now.Location())
	var shown []time.Time
	var most, up, down uint64
	counted := 0
	for i := range count {
		date := noon.AddDate(0, 0, -i)
		key := date.Format(time.DateOnly)
		if key < days[0].Day {
			break
		}
		shown = append(shown, date)
		if day, ok := byDay[key]; ok {
			most, up, down = max(most, day.Up+day.Down), up+day.Up, down+day.Down
			counted++
		}
	}
	for _, date := range shown {
		day, ok := byDay[date.Format(time.DateOnly)]
		if !ok {
			fmt.Fprintf(&text, "\n%s: not counted", date.Format("Mon 2 Jan"))
			continue
		}
		fmt.Fprintf(&text, "\n%s %s %s", date.Format("Mon 2 Jan"), trafficBar(day.Up+day.Down, most), formatTraffic(day.Up, day.Down))
	}
	if counted > 1 {
		fmt.Fprintf(&text, "\n\nIn these %d days: %s\nA day: %s", counted, formatTraffic(up, down), formatTraffic(up/uint64(counted), down/uint64(counted)))
	}

	var months []dayTraffic // by month, the latest first
	for _, day := range slices.Backward(days) {
		month := day.Day[:len("2006-01")]
		if len(months) == 0 || months[len(months)-1].Day != month {
			months = append(months, dayTraffic{Day: month})
		}
		last := &months[len(months)-1]
		last.Up, last.Down = last.Up+day.Up, last.Down+day.Down
	}
	text.WriteString("\n")
	for _, month := range months[:min(len(months), maxTrafficMonths)] {
		date, _ := time.Parse("2006-01", month.Day)
		fmt.Fprintf(&text, "\n%s: %s", date.Format("January 2006"), formatTraffic(month.Up, month.Down))
	}
	return text.String()
}

func formatTraffic(up, down uint64) string {
	return "↑ " + formatBytes(up) + " ↓ " + formatBytes(down)
}

// trafficBar draws an amount next to the largest one.
func trafficBar(amount, most uint64) string {
	const steps = 10
	filled := 0
	if most > 0 {
		filled = int(steps*float64(amount)/float64(most) + 0.5)
	}
	return strings.Repeat("▓", filled) + strings.Repeat("░", steps-filled)
}
