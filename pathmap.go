package main

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pyed/rtapi"
)

// rTorrent and rtelegram can see the same folder under different paths: when
// rTorrent runs in a container, what it calls /downloads may be
// /volume1/downloads here. A pathMap says which folder is which.
type pathMap []pathRule

type pathRule struct {
	from string // a folder as rTorrent names it, slash-separated and clean
	to   string // the same folder on this machine
}

// parsePathMap reads -path-map: FROM=TO rules separated by commas.
func parsePathMap(text string) (pathMap, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var rules pathMap
	for _, rule := range strings.Split(text, ",") {
		from, to, ok := strings.Cut(rule, "=")
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if !ok || !path.IsAbs(from) || !filepath.IsAbs(to) {
			return nil, fmt.Errorf("%q is not a rule such as /downloads=/volume1/downloads: a folder as rTorrent names it, and the same folder on this machine", strings.TrimSpace(rule))
		}
		from = path.Clean(from)
		if slices.ContainsFunc(rules, func(other pathRule) bool { return other.from == from }) {
			return nil, fmt.Errorf("%s is there twice", from)
		}
		rules = append(rules, pathRule{from: from, to: filepath.Clean(to)})
	}
	// The most specific rule for a path is the one that applies.
	slices.SortFunc(rules, func(x, y pathRule) int {
		return cmp.Or(cmp.Compare(len(y.from), len(x.from)), cmp.Compare(x.from, y.from))
	})
	return rules, nil
}

// local returns where this machine has a path rTorrent reports, or "" when no
// rule covers it. Without rules, both see the same paths.
func (m pathMap) local(remote string) string {
	if len(m) == 0 || remote == "" {
		return remote
	}
	remote = path.Clean(filepath.ToSlash(remote))
	for _, rule := range m {
		if remote == rule.from {
			return rule.to
		}
		rest, inside := strings.CutPrefix(remote, strings.TrimSuffix(rule.from, "/")+"/")
		if !inside {
			continue
		}
		if rest = filepath.FromSlash(rest); !filepath.IsLocal(rest) {
			return ""
		}
		return filepath.Join(rule.to, rest)
	}
	return ""
}

// dataPath returns where a torrent keeps its data on this machine, or "" when
// that is not known.
func (a *application) dataPath(torrent *rtapi.Torrent) string {
	return a.paths.local(dataPath(torrent))
}

// unlocated says why dataPath does not know where a torrent keeps its data.
func (a *application) unlocated(torrent *rtapi.Torrent) error {
	if remote := dataPath(torrent); remote != "" && len(a.paths) > 0 {
		return fmt.Errorf("rTorrent keeps %s in %s, which no rule of -path-map covers", torrent.Name, filepath.ToSlash(remote))
	}
	return errors.New("rTorrent did not report where " + torrent.Name + " keeps its data")
}
