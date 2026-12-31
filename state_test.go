package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

func TestStateSavesAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")
	loaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.update(func(data *stateData) {
		data.Sorts = map[int64]rtapi.Sorting{111: rtapi.ByNameRev}
	}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode = %v, want 0600", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}

	reloaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.read(func(data *stateData) {
		if data.Version != stateVersion || data.Sorts[111] != rtapi.ByNameRev {
			t.Fatalf("reloaded state = %+v", data)
		}
	})
}

func TestStateRefusesDamagedOrNewerFiles(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"damaged.json": `{"version": 1, "sorts": `,
		"newer.json":   `{"version": 99}`,
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadState(path); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("loadState(%s) = %v, want an error naming the file", name, err)
		}
	}
	if fresh, err := loadState(filepath.Join(dir, "missing.json")); err != nil || fresh == nil {
		t.Fatalf("a missing file should start empty: %v", err)
	}
}

// whenWritten returns what reports whether the file at path was written since.
func whenWritten(t *testing.T, path string) func() bool {
	t.Helper()
	old := time.Unix(1e9, 0)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return func() bool {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return !info.ModTime().Equal(old)
	}
}

// While the disk is busy, the state can be read and changed. What changed
// meanwhile is saved at once, and each change is reported when it is.
func TestABusyDiskKeepsNobodyFromTheState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	stored := &state{path: path}
	stored.saving.Lock() // as while it is written
	saved := make(chan error, 3)
	for i := range 3 {
		go func() {
			saved <- stored.update(func(data *stateData) { data.Menu = append(slices.Clip(data.Menu), strconv.Itoa(i)) })
		}()
	}
	changes := func(s *state) (count int) {
		s.read(func(data *stateData) { count = len(data.Menu) })
		return count
	}
	until(t, "three changes", func() bool { return changes(stored) == 3 })
	stored.change(func(data *stateData) { data.CompletedWatermark = 7 })
	if len(saved) > 0 {
		t.Error("a change was reported before it was saved")
	}
	stored.saving.Unlock()
	for range 3 {
		if err := <-saved; err != nil {
			t.Error(err)
		}
	}
	reloaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if count := changes(reloaded); count != 3 || reloaded.data.CompletedWatermark != 7 {
		t.Errorf("%d changes were saved, and %d", count, reloaded.data.CompletedWatermark)
	}

	// What the file has is not written again.
	written := whenWritten(t, path)
	if err := stored.save(3); err != nil || written() {
		t.Errorf("the last change was written again, or not: %v", err)
	}
	if err := stored.update(func(*stateData) {}); err != nil || !written() {
		t.Errorf("an update that only saves did not: %v", err)
	}
}

// Changes that could not be saved go to the file, all at once, with the next that
// can be.
func TestAFailedSaveIsMadeUpFor(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "folder")
	if err := os.WriteFile(folder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stored := &state{path: filepath.Join(folder, "state.json")}
	for at := range uint64(2) {
		if err := stored.update(func(data *stateData) { data.CompletedWatermark = 7 + at }); err == nil {
			t.Fatal("saved beneath a file")
		}
	}
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	if err := stored.save(1); err != nil { // as for one that waited meanwhile
		t.Fatal(err)
	}
	if reloaded, err := loadState(stored.path); err != nil || reloaded.data.CompletedWatermark != 8 {
		t.Errorf("reloaded %+v, %v", reloaded, err)
	}
	written := whenWritten(t, stored.path)
	if err := stored.save(2); err != nil || written() {
		t.Errorf("the second was written again, though it was saved with the first: %v", err)
	}
}

func TestNilStateReadsEmptyAndRefusesUpdates(t *testing.T) {
	var missing *state
	missing.read(func(data *stateData) {
		if data.Sorts != nil {
			t.Fatal("nil state read non-empty data")
		}
	})
	if err := missing.update(func(*stateData) {}); err == nil {
		t.Fatal("nil state accepted an update")
	}
}

func TestSortOrderSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	stored, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	_, client := newFakeRtorrent(t)
	telegramFake := &fakeTelegram{sent: make(chan sentMessage, 1)}
	app := &application{
		bot: newTestBot(t, telegramFake, "123:SECRET"), rtorrent: client,
		logger: log.New(io.Discard, "", 0), token: "123:SECRET", state: stored,
		masters: principals{ids: map[int64]struct{}{7: {}}},
	}
	app.handle(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: 7}, Chat: models.Chat{ID: 111, Type: models.ChatTypePrivate}, Text: "sort rev size",
	}})
	expectSent(t, telegramFake.sent, 111, "sort: by reversed size")

	restarted, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	restarted.read(func(data *stateData) {
		if data.Sorts[111] != rtapi.BySizeRev {
			t.Fatalf("sort after restart = %v", data.Sorts[111])
		}
	})
}

// What 3.2.0 remembered, which wrote this file, is all there, and is saved as it
// was: 3.2.0 could read it back.
func TestStateOf320(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("testdata", "state-3.2.0.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.update(func(*stateData) {}); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var before, after map[string]any
	if err := errors.Join(json.Unmarshal(content, &before), json.Unmarshal(saved, &after)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("it became %s", saved)
	}
	if rules := loaded.data.Watch; len(rules) != 2 || !slices.Contains(rules[0].Seen, (searchResult{GUID: "https://indexer.example/details/1"}).key()) || rules[1].Query != "film mad max" {
		t.Errorf("the watch rules are %+v", rules)
	}
	if quiet := loaded.data.Quiet; quiet == nil || !quiet.on(time.Date(2026, time.October, 1, 23, 30, 0, 0, time.Local)) || *quiet.Down != 5<<20 || quiet.Up != nil {
		t.Errorf("quiet hours are %+v", quiet)
	}
}
