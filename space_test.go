package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// block is what the tests' files are a multiple of, since file systems give
// files whole blocks.
const block = 4096

// A fakeDisk is as large as total, and holds the files beneath root, and used.
type fakeDisk struct {
	*testing.T
	root        string
	total, used uint64
	// kept, when it is not nil, has snapshots keep what is deleted: it holds
	// the size of each file there ever was.
	kept map[fileID]uint64
}

func (d *fakeDisk) free(dir string) (free, total uint64, err error) {
	if _, err := os.Stat(dir); err != nil {
		return 0, 0, err
	}
	root, err := os.OpenRoot(d.root)
	if err != nil {
		d.Error(err)
		return 0, 0, err
	}
	defer root.Close()
	sizes := d.kept
	if sizes == nil {
		sizes = make(map[fileID]uint64)
	}
	if err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		id, _, size, err := linksOf(root, name, info)
		sizes[id] = size
		return err
	}); err != nil {
		d.Errorf("reading %s: %s", d.root, err)
	}
	used := d.used
	for _, size := range sizes {
		used += size
	}
	return d.total - min(d.total, used), d.total, nil
}

// A spaceBench has torrents with data on a fake disk, and one rule, space.
type spaceBench struct {
	*ruleBench
	disk *fakeDisk
	root string
}

// newSpaceBench makes a disk of so many blocks, and a rule that keeps keep of
// them free.
func newSpaceBench(t *testing.T, total, keep uint64, filter string) *spaceBench {
	t.Helper()
	root := canonicalPath(t.TempDir())
	bench := &spaceBench{root: root, disk: &fakeDisk{T: t, root: root, total: total * block}}
	bench.ruleBench = newRuleBench(t, nil, torrentRule{Name: "space", Action: bulkDelData, Keep: keep * block, Filter: filter})
	bench.app.dataRoot, bench.app.diskSpace, bench.app.spacePoll = root, bench.disk.free, time.Millisecond
	bench.rtorrent.set(func(f *fakeRtorrent) { f.files = make(map[string][]rtapi.File) })
	return bench
}

// add adds a torrent that was added so many days ago, with a file of so many
// blocks in a folder of its name.
func (b *spaceBench) add(name, hash string, days, blocks int) *rtapi.Torrent {
	b.Helper()
	path := filepath.Join(b.root, name)
	writeFiles(b.T, b.root, map[string]int{name + "/" + name + ".bin": blocks * block})
	return b.load(name, hash, days, blocks, path, name+".bin")
}

// load loads a torrent whose data is there.
func (b *spaceBench) load(name, hash string, days, blocks int, path string, files ...string) *rtapi.Torrent {
	size := uint64(blocks * block)
	torrent := &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: rtapi.Seeding, Size: size, Completed: size,
		Path: path, Directory: path, MultiFile: true, Started: unix(ruleTime.AddDate(0, 0, -days))}
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, torrent)
		for _, file := range files {
			f.files[torrent.Hash] = append(f.files[torrent.Hash], rtapi.File{Path: file, Size: size})
		}
	})
	return torrent
}

// more adds a file to a torrent.
func (b *spaceBench) more(name, hash, file string, blocks int) {
	b.Helper()
	writeFiles(b.T, b.root, map[string]int{name + "/" + file: blocks * block})
	b.rtorrent.set(func(f *fakeRtorrent) {
		hash := strings.Repeat(hash, 40)
		f.files[hash] = append(f.files[hash], rtapi.File{Path: file, Size: uint64(blocks * block)})
	})
}

// link gives a file of a torrent another name.
func (b *spaceBench) link(from, to string) {
	b.Helper()
	from, to = filepath.Join(b.root, filepath.FromSlash(from)), filepath.Join(b.root, filepath.FromSlash(to))
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		b.Fatal(err)
	}
	if err := os.Link(from, to); err != nil {
		b.Fatal(err)
	}
}

// blocks is a size as the bot writes it.
func blocks(count uint64) string { return formatBytes(count * block) }

func TestRulesKeepSpaceFree(t *testing.T) {
	bench := newSpaceBench(t, 100, 40, "-keep")
	bench.add("younger", "A", 20, 15)
	bench.add("oldest", "B", 90, 5)
	bench.add("old", "C", 60, 10)
	bench.add("keep-this", "D", 200, 10)
	downloading := bench.add("download", "E", 80, 10)
	downloading.State, downloading.Completed = rtapi.Leeching, 0
	bench.add("young", "F", 10, 5)

	// 45 of 100 blocks are free, and then the 40 it keeps.
	for _, used := range []uint64{0, 0, 5} {
		bench.disk.used = used * block
		if sent := bench.check(); len(sent) != 0 || bench.called("f.multicall") != "" {
			t.Fatalf("with space enough = %q", sent)
		}
	}
	// 28 are: 12 must go, and the oldest two are that and more.
	bench.disk.used = 17 * block
	sent := bench.check()
	want := "🤖 Rule space\nOnly " + blocks(28) + " was free, less than the " + blocks(40) + " it keeps.\n\n" +
		"Removed 2 torrents and deleted their data, " + blocks(15) + ".\n• oldest\n• old\n\nNow " + blocks(43) + " is free."
	if len(sent) != 1 || sent[0] != want {
		t.Fatalf("short of space = %q, want %q", sent, want)
	}
	if erased := bench.called("d.erase"); erased != "BC" || exists(t, filepath.Join(bench.root, "old")) || !exists(t, filepath.Join(bench.root, "younger", "younger.bin")) {
		t.Fatalf("removed %s", erased)
	}
	if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
		t.Fatalf("with space again = %q", sent)
	}
}

// The rules after one that made room see what is left.
func TestRulesAfterOneThatMadeRoom(t *testing.T) {
	bench := newSpaceBench(t, 100, 85, "is:seeding")
	bench.app.state.change(func(data *stateData) {
		data.Rules = append(data.Rules, torrentRule{Name: "halt", Action: bulkStop, Filter: "ratio>1", ChatID: 111})
	})
	bench.add("a", "A", 90, 10)
	bench.add("b", "B", 80, 10)
	bench.check()
	bench.rtorrent.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			torrent.Ratio = 2
		}
	})
	if sent := bench.check(); len(sent) != 2 || !strings.HasPrefix(sent[1], "🤖 Rule halt\nStopped 1 torrent.\n• b") {
		t.Fatalf("sent = %q", sent)
	}
}

// A torrent goes only once two checks in a row found that it may, and is not
// told of before.
func TestRulesKeepSpaceWithWhatMatchedTwice(t *testing.T) {
	bench := newSpaceBench(t, 100, 90, "is:seeding")
	bench.add("one", "A", 20, 10)
	bench.add("two", "B", 10, 10)
	if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
		t.Fatalf("first check = %q", sent)
	}
	bench.add("new", "C", 30, 10)
	if sent := bench.check(); len(sent) != 1 || !strings.Contains(sent[0], "Removed 2 torrents") || !strings.HasSuffix(sent[0], "\n\nNow "+blocks(90)+" is free.") || bench.called("d.erase") != "AB" {
		t.Fatalf("second check = %q", sent)
	}
}

// The filter's order is the order in which torrents go.
func TestRulesKeepSpaceInOrder(t *testing.T) {
	bench := newSpaceBench(t, 100, 75, "is:seeding sort:-size")
	bench.add("small", "A", 90, 5)
	bench.add("large", "B", 10, 20)
	bench.add("medium", "C", 50, 10)
	bench.check()
	if sent := bench.check(); len(sent) != 1 || bench.called("d.erase") != "B" {
		t.Fatalf("by size = %q", sent)
	}
	rule := bench.rules()[0]
	if does := rule.does(); does != "removes torrents matching is:seeding sort:-size, and deletes their data, while less than "+blocks(75)+" is free" {
		t.Errorf("does = %q", does)
	}
	rule.Filter = "is:seeding"
	if does := rule.does(); does != "removes torrents matching is:seeding, and deletes their data, the oldest first, while less than "+blocks(75)+" is free" {
		t.Errorf("does = %q", does)
	}
}

// Torrents that share their data go together, or not at all.
func TestRulesKeepSpaceWithSharedData(t *testing.T) {
	bench := newSpaceBench(t, 100, 90, "is:seeding -stays")
	bench.add("alone", "A", 10, 10)
	bench.add("cross", "B", 90, 10)
	bench.load("cross-seed", "C", 50, 10, filepath.Join(bench.root, "cross"), "cross.bin")
	bench.add("shared", "D", 200, 10)
	bench.load("stays", "E", 5, 10, filepath.Join(bench.root, "shared"), "shared.bin")
	bench.check()
	sent := bench.check()
	if len(sent) != 1 || !strings.Contains(sent[0], "Removed 3 torrents") || bench.called("d.erase") != "ABC" {
		t.Fatalf("shared data = %q", sent)
	}
	bench.disk.used = 30 * block
	want := "🤖 Rule space\nOnly " + blocks(60) + " is free, less than the " + blocks(90) + " it keeps, and it finds nothing to remove.\n• It leaves 2 torrents whose data is also that of torrents that stay."
	if sent := bench.check(); len(sent) != 1 || sent[0] != want {
		t.Fatalf("nothing left = %q, want %q", sent, want)
	}
	for range 2 {
		if sent := bench.check(); len(sent) != 0 {
			t.Fatalf("told again = %q", sent)
		}
	}
	// Once there was space, it is news again.
	bench.disk.used = 0
	if sent := bench.check(); len(sent) != 0 {
		t.Fatalf("with space = %q", sent)
	}
	bench.disk.used = 30 * block
	if sent := bench.check(); len(sent) != 1 || sent[0] != want {
		t.Fatalf("short again = %q", sent)
	}
}

// Deleting data that has other names on the disk frees nothing, so torrents
// with such data stay, unless all of the names go.
func TestRulesKeepSpaceDespiteHardLinks(t *testing.T) {
	bench := newSpaceBench(t, 100, 80, "is:seeding")
	bench.add("in-library", "A", 90, 9)
	bench.link("in-library/in-library.bin", "library/film.mkv")
	bench.more("in-library", "A", "info.txt", 1)
	bench.add("first", "B", 80, 10)
	bench.link("first/first.bin", "second/second.bin") // a cross-seed's
	bench.load("second", "C", 70, 10, filepath.Join(bench.root, "second"), "second.bin")
	// Most of it has no other name.
	bench.add("half", "D", 60, 1)
	bench.more("half", "D", "more.bin", 4)
	bench.link("half/half.bin", "library/sample.mkv")

	command(bench.app, fmt.Sprintf("rules add more deldata keep=%dK is:seeding", 95*block/1024))
	want := "Only " + blocks(75) + " is free, so it would remove 3 torrents now, which frees " + blocks(14) + ":\n• first\n• second\n• half\n\nThat is not enough.\n• It leaves 1 torrent " + leftLinked + ".\n\n"
	if draft := nextSent(t, bench.telegram); !strings.Contains(draft.text, want) {
		t.Fatalf("preview = %q, want %q", draft.text, want)
	}
	bench.check()
	bench.called("")
	// 75 blocks are free: the library keeps the first, and the cross-seeds free
	// 10 together.
	sent := bench.check()
	if len(sent) != 1 || !strings.HasSuffix(sent[0], "\n• first\n• second\n\nNow "+blocks(85)+" is free.") {
		t.Fatalf("with hard links = %q", sent)
	}
	if exists(t, filepath.Join(bench.root, "second")) || !exists(t, filepath.Join(bench.root, "in-library", "in-library.bin")) {
		t.Fatal("the wrong data was deleted")
	}
	bench.called("")
	bench.disk.used = 9 * block
	if sent := bench.check(); len(sent) != 1 || !strings.HasSuffix(sent[0], "\n• half\n\nNow "+blocks(80)+" is free.") {
		t.Fatalf("with a hard link to a little of it = %q", sent)
	}
	bench.disk.used = 20 * block
	want = "Only " + blocks(69) + " is free, less than the " + blocks(80) + " it keeps, and it finds nothing to remove.\n• It leaves 1 torrent " + leftLinked + "."
	if sent := bench.check(); len(sent) != 1 || !strings.HasSuffix(sent[0], want) {
		t.Fatalf("only linked data left = %q, want %q", sent, want)
	}
	// Its files are looked at again a day later, when the library let go.
	if err := os.Remove(filepath.Join(bench.root, "library", "film.mkv")); err != nil {
		t.Fatal(err)
	}
	bench.called("")
	for range 3 {
		if sent := bench.check(); len(sent) != 0 || bench.called("f.multicall") != "" {
			t.Fatalf("looked at it again = %q", sent)
		}
	}
	bench.now = bench.now.Add(oneDay)
	if sent := bench.check(); len(sent) != 1 || !strings.Contains(sent[0], "• in-library") {
		t.Fatalf("a day later = %q", sent)
	}
}

// Cross-seeds with hard links go together even when their files were looked at
// at different checks.
func TestRulesRememberHardLinks(t *testing.T) {
	bench := newSpaceBench(t, 100, 95, "is:seeding -later")
	bench.add("first", "A", 80, 10)
	bench.link("first/first.bin", "second/second.bin")
	second := bench.load("later", "B", 70, 10, filepath.Join(bench.root, "second"), "second.bin")
	bench.check()
	if sent := bench.check(); len(sent) != 1 || !strings.Contains(sent[0], "finds nothing to remove") {
		t.Fatalf("one of them = %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { second.Name = "second" })
	bench.now = bench.now.Add(12 * time.Hour)
	bench.check()
	bench.called("")
	if sent := bench.check(); len(sent) != 1 || !strings.HasSuffix(sent[0], "• first\n• second\n\nNow "+blocks(100)+" is free.") {
		t.Fatalf("both = %q", sent)
	}
}

// A check asks for the files of so many torrents at most, and goes on where the
// last one stopped.
func TestRulesLookAtFilesInTurn(t *testing.T) {
	bench := newSpaceBench(t, 10000, 9990, "is:seeding")
	path := filepath.Join(bench.root, "x")
	hash := func(i int) string { return fmt.Sprintf("%02X", i) }
	const count = maxSpaceReads + 20
	for i := range count {
		name := fmt.Sprintf("t%03d", i)
		writeFiles(t, bench.root, map[string]int{"x/" + name + "/file": block})
		if i < count-1 {
			bench.link("x/"+name+"/file", "library/"+name)
		}
		torrent := bench.load(name, "", 500-i, 1, filepath.Join(path, name))
		torrent.Hash = strings.Repeat(hash(i)[:1], 38) + hash(i)
		bench.rtorrent.set(func(f *fakeRtorrent) { f.files[torrent.Hash] = []rtapi.File{{Path: "file", Size: block}} })
	}
	asked := func() int {
		calls := bench.rtorrent.countCalls("f.multicall")
		bench.rtorrent.set(func(f *fakeRtorrent) { f.calls = nil })
		return calls
	}
	bench.check()
	card := func(want string) {
		t.Helper()
		command(bench.app, "rules")
		press(bench.app, master, nextSent(t, bench.telegram).messageID, "ru:0")
		if card := lastEdit(t, bench.telegram); !strings.Contains(card.text, want) {
			t.Fatalf("card = %q, want %q", card.text, want)
		}
	}
	card("It finds nothing to remove among the first torrents, and looks at 200 more at each check.\n• It leaves 200 torrents " + leftLinked)
	asked()
	if sent := bench.check(); len(sent) != 0 || asked() != maxSpaceReads {
		t.Fatalf("first look = %q", sent)
	}
	// The card goes by what the checks found.
	card(fmt.Sprintf("so it would remove 1 torrent now, which frees %s:\n• t%03d\n\nThat is not enough.\n• It leaves 219 torrents %s", blocks(1), count-1, leftLinked))
	asked()
	sent := bench.check()
	if len(sent) != 1 || !strings.Contains(sent[0], fmt.Sprintf("Removed 1 torrent and deleted their data, %s.\n• t%03d", blocks(1), count-1)) {
		t.Fatalf("second look = %q", sent)
	}
	if calls := asked(); calls != 21 { // 20, and the one to remove again
		t.Fatalf("the second look asked for the files of %d torrents", calls)
	}
}

// When deleting makes no room, the rule is paused after a little.
func TestRulesThatFreeNothingArePaused(t *testing.T) {
	for name, unproven := range map[string]int{"at once": 1, "bit by bit": 2} {
		t.Run(name, func(t *testing.T) {
			bench := newSpaceBench(t, 100, 90, "is:seeding -later")
			bench.disk.kept = make(map[fileID]uint64)
			bench.app.spaceTrial = uint64(20 * unproven * block)
			bench.add("a", "A", 90, 10)
			bench.add("b", "B", 80, 10)
			later := []*rtapi.Torrent{bench.add("later-c", "C", 70, 10), bench.add("later-d", "D", 60, 10), bench.add("later-e", "E", 50, 10)}
			if unproven == 1 {
				bench.rtorrent.set(func(*fakeRtorrent) {
					for _, torrent := range later {
						torrent.Name = torrent.Name[len("later-"):]
					}
				})
			}
			bench.check()
			sent := bench.check()
			if unproven == 2 {
				if len(sent) != 1 || !strings.HasSuffix(sent[0], "• a\n• b\n\nNow "+blocks(50)+" is free, still less than it keeps.") || bench.rules()[0].Paused {
					t.Fatalf("a little = %q", sent)
				}
				bench.rtorrent.set(func(*fakeRtorrent) {
					for _, torrent := range later {
						torrent.Name = torrent.Name[len("later-"):]
					}
				})
				bench.check()
				sent = bench.check()
			}
			if len(sent) != 1 || !strings.HasSuffix(sent[0], "\n\n⚠️ Deleting "+blocks(uint64(20*unproven))+" made no room. Snapshots keep what is deleted, "+
				"and so do programs that have it open, or something else fills the disk as fast, so the rule is paused. /rules turns it on again.") {
				t.Fatalf("no room = %q", sent)
			}
			if erased := bench.called("d.erase"); erased != "ABCD"[:2*unproven] || !bench.rules()[0].Paused {
				t.Fatalf("removed %s, rule %+v", erased, bench.rules()[0])
			}
			if sent := bench.check(); len(sent) != 0 || bench.called("d.erase") != "" {
				t.Fatalf("paused, but %q", sent)
			}
		})
	}
}

// Once deleting made room, what freed nothing before no longer counts.
func TestRulesForgetWhatFreedNothing(t *testing.T) {
	bench := newSpaceBench(t, 100, 95, "is:seeding")
	bench.app.spaceTrial = 15 * block
	for i, room := range []bool{false, true, false} {
		bench.disk.kept = nil
		if !room {
			bench.disk.kept = make(map[fileID]uint64)
		}
		bench.disk.used = 0
		bench.add(fmt.Sprint("t", i), string(rune('A'+i)), 90, 10)
		bench.check()
		if sent := bench.check(); len(sent) != 1 || bench.called("d.erase") != string(rune('A'+i)) || bench.rules()[0].Paused {
			t.Fatalf("%d = %q, %+v", i, sent, bench.rules()[0])
		}
	}
}

// Downloads that fill the disk as fast as the rule empties it do not make it
// think that deleting is no use.
func TestRulesKeepSpaceWhileDownloading(t *testing.T) {
	bench := newSpaceBench(t, 100, 99, "is:seeding")
	bench.app.spaceTrial = 10 * block
	bench.add("a", "A", 90, 10)
	bench.add("b", "B", 80, 10)
	bench.add("c", "C", 70, 10)
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.totals[1] = 1000
		f.onCall = func(method string) {
			if method == "d.erase" {
				bench.disk.used += 10 * block
				f.totals[1] += 10 * block
			}
		}
	})
	bench.check()
	sent := bench.check()
	if len(sent) != 1 || !strings.HasSuffix(sent[0], "• a\n• b\n• c\n\nNow "+blocks(70)+" is free, still less than it keeps.") || bench.rules()[0].Paused {
		t.Fatalf("while downloading = %q", sent)
	}
	// Once it knows that deleting makes room, it need not look after each.
	if erases := len(bench.rtorrent.requestsContaining("d.erase")); erases != 2 {
		t.Fatalf("removed them in %d parts", erases)
	}
}

// Each disk is to have the space, but one smaller than that never can.
func TestRulesKeepSpaceOnEachDisk(t *testing.T) {
	bench := newSpaceBench(t, 1000, 500, "is:seeding")
	for _, name := range []string{"small", "full", "empty"} {
		if err := os.Mkdir(filepath.Join(bench.root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	add := func(folder, name, hash string, days int) {
		writeFiles(t, bench.root, map[string]int{folder + "/" + name + "/f": 10 * block})
		bench.load(name, hash, days, 10, filepath.Join(bench.root, folder, name), "f")
	}
	add("small", "on-small", "A", 90)
	add("empty", "on-empty", "B", 80)
	add("full", "on-full", "C", 70)
	add("full", "on-full-2", "D", 60)
	add("empty", "on-empty-2", "E", 50)
	full := uint64(491)
	bench.app.diskSpace = func(dir string) (free, total uint64, err error) {
		if _, err := os.Stat(dir); err != nil {
			return 0, 0, err
		}
		switch filepath.Base(dir) {
		case "small":
			return 10 * block, 400 * block, nil
		case "full":
			for _, name := range []string{"on-full", "on-full-2"} {
				if !exists(t, filepath.Join(dir, name)) {
					full = 501
				}
			}
			return full * block, 1000 * block, nil
		case "empty":
			return 900 * block, 1000 * block, nil
		}
		return block, 2 * block, nil // the data root, where they are mounted
	}
	bench.check()
	if sent := bench.check(); len(sent) != 1 || !strings.HasSuffix(sent[0], "Removed 1 torrent and deleted their data, "+blocks(10)+".\n• on-full\n\nNow "+blocks(501)+" is free.") || bench.called("d.erase") != "C" {
		t.Fatalf("with several disks = %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.torrents = f.torrents[:2] })
	if sent := bench.check(); len(sent) != 0 {
		t.Fatalf("with space on the disks it counts = %q", sent)
	}
	// With nothing that may go, the largest disk is the one it speaks of.
	command(bench.app, "rules add none deldata keep=1M is:seeding on-small -on")
	if sent := nextSent(t, bench.telegram); !strings.Contains(sent.text, "\n\n"+blocks(900)+" is free, and it matches no torrents now.\n\nOnce it is on, ") {
		t.Fatalf("with nothing that may go = %q", sent.text)
	}
	command(bench.app, "rules add more deldata keep=4M is:seeding")
	if sent := nextSent(t, bench.telegram); sent.text != "rules: the disk holds "+blocks(1000)+", so there can never be 4.0 MiB free" {
		t.Fatalf("more than any disk holds = %q", sent.text)
	}
}

// No more go in a day than may.
func TestRulesKeepSpaceWithinTheLimit(t *testing.T) {
	bench := newSpaceBench(t, 100, 90, "is:seeding")
	bench.app.state.change(func(data *stateData) { data.Rules[0].Max = 2 })
	bench.add("a", "A", 90, 5)
	bench.add("b", "B", 80, 5)
	bench.add("c", "C", 70, 5)
	bench.add("d", "D", 60, 5)
	bench.check()
	if sent := bench.check(); len(sent) != 1 || bench.called("d.erase") != "AB" || !strings.HasSuffix(sent[0], "is free.") {
		t.Fatalf("two a day = %q", sent)
	}
	bench.disk.used = 10 * block
	want := "it finds nothing to remove.\n• It may remove only 2 a day. To let it remove more, delete it, and add it with max=N."
	if sent := bench.check(); len(sent) != 1 || !strings.HasSuffix(sent[0], want) || bench.called("f.multicall") != "" {
		t.Fatalf("more than two = %q", sent)
	}
	bench.now = bench.now.Add(oneDay)
	if sent := bench.check(); len(sent) != 1 || bench.called("d.erase") != "CD" {
		t.Fatalf("the next day = %q", sent)
	}
}

// Torrents that cannot be removed are left for a day, and others go.
func TestRulesKeepSpaceDespiteFailures(t *testing.T) {
	bench := newSpaceBench(t, 100, 90, "is:seeding")
	bench.add("a", "A", 90, 10)
	bench.add("b", "B", 80, 10)
	bench.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.erase " + strings.Repeat("A", 40): true} })
	bench.check()
	sent := bench.check()
	if len(sent) != 1 || !strings.HasSuffix(sent[0], "it keeps.\n\nNothing was removed.\n\nKept 1 torrent loaded, with their data:\n• a: rTorrent did not remove it: refused") {
		t.Fatalf("with a failure = %q", sent)
	}
	if sent := bench.check(); len(sent) != 1 || !strings.HasSuffix(sent[0], "\n• b\n\nNow "+blocks(90)+" is free.") {
		t.Fatalf("the next check = %q", sent)
	}
	bench.disk.used = 5 * block
	if sent := bench.check(); len(sent) != 1 || !strings.HasSuffix(sent[0], "it finds nothing to remove.\n• It leaves 1 torrent "+leftFailed+".") {
		t.Fatalf("after a failure = %q", sent)
	}
	bench.rtorrent.set(func(f *fakeRtorrent) { f.faults = nil })
	bench.now = bench.now.Add(oneDay)
	if sent := bench.check(); len(sent) != 1 || !strings.Contains(sent[0], "• a") {
		t.Fatalf("a day later = %q", sent)
	}
}

// When torrents go but their data does not, removing more is no use.
func TestRulesStopWhenDataStays(t *testing.T) {
	bench := newSpaceBench(t, 100, 90, "is:seeding")
	bench.app.spaceTrial = block
	bench.add("a", "A", 90, 10)
	bench.add("b", "B", 80, 10)
	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.erase" { // the fake's lock is held
				path := filepath.Join(bench.root, "a")
				f.torrents = append(f.torrents, &rtapi.Torrent{Name: "newcomer", Hash: strings.Repeat("F", 40), State: rtapi.Seeding, Path: path, Directory: path, MultiFile: true})
				f.onCall = nil
			}
		}
	})
	bench.check()
	sent := bench.check()
	if len(sent) != 1 || !strings.HasSuffix(sent[0], "\n\nRemoved 1 torrent from rTorrent, but kept their data:\n• a: its data overlaps that of newcomer, which is loaded\n\n"+
		"⚠️ Torrents went, but not their data, so the rule is paused. /rules turns it on again.") {
		t.Fatalf("when data stays = %q", sent)
	}
	if erased := bench.called("d.erase"); erased != "A" || !bench.rules()[0].Paused {
		t.Fatalf("removed %s, rule %+v", erased, bench.rules()[0])
	}
}

// Problems are told once each.
func TestRulesThatCannotKeepSpace(t *testing.T) {
	bench := newSpaceBench(t, 100, 90, "is:seeding")
	bench.add("a", "A", 90, 20)
	bench.check()
	problem := func(want string) {
		t.Helper()
		if sent := bench.check(); len(sent) != 1 || sent[0] != "🤖 Rule space\nNothing was done: "+want+"." {
			t.Fatalf("%q, want %q", sent, want)
		}
		for range 2 {
			if sent := bench.check(); len(sent) != 0 {
				t.Fatalf("told again: %q", sent)
			}
		}
	}
	bench.app.dataRoot = ""
	problem(errDataOff.Error())
	bench.app.dataRoot = bench.root

	bench.app.diskSpace = func(string) (uint64, uint64, error) { return 0, 0, errors.ErrUnsupported }
	problem("keep= does not work on this system, which does not say how much space is free")
	bench.app.diskSpace = func(string) (uint64, uint64, error) {
		return 0, 0, &fs.PathError{Op: "statfs", Path: "/x", Err: fs.ErrPermission}
	}
	problem("how much space is free is not known: permission denied")
	bench.app.diskSpace = bench.disk.free
	bench.disk.total = 90 * block
	problem("the disk holds " + blocks(90) + ", so there can never be " + blocks(90) + " free")
	bench.disk.total = 100 * block

	bench.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, &rtapi.Torrent{Name: "lost", Hash: strings.Repeat("B", 40), State: rtapi.Stopped})
	})
	if sent := bench.check(); len(sent) != 1 || !strings.Contains(sent[0], "lost") || !strings.HasSuffix(sent[0], ", and others may share it.") {
		t.Fatalf("with a torrent of unknown location = %q", sent)
	}
	if bench.called("d.erase") != "" {
		t.Fatal("removed something")
	}
}

// The preview names what goes now, and turning the rule on removes only that,
// and only while space is still short.
func TestTurningOnARuleThatKeepsSpace(t *testing.T) {
	bench := newSpaceBench(t, 100, 40, "is:seeding")
	bench.app.state.change(func(data *stateData) { data.Rules = nil })
	app, telegramFake := bench.app, bench.telegram
	bench.add("a", "A", 90, 10)
	bench.add("b", "B", 80, 10)
	draft := func(keep int) sentMessage {
		t.Helper()
		command(app, fmt.Sprintf("rules add space deldata keep=%dK is:seeding", keep*block/1024))
		return nextSent(t, telegramFake)
	}
	message := draft(70)
	want := "Rule space removes torrents matching is:seeding, and deletes their data, the oldest first, while less than " + blocks(70) + " is free, at most 25 a day.\n\n" +
		blocks(80) + " is free, so it has nothing to do now. It matches 2 torrents, to go in this order:\n• a\n• b\n\nOnce it is on, others go once two checks in a row, 15 minutes apart, find them."
	if message.text != want {
		t.Fatalf("with space = %q, want %q", message.text, want)
	}
	press(app, master, message.messageID, "ru:cancel")

	message = draft(85)
	if !strings.Contains(message.text, "\n\nOnly "+blocks(80)+" is free, so it would remove 1 torrent now, which frees "+blocks(10)+":\n• a\n\nTurning it on does this to them now; after that, others go") {
		t.Fatalf("short of space = %q", message.text)
	}
	bench.add("older", "C", 100, 1) // was not shown
	press(app, master, message.messageID, "ru:on")
	app.wg.Wait()
	if edit := lastEdit(t, telegramFake); !strings.HasSuffix(edit.text, " is free.\n\nOnly "+blocks(79)+" was free, less than the "+blocks(85)+" it keeps.\n\nRemoved 1 torrent and deleted their data, "+blocks(10)+".\n• a\n\nNow "+blocks(89)+" is free.") ||
		bench.called("d.erase") != "A" {
		t.Fatalf("turned on = %q", edit.text)
	}
	if rules := bench.rules(); len(rules) != 1 || rules[0] != (torrentRule{Name: "space", Action: bulkDelData, Keep: 85 * block, Filter: "is:seeding", ChatID: 111}) {
		t.Fatalf("rules = %+v", rules)
	}

	// What went counts towards the day's limit.
	app.state.change(func(data *stateData) { data.Rules = nil })
	command(app, fmt.Sprintf("rules add space deldata keep=%dK max=1 is:seeding", 95*block/1024))
	message = nextSent(t, telegramFake)
	if !strings.Contains(message.text, ", which frees "+blocks(1)+":\n• older\n\nThat is not enough.\n• It may remove only 1 a day.") {
		t.Fatalf("not enough = %q", message.text)
	}
	press(app, master, message.messageID, "ru:on")
	app.wg.Wait()
	lastEdit(t, telegramFake)
	bench.called("")
	bench.check()
	if sent := bench.check(); bench.called("d.erase") != "" {
		t.Fatalf("over the day's limit = %q", sent)
	}

	// Space that is there by the time it is turned on spares them.
	app.state.change(func(data *stateData) { data.Rules = nil })
	message = draft(95)
	bench.disk.total = 200 * block
	press(app, master, message.messageID, "ru:on")
	app.wg.Wait()
	if edit := lastEdit(t, telegramFake); !strings.HasSuffix(edit.text, "\n\nThere is nothing to remove any more.") || bench.called("d.erase") != "" {
		t.Fatalf("with space by then = %q", edit.text)
	}
}

// Files of torrents outside the data root, or gone, are of no use.
func TestRulesPassOverDataThatIsNotThere(t *testing.T) {
	bench := newSpaceBench(t, 100, 95, "is:seeding")
	outside := t.TempDir()
	writeFiles(t, outside, map[string]int{"far/f": block})
	bench.load("far", "A", 90, 1, filepath.Join(outside, "far"), "f")
	bench.load("gone", "B", 80, 1, filepath.Join(bench.root, "gone"), "f")
	bench.load("nowhere", "C", 70, 1, filepath.Join(bench.root, "no", "folder"), "f")
	hollow := bench.add("hollow", "D", 60, 0) // its file is empty
	hollow.Size, hollow.Completed = block, block
	bench.disk.used = 10 * block
	bench.check()
	sent := bench.check()
	want := "\n• It leaves 1 torrent " + leftOutside + ".\n• It leaves 3 torrents " + leftAbsent + "."
	if len(sent) != 1 || !strings.HasSuffix(sent[0], want) {
		t.Fatalf("nothing to free = %q, want %q", sent, want)
	}
	bench.called("")
	if bench.check(); bench.called("f.multicall") != "" {
		t.Fatal("looked for their files again")
	}
}

func TestFilesOnDisk(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]int{"a": 3 * block, "b": block})
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "a-again")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files := make(map[string]fileID)
	for name, want := range map[string]struct{ names, size uint64 }{"a": {2, 3 * block}, "a-again": {2, 3 * block}, "b": {1, block}} {
		info, err := root.Lstat(name)
		if err != nil {
			t.Fatal(err)
		}
		id, names, size, err := linksOf(root, name, info)
		if err != nil || names != want.names || size != want.size {
			t.Errorf("%s has %d names and %d bytes, %v, want %+v", name, names, size, err, want)
		}
		files[name] = id
	}
	if files["a"] != files["a-again"] || files["a"] == files["b"] {
		t.Errorf("files = %v", files)
	}

	free, total, err := diskSpace(dir)
	if err != nil || free == 0 || free > total || total < 1<<20 || total > math.MaxInt64 {
		t.Errorf("the disk has %d of %d free, %v", free, total, err)
	}
	if _, _, err := diskSpace(filepath.Join(dir, "missing")); err == nil {
		t.Error("a folder that is not there is on a disk")
	}
}

func TestCompactSize(t *testing.T) {
	for size, want := range map[uint64]string{0: "0", 1023: "1023", 1024: "1K", 1536 << 20: "1536M", 200 << 30: "200G", 3 << 40: "3T", 2048 << 40: "2048T"} {
		if got := compactSize(size); got != want {
			t.Errorf("%d = %q, want %q", size, got, want)
		}
		if again, err := parseSize(compactSize(size)); err != nil || again != size {
			t.Errorf("%q = %d, %v, want %d", compactSize(size), again, err, size)
		}
	}
}

// What a unit frees depends on the names that all of the others have.
func TestWeigh(t *testing.T) {
	at := func(hours int) time.Time { return ruleTime.Add(time.Duration(hours) * time.Hour) }
	files := make(map[fileID]*linkedFile)
	turn := 0
	unit := func(hours int, own uint64, links ...fileLink) *spaceUnit {
		turn++
		unit := &spaceUnit{turn: turn, reading: reading{at: at(hours), own: own, links: links}}
		unit.link(files)
		return unit
	}
	file := func(id, name, names, size uint64) fileLink {
		return fileLink{file: fileID{1, id}, name: name, names: names, size: size}
	}
	a := unit(0, 5, file(1, 10, 2, 100), file(2, 20, 2, 1000))
	b := unit(1, 7, file(1, 11, 2, 100))
	c := unit(0, 9, file(2, 21, 3, 1000))
	alone := unit(0, 1)
	for i, step := range []struct {
		units []*spaceUnit
		frees uint64
		holds uint64
	}{{[]*spaceUnit{a}, 105, 1105}, {[]*spaceUnit{a, b}, 112, 1112}, {[]*spaceUnit{a, b, c}, 121, 1121}, {[]*spaceUnit{alone}, 1, 1}} {
		if frees, holds := weigh(step.units, files); frees != step.frees || holds != step.holds {
			t.Errorf("%d frees %d of %d, want %d of %d", i, frees, holds, step.frees, step.holds)
		}
	}
	if group := b.group(files); !slices.Equal(group, []*spaceUnit{a, b, c}) {
		t.Errorf("group = %v", group)
	}
	a.goes = true
	if group := b.group(files); !slices.Equal(group, []*spaceUnit{b}) {
		t.Errorf("group without what goes = %v", group)
	}
	if group := alone.group(files); len(group) != 1 {
		t.Errorf("group = %v", group)
	}
	// The last look at a file counts: an earlier one that saw fewer names does
	// not make it free anything.
	unit(5, 0, file(1, 12, 4, 200))
	unit(2, 0, file(1, 12, 3, 100))
	if frees, holds := weigh([]*spaceUnit{b}, files); frees != 7 || holds != 207 {
		t.Errorf("frees %d of %d", frees, holds)
	}
}

// rTorrent stops downloads when a disk is all but full, and leaves them so.
// Once there is space, the bot offers to start them.
func TestSpaceAgain(t *testing.T) {
	torrent := func(name, hash string) *rtapi.Torrent {
		return &rtapi.Torrent{Name: name, Hash: strings.Repeat(hash, 40), State: rtapi.Leeching, Size: 100, Path: "/data/" + name, Directory: "/data"}
	}
	torrents := rtapi.Torrents{torrent("one", "A"), torrent("two", "B"), torrent("other", "C")}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	app.lowDisk = 5 << 30
	app.diskSpace = func(string) (uint64, uint64, error) { return 0, 1 << 40, nil } // of no use without a data root
	subscribe(t, app, 111, eventDisk)
	w := &watcher{}
	check := func(free uint64) (sent []sentMessage) {
		t.Helper()
		rtorrentFake.set(func(f *fakeRtorrent) { f.freeSpace = free })
		app.checkEvents(context.Background(), w, time.Now())
		for len(telegramFake.sent) > 0 {
			sent = append(sent, nextSent(t, telegramFake))
		}
		return sent
	}
	fail := func(message string, torrents ...*rtapi.Torrent) {
		rtorrentFake.set(func(f *fakeRtorrent) {
			for _, torrent := range torrents {
				torrent.State, torrent.Message = rtapi.Error, message
				f.runOf(torrent).idle = true
			}
		})
	}
	if sent := check(1 << 30); len(sent) != 1 || !strings.HasPrefix(sent[0].text, "💾 Low disk space") || len(sent[0].buttons) != 0 {
		t.Fatalf("low = %+v", sent)
	}
	fail("Low diskspace.", torrents[:2]...)
	if sent := check(1 << 30); len(sent) != 0 {
		t.Fatalf("still low = %+v", sent)
	}
	sent := check(8 << 30)
	if len(sent) != 1 || sent[0].text != "💾 Space again: 8.0 GiB free where rTorrent saves data. While there was too little, it stopped 2 torrents:\n• one\n• two" ||
		strings.Join(buttonTexts(sent[0].buttons), ",") != "▶ Start again=sa" {
		t.Fatalf("space again = %+v", sent)
	}
	if again := check(8 << 30); len(again) != 0 {
		t.Fatalf("told again = %+v", again)
	}
	press(app, master, sent[0].messageID, "sa")
	if got := nextSent(t, telegramFake); got.text != "Started: one, two" || rtorrentFake.runOf(torrents[0]).idle {
		t.Fatalf("started = %q, %+v", got.text, torrents[0])
	}
	press(app, master, sent[0].messageID, "sa")
	if answer := lastAnswer(t, telegramFake); !answer.alert || answer.text != "No torrent is stopped for lack of space any more." {
		t.Fatalf("pressed again = %+v", answer)
	}

	// The message is gone once a tracker answers that the torrent stopped. Only
	// downloads are stopped for lack of space.
	check(1 << 30)
	done := torrent("done", "D")
	done.Completed = done.Size
	fail("", torrents[0], done)
	fail("Tracker: [Failure reason \"stopped\"]", torrents[1])
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents = append(slices.Clone(torrents), done)
		for _, torrent := range []*rtapi.Torrent{torrents[0], torrents[1], done} {
			f.runOf(torrent).hashingFailed = true
		}
	})
	if sent := check(8 << 30); len(sent) != 1 || !strings.HasSuffix(sent[0].text, " it stopped 2 torrents:\n• one\n• two") {
		t.Fatalf("without the message = %+v", sent)
	}
	press(app, master, sent[0].messageID, "sa")
	if got := nextSent(t, telegramFake); got.text != "Started: one, two" {
		t.Fatalf("started = %q", got.text)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.torrents = torrents })

	// Others that stopped, and none, are no reason to say so.
	check(1 << 30)
	fail("Tracker: [Timeout was reached]", torrents[0])
	fail("Download registered as completed, but hash check returned unfinished chunks.", torrents[1])
	if sent := check(8 << 30); len(sent) != 0 {
		t.Fatalf("none stopped for space = %+v", sent)
	}

	// When every torrent stopped, this machine says how much is free, and
	// where: another disk's space is of no use to them.
	free := map[string]uint64{"/data": 1 << 30, "/": 9 << 30}
	app.dataRoot = "/"
	app.diskSpace = func(dir string) (uint64, uint64, error) {
		if space, ok := free[filepath.ToSlash(dir)]; ok {
			return space, 100 << 30, nil
		}
		return 0, 0, fs.ErrNotExist
	}
	check(1 << 30)
	fail("Low diskspace.", torrents...)
	if sent := check(0); len(sent) != 0 || !w.lowDisk {
		t.Fatalf("with space on another disk = %+v", sent)
	}
	free["/data"] = 6 << 30
	lists := 0
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			// After those that look for a torrent to ask through.
			if strings.HasPrefix(method, "d.multicall") {
				if lists++; lists == 4 {
					f.faults = map[string]bool{"d.multicall2": true, "d.multicall.filtered": true}
				}
			}
		}
	})
	if sent := check(0); len(sent) != 0 || lists < 4 {
		t.Fatalf("when the list fails = %+v after %d lists", sent, lists)
	}
	rtorrentFake.set(func(f *fakeRtorrent) { f.faults, f.onCall = nil, nil })
	if sent := check(0); len(sent) != 1 || !strings.Contains(sent[0].text, "Space again: 9.0 GiB free") || !strings.HasSuffix(sent[0].text, "stopped 3 torrents:\n• one\n• two\n• other") {
		t.Fatalf("with every torrent stopped = %+v", sent)
	}

	// A disk that cannot be asked may have space.
	w.lowDisk = true
	delete(free, "/data")
	if sent := check(0); len(sent) != 1 || !strings.Contains(sent[0].text, "stopped 3 torrents") {
		t.Fatalf("with a disk that does not say = %+v", sent)
	}
}
