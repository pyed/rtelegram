package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

const (
	// trafficSaveInterval is how often the traffic count is saved between
	// digests; a restart of rtelegram loses at most this much counting.
	trafficSaveInterval = 10 * time.Minute
	// trafficInterval is how often traffic is counted. Digests and /traffic
	// count it once more, so that they are up to date.
	trafficInterval = 5 * time.Minute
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
	// Newest is when the torrent started last was started, by any look: one
	// started since is new, and all it transferred counts. Zero is before the
	// first look, or a count from before rtelegram 3.3.
	Newest uint64 `json:"newest,omitempty"`
	// Since is when counting began, in Unix seconds.
	Since int64 `json:"since"`
}

// dayTraffic is what torrents transferred on a day. A day without one was not
// counted, as when rtelegram did not run.
type dayTraffic struct {
	Day  string `json:"day"` // 2006-01-02, in the bot's time zone
	Up   uint64 `json:"up"`
	Down uint64 `json:"down"`
	// Free is how much space was free on the disk of the data root at the last
	// count of the day, or 0 when that is not known.
	Free uint64 `json:"free,omitempty"`
}

// addTraffic adds what was transferred on a day to days, which are in order,
// notes how much space is free, and forgets days beyond maxTrafficDays.
func addTraffic(days []dayTraffic, day string, up, down, free uint64) []dayTraffic {
	at, found := slices.BinarySearchFunc(days, day, func(d dayTraffic, day string) int { return cmp.Compare(d.Day, day) })
	if !found {
		days = slices.Insert(days, at, dayTraffic{Day: day})
	}
	days[at].Up += up
	days[at].Down += down
	days[at].Free = cmp.Or(free, days[at].Free)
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
	transfers, err := a.rtorrent.TransfersContext(ctx)
	if err != nil {
		return traffic{}, err
	}
	latest := uint64(max(now.Add(clockSlack).Unix(), 0))
	free := a.rootSpace()

	var counted traffic
	a.state.change(func(data *stateData) {
		if data.Traffic == nil {
			data.Traffic = &traffic{Since: now.Unix()}
		}
		count := data.Traffic
		before := *count
		looked := make(map[string]rtapi.Transfer, len(transfers))
		var all, old seenTorrents
		for _, transfer := range transfers {
			looked[transfer.Hash] = transfer
			all.add(transfer)
			last, known := a.transfers[transfer.Hash]
			// Of a torrent started since the last look, all counts. Another
			// that was not there then is one rTorrent had not loaded yet, as
			// after a restart, whose totals say what it ever transferred.
			if transfer.Started > before.Newest && before.Newest > 0 {
				if transfer.Up < last.Up || transfer.Down < last.Down {
					last = rtapi.Transfer{} // it was removed, and added again
				}
				known = true
			} else {
				old.add(transfer)
			}
			if known {
				count.Up += growth(last.Up, transfer.Up)
				count.Down += growth(last.Down, transfer.Down)
			}
			if transfer.Started <= latest {
				count.Newest = max(count.Newest, transfer.Started)
			}
		}
		if a.transfers == nil && before.Seen == old.fingerprint() {
			// rtelegram restarted, and rTorrent has the torrents it had at the
			// last look, so what they transferred meanwhile counts.
			count.Up += growth(before.SeenUp, old.up)
			count.Down += growth(before.SeenDown, old.down)
		}
		count.SeenUp, count.SeenDown, count.Seen = all.up, all.down, all.fingerprint()
		count.Newest = max(count.Newest, 1)
		data.Days = addTraffic(data.Days, now.Format(time.DateOnly), count.Up-before.Up, count.Down-before.Down, free)
		counted = *count
		a.trafficUnsaved = a.trafficUnsaved || counted != before
		a.transfers = looked
	})
	a.trafficCounted = now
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

// trafficDue reports whether it is time to count traffic again.
func (a *application) trafficDue(now time.Time) bool {
	a.trafficMu.Lock()
	defer a.trafficMu.Unlock()
	return now.Sub(a.trafficCounted).Abs() >= trafficInterval
}

// seenTorrents adds up torrents' totals, and notes which torrents they are.
type seenTorrents struct {
	up, down uint64
	hashes   []string
}

func (s *seenTorrents) add(transfer rtapi.Transfer) {
	if transfer == (rtapi.Transfer{Hash: transfer.Hash}) {
		return // never started, so it counts as new once it is
	}
	s.up, s.down, s.hashes = s.up+transfer.Up, s.down+transfer.Down, append(s.hashes, transfer.Hash)
}

// fingerprint names the set of torrents in a few characters.
func (s *seenTorrents) fingerprint() string {
	slices.Sort(s.hashes)
	sum := sha256.Sum256([]byte(strings.Join(s.hashes, ",")))
	return hex.EncodeToString(sum[:16])
}

// trafficNow counts traffic once more, and returns what each day came to. space
// says how much is free, and note why the last minutes are missing, if they
// are.
func (a *application) trafficNow(ctx context.Context, now time.Time) (days []dayTraffic, space, note string) {
	if _, err := a.countTraffic(ctx, now); err != nil {
		return a.trafficDays(0), "", "\n\nThis does not include the last few minutes: " + plainError(err)
	}
	free, err := a.freeSpace(ctx, nil)
	if days = a.trafficDays(free); err == nil {
		space = "\n\n" + a.spaceText(days, now, free)
	}
	return days, space, ""
}

// trafficDays returns what each day came to. Its free space is left out unless
// it is that of the disk rTorrent saves to, which has free left now: that can
// be another, as one mounted beneath the data root.
func (a *application) trafficDays(free uint64) (days []dayTraffic) {
	a.state.read(func(data *stateData) { days = slices.Clone(data.Days) })
	here := float64(a.rootSpace())
	if here == 0 || math.Abs(here-float64(free)) > max(here/100, 1<<30) {
		for i := range days {
			days[i].Free = 0
		}
	}
	return days
}

// rootSpace returns how much space is free on the disk of the data root, or 0
// when that is not known.
func (a *application) rootSpace() uint64 {
	root := a.dataRootPath()
	if root == "" {
		return 0
	}
	free, _, err := a.space(root)
	if err != nil {
		return 0
	}
	return free
}

// spaceText says how much space is free, and when it is used up if the disk
// goes on filling up as in the last days, but for a rule that keeps it from
// that.
func (a *application) spaceText(days []dayTraffic, now time.Time, free uint64) string {
	text, kept := "Free space: "+formatBytes(free), false
	a.state.read(func(data *stateData) {
		kept = slices.ContainsFunc(data.Rules, func(rule torrentRule) bool { return rule.Keep > 0 && !rule.Paused })
	})
	if forecast := spaceForecast(days, now); forecast != "" && !kept {
		text += ". " + forecast
	}
	return text
}

// spaceForecast says when the disk is full if it goes on filling up as in the
// last days, or "" when it does not, or that is far off.
func spaceForecast(days []dayTraffic, now time.Time) string {
	const (
		longest  = 14 // how many days it goes by,
		shortest = 3  // at least,
		farthest = 90 // and how many it looks ahead
	)
	if len(days) == 0 || days[len(days)-1].Day != now.Format(time.DateOnly) {
		return ""
	}
	free := days[len(days)-1].Free
	// From the day with the most free, so that space made since does not hide
	// how fast it goes.
	var most uint64
	var passed float64
	for _, day := range days {
		date, err := time.ParseInLocation(time.DateOnly, day.Day, now.Location())
		// It was counted last at the day's end.
		ago := now.Sub(date.AddDate(0, 0, 1)).Hours() / 24
		if err == nil && ago >= shortest && ago <= longest && day.Free > most {
			most, passed = day.Free, ago
		}
	}
	if free == 0 || most <= free {
		return ""
	}
	left := float64(free) / float64(most-free) * passed
	if left > farthest {
		return ""
	}
	return fmt.Sprintf("At the pace of the last %d days, the disk is full in about %s.", int(math.Round(passed)), plural(max(int(math.Round(left)), 1), "day"))
}

// traffic answers /traffic [DAYS] with what torrents transferred on each of
// the last days, and in each month.
func (a *application) traffic(ctx context.Context, chatID int64, arguments []string) {
	count := daysArgument(arguments, defaultTrafficDays)
	if count == 0 {
		a.send(ctx, chatID, fmt.Sprintf("traffic: use traffic, or traffic DAYS, up to %d", maxTrafficDays))
		return
	}
	now := a.clock()
	days, space, note := a.trafficNow(ctx, now)
	if len(days) == 0 {
		a.send(ctx, chatID, "traffic: nothing is counted yet"+note)
		return
	}
	text := renderTraffic(days, now, count) + space + note
	a.sendScreen(ctx, chatID, text, &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{graphButton()}}, nil)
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
