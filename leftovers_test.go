package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pyed/rtapi"
)

// writeFiles writes files of the given sizes under root, by slash-separated
// path; a path that ends in a slash is an empty folder.
func writeFiles(t *testing.T, root string, files map[string]int) {
	t.Helper()
	for name, size := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// folderTorrent and fileTorrent keep their data in path, one in a folder of
// its own, and one as a file.
func folderTorrent(hash, path string) *rtapi.Torrent {
	return &rtapi.Torrent{Name: filepath.Base(path), Hash: strings.Repeat(hash, 40), State: rtapi.Seeding, Path: path, Directory: path, MultiFile: true}
}

func fileTorrent(hash, path string) *rtapi.Torrent {
	return &rtapi.Torrent{Name: filepath.Base(path), Hash: strings.Repeat(hash, 40), State: rtapi.Seeding, Path: path, Directory: filepath.Dir(path)}
}

// /leftovers reports what is next to torrents' data and belongs to none, and
// deletes nothing.
func TestLeftoversFindsDataWithoutATorrent(t *testing.T) {
	root := t.TempDir()
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	writeFiles(t, root, map[string]int{
		"alpha/a.mkv": 10, "alpha/not in the torrent.txt": 10, // inside a torrent's folder, which is its own business
		"beta.iso":        10,
		"tv/gamma/g.mkv":  10,
		"tv/Old Show/1":   2 << 20,
		"tv/Old Show/x/2": 1 << 20,
		"tv/notes.txt":    7,
		"movies/film.mkv": 5 << 20,
		// None of these is worth telling about.
		"tv/.hidden/h": 10, ".DS_Store": 10, "@eaDir/thumb": 10, "#recycle/r": 10, "Thumbs.db": 10,
		"nothing in it/x/": 0,
		// rTorrent's session is no torrent's data, but it must stay.
		"session/rtorrent.lock": 1, "session/" + strings.Repeat("A", 40) + ".torrent": 10,
	})
	torrents := rtapi.Torrents{folderTorrent("A", in("alpha")), fileTorrent("B", in("beta.iso")), folderTorrent("C", in("tv/gamma")),
		fileTorrent("D", in("tv/its data is gone.mkv")), fileTorrent("E", in("a folder that is gone/e.mkv"))}
	app, telegramFake, rtorrentFake := buttonApp(t, torrents)
	app.dataRoot = root

	want := "No torrent uses these 3 in " + root + ", 8.0 MiB in all:\n• movies: 5.0 MiB\n• tv/Old Show: 3.0 MiB\n• tv/notes.txt: 7 B" +
		"\n\nLook at them before you delete any: they can be yours, or another program's."
	if got := lastSentText(t, telegramFake, app, "leftovers"); got != want {
		t.Fatalf("leftovers = %q\nwant %q", got, want)
	}
	for _, name := range []string{"movies/film.mkv", "tv/Old Show/x/2", "tv/notes.txt", "session/rtorrent.lock"} {
		if !exists(t, in(name)) {
			t.Errorf("%s is gone", name)
		}
	}

	// A torrent that comes while it looks may use what it found.
	lists := 0
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.multicall2" {
				if lists++; lists == 2 {
					f.torrents = append(f.torrents, fileTorrent("F", in("movies/film.mkv")), folderTorrent("9", in("tv/Old Show")))
				}
			}
		}
	})
	if got := lastSentText(t, telegramFake, app, "leftovers"); !strings.HasPrefix(got, "No torrent uses this in "+root+":\n• tv/notes.txt: 7 B\n\n") {
		t.Fatalf("with new torrents = %q", got)
	}
	if err := os.Remove(in("tv/notes.txt")); err != nil {
		t.Fatal(err)
	}
	if got := lastSentText(t, telegramFake, app, "leftovers"); got != "Nothing is left over: all there is next to torrents' data in "+root+" belongs to torrents." {
		t.Fatalf("without leftovers = %q", got)
	}
}

// What it cannot know, or does not look at, it says.
func TestLeftoversSaysWhatItDoesNotKnow(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	writeFiles(t, root, map[string]int{"tv/a/1": 1, "tv/b.mkv": 1, "tv/maybe a file of the torrent": 1, "left": 1, "x/x": 1, "not opened yet.iso": 1})
	torrents := rtapi.Torrents{
		{Name: "not opened yet.iso", Hash: strings.Repeat("F", 40), State: rtapi.Stopped, Directory: root},
		folderTorrent("A", in("tv")), fileTorrent("B", in("tv/b.mkv")), folderTorrent("C", in("x")),
		fileTorrent("D", filepath.Join(elsewhere, "d.mkv")),
		{Name: "magnet", Hash: strings.Repeat("E", 40), State: rtapi.Leeching},
	}
	app, telegramFake, _ := buttonApp(t, torrents)
	if got := lastSentText(t, telegramFake, app, "leftovers"); !strings.HasPrefix(got, "leftovers: looking at data is off; set -data-root") {
		t.Fatalf("without -data-root = %q", got)
	}
	app.dataRoot = root
	want := "No torrent uses this in " + root + ":\n• left: 1 B\n\nLook at them before you delete any: they can be yours, or another program's." +
		"\n\nWhere 1 torrent has its data is not known, so some of this may be theirs." +
		"\n\nNot looked at, since torrents keep files there without a folder of their own: tv" +
		"\n\n1 torrent keeps its data outside -data-root, where this did not look."
	if got := lastSentText(t, telegramFake, app, "leftovers"); got != want {
		t.Fatalf("leftovers = %q\nwant %q", got, want)
	}

	// The data root itself can be such a folder.
	loose, _, _ := buttonApp(t, rtapi.Torrents{folderTorrent("A", root), fileTorrent("B", in("left"))})
	if left, err := loose.findLeftovers(context.Background(), root); err != nil || len(left.found) != 0 || !slices.Equal(left.loose, []string{filepath.ToSlash(canonicalPath(root))}) {
		t.Errorf("with files right in the data root = %+v, %v", left, err)
	}

	left := leftovers{unlocated: 2, outside: 2, unreadable: 1}
	if got := left.report("/data"); !strings.HasSuffix(got, "\n\nWhere 2 torrents have their data is not known, so some of this may be theirs."+
		"\n\n2 torrents keep their data outside -data-root, where this did not look.\n\nSome files or folders could not be read, so there can be more.") {
		t.Errorf("report = %q", got)
	}

	// One look at a time.
	app.leftoversMu.Lock()
	if got := lastSentText(t, telegramFake, app, "leftovers"); got != "leftovers: still looking since it was asked before" {
		t.Errorf("a second look = %q", got)
	}
	app.leftoversMu.Unlock()

	down, err := rtapi.NewClient("127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	app.rtorrent = down
	if got := lastSentText(t, telegramFake, app, "leftovers"); !strings.HasPrefix(got, "leftovers: rTorrent is not answering") {
		t.Errorf("while rTorrent is down = %q", got)
	}
	app.wg.Wait()
	if !app.leftoversMu.TryLock() {
		t.Error("a look that failed blocks the next")
	}
}

// Folders that rTorrent knows under other paths are found where they are here,
// and a hard link to a torrent's file is no leftover: it takes no space.
func TestLeftoversKnowsATorrentsFileByAnyName(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]int{"film.mkv": 10, "left.mkv": 10})
	if err := os.Link(filepath.Join(root, "film.mkv"), filepath.Join(root, "the same film.mkv")); err != nil {
		t.Skip("no hard links here:", err)
	}
	app, _, _ := buttonApp(t, rtapi.Torrents{fileTorrent("A", "/downloads/film.mkv")})
	paths, err := parsePathMap("/downloads=" + root)
	if err != nil {
		t.Fatal(err)
	}
	app.paths = paths
	left, err := app.findLeftovers(context.Background(), root)
	if err != nil || len(left.found) != 1 || left.found[0] != (leftover{"left.mkv", 10}) || left.outside != 0 {
		t.Fatalf("leftovers = %+v, %v", left, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := app.findLeftovers(ctx, root); !errors.Is(err, context.Canceled) {
		t.Errorf("once the bot stops: %v", err)
	}
}
