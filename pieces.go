package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pyed/rtapi"
)

// A .torrent file has a hash of each piece of the torrent's data, by which a
// client tells whether what it receives is right. By the same hashes the bot
// tells whether what a disk gives back years later is what was written to it.
//
// rTorrent can check that, too, with /check. But it does not seed the torrent
// meanwhile, and a disk that fails to read ends it, since it maps files into
// its memory, where that comes as a signal and not as an error.

// A pieceMap says how a torrent's data is cut into pieces.
type pieceMap struct {
	length int64  // of each piece but the last, which may be shorter
	size   int64  // of all the data
	hashes []byte // sha1.Size bytes for each piece
	files  []pieceFile
}

// A pieceFile is a file of a torrent, whose data holds the files one after the
// other.
type pieceFile struct {
	path        string // as rTorrent names it inside the torrent's folder
	start, size int64
	// padding is zeros that have the next file start with a piece. They need
	// not be on the disk (BEP 47).
	padding bool
	whole   bool // rTorrent has all of it
}

// maxPieceLength and maxDataSize are more than any torrent has.
const (
	maxPieceLength = 1 << 40
	maxDataSize    = 1 << 50
)

// readPieces reads how the data of the torrent with this hash is cut into
// pieces from its .torrent file. The hash is that of the description, so that a
// damaged one is not taken for damaged data.
func readPieces(metainfo []byte, hash string) (*pieceMap, error) {
	damaged := errors.New("the .torrent file that rTorrent keeps of it is damaged")
	info, err := torrentInfo(metainfo)
	if err != nil {
		return nil, damaged
	}
	if sum := sha1.Sum(info); !strings.EqualFold(hex.EncodeToString(sum[:]), hash) {
		return nil, damaged
	}
	p := &pieceMap{}
	single := false
	sound := true // whether everything is of the kind it should be
	number := func(value []byte) int64 {
		n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(string(value), "i"), "e"), 10, 64)
		sound = sound && err == nil && n >= 0
		return n
	}
	text := func(value []byte) []byte {
		_, text, ok := bytes.Cut(value, []byte(":"))
		sound = sound && ok && value[0] >= '0' && value[0] <= '9'
		return text
	}
	err = bencodeEach(info, func(key string, value []byte) bool {
		switch key {
		case "piece length":
			p.length = number(value)
		case "pieces":
			p.hashes = text(value)
		case "length":
			p.files, single = []pieceFile{{size: number(value)}}, true
		case "files":
			if single {
				break
			}
			sound = sound && value[0] == 'l'
			bencodeEach(value, func(_ string, file []byte) bool {
				listed := pieceFile{size: -1}
				bencodeEach(file, func(key string, value []byte) bool {
					switch key {
					case "length":
						listed.size = number(value)
					case "attr":
						listed.padding = bytes.ContainsRune(text(value), 'p')
					}
					return true
				})
				sound = sound && listed.size >= 0
				p.files = append(p.files, listed)
				return sound
			})
		}
		return sound
	})
	for i := range p.files {
		p.files[i].start = p.size
		if p.size += min(p.files[i].size, maxDataSize); p.size > maxDataSize {
			sound = false
			break
		}
	}
	if err != nil || !sound || p.size == 0 || p.length == 0 || p.length > maxPieceLength ||
		int64(len(p.hashes)) != (p.size+p.length-1)/p.length*sha1.Size {
		return nil, errors.New("its .torrent file does not say how its data is cut into pieces")
	}
	return p, nil
}

// match notes what rTorrent says of the files: how they are called, and which it
// has all of.
func (p *pieceMap) match(files []rtapi.File) error {
	if len(files) != len(p.files) {
		return fmt.Errorf("rTorrent lists %s for it, and its .torrent file %d", plural(len(files), "file"), len(p.files))
	}
	for i, file := range files {
		if file.Size != uint64(p.files[i].size) {
			return fmt.Errorf("%s has another size in its .torrent file than in rTorrent", file.Path)
		}
		p.files[i].path, p.files[i].whole = file.Path, file.Complete()
	}
	return nil
}

// span returns where a piece starts and ends in the torrent's data.
func (p *pieceMap) span(piece int) (start, end int64) {
	start = int64(piece) * p.length
	return start, min(start+p.length, p.size)
}

// filesOf returns the indexes of the files that a piece has some of.
func (p *pieceMap) filesOf(piece int) []int {
	start, end := p.span(piece)
	var some []int
	first := sort.Search(len(p.files), func(i int) bool { return p.files[i].start+p.files[i].size > start })
	for i := first; i < len(p.files) && p.files[i].start < end; i++ {
		if p.files[i].size > 0 {
			some = append(some, i)
		}
	}
	return some
}

// owned returns the pieces that rTorrent has, as far as its files tell: those
// of files it has all of.
func (p *pieceMap) owned() (pieces []int, size int64) {
	next := 0
	for _, file := range p.files {
		if !file.whole || file.padding || file.size == 0 {
			continue
		}
		next = max(next, int(file.start/p.length))
		for last := int((file.start + file.size - 1) / p.length); next <= last; next++ {
			start, end := p.span(next)
			pieces, size = append(pieces, next), size+end-start
		}
	}
	return pieces, size
}

// A pieceReader reads the pieces of a torrent from its files.
type pieceReader struct {
	*pieceMap
	root   *os.Root
	data   string // the torrent's folder in root, or the file it consists of
	multi  bool   // whether it is a folder
	readAt func(file *os.File, p []byte, off int64) (int, error)
	rest   func(ctx context.Context, duration time.Duration) bool
	clock  func() time.Time
	buffer []byte
	// faults say why files cannot be read as they should, by index, after their
	// name, and unreadable that the disk failed to.
	faults     map[int]string
	unreadable bool
	file       *os.File // files[index], open
	index      int
}

func (r *pieceReader) close() {
	r.closeFile()
	r.root.Close()
}

func (r *pieceReader) closeFile() {
	if r.file != nil {
		r.file.Close()
		r.file = nil
	}
}

// name is where a file is in root.
func (r *pieceReader) name(i int) string {
	if !r.multi {
		return r.data
	}
	return filepath.Join(r.data, filepath.FromSlash(r.files[i].path))
}

// fault notes why a file cannot be read, or returns err when that says nothing
// about the file, as when the bot may not read it.
func (r *pieceReader) fault(i int, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		r.faults[i] = "is missing"
	case errors.Is(err, syscall.EIO):
		r.faults[i], r.unreadable = "cannot be read ("+reason(err)+")", true
	default:
		return fmt.Errorf("%s: %s", filepath.ToSlash(r.name(i)), reason(err))
	}
	return nil
}

// look finds out whether a file is there, and as long as it has to be.
func (r *pieceReader) look(i int) error {
	info, err := r.root.Stat(r.name(i))
	switch {
	case err != nil:
		return r.fault(i, err)
	case !info.Mode().IsRegular():
		r.faults[i] = "is not a file any more"
	case r.files[i].whole && info.Size() < r.files[i].size:
		r.faults[i] = "is cut short"
	}
	return nil
}

// ReadAt reads the file that is open.
func (r *pieceReader) ReadAt(p []byte, off int64) (int, error) {
	if r.readAt != nil {
		return r.readAt(r.file, p, off)
	}
	return r.file.ReadAt(p, off)
}

// zeros reads as zeros without end.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// copyFile writes a part of a file to w, or notes what is wrong with the file.
func (r *pieceReader) copyFile(w io.Writer, i int, from, length int64) error {
	if r.files[i].padding {
		_, err := io.CopyBuffer(w, io.LimitReader(zeros{}, length), r.buffer)
		return err
	}
	if r.file == nil || r.index != i {
		r.closeFile()
		if err := r.look(i); err != nil || r.faults[i] != "" {
			return err
		}
		file, err := r.root.Open(r.name(i))
		if err != nil {
			return r.fault(i, err)
		}
		r.file, r.index = file, i
		// What memory has of the file is not what the disk has.
		forgetCached(file, 0, 0)
	}
	copied, err := io.CopyBuffer(w, io.NewSectionReader(r, from, length), r.buffer)
	forgetCached(r.file, from, length)
	switch {
	case err != nil:
		r.faults[i], r.unreadable = "cannot be read ("+reason(err)+")", true
	case copied < length:
		r.faults[i] = "is cut short"
	}
	return nil
}

// right reports whether a piece has the hash it should have. It is not known
// when something is wrong with one of its files.
func (r *pieceReader) right(piece int) (right, known bool, err error) {
	start, end := r.span(piece)
	files := r.filesOf(piece)
	for _, i := range files {
		if r.faults[i] != "" {
			return false, false, nil
		}
	}
	hash := sha1.New()
	for _, i := range files {
		file := r.files[i]
		from, to := max(start, file.start), min(end, file.start+file.size)
		if err := r.copyFile(hash, i, from-file.start, to-from); err != nil || r.faults[i] != "" {
			return false, false, err
		}
	}
	return bytes.Equal(hash.Sum(nil), r.hashes[piece*sha1.Size:][:sha1.Size]), true, nil
}

// A dataReport is what came of comparing a torrent's data with its hashes.
type dataReport struct {
	pieces int   // how many were compared
	size   int64 // what was to be read
	wrong  int   // how many pieces do not have their hash
	// unsteady is how many did not have it at first, and had it when they were
	// read again.
	unsteady int
	inFiles  []string // the files that wrong pieces have some of, of a folder
	faults   []string // what is wrong with files otherwise
	// unreadable means that the disk failed to read.
	unreadable bool
}

func (r *dataReport) fine() bool { return r.wrong == 0 && len(r.faults) == 0 }

// String says what is wrong with the data, or that nothing is.
func (r *dataReport) String() string {
	var parts []string
	switch {
	case r.wrong > 0:
		verb := "are"
		if r.wrong == 1 {
			verb = "is"
		}
		part := fmt.Sprintf("%d of %s %s wrong", r.wrong, plural(r.pieces, "piece"), verb)
		if len(r.inFiles) > 0 {
			part += ", in " + someOf(r.inFiles)
		}
		parts = append(parts, part)
	case len(r.faults) == 0 && r.pieces == 1:
		return "its one piece is right"
	case len(r.faults) == 0:
		return fmt.Sprintf("all %d pieces are right", r.pieces)
	}
	if len(r.faults) > 0 {
		parts = append(parts, someOf(r.faults))
	}
	return strings.Join(parts, "; ")
}

// someOf lists up to three texts, and says how many more there are.
func someOf(all []string) string {
	const most = 3
	if len(all) <= most {
		return strings.Join(all, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(all[:most-1], ", "), len(all)-most+1)
}

const (
	// maxSecondLooks is how many wrong pieces are read again. Where more are
	// wrong, the disk is not what reads them so.
	maxSecondLooks = 100
	// breather is how long the bot reads until it rests, and maxRest the longest
	// rest.
	breather = 100 * time.Millisecond
	maxRest  = 10 * time.Second
)

// readSize is how much the bot asks the disk for at once.
const readSize = 1 << 20

// errStopped is the error of reading that was told to stop.
var errStopped = errors.New("stopped")

// restAfter returns how long to rest after having worked for a while, at a pace
// of that many times as long.
func restAfter(worked time.Duration, pace float64) time.Duration {
	return min(time.Duration(pace*float64(worked)), maxRest)
}

// compare reads the pieces that rTorrent has, and compares them with their
// hashes. After it has read for a while it rests, pace times as long. goOn is
// told how much it has read, and whether it returns false ends it.
func (r *pieceReader) compare(ctx context.Context, pace func() float64, goOn func(read, total int64) bool) (*dataReport, error) {
	pieces, total := r.owned()
	report := &dataReport{size: total}
	for i, file := range r.files {
		if file.whole && !file.padding && file.size > 0 {
			if err := r.look(i); err != nil {
				return nil, err
			}
		}
	}
	touched := make(map[int]bool)
	read, looks := int64(0), 0
	began := r.clock()
	for _, piece := range pieces {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		right, known, err := r.right(piece)
		if err != nil {
			return nil, err
		}
		if known && !right && looks < maxSecondLooks {
			looks++
			if right, known, err = r.right(piece); err != nil {
				return nil, err
			}
			if right {
				report.unsteady++
			}
		}
		if known {
			report.pieces++
		}
		if known && !right {
			report.wrong++
			for _, i := range r.filesOf(piece) {
				touched[i] = true
			}
		}
		start, end := r.span(piece)
		if read += end - start; !goOn(read, total) {
			return nil, errStopped
		}
		if worked := r.clock().Sub(began); worked >= breather {
			r.rest(ctx, restAfter(worked, pace()))
			began = r.clock()
		}
	}
	for i, file := range r.files {
		if fault := r.faults[i]; fault != "" {
			name := "its file"
			if r.multi {
				name = file.path
			}
			report.faults = append(report.faults, name+" "+fault)
		}
		if touched[i] && r.multi && !file.padding {
			report.inFiles = append(report.inFiles, file.path)
		}
	}
	report.unreadable = r.unreadable
	return report, nil
}

// A notMounted is the error for data that is not there, in a folder with
// nothing in it, as where a disk is not mounted.
type notMounted struct {
	folder string
	all    bool // whether that is where all data is
}

func (e notMounted) Error() string {
	return e.folder + " is empty. Is its disk not mounted?"
}

// emptied returns the folder in root that is empty and should hold data, or ""
// when the data is there, or only it is not.
func emptied(root *os.Root, data string) string {
	if _, err := root.Lstat(data); err == nil {
		return ""
	}
	for folder := filepath.Dir(data); ; folder = filepath.Dir(folder) {
		opened, err := root.Open(folder)
		if errors.Is(err, fs.ErrNotExist) && folder != "." {
			continue
		}
		if err != nil {
			return ""
		}
		_, err = opened.Readdirnames(1)
		opened.Close()
		if err == io.EOF {
			return folder
		}
		return ""
	}
}

// openPieces gets ready to read the data of a torrent.
func (a *application) openPieces(ctx context.Context, torrent *rtapi.Torrent) (*pieceReader, error) {
	if torrent.State == rtapi.Hashing {
		return nil, errors.New("rTorrent is checking it")
	}
	files, err := a.rtorrent.FilesContext(ctx, torrent.Hash)
	if err != nil {
		return nil, err
	}
	metainfo, err := a.rtorrent.MetainfoContext(ctx, torrent.Hash)
	if err != nil {
		return nil, err
	}
	pieces, err := readPieces(metainfo, torrent.Hash)
	if err != nil {
		return nil, err
	}
	if err := pieces.match(files); err != nil {
		return nil, err
	}
	if owned, _ := pieces.owned(); len(owned) == 0 {
		return nil, errors.New("nothing of it has finished downloading")
	}
	location := a.dataPath(torrent)
	if location == "" {
		return nil, a.unlocated(torrent)
	}
	data, err := containedRelative(a.dataRootPath(), location)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(a.dataRootPath())
	if err != nil {
		return nil, fmt.Errorf("open data root: %s", reason(err))
	}
	if folder := emptied(root, data); folder != "" {
		root.Close()
		return nil, notMounted{folder: filepath.Join(a.dataRootPath(), folder), all: folder == "."}
	}
	reader := &pieceReader{
		pieceMap: pieces, root: root, data: data, multi: torrent.MultiFile, readAt: a.readAt, rest: a.rest, clock: a.clock,
		buffer: make([]byte, readSize), faults: make(map[int]string),
	}
	if reader.rest == nil {
		reader.rest = waitFor
	}
	return reader, nil
}

// inspect compares the data that rTorrent has of a torrent with its hashes.
func (a *application) inspect(ctx context.Context, torrent *rtapi.Torrent, pace func() float64, goOn func(read, total int64) bool) (*dataReport, error) {
	reader, err := a.openPieces(ctx, torrent)
	if err != nil {
		return nil, err
	}
	defer reader.close()
	var report *dataReport
	gently(func() { report, err = reader.compare(ctx, pace, goOn) })
	if err != nil || report.fine() {
		return report, err
	}
	// Data that is moved, removed, or being checked looks damaged, too.
	now, err := a.rtorrent.GetTorrentContext(ctx, torrent.Hash)
	switch {
	case err != nil:
		return nil, err
	case now.State == rtapi.Hashing || a.dataPath(now) != a.dataPath(torrent) || hasAll(torrent) && !hasAll(now):
		return nil, errors.New("it changed while it was read")
	}
	return report, nil
}

// gently runs fn where it gets the disk and the processor only when nothing
// else wants them, on systems that know of such.
func gently(fn func()) {
	var bug any
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if cause := recover(); cause != nil {
				bug = fmt.Sprintf("%v\n%s", cause, debug.Stack())
			}
		}()
		// Priorities are a thread's. As it is never unlocked, this one ends with
		// the goroutine, rather than run others.
		runtime.LockOSThread()
		lowerPriority()
		fn()
	}()
	<-done
	if bug != nil {
		panic(bug)
	}
}
