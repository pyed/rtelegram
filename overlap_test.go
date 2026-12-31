package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pyed/rtapi"
)

// The index finds exactly the torrents that comparing every pair finds, in
// libraries where data is nested, shared, and differs only in case.
func TestSharingMatchesComparingEveryPair(t *testing.T) {
	base := t.TempDir()
	random := rand.New(rand.NewPCG(1, 2))
	names := []string{"a", "b", "A", "ab", "a b", "a-b", "b.c", "Ω", "ω"}
	for round := range 200 {
		torrents := make(rtapi.Torrents, 1+random.IntN(30))
		for i := range torrents {
			parts := []string{base}
			for range 1 + random.IntN(4) {
				parts = append(parts, names[random.IntN(len(names))])
			}
			torrents[i] = &rtapi.Torrent{Name: fmt.Sprint(i), Hash: fmt.Sprintf("%040X", i), Path: filepath.Join(parts...)}
		}
		torrents = append(torrents, &rtapi.Torrent{Name: "base", Path: base}, &rtapi.Torrent{Name: "root", Path: filepath.VolumeName(base) + string(filepath.Separator)})
		data := new(application).locate(torrents)
		if data.unknown != nil {
			t.Fatalf("round %d: %s is unknown", round, data.unknown.Name)
		}
		for _, torrent := range torrents {
			want := filterTorrents(torrents, func(other *rtapi.Torrent) bool {
				return overlapCanonical(data.paths[torrent], data.paths[other])
			})
			got := data.sharing(data.paths[torrent])
			byName := func(x, y *rtapi.Torrent) int { return strings.Compare(x.Name, y.Name) }
			slices.SortFunc(want, byName)
			slices.SortFunc(got, byName)
			if !slices.Equal(got, want) {
				t.Fatalf("round %d: sharing %s: got %s, want %s", round, data.paths[torrent], pluralNames(got), pluralNames(want))
			}
			if !slices.Contains(got, torrent) {
				t.Fatalf("round %d: %s does not share its own data", round, torrent.Name)
			}
		}
	}
}

func TestContainsPath(t *testing.T) {
	base := t.TempDir()
	in := func(names ...string) string { return filepath.Join(append([]string{base}, names...)...) }
	for _, folder := range []string{"Show", "movie"} {
		if err := os.MkdirAll(in(folder, "extras"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// On a system that ignores case these are the same folder.
	same := exists(t, in("show"))
	for _, test := range []struct {
		dir, path string
		want      bool
	}{
		{in("Show"), in("Show"), true},
		{in("Show"), in("Show", "extras"), true},
		{in("Show", "extras"), in("Show"), false},
		{in("Show"), in("Shows"), false},
		{in("Show"), in("movie"), false},
		{base, in("Show"), true},
		{filepath.VolumeName(base) + string(filepath.Separator), in("Show"), true},
		{in("Show"), in("Show", "..", "movie"), false},
		// Nothing says that these are different, so they count as the same.
		{in("missing"), in("Missing"), true},
		{in("Show"), in("SHOW", "extras"), true},
	} {
		if got := containsPath(test.dir, test.path); got != test.want {
			t.Errorf("containsPath(%s, %s) = %v, want %v", test.dir, test.path, got, test.want)
		}
	}
	if !same {
		// Here both exist, and are two folders.
		if err := os.MkdirAll(in("show"), 0o700); err != nil {
			t.Fatal(err)
		}
		if containsPath(in("Show"), in("show")) || overlapCanonical(in("Show"), in("show", "extras")) {
			t.Error("two folders whose names differ in case count as one")
		}
	}
}

func BenchmarkSharing(b *testing.B) {
	const count = 3000
	base := b.TempDir()
	torrents := make(rtapi.Torrents, count)
	for i := range torrents {
		torrents[i] = &rtapi.Torrent{Path: filepath.Join(base, fmt.Sprintf("folder%d", i%10), fmt.Sprintf("torrent %d", i))}
	}
	for b.Loop() {
		data := new(application).locate(torrents)
		for _, torrent := range torrents {
			if len(data.sharing(data.paths[torrent])) != 1 {
				b.Fatal("torrents share data")
			}
		}
	}
}

// A path that starts nowhere says nothing about where data is.
func TestRelativePathsAreUnknown(t *testing.T) {
	root := t.TempDir()
	torrents := rtapi.Torrents{fileTorrent("a", filepath.Join(root, "a")), {Name: "b", Directory: "downloads"}, {Name: "c"}}
	located := new(application).locate(torrents)
	if located.unknown != torrents[1] || len(located.paths) != 1 || located.paths[torrents[0]] == "" {
		t.Errorf("located %v, and not %+v", located.paths, located.unknown)
	}
}
