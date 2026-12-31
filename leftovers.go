package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pyed/rtapi"
)

// /leftovers finds data on disk that no torrent uses, such as what /del
// leaves there. It looks at what is next to torrents' data, in the folders
// they keep it in, and only reports what it finds: it may be someone's.

// leftoversPatience is how long /leftovers looks before it says that the
// answer can take a while.
const leftoversPatience = 3 * time.Second

// A leftover is a file or folder that no torrent uses.
type leftover struct {
	path string // inside the data root, slash-separated
	size uint64
}

// leftovers are what a look for them found.
type leftovers struct {
	found []leftover // the largest first
	// loose are the folders not looked into, since torrents keep their files
	// right in them, and nothing here says which files are theirs.
	loose []string
	// unlocated counts the torrents whose data is no one knows where, outside
	// those that keep it outside the data root, and unreadable the files and
	// folders that could not be read.
	unlocated, outside, unreadable int
}

// leftovers answers /leftovers. Adding up large folders can take minutes, so
// it looks in the background, once at a time.
func (a *application) leftovers(ctx context.Context, chatID int64) {
	root := a.dataRootPath()
	if root == "" {
		a.send(ctx, chatID, "leftovers: looking at data is off; set -data-root to the directory on this machine where rTorrent keeps data")
		return
	}
	if !a.leftoversMu.TryLock() {
		a.send(ctx, chatID, "leftovers: still looking since it was asked before")
		return
	}
	done := make(chan struct{})
	a.launch(ctx, func(ctx context.Context) {
		defer close(done)
		defer a.leftoversMu.Unlock()
		if left, err := a.findLeftovers(ctx, root); err != nil {
			a.send(ctx, chatID, "leftovers: "+plainError(err))
		} else {
			a.send(ctx, chatID, left.report(root))
		}
	})
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(leftoversPatience):
		a.send(ctx, chatID, "Looking at the data on disk. This can take minutes; the answer comes when it is done.")
	}
}

// findLeftovers looks for files and folders next to torrents' data, inside
// rootPath, that no torrent uses.
func (a *application) findLeftovers(ctx context.Context, rootPath string) (leftovers, error) {
	var left leftovers
	torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: dataPathFields})
	if err != nil {
		return left, err
	}
	rootPath = canonicalPath(rootPath)
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return left, fmt.Errorf("open data root: %w", err)
	}
	defer root.Close()

	data := a.locate(torrents)
	left.unlocated = len(torrents) - len(data.paths)
	folders := make(map[string][]string) // the names of torrents' data in each folder
	for _, path := range data.paths {
		relative, err := containedRelative(rootPath, path)
		if err != nil {
			left.outside++
			continue
		}
		folder := filepath.Dir(relative)
		folders[folder] = append(folders[folder], filepath.Base(relative))
	}
	for _, folder := range slices.Sorted(maps.Keys(folders)) {
		if len(data.around(filepath.Join(rootPath, folder))) > 0 {
			if folder == "." {
				folder = rootPath
			}
			left.loose = append(left.loose, filepath.ToSlash(folder))
			continue
		}
		unused, err := unusedEntries(root, rootPath, folder, folders[folder], data)
		if err != nil {
			left.unreadable++
			continue
		}
		for _, path := range unused {
			size, files, unreadable := measure(ctx, root, path)
			if ctx.Err() != nil {
				return left, ctx.Err()
			}
			left.unreadable += unreadable
			if files+unreadable > 0 {
				left.found = append(left.found, leftover{filepath.ToSlash(path), size})
			}
		}
	}

	// Torrents that came in the meantime may use some of it.
	if len(left.found) > 0 {
		if torrents, err = a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: dataPathFields}); err != nil {
			return left, err
		}
		data = a.locate(torrents)
		left.found = slices.DeleteFunc(left.found, func(l leftover) bool {
			return len(data.sharing(filepath.Join(rootPath, filepath.FromSlash(l.path)))) > 0
		})
	}
	slices.SortFunc(left.found, func(x, y leftover) int {
		return cmp.Or(cmp.Compare(y.size, x.size), cmp.Compare(x.path, y.path))
	})
	return left, nil
}

// unusedEntries returns the files and folders in folder, inside root, that no
// torrent uses. names are those of torrents' data in the folder.
func unusedEntries(root *os.Root, rootPath, folder string, names []string, data *dataMap) ([]string, error) {
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(folder))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // the data of torrents that never had any, or lost it
	}
	if err != nil {
		return nil, err
	}
	var unused []string
	var owned []fs.FileInfo // torrents' data in the folder, once it is needed
	for _, entry := range entries {
		// Symbolic links hold no data themselves.
		if systemEntry(entry.Name()) || !entry.IsDir() && !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(folder, entry.Name())
		if len(data.sharing(filepath.Join(rootPath, path))) > 0 || entry.IsDir() && isSession(root, path) {
			continue
		}
		if owned == nil {
			for _, name := range names {
				if info, err := root.Lstat(filepath.Join(folder, name)); err == nil {
					owned = append(owned, info)
				}
			}
		}
		// A torrent's file can have two names: a hard link, or, where the file
		// system lists accents in another form than they were written in, one.
		info, err := root.Lstat(path)
		if err != nil || slices.ContainsFunc(owned, func(other fs.FileInfo) bool { return os.SameFile(info, other) }) {
			continue
		}
		unused = append(unused, path)
	}
	return unused, nil
}

// systemEntry reports whether a file or folder of this name is one that a NAS
// or a desktop keeps for itself. All that are hidden count as that.
func systemEntry(name string) bool {
	switch strings.ToLower(name) {
	case "@eadir", "@tmp", "@recycle", "@sharebin", "#recycle", "#snapshot", "$recycle.bin", "lost+found",
		"system volume information", "thumbs.db", "desktop.ini":
		return true
	}
	return strings.HasPrefix(name, ".")
}

// isSession reports whether a folder is rTorrent's session, which is no
// torrent's data and yet nothing to delete.
func isSession(root *os.Root, folder string) bool {
	return slices.ContainsFunc([]string{"rtorrent.lock", "rtorrent.dht_cache"}, func(name string) bool {
		_, err := root.Lstat(filepath.Join(folder, name))
		return err == nil
	})
}

// measure adds up the files at path, inside root, following no links, until
// ctx ends.
func measure(ctx context.Context, root *os.Root, path string) (size uint64, files, unreadable int) {
	fs.WalkDir(root.FS(), filepath.ToSlash(path), func(_ string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && entry.Type().IsRegular() {
			var info fs.FileInfo
			if info, err = entry.Info(); err == nil {
				files++
				size += uint64(info.Size())
			}
		}
		if err != nil {
			unreadable++
		}
		return nil
	})
	return size, files, unreadable
}

// report says what was found in root.
func (left leftovers) report(root string) string {
	var text strings.Builder
	var size uint64
	for _, l := range left.found {
		size += l.size
	}
	switch len(left.found) {
	case 0:
		fmt.Fprintf(&text, "Nothing is left over: all there is next to torrents' data in %s belongs to torrents.", root)
	case 1:
		fmt.Fprintf(&text, "No torrent uses this in %s:", root)
	default:
		fmt.Fprintf(&text, "No torrent uses these %d in %s, %s in all:", len(left.found), root, formatBytes(size))
	}
	for _, l := range left.found {
		fmt.Fprintf(&text, "\n• %s: %s", l.path, formatBytes(l.size))
	}
	if len(left.found) > 0 {
		text.WriteString("\n\nLook at them before you delete any: they can be yours, or another program's.")
	}
	if left.unlocated > 0 {
		fmt.Fprintf(&text, "\n\nWhere %s %s data is not known, so some of this may be theirs.", plural(left.unlocated, "torrent"),
			map[bool]string{true: "has its", false: "have their"}[left.unlocated == 1])
	}
	if len(left.loose) > 0 {
		fmt.Fprintf(&text, "\n\nNot looked at, since torrents keep files there without a folder of their own: %s", strings.Join(left.loose, ", "))
	}
	if left.outside > 0 {
		fmt.Fprintf(&text, "\n\n%s %s data outside -data-root, where this did not look.", plural(left.outside, "torrent"),
			map[bool]string{true: "keeps its", false: "keep their"}[left.outside == 1])
	}
	if left.unreadable > 0 {
		text.WriteString("\n\nSome files or folders could not be read, so there can be more.")
	}
	return text.String()
}
