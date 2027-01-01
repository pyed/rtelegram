package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// films loads that many torrents of size bytes, and returns their names in the
// order in which a round reads them.
func (b *dataBench) films(count, size int) (names []string) {
	b.t.Helper()
	var torrents rtapi.Torrents
	for i := range count {
		torrents = append(torrents, b.add("", fmt.Sprintf("film%d.mkv", i), testFile{"", size}))
	}
	slices.SortFunc(torrents, func(x, y *rtapi.Torrent) int { return strings.Compare(x.Hash, y.Hash) })
	for _, torrent := range torrents {
		names = append(names, torrent.Name)
	}
	return names
}

// watchReads returns a function that returns the files that were read since it
// was last called, in order.
func (b *dataBench) watchReads() func() []string {
	var mu sync.Mutex
	var read []string
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if name := filepath.Base(file.Name()); len(read) == 0 || read[len(read)-1] != name {
			read = append(read, name)
		}
		return file.ReadAt(p, off)
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		defer func() { read = nil }()
		return read
	}
}

// scrubs has the bot look for what is due at a time, and returns what it says.
func (b *dataBench) scrubs(at time.Time) []sentMessage {
	b.at = at
	b.app.checkScrub(context.Background())
	return b.said()
}

// said returns the messages that came since it was last called.
func (b *dataBench) said() (messages []sentMessage) {
	b.app.wg.Wait()
	for {
		select {
		case message := <-b.telegram.sent:
			messages = append(messages, message)
		default:
			return messages
		}
	}
}

// says returns the only message that came, or fails.
func (b *dataBench) says() sentMessage {
	b.t.Helper()
	messages := b.said()
	if len(messages) != 1 {
		b.t.Fatalf("%d messages came: %+v", len(messages), messages)
	}
	return messages[0]
}

// torrent is a torrent as rTorrent has it.
func (b *dataBench) torrent(name string) *rtapi.Torrent {
	b.t.Helper()
	for _, torrent := range b.rtorrent.torrents {
		if torrent.Name == name {
			return torrent
		}
	}
	b.t.Fatalf("no torrent %s", name)
	return nil
}

func (b *dataBench) known() (damaged map[string]damage) {
	b.app.state.read(func(data *stateData) {
		damaged = make(map[string]damage)
		for _, found := range data.Damaged {
			damaged[found.Name] = found
		}
	})
	return damaged
}

func TestScrubDay(t *testing.T) {
	first := scrubDay(day(5, 3, 0))
	for _, test := range []struct {
		at   time.Time
		want int
	}{
		{day(4, 3, 0), -1}, {day(5, 2, 59), -1}, {day(5, 3, 0), 0}, {day(5, 23, 59), 0}, {day(6, 2, 59), 0}, {day(6, 3, 0), 1}, {day(31, 12, 0), 26}, {day(36, 12, 0), 31},
	} {
		if got := scrubDay(test.at) - first; got != test.want {
			t.Errorf("%s is %d days later, want %d", test.at, got, test.want)
		}
	}
	settings := scrubbing{Days: 10, Start: day(5, 12, 0)}
	for _, test := range []struct {
		at   time.Time
		want float64
	}{
		{day(5, 13, 0), 0}, {day(6, 2, 0), 0}, {day(6, 3, 0), 100}, {day(7, 3, 0), 200}, {day(14, 12, 0), 900}, {day(15, 3, 0), 1000}, {day(20, 12, 0), 1000},
	} {
		if got := settings.due(test.at, 1000); got != test.want {
			t.Errorf("%v of 1000 is due at %s, want %v", got, test.at, test.want)
		}
	}
}

// Messages about what was read wake nobody.
func TestScrubNotices(t *testing.T) {
	settings := &scrubbing{ChatID: -5, Thread: 7}
	for _, test := range []struct {
		at     time.Time
		silent bool
	}{{day(5, 0, 0), true}, {day(5, 3, 0), true}, {day(5, 7, 59), true}, {day(5, 8, 0), false}, {day(5, 23, 59), false}} {
		if got := settings.notice(test.at, "hello"); got.Silent != test.silent || got.ChatID != -5 || got.Thread != 7 || got.Text != "hello" {
			t.Errorf("at %s: %+v", test.at, got)
		}
	}
}

// A round reads all data once in its days, some each day from three o'clock.
func TestScrubReadsAShareADay(t *testing.T) {
	b := newDataBench(t)
	names := b.films(10, 40)
	reads := b.watchReads()
	command(b.app, "scrub every 5d")
	if screen := b.says(); !strings.Contains(screen.text, "is read once in 5 days, a share each night from 3:00") || !hasButton(screen.buttons, "✖ Turn off") {
		t.Fatalf("turned on: %q %v", screen.text, buttonTexts(screen.buttons))
	}
	// Its first share is read at once, once it has tried the first.
	if read := reads(); !slices.Equal(read, names[:2]) {
		t.Fatalf("read %v at first, want %v", read, names[:2])
	}
	for _, step := range []struct {
		at   time.Time
		want []string
	}{
		{day(5, 12, 10), nil}, {day(5, 23, 0), nil}, {day(6, 2, 59), nil},
		{day(6, 3, 0), names[2:4]}, {day(6, 3, 10), nil}, {day(6, 20, 0), nil},
		{day(8, 9, 0), names[4:8]}, // the bot did not run for a day
		{day(9, 2, 50), nil},
	} {
		if said := b.scrubs(step.at); said != nil {
			t.Errorf("at %s it says %v", step.at, said)
		}
		if read := reads(); !slices.Equal(read, step.want) {
			t.Errorf("at %s it read %v, want %v", step.at, read, step.want)
		}
	}
	// The rest, and the round is over.
	done := b.scrubs(day(9, 3, 0))
	if read := reads(); !slices.Equal(read, names[8:]) || len(done) != 1 ||
		done[0].text != "🧽 Read the data of all finished torrents since 5 Oct: 10 torrents, 400 B. All of it is right." || !done[0].silent || done[0].chatID != 111 {
		t.Fatalf("read %v in the end, and said %+v", read, done)
	}
	// The next one begins, with its first share due the next day.
	for _, step := range []struct {
		at   time.Time
		want []string
	}{{day(9, 3, 10), nil}, {day(10, 2, 59), nil}, {day(10, 3, 0), names[:2]}, {day(13, 3, 0), names[2:8]}} {
		b.scrubs(step.at)
		if read := reads(); !slices.Equal(read, step.want) {
			t.Errorf("in the next round, at %s it read %v, want %v", step.at, read, step.want)
		}
	}
	if settings := b.app.scrubbing(); settings.Previous == nil || settings.Previous.Torrents != 10 || settings.Previous.Size != 400 ||
		!settings.Previous.To.Equal(day(9, 3, 0)) || settings.Round.Torrents != 8 || !settings.Round.From.Equal(day(9, 3, 0)) {
		t.Errorf("settings = %+v", settings)
	}
}

// A round reads what is finished, and the same data once, however the list
// changes meanwhile.
func TestWhatARoundReads(t *testing.T) {
	b := newDataBench(t)
	names := b.films(6, 40)
	reads := b.watchReads()
	b.rtorrent.set(func(f *fakeRtorrent) {
		// One is not finished, one is being checked, and one has none of its
		// data, as before its metadata has arrived.
		*b.torrent(names[1]) = rtapi.Torrent{Name: names[1], Hash: b.torrent(names[1]).Hash, State: rtapi.Leeching, Size: 40, Completed: 30, Directory: b.root}
		b.torrent(names[2]).State = rtapi.Hashing
		empty := *b.torrent(names[3])
		empty.Hash, empty.Size, empty.Completed = strings.Repeat("0", 40), 0, 0
		// Another torrent seeds the same data, and comes later.
		same := *b.torrent(names[4])
		same.Hash = strings.Repeat("F", 40)
		f.torrents = append(f.torrents, &empty, &same)
	})
	command(b.app, "scrub every 2d")
	b.said()
	if read := reads(); !slices.Equal(read, []string{names[0], names[3]}) {
		t.Fatalf("read %v at first", read)
	}
	// What was added is read when its turn comes, or in the next round, and
	// what is gone is not missed.
	b.rtorrent.set(func(f *fakeRtorrent) {
		b.torrent(names[1]).State, b.torrent(names[1]).Completed = rtapi.Seeding, 40
		f.torrents = slices.DeleteFunc(f.torrents, func(torrent *rtapi.Torrent) bool { return torrent.Name == names[4] })
	})
	done := b.scrubs(day(6, 9, 0))
	if read := reads(); !slices.Equal(read, []string{names[5]}) || len(done) != 1 || !strings.Contains(done[0].text, ": 3 torrents, 120 B. All of it is right.") || done[0].silent {
		t.Fatalf("read %v then, and said %+v", read, done)
	}
	// One that is removed while others are read is not missed, and one that is
	// added after a while is read, too.
	b.scrubs(day(7, 9, 0))
	reads()
	added := false
	watched := b.app.readAt
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if !added {
			added = true
			b.at = b.at.Add(scrubInterval)
			b.rtorrent.set(func(f *fakeRtorrent) {
				late := *b.torrent(names[5])
				late.Name, late.Hash = "late.mkv", strings.Repeat("F", 39)+"E"
				f.torrents = append(f.torrents, &late)
				late.Directory += "/other"
				f.torrents = slices.DeleteFunc(f.torrents, func(torrent *rtapi.Torrent) bool { return torrent.Name == names[5] })
			})
		}
		return watched(file, p, off)
	}
	said := b.scrubs(day(8, 9, 0))
	if read := reads(); !slices.Equal(read, names[3:4]) || len(said) != 1 || !strings.Contains(said[0].text, ": 3 torrents, 120 B.\n❔ 1 torrent could not be read, late.mkv: ") {
		t.Errorf("read %v while the list changed, and said %+v", read, said)
	}
	b.app.readAt = watched
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = slices.DeleteFunc(f.torrents, func(torrent *rtapi.Torrent) bool { return torrent.Name == "late.mkv" })
	})

	// A library without anything to read is no round.
	b.rtorrent.set(func(f *fakeRtorrent) { f.torrents = nil })
	if said := b.scrubs(day(9, 9, 0)); said != nil {
		t.Errorf("with nothing loaded, it says %v", said)
	}
}

// Torrents that are removed before their turn are not missed, and each whose
// data is nowhere to be found is counted.
func TestScrubOfTorrentsThatAreGone(t *testing.T) {
	b := newDataBench(t)
	names := b.films(4, 40)
	command(b.app, "scrub every 1d")
	b.said()
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		b.rtorrent.set(func(f *fakeRtorrent) {
			f.torrents = slices.DeleteFunc(f.torrents, func(torrent *rtapi.Torrent) bool { return torrent.Name == names[1] })
		})
		return file.ReadAt(p, off)
	}
	if said := b.scrubs(day(6, 9, 0)); len(said) != 1 || said[0].text != "🧽 Read the data of all finished torrents since 5 Oct: 3 torrents, 120 B. All of it is right." {
		t.Errorf("without one: %+v", said)
	}
	if got := b.logs.String(); !strings.Contains(got, "[INFO] 🧽 Read the data of all finished torrents since 5 Oct: 3 torrents, 120 B.") {
		t.Errorf("logged %q", got)
	}
	b.app.readAt = nil
	b.rtorrent.set(func(f *fakeRtorrent) {
		for _, name := range names[2:] {
			b.torrent(name).Directory, b.torrent(name).Path = "", ""
		}
	})
	if said := b.scrubs(day(7, 9, 0)); len(said) != 1 || !strings.Contains(said[0].text, ": 1 torrent, 40 B.\n❔ 2 torrents could not be read, the last one "+names[3]+": rTorrent did not report where") {
		t.Errorf("with two that are nowhere: %+v", said)
	}
}

// A piece that is right only the second time is no damage, but worth a word.
func TestScrubTellsOfUnsteadyDisks(t *testing.T) {
	b := newDataBench(t)
	names := b.films(3, 40)
	command(b.app, "scrub every 1d")
	b.said()
	reads := make(map[string]int)
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		n, err := file.ReadAt(p, off)
		name := filepath.Base(file.Name())
		if reads[name]++; name != names[1] && reads[name] == 1 {
			p[0] ^= 1
		}
		return n, err
	}
	if said := b.scrubs(day(6, 9, 0)); len(said) != 1 || said[0].text != "🧽 Read the data of all finished torrents since 5 Oct: 3 torrents, 120 B. All of it is right.\n"+
		"⚠️ 2 pieces came out wrong at first, and right when read again. Bad memory, a cable, or a failing disk can do that." {
		t.Errorf("it says %+v", said)
	}
}

// One check reads at a time: someone may ask for the rest while the night's
// share is being read.
func TestScrubReadsOneAtATime(t *testing.T) {
	b := newDataBench(t)
	names := b.films(3, 40)
	command(b.app, "scrub every 1d")
	b.said()
	reads := b.watchReads()
	watched := b.app.readAt
	var once sync.Once
	var other sync.WaitGroup
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		once.Do(func() {
			if b.app.scrubMu.TryLock() {
				b.app.scrubMu.Unlock()
				t.Error("another round can start while the first is reading")
				return
			}
			other.Go(func() { b.app.checkScrub(context.Background()) })
		})
		return watched(file, p, off)
	}
	said := b.scrubs(day(6, 9, 0))
	other.Wait()
	if read := reads(); !slices.Equal(read, names) || len(said) != 1 {
		t.Errorf("read %v, and said %+v", read, said)
	}
}

// Once it has read a day's share, the bot does not ask rTorrent for its
// torrents again until the next.
func TestScrubAsksForTheListOnceADay(t *testing.T) {
	b := newDataBench(t)
	b.films(4, 40)
	command(b.app, "scrub every 4d")
	b.said()
	b.rtorrent.takeListed()
	for hour := range 14 {
		b.scrubs(day(5, 12+hour, 0))
	}
	if listed := b.rtorrent.takeListed(); len(listed) != 0 {
		t.Errorf("after the share was read, it listed %v", listed)
	}
	b.scrubs(day(6, 3, 0))
	b.scrubs(day(6, 4, 0))
	if listed := b.rtorrent.takeListed(); listed["d.hash="] != 4 {
		t.Errorf("for the next share, it listed %v", listed)
	}
	// Another number of days makes another share.
	command(b.app, "scrub every 2d")
	b.said()
	if got := b.app.scrubbing().Round.Torrents; got != 2 {
		t.Errorf("%d torrents were read", got)
	}
}

func TestScrubTellsOfDamage(t *testing.T) {
	b := newDataBench(t)
	names := b.films(4, 40)
	b.damage(names[0], 12)
	command(b.app, "scrub every 2d")
	said := b.said()
	hash := b.torrent(names[0]).Hash
	if len(said) != 2 || said[1].text != "🩹 Damaged data: "+names[0]+"\n1 of 4 pieces is wrong\n\nThe disk lost data, or a program changed the files. "+
		"Repair has rTorrent check the torrent and download again what is wrong, which undoes changes of your own." || said[1].silent ||
		!slices.Equal(buttonTexts(said[1].buttons), []string{"🔧 Repair=sf:" + hash, "ℹ️ Details=t:" + hash}) {
		t.Fatalf("of damage it says %+v", said)
	}
	if got := b.logs.String(); !strings.Contains(got, "[WARN] damaged data: "+names[0]+": 1 of 4 pieces is wrong") {
		t.Errorf("logged %q", got)
	}
	want := damage{Name: names[0], What: "1 of 4 pieces is wrong", Told: true}
	if known := b.known(); !reflect.DeepEqual(known, map[string]damage{names[0]: want}) {
		t.Errorf("known: %+v", known)
	}
	// Damage found at night comes without a sound.
	b.damage(names[3], 0)
	night := b.scrubs(day(6, 3, 0))
	if len(night) != 2 || !strings.HasPrefix(night[0].text, "🩹 Damaged data: "+names[3]) || !night[0].silent ||
		night[1].text != "🧽 Read the data of all finished torrents since 5 Oct: 4 torrents, 160 B.\n🩹 2 torrents had damaged data. /scrub lists what still is damaged." || !night[1].silent {
		t.Fatalf("at night it says %+v", night)
	}
	// The next round does not repeat what is known, but says when it is more,
	// and forgets what is right again.
	b.damage(names[0], 22)
	b.damage(names[3], 0)
	if said := b.scrubs(day(7, 12, 0)); len(said) != 1 || !strings.Contains(said[0].text, names[0]+"\n2 of 4 pieces are wrong\n") {
		t.Errorf("of more damage it says %+v", said)
	}
	if said := b.scrubs(day(8, 12, 0)); len(said) != 1 || !strings.Contains(said[0].text, "\n🩹 1 torrent had damaged data.") {
		t.Errorf("of the next round it says %+v", said)
	}
	if known := b.known(); len(known) != 1 || known[names[0]].What != "2 of 4 pieces are wrong" {
		t.Errorf("known then: %+v", known)
	}
	if said := b.scrubs(day(9, 12, 0)); said != nil {
		t.Errorf("of damage that is known it says %+v", said)
	}
	// A torrent that is gone takes its damage along.
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = slices.DeleteFunc(f.torrents, func(torrent *rtapi.Torrent) bool { return torrent.Hash == hash })
	})
	b.scrubs(day(10, 12, 0))
	if known := b.known(); len(known) != 0 {
		t.Errorf("known in the end: %+v", known)
	}
}

// When a disk dies, that is not a message for each torrent.
func TestMuchDamageIsToldTogether(t *testing.T) {
	b := newDataBench(t)
	names := b.films(12, 40)
	b.damage(names[0], 0)
	command(b.app, "scrub every 1d")
	said := b.said()
	if len(said) != 3 || !strings.HasPrefix(said[1].text, "🩹 Damaged data: "+names[0]) || !strings.HasPrefix(said[2].text, "🧽 Read") {
		t.Fatalf("of one it says %+v", said)
	}
	for _, name := range names[1:] {
		b.damage(name, 0)
	}
	// Some was told of a moment ago.
	b.app.damageTold = day(6, 3, 0).Add(-damageInterval + time.Minute)
	if said := b.scrubs(day(6, 3, 0)); len(said) != 1 || !strings.Contains(said[0].text, "🩹 12 torrents had damaged data") {
		t.Fatalf("shortly after some was told, it says %+v", said)
	}
	many := b.scrubs(day(6, 3, 10))
	if len(many) != 1 || !strings.HasPrefix(many[0].text, "🩹 11 torrents have damaged data:\n• film") || strings.Count(many[0].text, "\n• ") != 11 ||
		!strings.HasSuffix(many[0].text, "\n• and 1 more") || !slices.Equal(buttonTexts(many[0].buttons), []string{"🧽 Show=sb:show"}) {
		t.Fatalf("of many it says %+v", many)
	}
	if said := b.scrubs(day(6, 3, 30)); said != nil {
		t.Errorf("it says so again: %+v", said)
	}
	press(b.app, master, many[0].messageID, "sb:show")
	screen := b.says()
	if !strings.Contains(screen.text, "\n\n🩹 Damaged data:\n• film0.mkv: 1 of 4 pieces is wrong\n• film1.mkv: ") || !strings.Contains(screen.text, "\n• and 2 more\nUpdated ") ||
		len(screen.buttons) != maxRepairButtons+1 || screen.buttons[0][0].CallbackData != "sf:"+b.torrent("film0.mkv").Hash || screen.buttons[0][0].Text != "🔧 Repair film0.mkv" {
		t.Errorf("shown: %q %v", screen.text, buttonTexts(screen.buttons))
	}
	// Up to three are told of one by one: here the first at once, and the
	// others ten minutes later.
	b.app.state.change(func(data *stateData) { data.Damaged = nil })
	for _, name := range names[3:] {
		b.damage(name, 0)
	}
	if said := b.scrubs(day(7, 9, 0)); len(said) != 2 || !strings.HasPrefix(said[0].text, "🩹 Damaged data: film") {
		t.Errorf("of the first of three it says %+v", said)
	}
	if said := b.scrubs(day(7, 9, 10)); len(said) != 2 || !strings.HasPrefix(said[0].text, "🩹 Damaged data: film") || !strings.HasPrefix(said[1].text, "🩹 Damaged data: film") {
		t.Errorf("of the others it says %+v", said)
	}
}

func TestScrubNow(t *testing.T) {
	b := newDataBench(t)
	names := b.films(6, 40)
	reads := b.watchReads()
	command(b.app, "scrub now")
	if got := b.says().text; got != "scrub: reading all data is off. Turn it on with scrub every 90d, or name the torrents to read now" {
		t.Errorf("while off: %q", got)
	}
	command(b.app, "scrub every 6d")
	screen := b.says()
	if read := reads(); !slices.Equal(read, names[:1]) || b.app.pace() != scrubPace {
		t.Fatalf("read %v at first, at a pace of %v", read, b.app.pace())
	}
	// The rest is read faster.
	var paces []float64
	watched := b.app.readAt
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		paces = append(paces, b.app.pace())
		return watched(file, p, off)
	}
	press(b.app, master, screen.messageID, "sb:now")
	done := b.says()
	if read := reads(); !slices.Equal(read, names[1:]) || !strings.HasPrefix(done.text, "🧽 Read the data of all finished torrents since 5 Oct: 6 torrents") {
		t.Fatalf("read %v, and said %q", read, done.text)
	}
	if slices.Min(paces) != hurriedPace || slices.Max(paces) != hurriedPace {
		t.Errorf("at a pace of %v", paces)
	}
	if edit := lastEdit(t, b.telegram); edit.messageID != screen.messageID || !strings.HasPrefix(edit.text, "🧽 The data of all finished torrents is read once in 6 days") {
		t.Errorf("the screen says %q", edit.text)
	}
	// The next round is not in a hurry.
	if said := b.scrubs(day(5, 13, 0)); said != nil || len(reads()) != 0 || b.app.scrubbing().Hurry {
		t.Errorf("afterwards it says %+v", said)
	}
	command(b.app, "scrub now")
	if said := b.said(); len(said) != 2 || len(reads()) != 6 {
		t.Errorf("another round at once: %+v", said)
	}
}

func TestTurningScrubOff(t *testing.T) {
	b := newDataBench(t)
	names := b.films(4, 40)
	b.damage(names[1], 0)
	command(b.app, "scrub every 1d")
	b.said()
	var read []string
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if read = append(read, fmt.Sprint(filepath.Base(file.Name()), " ", off)); len(read) == 2 {
			command(b.app, "scrub off")
		}
		return file.ReadAt(p, off)
	}
	said := b.scrubs(day(6, 9, 0))
	if want := []string{names[0] + " 0", names[0] + " 10"}; !slices.Equal(read, want) {
		t.Errorf("read %v, want %v", read, want)
	}
	// What is damaged is not forgotten.
	if len(said) != 1 || !strings.HasPrefix(said[0].text, "🧽 rtelegram can read") || !strings.Contains(said[0].text, "\n\n🩹 Damaged data:\n• "+names[1]) || b.app.scrubbing() != nil {
		t.Errorf("turned off, it says %+v", said)
	}
	if said := b.scrubs(day(9, 9, 0)); said != nil || len(read) != 2 {
		t.Errorf("while off, it read %v and said %+v", read, said)
	}
	// Turned off and on again meanwhile, it begins anew.
	b.app.readAt = nil
	command(b.app, "scrub every 1d")
	b.said()
	turned := false
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if !turned {
			turned = true
			b.at = b.at.Add(time.Second)
			b.app.state.change(func(data *stateData) {
				data.Scrub = &scrubbing{Days: 2, ChatID: 111, Start: b.at.AddDate(0, 0, -1), Round: scrubRound{From: b.at}}
			})
		}
		return file.ReadAt(p, off)
	}
	b.scrubs(day(10, 9, 0))
	if settings := b.app.scrubbing(); settings.Round.Torrents != 2 || settings.Previous != nil {
		t.Errorf("begun anew: %+v", settings)
	}
	// So it does when that happens once the data was read, while the bot looks
	// whether the torrent is as it was.
	b.app.readAt = nil
	command(b.app, "scrub off")
	command(b.app, "scrub every 1d")
	b.said()
	b.app.state.change(func(data *stateData) { data.Damaged = nil })
	turned = false
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if off == 30 && filepath.Base(file.Name()) == names[1] {
			b.rtorrent.set(func(f *fakeRtorrent) {
				f.onCall = func(method string) {
					if method == "d.name" && !turned {
						turned = true
						b.at = b.at.Add(time.Second)
						b.app.state.change(func(data *stateData) {
							data.Scrub = &scrubbing{Days: 1, ChatID: 111, Start: b.at, Round: scrubRound{From: b.at}}
						})
					}
				}
			})
		}
		return file.ReadAt(p, off)
	}
	b.scrubs(day(11, 9, 0))
	if settings := b.app.scrubbing(); !turned || settings.Round.Torrents != 0 || settings.Last != "" || len(b.known()) != 0 {
		t.Errorf("begun anew after the data was read: %+v, known %+v", settings, b.known())
	}
}

// Without a data root, as before rTorrent has said where its data is, a round
// waits.
func TestScrubWaitsForTheDataRoot(t *testing.T) {
	b := newDataBench(t)
	names := b.films(2, 40)
	command(b.app, "scrub every 1d")
	b.said()
	reads := b.watchReads()
	b.app.setDataRoot("", finding{fine, "for the log"})
	if said := b.scrubs(day(6, 9, 0)); said != nil || len(reads()) != 0 || b.app.scrubbing().Round.Unread != 0 {
		t.Errorf("without a data root: %+v, %+v", said, b.app.scrubbing())
	}
	b.app.setDataRoot(b.root, finding{fine, "for the log"})
	if said := b.scrubs(day(6, 9, 10)); len(said) != 1 || !slices.Equal(reads(), names) {
		t.Errorf("with it: %+v", said)
	}
}

// With other days, as much of the round's time is over as before.
func TestChangingTheDaysOfARound(t *testing.T) {
	b := newDataBench(t)
	b.films(10, 40)
	command(b.app, "scrub every 10d")
	b.said()
	b.scrubs(day(9, 12, 0))
	if got := b.app.scrubbing().Round.Torrents; got != 5 {
		t.Fatalf("%d torrents were read in 5 of 10 days", got)
	}
	for _, step := range []struct {
		days string
		at   time.Time
		want int
	}{
		{"100d", day(9, 13, 0), 5}, {"100d", day(18, 13, 0), 6}, {"100d", day(20, 13, 0), 7}, {"10d", day(20, 14, 0), 7}, {"2w", day(21, 14, 0), 7}, {"14d", day(22, 14, 0), 8},
	} {
		b.at = step.at
		command(b.app, "scrub every "+step.days)
		b.said()
		if got := b.app.scrubbing().Round.Torrents; got != step.want {
			t.Errorf("every %s at %s: %d torrents were read, want %d", step.days, step.at, got, step.want)
		}
	}
	// It tells where it was last set, and is read once more after the start of
	// a round lies in the future, as after the clock was wrong.
	b.at = day(1, 12, 0)
	groupCommand(b.app, -5, 7, "/scrub every 1d")
	b.said()
	if settings := b.app.scrubbing(); settings.ChatID != -5 || settings.Thread != 7 || settings.Days != 1 {
		t.Errorf("settings = %+v", settings)
	}
}

func TestScrubThatCannotRead(t *testing.T) {
	b := newDataBench(t)
	b.films(5, 40)
	for text, want := range map[string]string{
		"scrub every":        scrubUsage,
		"scrub every 9d now": scrubUsage,
		"scrub now please":   scrubUsage,
		"scrub off now":      scrubUsage,
		"scrub every 0d":     "scrub: 0d is not between 1d and 730d",
		"scrub every 23h":    "scrub: 23h is not between 1d and 730d",
		"scrub every 731d":   "scrub: 731d is not between 1d and 730d",
		"scrub every 90":     "scrub: 90 is not between 1d and 730d",
		"scrub every month":  "scrub: month is not between 1d and 730d",
		"scrub zz":           `scrub: no torrent matches hash prefix "zz"`,
	} {
		command(b.app, text)
		if got := b.says().text; got != want {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}
	// It is not turned on when nothing can be read, and says why.
	refused := func(name, want string) {
		t.Helper()
		command(b.app, "scrub every 9d")
		if got := b.says().text; got != "scrub: "+want {
			t.Errorf("%s: %q\nwant %q", name, got, "scrub: "+want)
		}
		press(b.app, master, 5, "sb:30")
		if answer := lastAnswer(t, b.telegram); !answer.alert || answer.text != cutText(sentence(want), maxToastLength) {
			t.Errorf("%s: a press says %+v", name, answer)
		}
		if b.app.scrubbing() != nil {
			t.Errorf("%s: it was turned on", name)
		}
	}
	metainfo := b.rtorrent.metainfo
	var last *rtapi.Torrent
	for _, torrent := range b.rtorrent.torrents {
		if last == nil || torrent.Hash > last.Hash {
			last = torrent
		}
	}
	b.rtorrent.set(func(f *fakeRtorrent) { f.metainfo = nil })
	refused("without .torrent files", "the data of "+last.Name+" cannot be read: read .torrent file: rTorrent cannot read /session/"+last.Hash+".torrent")
	// Some that cannot be read are no reason not to read the rest.
	b.rtorrent.set(func(f *fakeRtorrent) { f.metainfo = map[string][]byte{last.Hash: metainfo[last.Hash]} })
	command(b.app, "scrub every 1d")
	if said := b.said(); len(said) != 2 || !strings.Contains(said[1].text, ": 1 torrent, 40 B.\n❔ 4 torrents could not be read, the last one film") ||
		!strings.Contains(said[1].text, ".mkv: read .torrent file: rTorrent cannot read /session/") {
		t.Errorf("with some that cannot be read: %+v", said)
	}
	command(b.app, "scrub off")
	b.said()
	b.rtorrent.set(func(f *fakeRtorrent) { f.metainfo, f.faults = metainfo, map[string]bool{"d.multicall2": true} })
	refused("while rTorrent refuses", "rTorrent refused: refused")
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = nil })
	b.app.dataRoot = ""
	refused("without a data root", errNoDataRoot.Error())
	command(b.app, "scrub "+last.Hash[:5])
	if got := b.says().text; got != "scrub: "+errNoDataRoot.Error() {
		t.Errorf("one without a data root: %q", got)
	}
	command(b.app, "scrub")
	if got := b.says().text; !strings.HasSuffix(got, "\n\n⚠️ This needs -data-root, the folder on this machine where rTorrent keeps data.") {
		t.Errorf("the screen without a data root: %q", got)
	}
	for _, data := range []string{"sb:0", "sb:731", "sb:stop", "sb:", "sb:maybe"} {
		press(b.app, master, 5, data)
		if answer := lastAnswer(t, b.telegram); !answer.alert || answer.text != "This button no longer applies." {
			t.Errorf("%s: %+v", data, answer)
		}
	}
}

func TestScrubWhileRTorrentIsDown(t *testing.T) {
	b := newDataBench(t)
	names := b.films(3, 40)
	b.damage(names[0], 0)
	command(b.app, "scrub every 1d")
	b.said()
	b.damage(names[0], 0)
	reads := b.watchReads()
	transport := b.app.rtorrent.HTTPClient.Transport
	down := func(when func(body string) bool) {
		b.app.rtorrent.HTTPClient.Transport = roundTripper(func(request *http.Request) (*http.Response, error) {
			body, err := request.GetBody()
			if err != nil {
				return nil, err
			}
			content, err := io.ReadAll(body)
			if err != nil {
				return nil, err
			}
			if when(string(content)) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
			}
			return transport.RoundTrip(request)
		})
	}
	down(func(string) bool { return true })
	if said := b.scrubs(day(6, 9, 0)); said != nil || len(reads()) != 0 {
		t.Errorf("while it is down, it says %+v", said)
	}
	b.scrubs(day(6, 9, 10))
	if got := strings.Count(b.logs.String(), "[ERROR] reading torrents' data: "); got != 1 {
		t.Errorf("logged %d errors: %s", got, b.logs)
	}
	command(b.app, "scrub")
	if got := b.says().text; !strings.Contains(got, "\n\n⚠️ rTorrent is not answering: ") || strings.Contains(got, "This round") || !strings.Contains(got, "\n\n🩹 Damaged data:\n• "+names[0]) {
		t.Errorf("the screen says %q", got)
	}
	// When the bot ends while it asks, that is no error.
	ctx, cancel := context.WithCancel(context.Background())
	down(func(string) bool { cancel(); return true })
	b.at = day(6, 11, 0)
	b.app.checkScrub(ctx)
	if got := strings.Count(b.logs.String(), "[ERROR] reading torrents' data: "); got != 1 {
		t.Errorf("logged %d errors when it ended: %s", got, b.logs)
	}
	// It goes down after it was asked for the list, and is back for the next.
	stuck := b.torrent(names[1]).Hash
	down(func(body string) bool { return strings.Contains(body, stuck) })
	if said := b.scrubs(day(6, 9, 20)); said != nil || !slices.Equal(reads(), names[:1]) || b.app.scrubbing().Round.Torrents != 1 {
		t.Errorf("when it goes down, it says %+v, of %+v", said, b.app.scrubbing())
	}
	b.app.rtorrent.HTTPClient.Transport = transport
	if said := b.scrubs(day(6, 9, 30)); len(said) != 1 || !slices.Equal(reads(), names[1:]) || !strings.Contains(said[0].text, "3 torrents, 120 B. All of it is right.") {
		t.Errorf("once it is back, it says %+v", said)
	}
	// A torrent it never answers about does not hold up the rest.
	down(func(body string) bool { return strings.Contains(body, stuck) })
	b.app.scrubStuck = ""
	b.scrubs(day(7, 9, 0))
	if said := b.scrubs(day(7, 9, 10)); len(said) != 1 || !slices.Equal(reads(), []string{names[0], names[2]}) ||
		!strings.Contains(said[0].text, "2 torrents, 80 B.\n❔ 1 torrent could not be read, "+names[1]+": rTorrent is not answering: ") {
		t.Errorf("with one it does not answer about, it says %+v", said)
	}
}

// A disk that is not mounted leaves an empty folder. That is not damage.
func TestScrubWithoutItsDisk(t *testing.T) {
	b := newDataBench(t)
	names := b.films(3, 40)
	command(b.app, "scrub every 1d")
	b.said()
	kept := b.root + "-kept"
	unmount := func() {
		if err := errors.Join(os.Rename(b.root, kept), os.Mkdir(b.root, 0o777)); err != nil {
			t.Fatal(err)
		}
	}
	mount := func() {
		if err := errors.Join(os.Remove(b.root), os.Rename(kept, b.root)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { os.RemoveAll(kept) })
	unmount()
	want := "🧽 The data of " + names[0] + " is not there: " + b.root + " is empty. Is its disk not mounted?"
	if said := b.scrubs(day(6, 9, 0)); len(said) != 1 || said[0].text != want {
		t.Fatalf("without the disk, it says %+v\nwant %q", said, want)
	}
	if said := b.scrubs(day(6, 9, 10)); said != nil || b.app.scrubbing().Last != "" || len(b.known()) != 0 {
		t.Errorf("a while later, it says %+v, of %+v", said, b.app.scrubbing())
	}
	mount()
	if said := b.scrubs(day(6, 9, 20)); len(said) != 1 || !strings.Contains(said[0].text, "3 torrents, 120 B. All of it is right.") {
		t.Errorf("once it is back, it says %+v", said)
	}
	unmount()
	if said := b.scrubs(day(7, 9, 0)); len(said) != 1 || said[0].text != want {
		t.Errorf("without the disk again, it says %+v", said)
	}
	mount()
	// It is told of anew when some was read since, also in the same round.
	command(b.app, "scrub every 3d")
	b.said()
	for days := range 2 {
		unmount()
		if said := b.scrubs(day(8+days, 9, 0)); len(said) != 1 || said[0].text != strings.Replace(want, names[0], names[days], 1) {
			t.Errorf("without the disk after %d days, it says %+v", days, said)
		}
		mount()
		if said := b.scrubs(day(8+days, 9, 10)); said != nil || b.app.scrubbing().Round.Torrents != 1+days {
			t.Errorf("once it is back after %d days, it says %+v, of %+v", days, said, b.app.scrubbing())
		}
	}

	// Of one of several disks, once in a round.
	b = newDataBench(t)
	for i := range 3 {
		b.add("tv", fmt.Sprintf("Show%d", i), testFile{"one.bin", 40})
	}
	b.films(2, 40)
	command(b.app, "scrub every 1d")
	b.said()
	if err := errors.Join(os.RemoveAll(b.path("tv")), os.Mkdir(b.path("tv"), 0o777)); err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		said := b.scrubs(day(6+round, 9, 0))
		if len(said) != 2 || !strings.HasSuffix(said[0].text, " is not there: "+b.path("tv")+" is empty. Is its disk not mounted?") ||
			!strings.Contains(said[1].text, ": 2 torrents, 80 B.\n❔ 3 torrents could not be read, the last one Show") || len(b.known()) != 0 {
			t.Errorf("round %d without one disk: %+v", round, said)
		}
	}
}

func TestScrubOutlivesARestart(t *testing.T) {
	b := newDataBench(t)
	names := b.films(5, 40)
	b.damage(names[1], 0)
	command(b.app, "scrub every 5d")
	b.said()
	b.scrubs(day(6, 9, 0))
	b.app = restarted(t, b.app)
	b.app.now = func() time.Time { return b.at }
	reads := b.watchReads()
	if said := b.scrubs(day(6, 9, 5)); said != nil || len(reads()) != 0 {
		t.Errorf("right after a restart: %+v", said)
	}
	if said := b.scrubs(day(7, 9, 0)); said != nil || !slices.Equal(reads(), names[2:3]) {
		t.Errorf("the day after a restart: %+v", said)
	}
	if known := b.known(); len(known) != 1 || !known[names[1]].Told || b.app.scrubbing().Round.Damaged != 1 {
		t.Errorf("known: %+v, %+v", known, b.app.scrubbing())
	}
	// What was read is saved, though not each torrent at once.
	loaded, err := loadState(b.app.state.path)
	if err != nil || loaded.data.Scrub.Last != b.torrent(names[2]).Hash || loaded.data.Scrub.Round.Torrents != 3 {
		t.Errorf("saved: %+v, %v", loaded.data.Scrub, err)
	}
}

// What takes a while is saved now and then, and not only in the end.
func TestScrubIsSavedAsItGoes(t *testing.T) {
	b := newDataBench(t)
	names := b.films(6, 40)
	b.app.state.path = filepath.Join(t.TempDir(), "state.json")
	saved := func() int {
		loaded, err := loadState(b.app.state.path)
		if err != nil || loaded.data.Scrub == nil {
			return -1
		}
		return loaded.data.Scrub.Round.Torrents
	}
	// The clock moves while the command is answered.
	var clock sync.Mutex
	b.app.now = func() time.Time {
		clock.Lock()
		defer clock.Unlock()
		return b.at
	}
	seen := make(map[string]int)
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		clock.Lock()
		b.at = b.at.Add(5 * time.Second) // 20 seconds for each
		clock.Unlock()
		if off == 0 {
			seen[filepath.Base(file.Name())] = saved()
		}
		return file.ReadAt(p, off)
	}
	command(b.app, "scrub every 1d")
	b.said()
	want := map[string]int{names[0]: 0, names[1]: 1, names[2]: 1, names[3]: 1, names[4]: 4, names[5]: 4}
	if !reflect.DeepEqual(seen, want) {
		t.Errorf("when each was read, that many were saved: %v, want %v", seen, want)
	}
	b.at = day(6, 9, 0)
	ctx, cancel := context.WithCancel(context.Background())
	count := 0
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if count++; count == 10 { // in the third
			cancel()
		}
		return file.ReadAt(p, off)
	}
	b.app.checkScrub(ctx)
	if got := saved(); got != 2 || count != 10 || b.app.scrubNow.String() != "" {
		t.Errorf("when the bot ends, %d were saved, after %d reads", got, count)
	}
}

func TestScrubScreen(t *testing.T) {
	b := newDataBench(t)
	names := b.films(4, 256)
	command(b.app, "scrub")
	off := b.says()
	if off.text != "🧽 rtelegram can read the data of all finished torrents every so often, and compare it with their hashes. "+
		"That finds what a disk lost without saying so, and files that a program changed.\n\n"+
		"It reads a share each night from 3:00, slowly, and tells you what is damaged, and when it has read everything. "+
		"You have 4 finished torrents with 1.0 KiB. How often should it read all that?\n\n"+
		"Every 30 days: 34 B a night\nEvery 90 days: 11 B a night\nEvery 180 days: 5 B a night" ||
		!slices.Equal(buttonTexts(off.buttons), []string{"Every 30 days=sb:30", "Every 90 days=sb:90", "Every 180 days=sb:180"}) {
		t.Fatalf("off: %q %v", off.text, buttonTexts(off.buttons))
	}
	press(b.app, master, off.messageID, "sb:30")
	b.said()
	on := lastEdit(t, b.telegram)
	head := "🧽 The data of all finished torrents is read once in 30 days, a share each night from 3:00, and compared with their hashes.\n\nThis round, since 5 Oct: "
	if on.messageID != off.messageID || !strings.HasPrefix(on.text, head) || !strings.HasSuffix(on.text, "\n\nNo damage is known.\nUpdated 12:00") ||
		!slices.Equal(buttonTexts(on.buttons), []string{"🔄 Refresh=sb:r", "⏩ Read the rest now=sb:now", "✖ Turn off=sb:off"}) {
		t.Fatalf("on: %q %v", on.text, buttonTexts(on.buttons))
	}
	refreshed := func() sentMessage {
		press(b.app, master, off.messageID, "sb:r")
		return lastEdit(t, b.telegram)
	}
	if got := refreshed().text; got != head+"25%, 1 of 4 torrents, about 34 B a night\n\nNo damage is known.\nUpdated 12:00" {
		t.Errorf("after the first share: %q", got)
	}
	// While the rest is read, with one that cannot be, and one that is damaged.
	b.damage(names[2], 0)
	b.rtorrent.set(func(f *fakeRtorrent) { delete(f.metainfo, b.torrent(names[1]).Hash) })
	var during sentMessage
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if filepath.Base(file.Name()) == names[3] && off == 100 {
			during = refreshed()
		}
		return file.ReadAt(p, off)
	}
	b.at = day(6, 14, 30)
	press(b.app, master, off.messageID, "sb:now")
	b.said()
	want := head + "75%, 3 of 4 torrents, about 34 B a night. The rest is read now\nReading now: " + names[3] + ", 39% of 256 B\n❔ 1 torrent could not be read, " + names[1] +
		": read .torrent file: rTorrent cannot read /session/" + b.torrent(names[1]).Hash + ".torrent\n\n🩹 Damaged data:\n• " + names[2] + ": 1 of 26 pieces is wrong\nUpdated 14:30"
	if during.text != want || !slices.Equal(buttonTexts(during.buttons),
		[]string{"🔧 Repair " + names[2] + "=sf:" + b.torrent(names[2]).Hash, "🔄 Refresh=sb:r", "✖ Turn off=sb:off"}) {
		t.Errorf("while the rest is read: %q %v\nwant %q", during.text, buttonTexts(during.buttons), want)
	}
	// And in the next round.
	if got := refreshed().text; !strings.Contains(got, "\n\nThis round, since 6 Oct: 0%, 0 of 4 torrents, about 34 B a night\nLast round: 3 torrents, 768 B, 5 Oct to 6 Oct 2026\n\n🩹") {
		t.Errorf("in the next round: %q", got)
	}
	press(b.app, master, off.messageID, "sb:off")
	if got := lastEdit(t, b.telegram); !strings.HasPrefix(got.text, "🧽 rtelegram can read") || !strings.Contains(got.text, "\n\n🩹 Damaged data:\n• "+names[2]) || len(got.buttons) != 2 {
		t.Errorf("turned off: %q %v", got.text, buttonTexts(got.buttons))
	}
	// With nothing to read, it can be turned on all the same. What was damaged
	// of torrents that are gone is not shown.
	b.rtorrent.set(func(f *fakeRtorrent) { f.torrents = nil })
	if got := refreshed().text; strings.Contains(got, names[2]) || len(b.known()) != 1 {
		t.Errorf("once the torrents are gone: %q, known %+v", got, b.known())
	}
	press(b.app, master, off.messageID, "sb:90")
	b.app.wg.Wait()
	if got := refreshed().text; !strings.Contains(got, "\n\nThis round, since 6 Oct: 0%, 0 of 0 torrents, about 0 B a night\n\nNo damage is known.") {
		t.Errorf("with nothing loaded: %q", got)
	}
	// A message that cannot be changed says so.
	b.telegram.editRefused = map[int]string{off.messageID: "Bad Request: message to edit not found"}
	press(b.app, master, off.messageID, "sb:r")
	if answer := lastAnswer(t, b.telegram); !answer.alert || !strings.Contains(answer.text, "message to edit not found") {
		t.Errorf("a message that is gone: %+v", answer)
	}
}

func TestReadNow(t *testing.T) {
	b := newDataBench(t)
	b.films(3, 40)
	show := b.add("", "Show", testFile{"one.bin", 20}, testFile{"two.bin", 25})
	reference := func(names ...string) string {
		var hashes []string
		for _, name := range names {
			hashes = append(hashes, b.torrent(name).Hash)
		}
		return strings.Join(hashes, " ")
	}
	// Each reading ends in the message that said it began.
	reads := func(text string) (began, ended sentMessage) {
		t.Helper()
		edits := len(b.telegram.edits)
		command(b.app, text)
		began = b.says()
		if len(b.telegram.edits) != edits+1 {
			t.Fatalf("%s: %d edits", text, len(b.telegram.edits)-edits)
		}
		ended = lastEdit(t, b.telegram)
		if ended.messageID != began.messageID {
			t.Fatalf("%s: message %d ended in message %d", text, began.messageID, ended.messageID)
		}
		return began, ended
	}
	began, ended := reads("scrub " + reference("film0.mkv"))
	if began.text != "🧽 Reading film0.mkv" || !slices.Equal(buttonTexts(began.buttons), []string{"✖ Stop=sb:stop"}) ||
		ended.text != "✅ film0.mkv: all 4 pieces are right, 40 B in 0s" || ended.buttons != nil {
		t.Errorf("one: %+v, then %+v", began, ended)
	}

	b.damage("Show/two.bin", 0)
	b.damage("film1.mkv", 0)
	os.Remove(b.path("film2.mkv"))
	began, ended = reads("scrub " + reference("film0.mkv", "film1.mkv", "film2.mkv", "Show"))
	if began.text != "🧽 Reading film0.mkv\nTorrent 1 of 4" || ended.text != "✅ film0.mkv: all 4 pieces are right, 40 B in 0s\n"+
		"🩹 film1.mkv: 1 of 4 pieces is wrong\n🩹 film2.mkv: its file is missing\n🩹 Show: 1 of 5 pieces is wrong, in two.bin\n\n"+repairAdvice ||
		!slices.Equal(buttonTexts(ended.buttons), []string{"🔧 Repair Show=sf:" + show.Hash, "🔧 Repair film1.mkv=sf:" + b.torrent("film1.mkv").Hash, "🔧 Repair film2.mkv=sf:" + b.torrent("film2.mkv").Hash}) {
		t.Errorf("several: %q\n%q %v", began.text, ended.text, buttonTexts(ended.buttons))
	}
	if known := b.known(); len(known) != 3 || !known["Show"].Told || known["Show"].What != "1 of 5 pieces is wrong, in two.bin" {
		t.Errorf("known: %+v", known)
	}
	if got := b.logs.String(); !strings.Contains(got, "[WARN] damaged data: Show: 1 of 5 pieces is wrong, in two.bin\n") {
		t.Errorf("logged %q", got)
	}
	// What was found is right again.
	b.damage("Show/two.bin", 0)
	if _, ended = reads("scrub " + show.Hash[:6]); ended.text != "✅ Show: all 5 pieces are right, 45 B in 0s" || len(b.known()) != 2 {
		t.Errorf("right again: %q, known %+v", ended.text, b.known())
	}

	// A disk that fails, and one that gives something else the next time.
	first := true
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		n, err := file.ReadAt(p, off)
		switch filepath.Base(file.Name()) {
		case "two.bin":
			return 0, syscall.EIO
		case "film0.mkv":
			if first {
				first, p[0] = false, p[0]^1
			}
		}
		return n, err
	}
	_, ended = reads("scrub " + reference("film0.mkv", "film1.mkv", "Show"))
	if want := "✅ film0.mkv: all 4 pieces are right, 40 B in 0s\n🩹 film1.mkv: 1 of 4 pieces is wrong\n🩹 Show: two.bin cannot be read (" + syscall.EIO.Error() + ")\n" +
		"⚠️ 1 piece came out wrong at first, and right when read again. Bad memory, a cable, or a failing disk can do that.\n\n" + repairAdvice + "\n\n" + unreadableAdvice; ended.text != want ||
		len(ended.buttons) != 1 {
		t.Errorf("failing: %q %v\nwant %q", ended.text, buttonTexts(ended.buttons), want)
	}
	b.app.readAt = nil

	// Some cannot be read at all.
	b.rtorrent.set(func(f *fakeRtorrent) {
		b.torrent("film1.mkv").State = rtapi.Hashing
		f.files[show.Hash][0].CompletedChunks, f.files[show.Hash][1].CompletedChunks = 0, 0
		show.State, show.Completed = rtapi.Leeching, 0
	})
	if _, ended = reads("scrub " + reference("film1.mkv", "Show")); ended.text != "❔ film1.mkv could not be read: rTorrent is checking it\n❔ Show could not be read: nothing of it has finished downloading" ||
		ended.buttons != nil || len(b.known()) != 3 {
		t.Errorf("unreadable: %q, known %+v", ended.text, b.known())
	}
	// A message that is gone is no reason not to say it.
	b.telegram.editRefused = map[int]string{len(b.telegram.chatIDs) + 1: "Bad Request: message to edit not found"}
	command(b.app, "scrub "+reference("film0.mkv"))
	if said := b.said(); len(said) != 2 || said[1].text != "✅ film0.mkv: all 4 pieces are right, 40 B in 0s" {
		t.Errorf("without its message: %+v", said)
	}
}

// Cards and lists offer to read the data of what they show.
func TestScrubButtons(t *testing.T) {
	b := newDataBench(t)
	b.films(3, 40)
	ended := func(began sentMessage) string {
		t.Helper()
		for _, edit := range slices.Backward(b.telegram.edits) {
			if edit.messageID == began.messageID {
				return edit.text
			}
		}
		t.Fatalf("%q was not edited", began.text)
		return ""
	}
	film := b.torrent("film1.mkv")
	command(b.app, "info "+film.Hash)
	card := b.says()
	if got := buttonTexts(card.buttons[:1]); !slices.Equal(got, []string{"⏸ Stop=a:stop", "🔍 Check=a:check", "🧽 Scrub=a:scrub"}) {
		t.Fatalf("a card offers %v", got)
	}
	press(b.app, master, card.messageID, "a:scrub")
	began := b.says()
	if answer := lastAnswer(t, b.telegram); answer.text != "Reading its data" || answer.alert || began.text != "🧽 Reading film1.mkv" ||
		ended(began) != "✅ film1.mkv: all 4 pieces are right, 40 B in 0s" {
		t.Errorf("answered %+v, sent %q, which became %q", answer, began.text, ended(began))
	}

	// A list first asks, and says how much that is.
	command(b.app, "search film")
	list := b.says()
	press(b.app, master, list.messageID, "bk")
	menu := lastEdit(t, b.telegram)
	if len(menu.buttons) != 5 || !slices.Equal(buttonTexts(menu.buttons[:2]), []string{"▶ Start=ba:start", "⏸ Stop=ba:stop", "🔍 Check=ba:check", "🧽 Scrub=ba:scrub"}) || len(menu.buttons[0]) != 2 {
		t.Fatalf("a list offers %v", buttonTexts(menu.buttons))
	}
	press(b.app, master, list.messageID, "ba:scrub")
	question := lastEdit(t, b.telegram)
	if question.text != "Read the data of 3 torrents whose name contains \"film\" now, 120 B, and compare it with their hashes?\n• film0.mkv\n• film1.mkv\n• film2.mkv" ||
		!slices.Equal(buttonTexts(question.buttons), []string{"🧽 Scrub 3=bc", "Cancel=back"}) {
		t.Fatalf("it asks %q %v", question.text, buttonTexts(question.buttons))
	}
	press(b.app, master, list.messageID, "bc")
	began = b.says()
	if began.text != "🧽 Reading film0.mkv\nTorrent 1 of 3" || strings.Count(ended(began), "are right") != 3 ||
		ended(list) != "Reading the data of 3 torrents. A message of its own says how far that is.\n• film0.mkv\n• film1.mkv\n• film2.mkv" {
		t.Errorf("sent %q, which became %q, and says %q", began.text, ended(began), ended(list))
	}

	// Not for all torrents, nor for what has no data, nor where none is seen.
	offered := func(text, label string) bool {
		t.Helper()
		command(b.app, text)
		shown := b.says()
		if strings.HasPrefix(text, "info") {
			return hasButton(shown.buttons, label)
		}
		press(b.app, master, shown.messageID, "bk")
		return hasButton(lastEdit(t, b.telegram).buttons, label)
	}
	if offered("list", "🧽 Scrub") {
		t.Error("it is offered for everything")
	}
	b.rtorrent.set(func(*fakeRtorrent) { film.State, film.Completed, film.Left = rtapi.Leeching, 30, 10 })
	if offered("info "+film.Hash, "🧽 Scrub") {
		t.Error("it is offered for a download")
	}
	b.rtorrent.set(func(*fakeRtorrent) { film.State, film.Completed, film.Left = rtapi.Seeding, 40, 0 })
	b.app.setDataRoot("", finding{fine, "for the log"})
	if offered("info "+film.Hash, "🧽 Scrub") || offered("search film", "🧽 Scrub") {
		t.Error("it is offered without a data root")
	}
	press(b.app, master, card.messageID, "a:scrub")
	if answer := lastAnswer(t, b.telegram); !answer.alert || answer.text != "scrub: "+errNoDataRoot.Error() {
		t.Errorf("without a data root, it answers %+v", answer)
	}
}

// Of many torrents, only those are listed that something is wrong with.
func TestReadingManyNow(t *testing.T) {
	b := newDataBench(t)
	names := b.films(maxBulkNames+2, 40)
	b.damage(names[4], 0)
	var references []string
	for _, torrent := range b.rtorrent.torrents {
		references = append(references, torrent.Hash)
	}
	command(b.app, "scrub "+strings.Join(references, " "))
	b.said()
	if got := lastEdit(t, b.telegram); got.text != fmt.Sprintf("✅ The data of 11 torrents is right.\n🩹 %s: 1 of 4 pieces is wrong\n\n%s", names[4], repairAdvice) {
		t.Errorf("of many: %q", got.text)
	}
	// Of ten, each is.
	b.damage(names[4], 0)
	command(b.app, "scrub "+strings.Join(references[:maxBulkNames], " "))
	b.said()
	if got := lastEdit(t, b.telegram).text; strings.Count(got, ": all 4 pieces are right, ") != maxBulkNames {
		t.Errorf("of ten: %q", got)
	}
}

// What comes of a reading fits its message, however long the names are.
func TestReadingManyLongNames(t *testing.T) {
	b := newDataBench(t)
	long := func(start string) string { return start + strings.Repeat("x", 170) }
	var references []string
	for i := range maxBulkNames + 3 {
		name := long(fmt.Sprintf("Show%02d ", i))
		references = append(references, b.add("", name, testFile{long("one"), 5}, testFile{long("two"), 5}).Hash)
		b.damage(name+"/"+long("one"), 0)
	}
	first := true
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if first {
			first = false
			return 0, syscall.EIO
		}
		return file.ReadAt(p, off)
	}
	command(b.app, "scrub "+strings.Join(references, " "))
	message := b.says()
	got := lastEdit(t, b.telegram)
	if got.messageID != message.messageID || !strings.Contains(got.text, "…\nAnd 3 more. /scrub lists what is damaged.\n\n") || strings.Count(got.text, "\n🩹 ") != maxBulkNames-1 ||
		!strings.HasSuffix(got.text, "\n\n"+repairAdvice+"\n\n"+unreadableAdvice) || len(got.buttons) != maxRepairButtons {
		t.Errorf("%d long: %q", telegramLength(got.text), got.text)
	}
}

func TestStoppingToReadNow(t *testing.T) {
	b := newDataBench(t)
	b.films(3, 40)
	first, second := b.torrent("film0.mkv").Hash, b.torrent("film1.mkv").Hash
	var stop func()
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if off == 10 && filepath.Base(file.Name()) == "film1.mkv" {
			stop()
		}
		return file.ReadAt(p, off)
	}
	stop = func() {
		press(b.app, master, len(b.telegram.chatIDs), "sb:stop") // the message that says it reads
	}
	command(b.app, "scrub "+first+" "+second)
	message := b.says()
	if got := lastEdit(t, b.telegram); got.messageID != message.messageID || got.text != "✅ film0.mkv: all 4 pieces are right, 40 B in 0s\nStopped at torrent 2 of 2." || got.buttons != nil {
		t.Errorf("stopped: %+v", got)
	}
	if answer := lastAnswer(t, b.telegram); answer.text != "Stopping…" || answer.alert {
		t.Errorf("a press says %+v", answer)
	}
	press(b.app, master, message.messageID, "sb:stop")
	if answer := lastAnswer(t, b.telegram); answer.text != "This button no longer applies." {
		t.Errorf("a press afterwards says %+v", answer)
	}
	command(b.app, "scrub "+second)
	b.said()
	if got := lastEdit(t, b.telegram); got.text != "Stopped reading film1.mkv, 50% of 40 B" {
		t.Errorf("one stopped: %+v", got)
	}

	// The bot ends while it reads.
	ctx, cancel := context.WithCancel(context.Background())
	stop = cancel
	ctx, end := withLifetimes(ctx)
	defer end()
	torrents, err := b.app.selected(ctx, []string{second}, false)
	if err == nil {
		err = b.app.readNow(ctx, 111, torrents)
	}
	message = b.says()
	if got := lastEdit(t, b.telegram); err != nil || got.messageID != message.messageID || got.text != "Stopped reading film1.mkv, 50% of 40 B" {
		t.Errorf("the bot ended: %+v, %v", got, err)
	}
}

// While data is read, the message says how far that is.
func TestProgressOfReading(t *testing.T) {
	job := &readJob{torrents: make(rtapi.Torrents, 3)}
	began := day(5, 12, 0)
	for _, test := range []struct {
		at          int32
		read, total int64
		now         time.Time
		want        string
	}{
		{0, 0, 0, began, "🧽 Reading film.mkv\nTorrent 1 of 3"},
		{1, 0, 4 << 30, began.Add(time.Minute), "🧽 Reading film.mkv, 0% of 4.0 GiB\nTorrent 2 of 3"},
		{1, 1 << 30, 4 << 30, began.Add(2 * time.Second), "🧽 Reading film.mkv, 25% of 4.0 GiB\nTorrent 2 of 3\n▓▓▓░░░░░░░"},
		{1, 1 << 30, 4 << 30, began.Add(20 * time.Second), "🧽 Reading film.mkv, 25% of 4.0 GiB\nTorrent 2 of 3\n▓▓▓░░░░░░░ 1m left"},
		{2, 4 << 30, 4 << 30, began.Add(80 * time.Second), "🧽 Reading film.mkv, 100% of 4.0 GiB\nTorrent 3 of 3\n▓▓▓▓▓▓▓▓▓▓"},
	} {
		job.at.Store(test.at)
		job.current.set("film.mkv", began, test.read, test.total)
		if got := job.progress(test.now); got != test.want {
			t.Errorf("progress = %q, want %q", got, test.want)
		}
	}

	b := newDataBench(t)
	b.films(1, 200)
	b.app.noLive, b.app.interval = false, time.Millisecond
	// Half of it is read once the message has said that some is.
	shown := make(chan struct{})
	var once sync.Once
	b.telegram.onEdit = func(text string) {
		if strings.HasPrefix(text, "🧽 Reading film0.mkv, ") {
			once.Do(func() { close(shown) })
		}
	}
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if off >= 100 {
			select {
			case <-shown:
			case <-time.After(10 * time.Second):
				t.Error("the message does not say how far it is")
			}
		}
		return file.ReadAt(p, off)
	}
	command(b.app, "scrub "+b.torrent("film0.mkv").Hash)
	message := b.says()
	edits := b.telegram.edits
	first := slices.IndexFunc(edits, func(edit sentMessage) bool { return strings.HasPrefix(edit.text, "🧽 Reading film0.mkv, ") })
	if first < 0 || !hasButton(edits[first].buttons, "✖ Stop") || edits[first].messageID != message.messageID ||
		!strings.HasPrefix(edits[len(edits)-1].text, "✅ film0.mkv: all 20 pieces are right") {
		t.Errorf("%d edits: %+v", len(edits), edits)
	}
}

// How far a reading is does not come after what came of it, however long
// Telegram takes.
func TestProgressComesBeforeTheEnd(t *testing.T) {
	b := newDataBench(t)
	b.films(1, 40)
	b.app.noLive, b.app.interval = false, time.Millisecond
	slow := make(chan struct{})
	var once sync.Once
	b.telegram.onEdit = func(text string) {
		if strings.HasPrefix(text, "🧽 Reading") {
			once.Do(func() { close(slow) })
			time.Sleep(100 * time.Millisecond)
		}
	}
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		<-slow // the message is being changed
		return file.ReadAt(p, off)
	}
	command(b.app, "scrub "+b.torrent("film0.mkv").Hash)
	b.said()
	if got := lastEdit(t, b.telegram).text; !strings.HasPrefix(got, "✅ film0.mkv: ") {
		t.Errorf("in the end, the message says %q", got)
	}
}

// Chats that move, and topics that are gone, take what the bot tells there
// along.
func TestScrubFollowsItsChat(t *testing.T) {
	app := &application{state: &state{}}
	app.state.data = stateData{
		Scrub:   &scrubbing{ChatID: -5, Thread: 7},
		Damaged: map[string]damage{"A": {ChatID: -5, Thread: 7}, "B": {ChatID: 111, Thread: 7}, "C": {ChatID: -5, Thread: 8}},
	}
	app.forgetTopic(-5, 7)
	if got := app.state.data; got.Scrub.Thread != 0 || !reflect.DeepEqual(got.Damaged, map[string]damage{"A": {ChatID: -5}, "B": {ChatID: 111, Thread: 7}, "C": {ChatID: -5, Thread: 8}}) {
		t.Errorf("without the topic: %+v, %+v", got.Scrub, got.Damaged)
	}
	app.moveChat(-5, -100005)
	if got := app.state.data; got.Scrub.ChatID != -100005 || !reflect.DeepEqual(got.Damaged, map[string]damage{"A": {ChatID: -100005}, "B": {ChatID: 111, Thread: 7}, "C": {ChatID: -100005, Thread: 8}}) {
		t.Errorf("in the new chat: %+v, %+v", got.Scrub, got.Damaged)
	}
	app.moveChat(222, 333)
	app.forgetTopic(222, 0)
	if app.state.data.Scrub.ChatID != -100005 {
		t.Errorf("another chat moved it: %+v", app.state.data.Scrub)
	}
}
