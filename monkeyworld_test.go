package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// A monkeyWorld is what is around the bot while monkeys use it: rTorrent with
// torrents and their data, Telegram, an indexer, a tracker's feed, and the
// network to all of them.
type monkeyWorld struct {
	t        *testing.T
	random   *rand.Rand
	telegram *fakeTelegram
	mail     *mailbox
	rtorrent *fakeRtorrent
	indexer  *fakeIndexer
	tracker  *fakeTracker
	disk     *fakeDisk
	state    string // where the bot keeps its state
	logs     *monkeyLog
	calm     bool // nothing ever goes wrong
	wordy    bool // names are long, and so is what lists them
	keeps    bool // no data may ever go
	// data is what the files of torrents hold that were finished, and right what
	// they should hold, by hash and path.
	data, right map[string]map[string][]byte
	// others are files that belong to no torrent. One in a torrent's folder moves
	// along with it.
	others    []*otherFile
	releases  []release
	published int                    // how many of the releases are out
	seen      map[string]os.FileInfo // files whose data was right, as they were then
	unmounted string                 // a folder that is not there for a while
	wasAway   bool                   // whether one was not at any time since the last look
	hidden    []string               // files that are beneath a folder that was mounted again
	migrated  bool                   // the group is a supergroup now
	// skies are how the network is to places, by their name; mu guards them. wrong
	// says that something is, and ended when it last was.
	mu    sync.Mutex
	skies map[string]sky
	wrong bool
	ended time.Time
	// changed is when rTorrent, or something else, last did what can change how
	// much is on the disk, and space what is free there, as of measured.
	changed, measured time.Time
	space             uint64
	// ill is a file that cannot be read, or that reads otherwise each time.
	ill      string
	unsteady bool
	moods    map[string]string // why trackers refuse all torrents, by their host
	excused  map[string]bool   // the torrents that something else than the bot stopped
}

type otherFile struct {
	path  string // beneath the root
	data  []byte
	moves bool // with a torrent whose folder it is in
}

// A release is a torrent that can be added.
type release struct {
	name, hash string
	metainfo   []byte
	files      []testFile
}

// A sky is how the network to a place is, and the place.
type sky struct {
	down   bool
	slow   time.Duration // how long a request takes at most, and its answer; 0 is as usual
	loses  int           // of so many percent of the requests, them or their answer
	errs   int           // to so many percent, a server answers with an error
	floods int           // and to so many, Telegram says that they are too many
}

func newMonkeyWorld(t *testing.T, random *rand.Rand, indexer *fakeIndexer, tracker *fakeTracker) *monkeyWorld {
	time.Sleep(time.Duration(random.Int64N(int64(700 * oneDay)))) // on any day, at any time
	w := &monkeyWorld{
		t: t, random: random, indexer: indexer, tracker: tracker, calm: random.IntN(3) == 0, wordy: random.IntN(5) == 0, logs: new(monkeyLog),
		data: make(map[string]map[string][]byte), right: make(map[string]map[string][]byte), seen: make(map[string]os.FileInfo),
		skies: make(map[string]sky), ended: time.Now(), moods: make(map[string]string), excused: make(map[string]bool),
	}
	w.disk = &fakeDisk{T: t, root: canonicalPath(t.TempDir()), total: 20 << 20}
	w.state = filepath.Join(t.TempDir(), "state", "state.json")
	w.telegram = &fakeTelegram{sent: make(chan sentMessage, 1<<16), migrated: make(map[int64]int64), taps: make(map[string][]string)}
	w.mail = &mailbox{news: make(chan struct{})}
	w.rtorrent, _ = newFakeRtorrent(t)
	w.rtorrent.set(func(f *fakeRtorrent) {
		f.disk, f.load, f.freeSpace = w.disk.root, w.load, 100<<30
		f.files, f.metainfo = make(map[string][]rtapi.File), make(map[string][]byte)
		f.hears, f.halted, f.begun = 2*time.Second, make(map[string]time.Time), make(map[string]time.Time)
		f.tracker = func(host string, _ *rtapi.Torrent) (string, bool) {
			return w.moods[host], !strings.Contains(host, "silent")
		}
		f.onCall = func(method string) {
			switch method {
			case "d.erase", "branch", "d.start", "d.directory_base.set", "execute.raw", "load.start", "load.raw_start", "load.start_verbose", "load.raw_start_verbose":
				w.touched()
			}
		}
	})
	return w
}

func (w *monkeyWorld) chance(percent int) bool { return w.random.IntN(100) < percent }

func (w *monkeyWorld) pick(values ...string) string { return values[w.random.IntN(len(values))] }

// touched notes that what is on the disk may change, now or in a moment.
func (w *monkeyWorld) touched() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.changed = time.Now()
}

// free is how much space is free on the disk with a folder, and how large it is.
// The bot asks often, so it is measured only when it may have changed.
func (w *monkeyWorld) free(folder string) (free, total uint64, err error) {
	if _, err := os.Stat(folder); err != nil {
		return 0, 0, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.measured.Sub(w.changed) < time.Hour {
		linked := map[string]bool{"Film (2019).mkv": true, "S01E01.mkv": true} // which have another name in the library
		var used uint64
		filepath.WalkDir(w.disk.root, func(_ string, entry os.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && !linked[entry.Name()] {
				if info, err := entry.Info(); err == nil {
					used += uint64(info.Size())
				}
			}
			return nil
		})
		w.measured, w.space = time.Now(), w.disk.total-min(used, w.disk.total)
	}
	return w.space, w.disk.total, nil
}

// read reads a file of a torrent, on a disk that may be ill.
func (w *monkeyWorld) read(file *os.File, p []byte, off int64) (int, error) {
	time.Sleep(20 * time.Millisecond)
	n, err := file.ReadAt(p, off)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ill == "" || filepath.Base(file.Name()) != w.ill || n == 0 {
		return n, err
	}
	if !w.unsteady {
		return 0, syscall.EIO
	}
	p[rand.IntN(n)] ^= 1
	return n, err
}

// library fills rTorrent with torrents that differ in all that matters.
func (w *monkeyWorld) library() {
	show := []testFile{{"S01E01.mkv", 9000}, {"S01E02.mkv", 7000}, {"subs/en.srt", 35}, {".pad/5", 5}, {"empty", 0}}
	w.add("tv", "Big.Show.S01", "tracker.example", false, show...)
	w.add("tv", "Big.Show.S01", "other.example", true, show...) // a cross-seed with the same data
	w.add("movies", "Film (2019).mkv", "tracker.example", true, testFile{"", 12000})
	w.add("movies", "Film (2020).mkv", "tracker.example", false, testFile{"", 9000})
	w.add("", "Loose.iso", "linux.example", false, testFile{"", 15000})
	w.add("", "nested", "linux.example", false, testFile{"a/b/c.bin", 5000}, testFile{"a/d.bin", 5001})
	w.add("nested/a", "b", "linux.example", false, testFile{"c.bin", 5000}) // whose folder is in the other's
	w.add("music", "ünï ✨ [FLAC]", "silent.example", true, testFile{"01 - ä.flac", 4000}, testFile{"02 - ß.flac", 4100}, testFile{"cover.jpg", 300})
	thing := func(i int) string { return fmt.Sprintf("Thing %02d", i) }
	things := 14 // which fill a second page
	if w.wordy {
		thing = func(i int) string { return fmt.Sprintf("Thing %02d %s", i, strings.Repeat("ß✨ long ", 11)+"name") }
		things = 25
	}
	for i := range things {
		w.add("many", thing(i), "tracker.example", i%2 == 0, testFile{"thing.bin", 3000 + i})
	}
	for path, moves := range map[string]bool{
		"notes.txt": false, "tv/readme.nfo": false, "movies/Film (2019).srt": false,
		"tv/Big.Show.S01/theme.mp3": true, "many/" + thing(3) + "/mine.txt": true, "nested/a/mine.txt": true, "music/ünï ✨ [FLAC]/.hidden": true,
	} {
		other := &otherFile{path: path, data: []byte("this is " + path), moves: moves}
		w.others = append(w.others, other)
		w.write(path, other.data)
	}
	slices.SortFunc(w.others, func(a, b *otherFile) int { return strings.Compare(a.path, b.path) })
	// A media library with hard links to what was downloaded.
	for from, to := range map[string]string{"movies/Film (2019).mkv": "library/Film.mkv", "tv/Big.Show.S01/S01E01.mkv": "library/Show 1.mkv"} {
		if err := os.MkdirAll(w.path("library"), 0o777); err != nil {
			w.t.Fatal(err)
		}
		if err := os.Link(w.path(from), w.path(to)); err != nil {
			w.t.Fatal(err)
		}
		data, err := os.ReadFile(w.path(to))
		if err != nil {
			w.t.Fatal(err)
		}
		w.others = append(w.others, &otherFile{path: to, data: data})
	}
	for i := range 40 {
		name := fmt.Sprintf("%s.S%02dE%02d.%s.%s-GRP", []string{"Show", "Film", "Thing"}[i%3], 1+i/12, 1+i%12, []string{"1080p", "720p"}[i%2], []string{"WEB", "CAM", "WEB"}[i%5%3])
		files := []testFile{{"release.mkv", 2000 + i}, {"release.nfo", 50}}
		if i%4 == 0 {
			files = []testFile{{"", 2500 + i}}
		}
		metainfo, hash := describe("https://tracker.example/"+passkey+"/announce", name, i%3 == 0, dataPiece*100, files, dataOf(name, files))
		w.releases = append(w.releases, release{name, strings.ToUpper(hex.EncodeToString(hash[:])), metainfo, files})
	}
	for range 10 {
		w.publish()
	}
}

// publish has the indexer and the tracker's feed list another release.
func (w *monkeyWorld) publish() string {
	if w.published == len(w.releases) {
		return "nothing new comes out"
	}
	w.published++
	var items []string
	var titles []string
	files := make(map[string][]byte)
	for i, r := range w.releases[max(w.published-15, 0):w.published] {
		link := w.magnet(r)
		if i%3 == 0 {
			link = w.tracker.server.URL + "/dl/" + url.PathEscape(r.name) + "?passkey=" + passkey
		}
		items = append(items, torznabItem(r.name, link, uint64(i)<<30, i))
		titles = append(titles, r.name)
		files[r.name] = r.metainfo
	}
	for _, word := range monkeyWords {
		w.indexer.setItems(word, items...)
	}
	w.tracker.set(func(f *fakeTracker) { f.files = files })
	w.tracker.list(titles...)
	return w.releases[w.published-1].name + " comes out"
}

func (w *monkeyWorld) path(name string) string {
	return filepath.Join(w.disk.root, filepath.FromSlash(name))
}

func (w *monkeyWorld) write(name string, data []byte) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(w.path(name)), 0o777); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(w.path(name), data, 0o666); err != nil {
		w.t.Fatal(err)
	}
}

func (w *monkeyWorld) magnet(r release) string {
	return "magnet:?xt=urn:btih:" + r.hash + "&dn=" + url.QueryEscape(r.name) + "&tr=" + url.QueryEscape("https://tracker.example/"+passkey+"/announce")
}

// add has rTorrent seed a torrent, with its files on the disk. Those that are
// there already are another's as well.
func (w *monkeyWorld) add(folder, name, tracker string, private bool, files ...testFile) {
	data := dataOf(name, files)
	for i, file := range files {
		if there, err := os.ReadFile(w.path(folder + "/" + name + "/" + file.path)); err == nil {
			data[i] = there
		}
	}
	metainfo, sum := describe("https://"+tracker+"/"+passkey+"/announce", name, private, dataPiece*100, files, data)
	torrent := newTorrent(release{name, strings.ToUpper(hex.EncodeToString(sum[:])), metainfo, files}, folder)
	ago := func(days int) uint64 { return uint64(time.Now().AddDate(0, 0, -w.random.IntN(days)).Unix()) }
	torrent.State, torrent.Private, torrent.Completed, torrent.Left, torrent.Finished, torrent.Started = rtapi.Seeding, private, torrent.Size, 0, ago(90), ago(200)
	torrent.Age, torrent.UpTotal = uint64(time.Now().Unix()), w.random.Uint64N(5*torrent.Size)
	torrent.Ratio = float64(torrent.UpTotal*1000/torrent.Size) / 1000
	torrent.Label = w.pick("", "tv", "movies", "%D1%84%20x", "keep")
	torrent.Tracker, torrent.TrackerCount = &url.URL{Scheme: "https", Host: tracker, Path: "/" + passkey + "/announce"}, 1+w.random.IntN(2)
	w.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, torrent)
		w.finish(f, torrent, release{name, torrent.Hash, metainfo, files}, data)
	})
}

// newTorrent is a release in rTorrent before it has any of its data.
func newTorrent(r release, folder string) *rtapi.Torrent {
	torrent := &rtapi.Torrent{Name: r.name, Hash: r.hash, MultiFile: r.files[0].path != "", Directory: strings.TrimSuffix("/downloads/"+folder, "/")}
	if torrent.MultiFile {
		torrent.Directory += "/" + r.name
	}
	for _, file := range r.files {
		torrent.Size += uint64(file.size)
	}
	torrent.Left = torrent.Size
	return torrent
}

// describe has rTorrent know what a release consists of, of which it has nothing
// yet.
func (w *monkeyWorld) describe(f *fakeRtorrent, r release) {
	var files []rtapi.File
	for i, file := range r.files {
		files = append(files, rtapi.File{Index: i, Path: cmp.Or(file.path, r.name), Size: uint64(file.size), Chunks: uint64(1+file.size/1000) * uint64(min(file.size, 1)), Priority: rtapi.FileNormal})
	}
	f.files[r.hash], f.metainfo[r.hash] = files, r.metainfo
}

// finish writes a release's files to the disk, where rTorrent has them.
func (w *monkeyWorld) finish(f *fakeRtorrent, torrent *rtapi.Torrent, r release, data [][]byte) {
	w.describe(f, r)
	right := make(map[string][]byte)
	for i, file := range f.files[r.hash] {
		f.files[r.hash][i].CompletedChunks = file.Chunks
		if !strings.HasPrefix(file.Path, ".pad/") {
			right[file.Path] = data[i]
		}
	}
	w.right[torrent.Hash] = right
	torrent.Path = torrent.Directory
	if !torrent.MultiFile {
		torrent.Path += "/" + torrent.Name
	}
	w.fetchAll(f, torrent)
}

// fetchAll writes what a torrent's files should hold, where they do not.
func (w *monkeyWorld) fetchAll(f *fakeRtorrent, torrent *rtapi.Torrent) {
	for name, data := range w.right[torrent.Hash] {
		at := beneath(torrent.Directory, name)
		if got, err := os.ReadFile(w.path(at)); err != nil || !bytes.Equal(got, data) {
			w.write(at, data)
		}
		if w.keeps {
			w.others = append(w.others, &otherFile{path: at, data: data, moves: true})
		}
	}
	w.data[torrent.Hash] = maps.Clone(w.right[torrent.Hash])
	w.accept(w.foldersIn(f))
}

func beneath(directory, name string) string {
	return strings.TrimPrefix(directory+"/"+name, "/downloads/")
}

// accept takes what files hold now for what they are to hold: those of torrents,
// given with their folders, that share them with one whose data changed.
func (w *monkeyWorld) accept(folders map[string]string) {
	for hash, folder := range folders {
		for name := range w.data[hash] {
			if now, err := os.ReadFile(w.path(beneath(folder, name))); err == nil {
				w.data[hash][name] = now
			}
		}
	}
	for _, other := range w.others {
		if now, err := os.ReadFile(w.path(other.path)); err == nil {
			other.data = now
		}
	}
}

// folders are where rTorrent has the torrents it has all data of, by hash.
func (w *monkeyWorld) folders() (folders map[string]string) {
	w.rtorrent.set(func(f *fakeRtorrent) { folders = w.foldersIn(f) })
	return folders
}

func (w *monkeyWorld) foldersIn(f *fakeRtorrent) map[string]string {
	folders := make(map[string]string)
	for _, torrent := range f.torrents {
		if torrent.Completed >= torrent.Size && w.data[torrent.Hash] != nil {
			folders[torrent.Hash] = torrent.Directory
		}
	}
	return folders
}

// lost says which data is gone that should be there, or is "".
func (w *monkeyWorld) lost() string {
	for hash, folder := range w.folders() {
		for name, data := range w.data[hash] {
			if at := beneath(folder, name); !w.away(at) && !w.intact(at, data) {
				return fmt.Sprintf("%s, which rTorrent has in %s, lost %s", hash, folder, name)
			}
		}
	}
	for _, other := range w.others {
		if w.away(other.path) || w.intact(other.path, other.data) {
			continue
		}
		found := w.disk.find(other.path, other.data, other.moves)
		if found == "" {
			return other.path + ", which is not to go, is gone"
		}
		other.path = found
	}
	return ""
}

// excuse has the torrents that do not run now not count as halted.
func (w *monkeyWorld) excuse() {
	w.rtorrent.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			if !f.active(torrent) {
				w.excused[torrent.Hash] = true
			}
		}
	})
}

// halted are the torrents that rTorrent does not run, though nobody stopped
// them, nor a full disk.
func (w *monkeyWorld) halted() (names []string) {
	w.rtorrent.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			if !f.active(torrent) && torrent.State != rtapi.Hashing && !w.excused[torrent.Hash] && !w.away(beneath(torrent.Directory, "")) {
				names = append(names, torrent.Name+" ("+torrent.State+", "+torrent.Message+")")
			}
		}
	})
	return names
}

// untold are the torrents that were moved or removed before their trackers had
// heard that they stopped.
func (w *monkeyWorld) untold() (names []string) {
	w.rtorrent.set(func(f *fakeRtorrent) { names = f.untold })
	return names
}

// trackersOff names a torrent whose trackers are all disabled, or is "".
func (w *monkeyWorld) trackersOff() (which string) {
	w.rtorrent.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			trackers := f.trackers[torrent.Hash]
			if len(trackers) > 0 && !slices.ContainsFunc(trackers, func(tracker rtapi.Tracker) bool { return tracker.Enabled }) {
				which = fmt.Sprintf("%s has no tracker any more: %+v", torrent.Name, trackers)
			}
		}
	})
	return which
}

// away reports whether a file is in a folder that is not there for a while.
func (w *monkeyWorld) away(path string) bool {
	return w.unmounted != "" && strings.HasPrefix(path, w.unmounted+"/")
}

// intact reports whether a file holds data. It reads the file only when that
// changed since it did.
func (w *monkeyWorld) intact(name string, data []byte) bool {
	info, err := os.Stat(w.path(name))
	if err != nil {
		return false
	}
	if before := w.seen[name]; before != nil && before.Size() == info.Size() && before.ModTime().Equal(info.ModTime()) && info.Size() == int64(len(data)) {
		return true
	}
	if got, err := os.ReadFile(w.path(name)); err != nil || !bytes.Equal(got, data) {
		return false
	}
	w.seen[name] = info
	return true
}

var (
	loadsInto   = regexp.MustCompile(`d\.directory\.set=(?:"|&#34;|&quot;)(.*?)(?:"|&#34;|&quot;)`)
	loadsLabels = regexp.MustCompile(`d\.custom1\.set=(?:"|&#34;|&quot;)(.*?)(?:"|&#34;|&quot;)`)
)

// load is what rTorrent does with a link or a file, while its lock is held: it
// has the torrent now, or does nothing at all.
func (w *monkeyWorld) load(body string) *rtapi.Torrent {
	for _, r := range w.releases {
		if !strings.Contains(strings.ToUpper(body), r.hash) && !strings.Contains(body, base64Of(r.metainfo)) {
			continue
		}
		f := w.rtorrent
		if slices.ContainsFunc(f.torrents, func(torrent *rtapi.Torrent) bool { return torrent.Hash == r.hash }) {
			return nil
		}
		delete(f.trackers, r.hash)
		delete(f.runs, r.hash)
		torrent := newTorrent(r, "")
		torrent.Age = uint64(time.Now().Unix())
		if into := loadsInto.FindStringSubmatch(body); into != nil {
			torrent.Directory = into[1] + strings.TrimPrefix(torrent.Directory, "/downloads")
		}
		if label := loadsLabels.FindStringSubmatch(body); label != nil {
			torrent.Label = label[1]
		}
		torrent.Tracker = &url.URL{Scheme: "https", Host: "tracker.example", Path: "/" + passkey + "/announce"}
		if r.hash[0] < '8' && strings.Contains(body, "magnet:") { // the trackers have to tell what it is first
			torrent.Name, torrent.MultiFile, torrent.Size, torrent.Left = r.hash+".meta", false, 1, 1
			delete(f.files, r.hash)
			return torrent
		}
		w.describe(f, r)
		return torrent
	}
	return nil
}

// event has something happen, and says what. What goes wrong spares calm
// monkeys, and ends some time.
func (w *monkeyWorld) event() string {
	w.touched()
	usual := []func() string{w.progress, w.progress, w.progress, w.progress, w.progress, w.progress, w.publish, w.publish, w.vanish, w.refusal, w.refusal, w.welcome,
		w.limit, w.freeSpace, w.restarts, w.damage, w.unmount}
	unusual := []func() string{w.weather, w.weather, w.weather, w.fault, w.fault, w.telegramFails, w.telegramFails, w.illness, w.stateless}
	switch {
	case w.wrong && w.chance(30):
		return w.recover()
	case !w.calm && w.chance(30):
		w.wrong = true
		return unusual[w.random.IntN(len(unusual))]()
	}
	return usual[w.random.IntN(len(usual))]()
}

// recover ends all that is wrong.
func (w *monkeyWorld) recover() string {
	w.mu.Lock()
	clear(w.skies)
	w.ill = ""
	w.mu.Unlock()
	w.stateful()
	w.rtorrent.set(func(f *fakeRtorrent) { f.faults = nil })
	w.telegram.mu.Lock()
	w.telegram.serverErrors, w.telegram.rateLimited, w.telegram.forbidden, w.telegram.failing = 0, 0, nil, nil
	w.telegram.mu.Unlock()
	if w.wrong {
		w.wrong, w.ended = false, time.Now()
	}
	return "all works again"
}

// fineSince reports whether nothing was wrong since then.
func (w *monkeyWorld) fineSince(then time.Time) bool { return !w.wrong && !w.ended.After(then) }

// change does something to a torrent, of those that suit it.
func (w *monkeyWorld) change(suits func(*fakeRtorrent, *rtapi.Torrent) bool, do func(*fakeRtorrent, *rtapi.Torrent) string) string {
	what := "nothing happens"
	w.rtorrent.set(func(f *fakeRtorrent) {
		able := filterTorrents(f.torrents, func(torrent *rtapi.Torrent) bool { return suits(f, torrent) })
		if len(able) > 0 {
			torrent := able[w.random.IntN(len(able))]
			what = torrent.Name + " " + do(f, torrent)
		}
	})
	return what
}

// progress has rTorrent go on with a torrent, mostly one that it is not done
// with.
func (w *monkeyWorld) progress() string {
	busy := w.chance(80)
	return w.change(func(f *fakeRtorrent, torrent *rtapi.Torrent) bool {
		if w.away(beneath(torrent.Directory, "")) {
			return false
		}
		return torrent.State == rtapi.Leeching || torrent.State == rtapi.Hashing || !busy && torrent.State == rtapi.Seeding
	}, func(f *fakeRtorrent, torrent *rtapi.Torrent) string {
		at := slices.IndexFunc(w.releases, func(r release) bool { return r.hash == torrent.Hash })
		switch {
		case torrent.State == rtapi.Hashing:
			return w.checked(f, torrent)
		case torrent.State == rtapi.Seeding:
			torrent.UpTotal, torrent.UpRate = torrent.UpTotal+w.random.Uint64N(1<<20), w.random.Uint64N(1<<20)
			torrent.Ratio = float64(torrent.UpTotal*1000/torrent.Size) / 1000
			f.totals[0] += 1 << 20
			return "uploads"
		case at >= 0 && strings.HasSuffix(torrent.Name, ".meta"):
			known := newTorrent(w.releases[at], "")
			torrent.Name, torrent.MultiFile, torrent.Size, torrent.Left = known.Name, known.MultiFile, known.Size, known.Left
			if torrent.MultiFile {
				torrent.Directory += "/" + known.Name
			}
			w.describe(f, w.releases[at])
			f.makeFiles(torrent)
			return "is known now"
		}
		f.makeFiles(torrent) // to write what it gets
		torrent.Completed = min(torrent.Size, torrent.Completed+w.random.Uint64N(torrent.Size+1))
		torrent.Left, torrent.DownRate = torrent.Size-torrent.Completed, w.random.Uint64N(1<<20)
		if torrent.Left > 0 {
			return "downloads"
		}
		torrent.State, torrent.Finished, torrent.DownRate = rtapi.Seeding, uint64(time.Now().Unix()), 0
		if at >= 0 {
			w.finish(f, torrent, w.releases[at], dataOf(w.releases[at].name, w.releases[at].files))
		} else {
			w.fetchAll(f, torrent)
		}
		return "is finished"
	})
}

// checked ends rTorrent's check of a torrent, which finds what is wrong with its
// data.
func (w *monkeyWorld) checked(f *fakeRtorrent, torrent *rtapi.Torrent) string {
	torrent.Left = 0
	for name, data := range w.right[torrent.Hash] {
		if got, err := os.ReadFile(w.path(beneath(torrent.Directory, name))); err != nil || !bytes.Equal(got, data) {
			torrent.Left = min(torrent.Left+1000, torrent.Size)
		}
	}
	if w.right[torrent.Hash] == nil {
		torrent.Left = torrent.Size
	}
	torrent.Completed = torrent.Size - torrent.Left
	switch started := f.runOf(torrent).started; {
	case torrent.Left == 0 && started:
		torrent.State = rtapi.Seeding
	case torrent.Left == 0:
		torrent.State = rtapi.Complete
	case started:
		torrent.State = rtapi.Leeching
	default:
		torrent.State = rtapi.Stopped
	}
	return fmt.Sprintf("is checked, and lacks %d bytes", torrent.Left)
}

// vanish has somebody remove a torrent with another program.
func (w *monkeyWorld) vanish() string {
	return w.change(func(*fakeRtorrent, *rtapi.Torrent) bool { return true }, func(f *fakeRtorrent, torrent *rtapi.Torrent) string {
		f.torrents = slices.DeleteFunc(slices.Clone(f.torrents), func(other *rtapi.Torrent) bool { return other == torrent })
		return "is removed"
	})
}

// refusal has the tracker of a torrent say something, or rTorrent itself.
func (w *monkeyWorld) refusal() string {
	return w.change((*fakeRtorrent).active, func(f *fakeRtorrent, torrent *rtapi.Torrent) string {
		torrent.State = rtapi.Error
		torrent.Message = w.pick(`Tracker: [Failure reason "Unregistered torrent"]`, `Tracker: [Failure reason "torrent not found"]`, "Tracker: [Timeout was reached]", "Low diskspace.",
			"Tracker: [Failure reason \"\u202e"+strings.Repeat("x", 5000)+"\"]")
		if torrent.Message == "Low diskspace." {
			f.stop(torrent)
			w.excused[torrent.Hash] = true
		}
		return "says " + cutText(torrent.Message, 60)
	})
}

// welcome has a tracker take a torrent that it refused.
func (w *monkeyWorld) welcome() string {
	return w.change(func(f *fakeRtorrent, torrent *rtapi.Torrent) bool {
		return torrent.State == rtapi.Error && f.active(torrent)
	}, func(f *fakeRtorrent, torrent *rtapi.Torrent) string {
		torrent.State, torrent.Message = rtapi.Leeching, ""
		if torrent.Completed >= torrent.Size {
			torrent.State = rtapi.Seeding
		}
		return "is well again"
	})
}

// mood has a tracker refuse all torrents from now on, or none.
func (w *monkeyWorld) mood() string {
	host, why := w.pick("tracker.example", "other.example", "new.example", "new.example"), w.pick("", "", "Unregistered torrent", "Invalid passkey", "[Could not connect to server]")
	w.rtorrent.set(func(*fakeRtorrent) { w.moods[host] = why })
	return fmt.Sprintf("%s says %q to all", host, why)
}

func (w *monkeyWorld) limit() string {
	w.rtorrent.set(func(f *fakeRtorrent) { f.limits = [2]uint64{w.random.Uint64N(1 << 20), 0} })
	return "somebody else sets limits"
}

func (w *monkeyWorld) freeSpace() string {
	free := w.random.Uint64N(10 << 30)
	w.rtorrent.set(func(f *fakeRtorrent) { f.freeSpace = free })
	return formatBytes(free) + " are free"
}

func (w *monkeyWorld) restarts() string {
	w.rtorrent.set(func(f *fakeRtorrent) {
		f.pid, f.totals, f.limits = f.pid+w.random.IntN(2), [2]uint64{}, [2]uint64{}
		for _, torrent := range f.torrents {
			torrent.UpRate, torrent.DownRate, torrent.Age = 0, 0, uint64(time.Now().Unix())
			if !f.active(torrent) {
				torrent.Path = ""
			}
		}
	})
	return "rTorrent restarts"
}

// single picks a torrent whose one file can be removed or damaged on its own.
func (w *monkeyWorld) single() (picked *rtapi.Torrent) {
	w.rtorrent.set(func(f *fakeRtorrent) {
		files := filterTorrents(f.torrents, func(t *rtapi.Torrent) bool { return !t.MultiFile })
		picked = files[w.random.IntN(len(files))]
	})
	return picked
}

// damage changes a byte in a file of a torrent, as a failing disk does.
func (w *monkeyWorld) damage() string {
	folders := w.folders()
	var files []string
	for hash, folder := range folders {
		for name, data := range w.data[hash] {
			if at := beneath(folder, name); len(data) > 0 && !w.away(at) {
				files = append(files, at)
			}
		}
	}
	if len(files) == 0 {
		return "there is nothing to damage"
	}
	slices.Sort(files)
	at := w.pick(files...)
	data, err := os.ReadFile(w.path(at))
	if err != nil {
		return at + " is not there"
	}
	data[w.random.IntN(len(data))] ^= 1
	w.write(at, data)
	w.accept(folders)
	return at + " is damaged"
}

// unmount has a folder not be there for a while.
func (w *monkeyWorld) unmount() string {
	if folder := w.unmounted; folder != "" {
		// What came into the folder that was in its place is out of sight now.
		hidden := func(path string) bool {
			_, err := os.Lstat(w.path(path))
			return w.away(path) && err == nil
		}
		for hash, folder := range w.folders() {
			for name := range w.data[hash] {
				if hidden(beneath(folder, name)) {
					w.hidden = append(w.hidden, beneath(folder, name))
					delete(w.data, hash)
					break
				}
			}
		}
		w.others = slices.DeleteFunc(w.others, func(other *otherFile) bool { return hidden(other.path) })
		err := os.RemoveAll(w.path(folder))
		if err == nil {
			err = os.Rename(w.path("."+folder), w.path(folder))
		}
		if err != nil {
			w.t.Fatal(err)
		}
		w.unmounted = ""
		return folder + " is mounted again"
	}
	folder := w.pick("many", "tv", "movies")
	if os.Rename(w.path(folder), w.path("."+folder)) != nil {
		return folder + " is not there"
	}
	w.unmounted, w.wasAway = folder, true
	if w.chance(50) {
		return folder + " is unmounted"
	}
	if err := os.Mkdir(w.path(folder), 0o777); err != nil {
		w.t.Fatal(err)
	}
	return folder + " is unmounted, and is an empty folder"
}

// weather has the network to a place turn bad.
func (w *monkeyWorld) weather() string {
	place := w.pick("rtorrent", "rtorrent", "telegram", "telegram", "web")
	bad := []sky{{down: true}, {slow: 50 * time.Second}, {slow: 5 * time.Second}, {loses: 30}, {loses: 80}, {errs: 40}, {errs: 100}, {floods: 40}}[w.random.IntN(8)]
	w.mu.Lock()
	defer w.mu.Unlock()
	w.skies[place] = bad
	return fmt.Sprintf("the network to %s is %+v", place, bad)
}

// fault has rTorrent refuse to do something.
func (w *monkeyWorld) fault() string {
	changes := []string{"d.start", "d.stop", "d.erase", "mv", "execute.raw", "execute.capture_nothrow", "d.custom1.set", "load.raw_start", "load.start", "load.start_verbose", "load.raw_start_verbose",
		"throttle.global_up.max_rate.set", "d.check_hash", "d.tracker_announce", "d.tracker.insert", "t.is_enabled.set", "f.priority.set", "branch"}
	refused := changes
	if w.chance(60) {
		refused = []string{w.pick(append(changes, "d.multicall.filtered", "f.multicall", "t.multicall", "system.time_seconds", "directory.default", "d.multicall2")...)}
	}
	w.rtorrent.set(func(f *fakeRtorrent) {
		f.faults = make(map[string]bool)
		for _, method := range refused {
			f.faults[method] = true
		}
	})
	return "rTorrent refuses " + strings.Join(refused, ", ")
}

// illness has a file of a torrent be unreadable, or read otherwise each time, as
// with bad memory.
func (w *monkeyWorld) illness() string {
	var names []string
	for hash := range w.folders() {
		for name, data := range w.data[hash] {
			if len(data) > 0 {
				names = append(names, path.Base(name))
			}
		}
	}
	if len(names) == 0 {
		return "no file can be ill"
	}
	slices.Sort(names)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ill, w.unsteady = w.pick(names...), w.chance(50)
	return fmt.Sprintf("%s is ill (unsteady: %t)", w.ill, w.unsteady)
}

// stateless has the disk with the bot's state fail, and stateful has it work.
func (w *monkeyWorld) stateless() string {
	folder := filepath.Dir(w.state)
	if os.Rename(folder, folder+" away") != nil {
		return "there is no state yet"
	}
	if err := os.WriteFile(folder, nil, 0o600); err != nil {
		w.t.Fatal(err)
	}
	return "the state cannot be saved"
}

func (w *monkeyWorld) stateful() {
	folder := filepath.Dir(w.state)
	if _, err := os.Stat(folder + " away"); err != nil {
		return
	}
	if err := cmp.Or(os.Remove(folder), os.Rename(folder+" away", folder)); err != nil {
		w.t.Fatal(err)
	}
}

func (w *monkeyWorld) telegramFails() string {
	chat := []int64{111, -100, -200}[w.random.IntN(3)]
	f := w.telegram
	f.mu.Lock()
	defer f.mu.Unlock()
	switch w.random.IntN(6) {
	case 0, 1:
		f.inline = !f.inline
		return fmt.Sprintf("somebody turns search as you type on or off (%t)", f.inline)
	case 2:
		f.forbidden = map[int64]bool{chat: true}
		return fmt.Sprintf("%d blocks the bot", chat)
	case 3:
		f.goneTopics = map[int]bool{1 + w.random.IntN(2): true}
		return "a topic is deleted"
	case 4:
		if len(f.chatIDs) > 0 {
			if f.editRefused == nil {
				f.editRefused = make(map[int]string)
			}
			f.editRefused[1+w.random.IntN(len(f.chatIDs))] = "Bad Request: message to edit not found"
		}
		return "a message is deleted"
	}
	f.migrated[-100], w.migrated = -200, true
	return "the group becomes a supergroup"
}

// monkeyAddress is where rTorrent is, which is no business of a chat's.
var monkeyAddress = &net.TCPAddr{IP: net.IPv4(192, 0, 2, 77), Port: 5000}

// A wire is the network between one life of the bot and the rest. Everything
// takes a while on it, and what is lost is lost before it arrives, or after.
type wire struct {
	world  *monkeyWorld
	app    *application
	mu     sync.Mutex
	random *rand.Rand
	said   int
	dead   bool
}

func newWire(world *monkeyWorld) *wire {
	return &wire{world: world, random: rand.New(rand.NewPCG(world.random.Uint64(), 0))}
}

// tried is how many messages the bot sent or changed, or tried to.
func (w *wire) tried() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.said
}

// cut ends the wire: nothing arrives any more.
func (w *wire) cut() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dead = true
}

func (w *wire) isDead() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dead
}

func (w *wire) RoundTrip(request *http.Request) (*http.Response, error) {
	place, usual := "web", 300*time.Millisecond
	switch request.URL.Host {
	case "rtorrent.test":
		place, usual = "rtorrent", 40*time.Millisecond
	case "api.telegram.org":
		place, usual = "telegram", 200*time.Millisecond
	}
	w.world.mu.Lock()
	sky := w.world.skies[place]
	w.world.mu.Unlock()
	w.mu.Lock()
	span := int64(cmp.Or(sky.slow, usual))
	there, back := time.Duration(w.random.Int64N(span)), time.Duration(w.random.Int64N(span))
	lost, early := w.random.IntN(100) < sky.loses, w.random.IntN(2) == 0
	errs, floods, patience := w.random.IntN(100) < sky.errs, place == "telegram" && w.random.IntN(100) < sky.floods, 1+w.random.IntN(40)
	switch path.Base(request.URL.Path) {
	case "sendMessage", "editMessageText", "sendPhoto", "editMessageMedia", "sendDocument":
		w.said++
	}
	w.mu.Unlock()
	address := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 443}
	if place == "rtorrent" {
		address = monkeyAddress
	}
	broken := func(what string, why syscall.Errno) (*http.Response, error) {
		return nil, &net.OpError{Op: what, Net: "tcp", Addr: address, Err: os.NewSyscallError(strings.Replace(what, "dial", "connect", 1), why)}
	}
	if !waitFor(request.Context(), there) || w.isDead() || sky.down || lost && early {
		if request.Body != nil {
			request.Body.Close()
		}
		if err := request.Context().Err(); err != nil {
			return nil, err
		}
		return broken("dial", syscall.ECONNREFUSED)
	}
	var answer *http.Response
	switch {
	case errs || floods:
		if request.Body != nil {
			io.Copy(io.Discard, request.Body)
			request.Body.Close()
		}
		answer = response(http.StatusBadGateway, "<html><h1>502 Bad Gateway</h1></html>")
		if place == "web" && patience%2 == 0 {
			// Feeds and indexers can refuse in an otherwise successful
			// response, echoing the very key the bot must keep to itself.
			query := request.URL.Query()
			key := cmp.Or(query.Get("passkey"), query.Get("apikey"))
			answer = response(http.StatusOK, `<error code="100" description="Invalid key `+key+`"/>`)
		}
		if place == "telegram" {
			answer = response(http.StatusBadGateway, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`)
		}
		if floods {
			answer = response(http.StatusTooManyRequests, fmt.Sprintf(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after %d","parameters":{"retry_after":%d}}`, patience, patience))
		}
	default:
		var err error
		if answer, err = w.answer(request); err != nil {
			return nil, err
		}
	}
	if !waitFor(request.Context(), back) || w.isDead() || lost {
		answer.Body.Close()
		if err := request.Context().Err(); err != nil {
			return nil, err
		}
		return broken("read", syscall.ECONNRESET)
	}
	if place == "telegram" {
		answer.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	}
	return answer, nil
}

// answer has the one that a request is for answer it.
func (w *wire) answer(request *http.Request) (*http.Response, error) {
	served := func(handler http.HandlerFunc) (*http.Response, error) {
		asked := request.Clone(request.Context())
		asked.RemoteAddr = "192.0.2.1:1234"
		answer := httptest.NewRecorder()
		handler(answer, asked)
		return answer.Result(), nil
	}
	address := request.URL.Scheme + "://" + request.URL.Host
	switch {
	case request.URL.Host == "rtorrent.test":
		return w.world.rtorrent.RoundTrip(request)
	case request.URL.Host == "api.telegram.org" && path.Base(request.URL.Path) == "getUpdates":
		if err := request.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		offset, _ := strconv.Atoi(request.FormValue("offset"))
		patience, _ := strconv.Atoi(request.FormValue("timeout"))
		text, err := w.world.mail.fetch(request.Context(), offset, time.Duration(patience)*time.Second)
		if err != nil {
			return nil, err
		}
		return response(http.StatusOK, text), nil
	case request.URL.Host == "api.telegram.org":
		return w.world.telegram.Do(request)
	case request.URL.String() == latestRelease:
		return response(http.StatusOK, `{"tag_name": "v9.9.9"}`), nil
	case address == w.world.indexer.server.URL:
		return served(w.world.indexer.server.Config.Handler.ServeHTTP)
	case address == w.world.tracker.server.URL:
		return served(w.world.tracker.server.Config.Handler.ServeHTTP)
	case strings.HasPrefix(request.URL.String(), linkBase): // the bot itself
		return served(w.app.answerLink)
	}
	if request.Body != nil {
		io.Copy(io.Discard, request.Body)
		request.Body.Close()
	}
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: request.URL.Hostname(), IsNotFound: true}}
}

// answered is what a tap was answered with, each time that it was.
func (f *fakeTelegram) answered(tap string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.taps[tap]
}

// listenNowhere opens a port that nobody can reach.
func listenNowhere(context.Context, string) (net.Listener, error) {
	return &nowhere{closed: make(chan struct{})}, nil
}

type nowhere struct {
	once   sync.Once
	closed chan struct{}
}

func (n *nowhere) Accept() (net.Conn, error) {
	<-n.closed
	return nil, net.ErrClosed
}

func (n *nowhere) Close() error {
	n.once.Do(func() { close(n.closed) })
	return nil
}

func (n *nowhere) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4zero, Port: 8750} }

// stacks are what all goroutines do.
func stacks() string {
	text := make([]byte, 1<<20)
	return string(text[:runtime.Stack(text, true)])
}
