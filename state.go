package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pyed/rtapi"
)

const stateVersion = 1

// stateData is everything rtelegram remembers across restarts.
type stateData struct {
	Version int                     `json:"version"`
	Sorts   map[int64]rtapi.Sorting `json:"sorts,omitempty"`
	// Notify holds each chat's event subscriptions.
	Notify map[int64]notifySettings `json:"notify,omitempty"`
	// CompletedWatermark is a finish time by which all that finished was
	// announced, and CompletedAt the torrents announced that finished then or
	// later. Zero means the watcher has not looked yet, so existing torrents
	// are not announced.
	CompletedWatermark uint64   `json:"completedWatermark,omitempty"`
	CompletedAt        []string `json:"completedAt,omitempty"`
	// Quiet holds the quiet hours schedule, if any, Brief the speed limits set
	// for a while, and Held those that the two took the place of.
	Quiet *quietHours    `json:"quiet,omitempty"`
	Brief [2]*briefLimit `json:"brief,omitzero"`
	Held  heldLimits     `json:"held,omitzero"`
	// Watch holds the rules that add new search results automatically.
	Watch []watchRule `json:"watch,omitempty"`
	// Rules act on the torrents their filters choose. Removals are what each,
	// by name, removed in the last day, Moved the torrents it moved, and Told
	// those it told of, with when they matched last, as hashMark has them.
	Rules    []torrentRule               `json:"rules,omitempty"`
	Removals map[string][]removalCount   `json:"removals,omitempty"`
	Moved    map[string][]string         `json:"moved,omitempty"`
	Told     map[string]map[string]int64 `json:"told,omitempty"`
	// Scrub is how often all data is read, and how far that is, and Damaged what
	// is wrong with torrents' data, by hash.
	Scrub   *scrubbing        `json:"scrub,omitempty"`
	Damaged map[string]damage `json:"damaged,omitempty"`
	// Digest holds each chat's digest.
	Digest map[int64]digestSettings `json:"digest,omitempty"`
	// Traffic counts what rTorrent transfers, for digests, and Days what it
	// transferred each day, in order, for /traffic.
	Traffic *traffic     `json:"traffic,omitempty"`
	Days    []dayTraffic `json:"days,omitempty"`
	// Menu is the commands of the menu the bot last registered, so that it
	// can tell its own menu from one set in BotFather.
	Menu []string `json:"menu,omitempty"`
	// Status holds each chat's status message.
	Status map[int64]statusMessage `json:"status,omitempty"`
	// Outbox holds the messages that wait to be sent, oldest first.
	Outbox []notice `json:"outbox,omitempty"`
	// Taken is the last of Telegram's updates that the bot took.
	Taken takenUpdate `json:"taken,omitzero"`
	// Screens are the lists and cards shown last, the newest at the end, so
	// that their buttons work after a restart.
	Screens []savedScreen `json:"screens,omitempty"`
}

// A takenUpdate is an update that a bot took: something said, or a tap. Telegram
// learns that it did only from the next request for more. A bot that is told to
// stop before that gets the update again, and would do the same twice.
type takenUpdate struct {
	Bot string    `json:"bot"` // the bot's ID, with which its token begins
	ID  int64     `json:"id"`
	At  time.Time `json:"at"`
}

func botID(token string) string {
	id, _, _ := strings.Cut(token, ":")
	return id
}

// last returns the ID after which updates are new to a bot, or 0 when that is not
// known. Telegram keeps updates for a day, and begins to number them anew after a
// week without any.
func (t takenUpdate) last(bot string, now time.Time) int64 {
	if age := now.Sub(t.At); t.Bot != bot || age < 0 || age > oneDay {
		return 0
	}
	return t.ID
}

// follow notes that another update was taken. Chats are handled side by side, so
// that it may have come before the last one.
func (t *takenUpdate) follow(next takenUpdate) {
	if next.ID > t.last(next.Bot, next.At) {
		*t = next
	}
}

type notifySettings struct {
	Events []string `json:"events"`
	Thread int      `json:"thread,omitempty"` // the forum topic to post in
}

// state holds stateData and saves it as JSON after every change. A state
// with no path keeps changes in memory only.
type state struct {
	path string
	mu   sync.Mutex // guards data and updates
	data stateData
	// updates counts the changes that are to be saved, and saved how many of
	// them the file has. saving guards the file and saved. It is taken before
	// mu, which nobody holds while the disk works.
	updates uint64
	saving  sync.Mutex
	saved   uint64
}

// defaultStatePath is rtelegram/state.json in the user's config directory.
func defaultStatePath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find a directory for the state file (set -state): %w", err)
	}
	return filepath.Join(dir, "rtelegram", "state.json"), nil
}

// loadState reads the state file at path, or starts empty when it does not
// exist yet. A file that cannot be read is an error rather than a fresh
// start, so a damaged file never silently loses subscriptions.
func loadState(path string) (*state, error) {
	s := &state{path: path, data: stateData{Version: stateVersion}}
	if path == "" {
		return s, nil
	}
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state file: %w", err)
	}
	if err := json.Unmarshal(content, &s.data); err != nil {
		return nil, fmt.Errorf("state file %s is damaged (move it aside to start fresh): %w", path, err)
	}
	if s.data.Version > stateVersion {
		return nil, fmt.Errorf("state file %s is from a newer rtelegram (version %d)", path, s.data.Version)
	}
	s.data.Version = stateVersion
	s.data.adoptQuietHours()
	return s, nil
}

// read calls fn with the current state. A nil state reads as empty.
func (s *state) read(fn func(*stateData)) {
	if s == nil {
		fn(&stateData{})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.data)
}

// update applies change and saves the result. If saving fails, the change is
// kept in memory and the error is returned so the caller can report it.
func (s *state) update(change func(*stateData)) error {
	if s == nil {
		return errors.New("no state store")
	}
	var update uint64
	s.change(func(data *stateData) {
		change(data)
		s.updates++
		update = s.updates
	})
	return s.save(update)
}

// change applies change in memory only, for frequent bookkeeping that the
// next update saves with everything else.
func (s *state) change(change func(*stateData)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.data)
}

// save writes the state, unless what is saved has the given update already, as
// when several came while the disk was busy: the first to have its turn then
// saves them all. A disk that rTorrent keeps busy can take seconds, for which
// only those wait who changed something.
func (s *state) save(update uint64) error {
	if s.path == "" {
		return nil
	}
	s.saving.Lock()
	defer s.saving.Unlock()
	if s.saved >= update {
		return nil
	}
	var content []byte
	var err error
	s.read(func(data *stateData) {
		content, err = json.MarshalIndent(data, "", "  ")
		update = s.updates
	})
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	if err := s.write(append(content, '\n')); err != nil {
		return err
	}
	s.saved = update
	return nil
}

// write replaces the state file atomically: by a private temporary file in the
// same directory.
func (s *state) write(content []byte) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	temp, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	defer os.Remove(temp.Name()) // a no-op once renamed
	if _, err := temp.Write(content); err != nil {
		temp.Close()
		return fmt.Errorf("save state: %w", err)
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return fmt.Errorf("save state: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	if err := os.Rename(temp.Name(), s.path); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	syncDir(dir)
	return nil
}

// check returns why the state could not be saved, by writing a file where it is
// kept, or, before it is saved there for the first time, where its directory
// goes.
func (s *state) check() error {
	if s.path == "" {
		return nil
	}
	dir := filepath.Dir(s.path)
	for {
		_, err := os.Stat(dir)
		if err == nil {
			break
		}
		if parent := filepath.Dir(dir); errors.Is(err, fs.ErrNotExist) && parent != dir {
			dir = parent
			continue
		}
		return err
	}
	temp, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if _, err := temp.Write(make([]byte, 4096)); err != nil {
		return err
	}
	return temp.Sync() // which finds a full disk
}

// syncDir asks the system to write dir's entries to disk, so that a file just
// renamed into it is there after a power cut, not the old one or none. It is
// best effort: Windows, and some file systems, cannot sync a directory.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if file, err := os.Open(dir); err == nil {
		file.Sync()
		file.Close()
	}
}
