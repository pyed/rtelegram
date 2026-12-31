package main

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pyed/rtapi"
)

// Before data is deleted, every other torrent that keeps data in the same
// place must be found, among thousands. A dataMap finds them without
// comparing every torrent with every other.
type dataMap struct {
	// paths is where each torrent keeps its data here, with symbolic links
	// resolved, and unknown a torrent whose place is not known, if any.
	paths   map[*rtapi.Torrent]string
	unknown *rtapi.Torrent
	// at holds the torrents by folded path, and folded those paths in order,
	// so that the ones inside a folder are next to each other.
	at     map[string]rtapi.Torrents
	folded []string
}

// locate maps where torrents keep their data on this machine.
func (a *application) locate(torrents rtapi.Torrents) *dataMap {
	return mapData(torrents, func(torrent *rtapi.Torrent) string {
		if path := a.dataPath(torrent); filepath.IsAbs(path) {
			return path
		}
		return ""
	})
}

// mapData maps torrents by where place says their data is, or "" when that is
// not known.
func mapData(torrents rtapi.Torrents, place func(*rtapi.Torrent) string) *dataMap {
	m := &dataMap{paths: make(map[*rtapi.Torrent]string, len(torrents)), at: make(map[string]rtapi.Torrents, len(torrents))}
	links := make(linkResolver)
	for _, torrent := range torrents {
		path := place(torrent)
		if path == "" {
			m.unknown = cmp.Or(m.unknown, torrent)
			continue
		}
		path = links.resolve(path)
		m.paths[torrent] = path
		folded := foldPath(path)
		m.at[folded] = append(m.at[folded], torrent)
	}
	m.folded = make([]string, 0, len(m.at))
	for folded := range m.at {
		m.folded = append(m.folded, folded)
	}
	slices.Sort(m.folded)
	return m
}

// foldPath is path as a file system that ignores case sees it. Paths that
// differ only in case are the same data on some systems.
func foldPath(path string) string {
	return strings.ToLower(strings.ToUpper(path))
}

// sharing returns the torrents whose data is at path, inside it, or around
// it, as overlapCanonical tells. path has its symbolic links resolved.
func (m *dataMap) sharing(path string) rtapi.Torrents {
	if path == "" {
		return nil
	}
	found := m.around(path)
	folded := foldPath(path)
	inside := strings.TrimSuffix(folded, string(filepath.Separator)) + string(filepath.Separator)
	for i, _ := slices.BinarySearch(m.folded, inside); i < len(m.folded) && strings.HasPrefix(m.folded[i], inside); i++ {
		if m.folded[i] != folded {
			found = append(found, m.overlapping(m.folded[i], path)...)
		}
	}
	return found
}

// around returns the torrents whose data is at path or around it.
func (m *dataMap) around(path string) rtapi.Torrents {
	var found rtapi.Torrents
	for folded := foldPath(path); ; folded = filepath.Dir(folded) {
		found = append(found, m.overlapping(folded, path)...)
		if folded == filepath.Dir(folded) {
			return found
		}
	}
}

// overlapping returns those of the torrents at a folded path whose data
// overlaps path.
func (m *dataMap) overlapping(folded, path string) rtapi.Torrents {
	return filterTorrents(m.at[folded], func(torrent *rtapi.Torrent) bool { return overlapCanonical(path, m.paths[torrent]) })
}

// overlapCanonical reports whether two paths, with symbolic links resolved,
// are the same, or one is inside the other.
func overlapCanonical(left, right string) bool {
	return left != "" && right != "" && (containsPath(left, right) || containsPath(right, left))
}

// containsPath reports whether path is dir or inside it. Where the two differ
// only in case, the file system is asked whether they are the same; one that
// cannot say, as for a path that does not exist, counts as the same, since
// data is deleted only when it is certain that nothing else uses it.
func containsPath(dir, path string) bool {
	separator := string(filepath.Separator)
	dir, path = filepath.Clean(dir), filepath.Clean(path)
	if dir == path || strings.HasPrefix(path, strings.TrimSuffix(dir, separator)+separator) {
		return true
	}
	depth := pathDepth(path) - pathDepth(dir)
	if depth < 0 || dir == filepath.Dir(dir) {
		return false
	}
	around := path
	for range depth {
		around = filepath.Dir(around)
	}
	if foldPath(around) != foldPath(dir) {
		return false
	}
	left, leftErr := os.Stat(dir)
	right, rightErr := os.Stat(around)
	return leftErr != nil || rightErr != nil || os.SameFile(left, right)
}

// pathDepth is how many folders deep path is.
func pathDepth(path string) int {
	return strings.Count(filepath.Clean(path), string(filepath.Separator))
}

// A linkResolver follows the symbolic links in paths. Thousands of torrents
// share a few folders, so it follows each folder's links once.
type linkResolver map[string]string

func (r linkResolver) resolve(path string) string {
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if dir == path {
		return path
	}
	resolved, ok := r[dir]
	if !ok {
		resolved = canonicalPath(dir)
		r[dir] = resolved
	}
	path = filepath.Join(resolved, filepath.Base(path))
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return path
	}
	return canonicalPath(path)
}

// canonicalPath is path with symbolic links resolved, as far as they exist.
func canonicalPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}
