package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pyed/rtapi"
)

// mapped makes a path map of FROM, TO pairs.
func mapped(t *testing.T, pairs ...string) pathMap {
	t.Helper()
	var rules []string
	for i := 0; i < len(pairs); i += 2 {
		rules = append(rules, pairs[i]+"="+pairs[i+1])
	}
	paths, err := parsePathMap(strings.Join(rules, ", "))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestPathMapFindsRTorrentsFoldersHere(t *testing.T) {
	base := t.TempDir()
	in := func(names ...string) string { return filepath.Join(append([]string{base}, names...)...) }
	paths := mapped(t, "/downloads/", in("volume1", "downloads"), "/downloads/tv", in("volume2", "tv"), "/media", in("media"))
	for remote, want := range map[string]string{
		"/downloads":                   in("volume1", "downloads"),
		"/downloads/":                  in("volume1", "downloads"),
		"/downloads/movie.mkv":         in("volume1", "downloads", "movie.mkv"),
		"/downloads/a/b/c":             in("volume1", "downloads", "a", "b", "c"),
		"/downloads/tv/show":           in("volume2", "tv", "show"), // the most specific rule
		"/downloads/tv":                in("volume2", "tv"),
		"/downloads/tvshows":           in("volume1", "downloads", "tvshows"),
		"/media/x":                     in("media", "x"),
		"/downloads/tv/../../media/x":  in("media", "x"),
		"/downloads/../etc/passwd":     "",
		"/downloads2/x":                "",
		"/home/user":                   "",
		"/":                            "",
		"":                             "",
		"downloads/x":                  "", // relative to wherever rTorrent runs
		"/downloads/tv/../../../../..": "",
	} {
		if got := paths.local(remote); got != want {
			t.Errorf("%s is here at %q, want %q", remote, got, want)
		}
	}
	// A rule for / covers everything, but not what is relative.
	everything := mapped(t, "/", in("root"))
	if got := everything.local("/data/x"); got != in("root", "data", "x") {
		t.Errorf("/data/x with a rule for / = %q", got)
	}
	if got := everything.local("data/x"); got != "" {
		t.Errorf("data/x with a rule for / = %q", got)
	}
	// Names that Windows keeps for devices name no file there.
	if got := paths.local("/downloads/a/NUL"); runtime.GOOS == "windows" && got != "" {
		t.Errorf("a device = %q", got)
	}
	// Without rules, both see the same paths.
	if got := pathMap(nil).local("/data/x"); got != "/data/x" {
		t.Errorf("/data/x without rules = %q", got)
	}
}

func TestPathMapRefusesMistakes(t *testing.T) {
	here := t.TempDir()
	for text, want := range map[string]string{
		"/downloads":                                 "is not a rule such as",
		"/downloads=":                                "is not a rule such as",
		"downloads=" + here:                          "is not a rule such as",
		"/downloads=relative":                        "is not a rule such as",
		"/a=" + here + ",,":                          "is not a rule such as",
		"/a=" + here + ",/a/=" + here:                "/a is there twice",
		"/a=" + here + ", /b/../a = " + here + "sub": "/a is there twice",
	} {
		if _, err := parsePathMap(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("parsePathMap(%q) = %v, want %q", text, err, want)
		}
	}
	for _, none := range []string{"", "  "} {
		if paths, err := parsePathMap(none); paths != nil || err != nil {
			t.Errorf("parsePathMap(%q) = %v, %v", none, paths, err)
		}
	}
}

// With -path-map, deldata deletes a torrent's data where this machine has it,
// and deletes nothing while no rule says where some torrent's data is.
func TestDeldataFollowsThePathMap(t *testing.T) {
	root := filepath.Join(t.TempDir(), "volume1")
	setUp := func(others ...*rtapi.Torrent) (*application, *fakeTelegram, *fakeRtorrent) {
		show, other := dataTorrent(t, "show", "A", filepath.Join(root, "show"), false), dataTorrent(t, "other", "B", filepath.Join(root, "other"), false)
		show.Path, show.Directory = "/downloads/show", "/downloads/show"
		other.Path, other.Directory = "/downloads/other", "/downloads/other"
		torrents := append(rtapi.Torrents{show, other}, others...)
		app, telegramFake, rtorrentFake := buttonApp(t, torrents)
		app.dataRoot, app.paths = root, mapped(t, "/downloads", root)
		rtorrentFake.set(func(f *fakeRtorrent) { f.files = dataFiles(torrents) })
		return app, telegramFake, rtorrentFake
	}

	app, telegramFake, _ := setUp()
	if got := lastSentText(t, telegramFake, app, "deldata aaa confirm"); got != "Deleted with data: show" {
		t.Fatalf("deldata = %q", got)
	}
	// What is not part of the torrent stays, and the reply says where that
	// is on this machine.
	app, telegramFake, _ = setUp()
	writeFiles(t, root, map[string]int{"show/notes.txt": 1})
	if got, want := lastSentText(t, telegramFake, app, "deldata aaa confirm"), "Deleted with data: show\n1 file that is not part of it stays in "+filepath.Join(root, "show")+"."; got != want {
		t.Fatalf("deldata of a folder with another file = %q, want %q", got, want)
	}
	if exists(t, filepath.Join(root, "show", "show.bin")) || !exists(t, filepath.Join(root, "show", "notes.txt")) {
		t.Fatal("deldata deleted something other than the torrent's file")
	}
	if err := os.Remove(filepath.Join(root, "show", "notes.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "show")); err != nil {
		t.Fatal(err)
	}
	if exists(t, filepath.Join(root, "show")) || !exists(t, filepath.Join(root, "other")) {
		t.Fatal("deldata deleted something other than the torrent's data")
	}

	// It may be the same data, seen through another of the container's mounts.
	stray := &rtapi.Torrent{Name: "stray", Hash: strings.Repeat("C", 40), State: rtapi.Seeding, Path: "/data/show", Directory: "/data/show", MultiFile: true}
	app, telegramFake, rtorrentFake := setUp(stray)
	want := "deldata: rTorrent keeps stray in /data/show, which no rule of -path-map covers, and they may share it"
	if got := lastSentText(t, telegramFake, app, "deldata aaa confirm"); got != want {
		t.Fatalf("deldata with a torrent no rule covers = %q, want %q", got, want)
	}
	if !exists(t, filepath.Join(root, "show")) || len(rtorrentFake.called("d.erase")) != 0 {
		t.Fatal("deldata removed something though it could not tell what is shared")
	}

	// A path no rule covers is not taken as one of this machine's.
	app, telegramFake, rtorrentFake = setUp()
	rtorrentFake.set(func(f *fakeRtorrent) {
		f.torrents[0].Path, f.torrents[0].Directory = filepath.Join(root, "show"), filepath.Join(root, "show")
	})
	if got := lastSentText(t, telegramFake, app, "deldata aaa confirm"); !strings.Contains(got, "no rule of -path-map covers") {
		t.Fatalf("deldata of a torrent no rule covers = %q", got)
	}
	if !exists(t, filepath.Join(root, "show")) {
		t.Fatal("deldata deleted data at a path only this machine has")
	}
}

func TestGetFollowsThePathMap(t *testing.T) {
	root := t.TempDir()
	torrent, files := showTorrent(t, root)
	torrent.Path, torrent.Directory = "/downloads/show", "/downloads/show"
	app, telegramFake, _ := fileApp(t, root, torrent, files)
	app.paths = mapped(t, "/downloads", root)
	command(app, "get aaa 1")
	app.wg.Wait()
	if len(telegramFake.documents) != 1 || telegramFake.documents[0].content != "episode one" {
		t.Fatalf("documents = %+v", telegramFake.documents)
	}
	drain(telegramFake)

	app.paths = mapped(t, "/other", root)
	if got := lastSentText(t, telegramFake, app, "get aaa 1"); !strings.Contains(got, "rTorrent keeps show in /downloads/show, which no rule of -path-map covers") {
		t.Fatalf("get of a torrent no rule covers = %q", got)
	}
	if len(telegramFake.documents) != 1 {
		t.Fatal("sent a file from a place no rule covers")
	}
}

// With a path map, rTorrent may run in a container or on another machine: its
// download directory is looked up in the map.
func TestDataRootFollowsThePathMap(t *testing.T) {
	downloads := t.TempDir()
	rtorrentFake, client := newFakeRtorrent(t)
	rtorrentFake.set(func(f *fakeRtorrent) { f.directory = "/downloads/" })
	ctx := context.Background()
	container := config{rtorrentAddress: "rtorrent:5000", paths: mapped(t, "/downloads", downloads)}
	if root, why, pending := chooseDataRoot(ctx, container, client); root != downloads || pending || !strings.Contains(why.text, downloads) {
		t.Fatalf("mapped download directory: %q, %q, %v", root, why.text, pending)
	}
	container.paths = mapped(t, "/data", downloads)
	if root, why, pending := chooseDataRoot(ctx, container, client); root != "" || pending || !strings.Contains(why.text, `-path-map does not lead from rTorrent's download directory "/downloads/"`) {
		t.Fatalf("unmapped download directory: %q, %q, %v", root, why.text, pending)
	}
	container.paths = mapped(t, "/downloads", filepath.Join(downloads, "missing"))
	if root, _, _ := chooseDataRoot(ctx, container, client); root != "" {
		t.Fatalf("a mapped directory that is not there was chosen: %q", root)
	}
	container.dataRoot = downloads
	if root, _, _ := chooseDataRoot(ctx, container, client); root != downloads {
		t.Fatalf("explicit -data-root = %q", root)
	}
}
