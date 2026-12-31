package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// A dataBench is a bot whose rTorrent has torrents with data on the disk, in
// pieces of dataPiece bytes.
type dataBench struct {
	t        *testing.T
	app      *application
	telegram *fakeTelegram
	rtorrent *fakeRtorrent
	root     string
	logs     *bytes.Buffer
	at       time.Time
}

const dataPiece = 10

func newDataBench(t *testing.T) *dataBench {
	t.Helper()
	b := &dataBench{t: t, root: t.TempDir(), logs: new(bytes.Buffer), at: day(5, 12, 0)}
	b.app, b.telegram, b.rtorrent = buttonApp(t, nil)
	b.app.logger = log.New(b.logs, "", 0)
	b.app.now = func() time.Time { return b.at }
	b.app.rest = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
	b.app.setDataRoot(b.root, finding{fine, "for the log"})
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.session = "/session/"
		f.files, f.metainfo = make(map[string][]rtapi.File), make(map[string][]byte)
	})
	return b
}

// dataOf is what a torrent's files hold: something else for each name, and
// nothing but zeros in padding.
func dataOf(name string, files []testFile) [][]byte {
	sum := sha1.Sum([]byte(name))
	source := rand.New(rand.NewPCG(uint64(sum[0])<<8|uint64(sum[1]), uint64(sum[2])))
	data := make([][]byte, len(files))
	for i, file := range files {
		data[i] = make([]byte, file.size)
		for j := range data[i] {
			if !strings.HasPrefix(file.path, ".pad/") {
				data[i][j] = byte(source.Uint32())
			}
		}
	}
	return data
}

// add loads a finished torrent, whose files are in folder, and writes them to
// the disk, but for padding.
func (b *dataBench) add(folder, name string, files ...testFile) *rtapi.Torrent {
	b.t.Helper()
	data := dataOf(name, files)
	metainfo, sum := describe("http://tracker.example/announce", name, false, dataPiece, files, data)
	torrent := &rtapi.Torrent{Name: name, Hash: strings.ToUpper(hex.EncodeToString(sum[:])), State: rtapi.Seeding,
		MultiFile: files[0].path != "", Directory: filepath.ToSlash(filepath.Join(b.root, folder))}
	if torrent.MultiFile {
		torrent.Directory += "/" + name
	}
	torrent.Path = filepath.ToSlash(dataPath(torrent))
	var listed []rtapi.File
	start := 0
	for i, file := range files {
		chunks := 0
		if file.size > 0 {
			chunks = (start+file.size-1)/dataPiece - start/dataPiece + 1
		}
		start += file.size
		path := file.path
		if path == "" {
			path = name
		}
		listed = append(listed, rtapi.File{Path: path, Size: uint64(file.size), Chunks: uint64(chunks), CompletedChunks: uint64(chunks), Priority: 1})
		if !strings.HasPrefix(file.path, ".pad/") {
			b.write(filepath.Join(filepath.FromSlash(torrent.Path), filepath.FromSlash(file.path)), data[i])
		}
	}
	torrent.Size = uint64(start)
	torrent.Completed = torrent.Size
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, torrent)
		f.files[torrent.Hash], f.metainfo[torrent.Hash] = listed, metainfo
	})
	return torrent
}

func (b *dataBench) write(path string, data []byte) {
	b.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o666); err != nil {
		b.t.Fatal(err)
	}
}

// path is where a file in the download folder is.
func (b *dataBench) path(name string) string { return filepath.Join(b.root, filepath.FromSlash(name)) }

// damage changes a byte of a file.
func (b *dataBench) damage(name string, at int) {
	b.t.Helper()
	data, err := os.ReadFile(b.path(name))
	if err != nil {
		b.t.Fatal(err)
	}
	data[at] ^= 1
	b.write(b.path(name), data)
}

func (b *dataBench) inspect(torrent *rtapi.Torrent) (*dataReport, error) {
	return b.app.inspect(context.Background(), torrent, func() float64 { return 0 }, func(int64, int64) bool { return true })
}

func TestReadPieces(t *testing.T) {
	files := []testFile{{"a.bin", 25}, {"empty", 0}, {".pad/5", 5}, {"b/c.bin", 12}}
	data := dataOf("Show", files)
	metainfo, hash := describe("http://tracker.example/announce", "Show", true, 10, files, data)
	text := hex.EncodeToString(hash[:])
	for _, hash := range []string{text, strings.ToUpper(text)} {
		p, err := readPieces(metainfo, hash)
		if err != nil {
			t.Fatal(err)
		}
		want := []pieceFile{{size: 25}, {start: 25}, {start: 25, size: 5, padding: true}, {start: 30, size: 12}}
		first := sha1.Sum(data[0][:10])
		if p.length != 10 || p.size != 42 || len(p.hashes) != 5*sha1.Size || !reflect.DeepEqual(p.files, want) || !bytes.HasPrefix(p.hashes, first[:]) {
			t.Errorf("read %+v", p)
		}
		if start, end := p.span(4); start != 40 || end != 42 {
			t.Errorf("the last piece is from %d to %d", start, end)
		}
	}
	metainfo, hash = describe("http://tracker.example/announce", "film.mkv", false, 10, []testFile{{"", 40}}, dataOf("film.mkv", []testFile{{"", 40}}))
	if p, err := readPieces(metainfo, hex.EncodeToString(hash[:])); err != nil || len(p.hashes) != 4*sha1.Size || !reflect.DeepEqual(p.files, []pieceFile{{size: 40}}) {
		t.Errorf("of a single file, read %+v, %v", p, err)
	}

	// One bit of the description is wrong, as on a disk that loses data.
	for i := range metainfo {
		spoilt := bytes.Clone(metainfo)
		spoilt[i] ^= 1
		if p, err := readPieces(spoilt, hex.EncodeToString(hash[:])); err == nil && !bytes.Equal(p.hashes, metainfo[len(metainfo)-2-80:len(metainfo)-2]) {
			t.Errorf("with byte %d wrong, read %+v", i, p)
		}
	}
}

func TestReadPiecesThatMakeNoSense(t *testing.T) {
	hashes := func(count int) string { return fmt.Sprintf("6:pieces%d:%s", 20*count, strings.Repeat("h", 20*count)) }
	for name, info := range map[string]string{
		"nothing":                      "de",
		"no pieces":                    "d6:lengthi5e12:piece lengthi10ee",
		"no piece length":              "d6:lengthi5e" + hashes(1) + "e",
		"pieces of nothing":            "d6:lengthi5e12:piece lengthi0e" + hashes(1) + "e",
		"pieces of less":               "d6:lengthi5e12:piece lengthi-10e" + hashes(1) + "e",
		"huge pieces":                  "d6:lengthi5e12:piece lengthi9223372036854775807e" + hashes(1) + "e",
		"too few pieces":               "d6:lengthi25e12:piece lengthi10e" + hashes(2) + "e",
		"too many pieces":              "d6:lengthi25e12:piece lengthi10e" + hashes(4) + "e",
		"half a hash":                  "d6:lengthi5e12:piece lengthi10e6:pieces10:hhhhhhhhhhe",
		"pieces that are a number":     "d6:lengthi5e12:piece lengthi10e6:piecesi20ee",
		"a length that is text":        "d6:length1:512:piece lengthi10e" + hashes(1) + "e",
		"a length that is no number":   "d6:lengthi5x5e12:piece lengthi10e" + hashes(1) + "e",
		"a length below nothing":       "d6:lengthi-5e12:piece lengthi10e" + hashes(1) + "e",
		"less than nothing":            "d6:lengthi-5e12:piece lengthi10e" + hashes(0) + "e",
		"one length is no number":      "d5:filesld6:lengthi5xeed6:lengthi5eee12:piece lengthi10e" + hashes(1) + "e",
		"pieces in a list":             "d6:lengthi5e12:piece lengthi10e6:piecesl19:hhhhhhhhhhhhhhhhhhhee",
		"more than any torrent has":    "d5:filesld6:lengthi9223372036854775807eed6:lengthi9223372036854775807eee12:piece lengthi1099511627776e" + hashes(2048) + "e",
		"no files":                     "d5:filesle12:piece lengthi10e" + hashes(0) + "e",
		"empty files":                  "d5:filesld6:lengthi0eee12:piece lengthi10e" + hashes(0) + "e",
		"files that are no list":       "d5:filesi5e12:piece lengthi10e" + hashes(1) + "e",
		"files in a dictionary":        "d5:filesd1:ad6:lengthi5eee12:piece lengthi10e" + hashes(1) + "e",
		"a file that is a number":      "d5:filesli5ee12:piece lengthi10e" + hashes(1) + "e",
		"a file without a length":      "d5:filesld6:lengthi5eed4:pathl1:aeee12:piece lengthi10e" + hashes(1) + "e",
		"files larger than any number": "d5:filesld6:lengthi9223372036854775807eed6:lengthi9223372036854775807eee12:piece lengthi1099511627776e" + hashes(1) + "e",
	} {
		sum := sha1.Sum([]byte(info))
		if p, err := readPieces([]byte("d4:info"+info+"e"), hex.EncodeToString(sum[:])); err == nil {
			t.Errorf("%s: read %+v", name, p)
		}
	}
	for _, metainfo := range []string{"", "d", "de", "d4:infoi5ee", "d4:infod6:lengthi5e"} {
		if p, err := readPieces([]byte(metainfo), strings.Repeat("0", 40)); err == nil || err.Error() != "the .torrent file that rTorrent keeps of it is damaged" {
			t.Errorf("%q: read %+v, %v", metainfo, p, err)
		}
	}
}

// Attributes say more than whether a file is padding, and a length is that of a
// single file, whatever else there is.
func TestReadPiecesOfOddTorrents(t *testing.T) {
	for info, want := range map[string][]pieceFile{
		"5:filesld4:attr1:x6:lengthi4e4:pathl1:aeed4:attr2:hp6:lengthi6e4:pathl1:beee": {{size: 4}, {start: 4, size: 6, padding: true}},
		"6:lengthi10e5:filesld6:lengthi7eee":                                           {{size: 10}},
		"5:filesld6:lengthi7eee6:lengthi10e":                                           {{size: 10}},
	} {
		info = "d" + info + "12:piece lengthi10e6:pieces20:" + strings.Repeat("h", 20) + "e"
		sum := sha1.Sum([]byte(info))
		if p, err := readPieces([]byte("d4:info"+info+"e"), hex.EncodeToString(sum[:])); err != nil || !reflect.DeepEqual(p.files, want) {
			t.Errorf("%s: read %+v, %v", info, p, err)
		}
	}
}

func FuzzReadPieces(f *testing.F) {
	files := []testFile{{"a.bin", 25}, {"empty", 0}, {".pad/5", 5}, {"b/c.bin", 12}}
	metainfo, _ := describe("", "Show", true, 10, files, dataOf("Show", files))
	info, err := torrentInfo(metainfo)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(info)
	f.Fuzz(func(t *testing.T, info []byte) {
		sum := sha1.Sum(info)
		p, err := readPieces(slices.Concat([]byte("d4:info"), info, []byte("e")), hex.EncodeToString(sum[:]))
		if err != nil {
			return
		}
		for i := range p.files {
			p.files[i].whole = true
		}
		if len(p.hashes) > 1<<16 {
			return
		}
		pieces, size := p.owned()
		if size > p.size || len(pieces) > len(p.hashes)/sha1.Size {
			t.Errorf("%d pieces of %d bytes, in %+v", len(pieces), size, p)
		}
	})
}

// randomLayout returns files of random sizes, some of which are empty, and
// some padding.
func randomLayout(source *rand.Rand) []testFile {
	files := make([]testFile, 1+source.IntN(8))
	total := 0
	for i := range files {
		files[i] = testFile{fmt.Sprintf("f%d", i), source.IntN(35)}
		if source.IntN(4) == 0 {
			files[i].size = 0
		}
		if left := (dataPiece - total%dataPiece) % dataPiece; left > 0 && source.IntN(4) == 0 {
			files[i] = testFile{fmt.Sprintf(".pad/%d", i), left}
		}
		total += files[i].size
	}
	if total == 0 {
		files[0] = testFile{"f0", 5}
	}
	return files
}

func TestReadingFindsWhatIsWrong(t *testing.T) {
	source := rand.New(rand.NewPCG(1, 2))
	for round := range 150 {
		b := newDataBench(t)
		layout := randomLayout(source)
		torrent := b.add("", "Show", layout...)
		if source.IntN(4) == 0 { // some files were not to be downloaded
			b.rtorrent.set(func(f *fakeRtorrent) {
				for i := range f.files[torrent.Hash] {
					if source.IntN(2) == 0 && f.files[torrent.Hash][i].Chunks > 0 {
						f.files[torrent.Hash][i].CompletedChunks--
					}
				}
				torrent.Completed-- // or all files would be complete
				torrent.State, torrent.Partial = rtapi.Leeching, true
			})
		}
		// What is to be found, byte by byte.
		start := 0
		wrong, looked := make(map[int]bool), make(map[int]bool)
		spoilt := make(map[string]bool)
		var spans [][2]int
		for i, file := range layout {
			spans = append(spans, [2]int{start, start + file.size})
			listed := b.rtorrent.files[torrent.Hash][i]
			padding := strings.HasPrefix(file.path, ".pad/")
			for at := start; at < start+file.size && listed.Complete() && !padding; at++ {
				looked[at/dataPiece] = true
			}
			if file.size > 0 && !padding && source.IntN(3) == 0 {
				at := source.IntN(file.size)
				b.damage("Show/"+file.path, at)
				wrong[(start+at)/dataPiece] = true
			}
			start += file.size
		}
		for piece := range wrong {
			if !looked[piece] {
				delete(wrong, piece)
			}
		}
		for i, file := range layout {
			for piece := range wrong {
				if !strings.HasPrefix(file.path, ".pad/") && spans[i][0] < (piece+1)*dataPiece && spans[i][1] > piece*dataPiece && file.size > 0 {
					spoilt[file.path] = true
				}
			}
		}
		report, err := b.inspect(torrent)
		if len(looked) == 0 {
			if err == nil || err.Error() != "nothing of it has finished downloading" {
				t.Errorf("round %d: with nothing finished: %+v, %v", round, report, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		found := make(map[string]bool)
		for _, path := range report.inFiles {
			found[path] = true
		}
		if report.pieces != len(looked) || report.wrong != len(wrong) || !reflect.DeepEqual(found, spoilt) || report.faults != nil || report.unsteady != 0 {
			t.Errorf("round %d: of %v\nfound %+v\nwant %d of %d pieces wrong, in %v", round, layout, report, len(wrong), len(looked), spoilt)
		}
		if report.fine() != (len(wrong) == 0) {
			t.Errorf("round %d: %+v is fine: %v", round, report, report.fine())
		}
	}
}

func TestFilesThatAreNotAsTheyShouldBe(t *testing.T) {
	files := []testFile{{"one.bin", 20}, {"two.bin", 25}, {"extra/three.bin", 15}, {"empty.txt", 0}}
	for name, test := range map[string]struct {
		change func(b *dataBench)
		want   string
	}{
		"right":   {func(b *dataBench) {}, "all 6 pieces are right"},
		"wrong":   {func(b *dataBench) { b.damage("Show/two.bin", 3) }, "1 of 6 pieces is wrong, in two.bin"},
		"shared":  {func(b *dataBench) { b.damage("Show/two.bin", 24) }, "1 of 6 pieces is wrong, in two.bin, extra/three.bin"},
		"several": {func(b *dataBench) { b.damage("Show/two.bin", 24); b.damage("Show/one.bin", 0) }, "2 of 6 pieces are wrong, in one.bin, two.bin, extra/three.bin"},
		// A piece that has some of a missing file cannot be judged.
		"missing": {func(b *dataBench) { os.Remove(b.path("Show/two.bin")) }, "two.bin is missing"},
		"missing and wrong": {func(b *dataBench) { os.Remove(b.path("Show/two.bin")); b.damage("Show/one.bin", 19) },
			"1 of 3 pieces is wrong, in one.bin; two.bin is missing"},
		"cut short": {func(b *dataBench) { os.Truncate(b.path("Show/two.bin"), 24) }, "two.bin is cut short"},
		// None of it is read then.
		"cut short and wrong": {func(b *dataBench) { b.damage("Show/two.bin", 0); os.Truncate(b.path("Show/two.bin"), 24) }, "two.bin is cut short"},
		"longer":              {func(b *dataBench) { b.write(b.path("Show/two.bin"), append(dataOf("Show", files)[1], 1, 2, 3)) }, "all 6 pieces are right"},
		"no longer a file": {func(b *dataBench) { os.Remove(b.path("Show/two.bin")); os.Mkdir(b.path("Show/two.bin"), 0o777) },
			"two.bin is not a file any more"},
		"no empty file": {func(b *dataBench) { os.Remove(b.path("Show/empty.txt")) }, "all 6 pieces are right"},
		"gone": {func(b *dataBench) { os.RemoveAll(b.path("Show")); b.write(b.path("other"), nil) },
			"one.bin is missing, two.bin is missing, extra/three.bin is missing"},
	} {
		b := newDataBench(t)
		torrent := b.add("", "Show", files...)
		test.change(b)
		report, err := b.inspect(torrent)
		if err != nil || report.String() != test.want || report.unreadable || report.fine() != strings.HasPrefix(test.want, "all") {
			t.Errorf("%s: found %q, %v, want %q", name, report, err, test.want)
		}
	}

	// Files that share a piece are each looked at.
	small := newDataBench(t)
	tiny := small.add("", "Tiny", testFile{"a.txt", 3}, testFile{"b.txt", 3}, testFile{"c.txt", 4})
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		os.Remove(small.path("Tiny/" + name))
	}
	if report, err := small.inspect(tiny); err != nil || report.String() != "a.txt is missing, b.txt is missing, c.txt is missing" {
		t.Errorf("without its files: %q, %v", report, err)
	}

	// Of a torrent that is one file, its name says nothing new.
	for name, test := range map[string]struct {
		change func(b *dataBench)
		want   string
	}{
		"right":   {func(b *dataBench) {}, "its one piece is right"},
		"wrong":   {func(b *dataBench) { b.damage("film.mkv", 9) }, "1 of 1 piece is wrong"},
		"missing": {func(b *dataBench) { os.Remove(b.path("film.mkv")); b.write(b.path("other"), nil) }, "its file is missing"},
	} {
		b := newDataBench(t)
		torrent := b.add("", "film.mkv", testFile{"", 10})
		test.change(b)
		if report, err := b.inspect(torrent); err != nil || report.String() != test.want {
			t.Errorf("%s: found %q, %v, want %q", name, report, err, test.want)
		}
	}

	// A list of files is kept short.
	b := newDataBench(t)
	var many []testFile
	for i := range 9 {
		many = append(many, testFile{fmt.Sprintf("%d.bin", i), 10})
	}
	torrent := b.add("", "Many", many...)
	for i := range 4 {
		os.Remove(b.path(fmt.Sprintf("Many/%d.bin", i)))
		b.damage(fmt.Sprintf("Many/%d.bin", i+4), 0)
	}
	if report, err := b.inspect(torrent); err != nil || report.String() !=
		"4 of 5 pieces are wrong, in 4.bin, 5.bin, and 2 more; 0.bin is missing, 1.bin is missing, and 2 more" {
		t.Errorf("of many files: %q, %v", report, err)
	}
}

// Of a torrent that is still downloaded, the files that are finished are read.
// One that shares a piece with them may be shorter than it will be.
func TestFilesOfADownload(t *testing.T) {
	b := newDataBench(t)
	torrent := b.add("", "Show", testFile{"one.bin", 15}, testFile{"two.bin", 25})
	b.rtorrent.set(func(f *fakeRtorrent) {
		torrent.State, torrent.Completed, torrent.Left = rtapi.Leeching, 20, 20
		f.files[torrent.Hash][1].CompletedChunks = 1
	})
	os.Truncate(b.path("Show/two.bin"), 5)
	if report, err := b.inspect(torrent); err != nil || report.String() != "all 2 pieces are right" {
		t.Errorf("found %q, %v", report, err)
	}
	b.damage("Show/one.bin", 3)
	if report, err := b.inspect(torrent); err != nil || report.String() != "1 of 2 pieces is wrong, in one.bin" {
		t.Errorf("found %q, %v", report, err)
	}
	// But not shorter than what they share.
	os.Truncate(b.path("Show/two.bin"), 3)
	if report, err := b.inspect(torrent); err != nil || report.String() != "1 of 1 piece is wrong, in one.bin; two.bin is cut short" {
		t.Errorf("found %q, %v", report, err)
	}
}

// An error says something about a file, or about the bot.
func TestFaultsOfFiles(t *testing.T) {
	for _, test := range []struct {
		err        error
		fault      string
		unreadable bool
		want       string
	}{
		{&os.PathError{Op: "openat", Path: "two.bin", Err: os.ErrNotExist}, "is missing", false, ""},
		{&os.PathError{Op: "openat", Path: "two.bin", Err: syscall.EIO}, "cannot be read (" + syscall.EIO.Error() + ")", true, ""},
		{&os.PathError{Op: "openat", Path: "two.bin", Err: os.ErrPermission}, "", false, "Show/two.bin: " + os.ErrPermission.Error()},
	} {
		reader := &pieceReader{pieceMap: &pieceMap{files: []pieceFile{{path: "one.bin"}, {path: "two.bin"}}}, data: "Show", multi: true, faults: make(map[int]string)}
		err := reader.fault(1, test.err)
		if reader.faults[1] != test.fault || reader.unreadable != test.unreadable || (test.want == "") != (err == nil) || err != nil && err.Error() != test.want {
			t.Errorf("%v: the file %q, unreadable %v, and the error %v", test.err, reader.faults[1], reader.unreadable, err)
		}
	}
}

// A disk gives an error for what it cannot read, or something else than what
// it gives the next time.
func TestDisksThatFail(t *testing.T) {
	files := []testFile{{"one.bin", 20}, {"two.bin", 20}, {"three.bin", 20}}
	b := newDataBench(t)
	torrent := b.add("", "Show", files...)
	reads := make(map[string]int)
	var fails func(name string, p []byte, off int64, count int) error
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		n, err := file.ReadAt(p, off)
		name := filepath.Base(file.Name())
		reads[name]++
		if failure := fails(name, p[:n], off, reads[name]); failure != nil {
			return 0, failure
		}
		return n, err
	}
	for name, test := range map[string]struct {
		fails    func(name string, p []byte, off int64, count int) error
		want     string
		unsteady int
		reads    map[string]int
	}{
		"unreadable": {func(name string, p []byte, off int64, count int) error {
			if name == "two.bin" && off >= 10 {
				return &os.PathError{Op: "read", Path: name, Err: syscall.EIO}
			}
			return nil
			// It is not asked for more of that file.
		}, "two.bin cannot be read (" + syscall.EIO.Error() + ")", 0, map[string]int{"one.bin": 2, "two.bin": 2, "three.bin": 2}},
		"unsteady": {func(name string, p []byte, off int64, count int) error {
			if name != "two.bin" && count == 1 {
				p[0] ^= 1
			}
			return nil
		}, "all 6 pieces are right", 2, map[string]int{"one.bin": 3, "two.bin": 2, "three.bin": 3}},
		"wrong, and then unreadable": {func(name string, p []byte, off int64, count int) error {
			if name == "one.bin" && count == 2 {
				return syscall.EIO
			}
			p[0] ^= 1
			return nil
		}, "4 of 4 pieces are wrong, in two.bin, three.bin; one.bin cannot be read (" + syscall.EIO.Error() + ")", 0,
			map[string]int{"one.bin": 2, "two.bin": 4, "three.bin": 4}},
		"shorter than it says": {func(name string, p []byte, off int64, count int) error {
			if name == "one.bin" {
				return errors.New("EOF")
			}
			return nil
		}, "one.bin cannot be read (EOF)", 0, map[string]int{"one.bin": 1, "two.bin": 2, "three.bin": 2}},
	} {
		clear(reads)
		fails = test.fails
		report, err := b.inspect(torrent)
		if err != nil || report.String() != test.want || report.unsteady != test.unsteady || report.unreadable != strings.Contains(test.want, "cannot be read") || !reflect.DeepEqual(reads, test.reads) {
			t.Errorf("%s: found %q, unsteady %d, unreadable %v, %v, after reading %v\nwant %q, %d, after %v",
				name, report, report.unsteady, report.unreadable, err, reads, test.want, test.unsteady, test.reads)
		}
	}

	// When everything is wrong, not all of it is read twice.
	large := b.add("", "large.bin", testFile{"", 10 * (maxSecondLooks + 50)})
	fails = func(_ string, p []byte, _ int64, _ int) error {
		p[0] ^= 1
		return nil
	}
	clear(reads)
	if report, err := b.inspect(large); err != nil || report.wrong != maxSecondLooks+50 || reads["large.bin"] != 2*maxSecondLooks+50 {
		t.Errorf("with everything wrong: %v, %v, after %d reads", report, err, reads["large.bin"])
	}
}

func TestReadingWaitsAndStops(t *testing.T) {
	b := newDataBench(t)
	torrent := b.add("", "film.mkv", testFile{"", 65})
	files := make(map[*os.File]bool)
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		files[file] = true
		b.at = b.at.Add(breather / 2)
		return file.ReadAt(p, off)
	}
	var rests []time.Duration
	b.app.rest = func(_ context.Context, duration time.Duration) bool {
		rests = append(rests, duration)
		b.at = b.at.Add(duration)
		return true
	}
	var seen []int64
	pace := 1.0
	report, err := b.app.inspect(context.Background(), torrent, func() float64 { pace++; return pace }, func(read, total int64) bool {
		if total != 65 {
			t.Errorf("%d bytes are to be read", total)
		}
		seen = append(seen, read)
		return true
	})
	// It reads seven times for half a breather, and rests after each two.
	if err != nil || !report.fine() || !slices.Equal(rests, []time.Duration{2 * breather, 3 * breather, 4 * breather}) {
		t.Errorf("rested %v: %v, %v", rests, report, err)
	}
	if !slices.Equal(seen, []int64{10, 20, 30, 40, 50, 60, 65}) {
		t.Errorf("told of %v bytes", seen)
	}
	if len(files) != 1 {
		t.Errorf("the file was opened %d times", len(files))
	}
	for _, test := range []struct {
		worked time.Duration
		pace   float64
		want   time.Duration
	}{{breather, 0, 0}, {breather, 3, 3 * breather}, {time.Second, 1.5, 1500 * time.Millisecond}, {time.Minute, 3, maxRest}} {
		if got := restAfter(test.worked, test.pace); got != test.want {
			t.Errorf("after %s, at a pace of %v, it rests %s, want %s", test.worked, test.pace, got, test.want)
		}
	}

	b.app.readAt = nil
	count := 0
	if report, err := b.app.inspect(context.Background(), torrent, b.app.pace, func(int64, int64) bool { count++; return count < 3 }); !errors.Is(err, errStopped) || report != nil || count != 3 {
		t.Errorf("told to stop: %v, %v, after %d", report, err, count)
	}
	ctx, cancel := context.WithCancel(context.Background())
	count = 0
	if report, err := b.app.inspect(ctx, torrent, b.app.pace, func(int64, int64) bool { count++; cancel(); return true }); !errors.Is(err, context.Canceled) || report != nil || count != 1 {
		t.Errorf("canceled: %v, %v, after %d", report, err, count)
	}
	// It does not finish a rest, either.
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		b.at = b.at.Add(breather)
		return file.ReadAt(p, off)
	}
	b.app.rest = nil
	ctx, cancel = context.WithTimeout(context.Background(), breather)
	defer cancel()
	began := time.Now()
	if report, err := b.app.inspect(ctx, torrent, func() float64 { return 1000 }, func(int64, int64) bool { return true }); err == nil || report != nil || time.Since(began) > maxRest/2 {
		t.Errorf("canceled while it rests: %v, %v, after %s", report, err, time.Since(began))
	}
}

// One file is open at a time, and none is in the end.
func TestReadingClosesItsFiles(t *testing.T) {
	b := newDataBench(t)
	torrent := b.add("", "Show", testFile{"one.bin", 25}, testFile{"two.bin", 20}, testFile{"three.bin", 5})
	files := make(map[*os.File]bool)
	open := func() (count int) {
		for file := range files {
			if _, err := file.Stat(); err == nil {
				count++
			}
		}
		return count
	}
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		if files[file] = true; open() != 1 {
			t.Errorf("%d files are open while %s is read", open(), file.Name())
		}
		return file.ReadAt(p, off)
	}
	if report, err := b.inspect(torrent); err != nil || !report.fine() || len(files) != 3 || open() != 0 {
		t.Errorf("opened %d files, of which %d still are: %v, %v", len(files), open(), report, err)
	}
}

func TestDataThatCannotBeRead(t *testing.T) {
	for name, test := range map[string]struct {
		change func(b *dataBench, torrent *rtapi.Torrent)
		want   string
	}{
		"not loaded":                {func(b *dataBench, _ *rtapi.Torrent) { b.rtorrent.torrents = nil }, "it is no longer loaded"},
		"without its .torrent file": {func(b *dataBench, torrent *rtapi.Torrent) { delete(b.rtorrent.metainfo, torrent.Hash) }, "read .torrent file: rTorrent cannot read /session/HASH.torrent"},
		"another's .torrent file": {func(b *dataBench, torrent *rtapi.Torrent) {
			b.rtorrent.metainfo[torrent.Hash] = b.rtorrent.metainfo["other"]
		}, "the .torrent file that rTorrent keeps of it is damaged"},
		"fewer files": {func(b *dataBench, torrent *rtapi.Torrent) {
			b.rtorrent.files[torrent.Hash] = b.rtorrent.files[torrent.Hash][:1]
		}, "rTorrent lists 1 file for it, and its .torrent file 2"},
		"files of other sizes": {func(b *dataBench, torrent *rtapi.Torrent) { b.rtorrent.files[torrent.Hash][1].Size++ }, "two.bin has another size in its .torrent file than in rTorrent"},
		"somewhere else": {func(b *dataBench, torrent *rtapi.Torrent) {
			torrent.Directory = filepath.ToSlash(filepath.Dir(b.root)) + "/elsewhere/Show"
		}, "torrent data path is not strictly inside the configured data root"},
		"nowhere":                       {func(b *dataBench, torrent *rtapi.Torrent) { torrent.Directory, torrent.Path = "", "" }, "rTorrent did not report where Show keeps its data"},
		"an empty folder":               {func(b *dataBench, _ *rtapi.Torrent) { os.RemoveAll(b.path("tv/Show")) }, "ROOT/tv is empty. Is its disk not mounted?"},
		"a folder in an empty folder":   {func(b *dataBench, _ *rtapi.Torrent) { os.RemoveAll(b.path("tv")) }, "ROOT is empty. Is its disk not mounted?"},
		"a folder that is not there":    {func(b *dataBench, _ *rtapi.Torrent) { os.RemoveAll(b.path("tv")); b.write(b.path("other"), nil) }, ""},
		"a data root that is not there": {func(b *dataBench, _ *rtapi.Torrent) { b.app.setDataRoot(b.path("gone"), finding{}) }, "torrent data path is not strictly inside the configured data root"},
	} {
		b := newDataBench(t)
		torrent := b.add("tv", "Show", testFile{"one.bin", 20}, testFile{"two.bin", 25})
		b.rtorrent.set(func(f *fakeRtorrent) {
			f.metainfo["other"], _ = describe("", "Other", false, dataPiece, []testFile{{"", 5}}, [][]byte{make([]byte, 5)})
			test.change(b, torrent)
		})
		want := strings.NewReplacer("ROOT/tv", b.path("tv"), "ROOT", b.root, "HASH", torrent.Hash).Replace(test.want)
		report, err := b.inspect(torrent)
		if test.want == "" {
			if err != nil || report.String() != "one.bin is missing, two.bin is missing" {
				t.Errorf("%s: %v, %v", name, report, err)
			}
			continue
		}
		if err == nil || report != nil || plainError(err) != want {
			t.Errorf("%s: %v, %v\nwant %s", name, report, err, want)
		}
		var unmounted notMounted
		if errors.As(err, &unmounted) != strings.Contains(want, "mounted") || unmounted.all != strings.HasPrefix(want, b.root+" ") {
			t.Errorf("%s: %+v", name, unmounted)
		}
	}
}

// What happens to a torrent while its data is read is not damage.
func TestTorrentsThatChangeWhileTheyAreRead(t *testing.T) {
	for name, test := range map[string]struct {
		change func(b *dataBench, torrent *rtapi.Torrent)
		want   string
	}{
		"nothing":  {func(*dataBench, *rtapi.Torrent) {}, ""},
		"moved":    {func(_ *dataBench, torrent *rtapi.Torrent) { torrent.Directory += "/new" }, "it changed while it was read"},
		"checked":  {func(_ *dataBench, torrent *rtapi.Torrent) { torrent.State = rtapi.Hashing }, "it changed while it was read"},
		"redone":   {func(_ *dataBench, torrent *rtapi.Torrent) { torrent.State, torrent.Completed = rtapi.Leeching, 0 }, "it changed while it was read"},
		"removed":  {func(b *dataBench, _ *rtapi.Torrent) { b.rtorrent.torrents = nil }, "it is no longer loaded"},
		"renamed":  {func(_ *dataBench, torrent *rtapi.Torrent) { torrent.Label = "tv" }, ""},
		"finished": {func(_ *dataBench, torrent *rtapi.Torrent) { torrent.State = rtapi.Complete }, ""},
	} {
		b := newDataBench(t)
		torrent := *b.add("", "Show", testFile{"one.bin", 20}, testFile{"two.bin", 25})
		b.damage("Show/one.bin", 3)
		report, err := b.app.inspect(context.Background(), &torrent, b.app.pace, func(read, total int64) bool {
			if read == total {
				b.rtorrent.set(func(f *fakeRtorrent) { test.change(b, f.torrents[0]) })
			}
			return true
		})
		switch {
		case test.want == "" && (err != nil || report.wrong != 1):
			t.Errorf("%s: %v, %v", name, report, err)
		case test.want != "" && (err == nil || report != nil || plainError(err) != test.want):
			t.Errorf("%s: %v, %v, want %s", name, report, err, test.want)
		}
	}
}

func TestFilesTheBotMayNotRead(t *testing.T) {
	b := newDataBench(t)
	torrent := b.add("", "Show", testFile{"one.bin", 20}, testFile{"two.bin", 25})
	if os.Chmod(b.path("Show/two.bin"), 0); !unreadableFile(b.path("Show/two.bin")) {
		t.Skip("this user may read any file here")
	}
	if report, err := b.inspect(torrent); err == nil || report != nil || !strings.HasPrefix(err.Error(), "Show/two.bin: ") {
		t.Errorf("found %v, %v", report, err)
	}
}

func unreadableFile(path string) bool {
	file, err := os.Open(path)
	if err == nil {
		file.Close()
	}
	return err != nil
}

func TestLinksOutOfTheDataRoot(t *testing.T) {
	b := newDataBench(t)
	torrent := b.add("", "Show", testFile{"one.bin", 20}, testFile{"two.bin", 25})
	outside := filepath.Join(t.TempDir(), "two.bin")
	b.write(outside, dataOf("Show", []testFile{{"one.bin", 20}, {"two.bin", 25}})[1])
	os.Remove(b.path("Show/two.bin"))
	if err := os.Symlink(outside, b.path("Show/two.bin")); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	if report, err := b.inspect(torrent); err == nil || report != nil || !strings.Contains(err.Error(), "escapes") {
		t.Errorf("a link out of the data root: %v, %v", report, err)
	}
	// One within it is followed, as rTorrent does.
	os.Remove(b.path("Show/two.bin"))
	b.write(b.path("elsewhere/two.bin"), dataOf("Show", []testFile{{"one.bin", 20}, {"two.bin", 25}})[1])
	if err := os.Symlink(filepath.Join("..", "elsewhere", "two.bin"), b.path("Show/two.bin")); err != nil {
		t.Fatal(err)
	}
	if report, err := b.inspect(torrent); err != nil || !report.fine() {
		t.Errorf("a link within the data root: %v, %v", report, err)
	}
}

func TestABugWhileReadingIsCaught(t *testing.T) {
	b := newDataBench(t)
	if b.app.guard("reading", func() { gently(func() { panic("oh no") }) }) {
		t.Error("the bug went unnoticed")
	}
	if got := b.logs.String(); !strings.Contains(got, "oh no") || !strings.Contains(got, "TestABugWhileReadingIsCaught") {
		t.Errorf("logged %q", got)
	}
}
