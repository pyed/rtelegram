package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// TestIntegrationAgainstRTorrent has the bot control a real rTorrent, as its
// owner would from Telegram: it adds torrents, one of which rTorrent downloads
// from a peer here and seeds to another, tells of what happens to them, and
// deletes them with their data. The fake rTorrent of the other tests does what
// its author read that rTorrent does; this checks that it does.
//
// RTELEGRAM_TEST_RTORRENT is the SCGI socket of an rTorrent on this machine
// with no torrents, whose download directory is empty, and which does not
// encrypt connections, as the peer here cannot. RTELEGRAM_TEST_CONTROL is a
// script that stops and starts it when it is given stop and start. Set
// RTELEGRAM_TEST_PEER to a local IPv4 address outside 127/8 for libtorrent
// versions that reject loopback peers.
func TestIntegrationAgainstRTorrent(t *testing.T) {
	address := os.Getenv("RTELEGRAM_TEST_RTORRENT")
	if address == "" {
		t.Skip("set RTELEGRAM_TEST_RTORRENT to the SCGI socket of an rTorrent without torrents to run")
	}
	b := newRealBench(t, address)
	swarm := newSwarm(t)

	b.has("/version", "rTorrent", "rtelegram")
	b.has("/list", "list: No torrents")
	b.has("/errors", "No errors")
	b.has("/count", "Total: 0")
	b.has("/status", "Torrents: 0 · 0 downloading · 0 uploading", "Peers: none · port 500")
	b.has("/leftovers", "Nothing is left over")
	b.checkup(0, ", with 0 torrents loaded, answers in ", "It keeps its torrents across restarts, in ",
		"Whether peers can reach rTorrent on port 500", "No torrent has an error", "/get, /scrub, and deldata work beneath "+b.root+". Whether the data is there")

	// A single file in a folder of its own, private, from a tracker that lets
	// the bot's rTorrent in.
	film := swarm.torrent(t, "Film é 2160p.mkv", true, testFile{"", 700_001})
	// Neither of its folders is there, and rTorrent makes only the last.
	reply := b.upload(film, "movies/new l=Movies")
	if !strings.HasSuffix(reply, "> Film é 2160p.mkv") {
		t.Fatalf("adding the film: %q", reply)
	}
	b.wait("the film to connect to its peer", func() bool { return film.requested() })
	b.has("/down", "> Film é 2160p.mkv\n", "0%")
	b.has("/search is:downloading label:movies folder:movies/new", "> Film é 2160p.mkv")
	b.has("/status", "Torrents: 1 · 1 downloading", "Peers: 0 in, 1 out · port 500", "may be closed", "Free space: ")
	b.has("/labels", "Movies: 1 torrent")
	b.has("/trackers", "127.0.0.1: 1 torrent")
	b.quiet("while the film downloads")
	b.counted("before the download", 0, 0)

	film.release()
	b.wait("the film to finish", func() bool { return b.torrent(film).Finished > 0 })
	b.tells("the film finished", "✅ Completed: Film é 2160p.mkv\n683.6 KiB")
	b.quiet("after the film finished")
	b.has("/search is:finished is:seeding ratio<1 size>600K size<700K seeded<1h age<1h", "> Film é 2160p.mkv")
	b.has("/status", "Torrents: 1 · 0 downloading")
	b.counted("after the download", 0, film.size())
	if got := contentOf(t, filepath.Join(b.root, "movies/new", film.name)); !bytes.Equal(got, film.data[0]) {
		t.Errorf("rTorrent saved %d bytes other than the film's %d", len(got), film.size())
	}

	// A peer that connects to rTorrent, and downloads the film from it.
	stats, err := b.rt.Stats()
	if err != nil {
		t.Fatal(err)
	}
	film.leech(t, "127.0.0.1:"+stats.Port)
	b.wait("the film to be uploaded", func() bool { return b.torrent(film).UpTotal >= film.size() })
	b.has("/status", "1 in, ", "port "+stats.Port+" open ✅")
	b.has("/search ratio>=1", "> Film é 2160p.mkv")
	b.checkup(0, "Peers can reach rTorrent on port "+stats.Port+": 1 of ", " is free where rTorrent saves data",
		"The data of the 1 torrent looked at is there, beneath "+b.root)
	b.counted("after the upload", film.size(), film.size())

	// rTorrent stops what downloads to a disk that is nearly full, and does not
	// start it again. Here no disk has what it is told to go by.
	big := swarm.torrent(t, "too big", true, testFile{"", 300_000})
	b.upload(big, "")
	b.wait("the big torrent to connect to its peer", big.requested)
	const never uint64 = 1 << 62
	b.app.lowDisk = never
	b.tells("little space", "💾 Low disk space: ")
	b.call("close_low_diskspace", "", strconv.FormatUint(never, 10))
	// Its message lasts until the tracker answers that the torrent stopped.
	b.tells("a torrent stopped for it", "⚠️ Error: too big\n", " Start again once ")
	b.has("/doctor", "⚠️ Only ", " is free where rTorrent saves data")
	b.app.lowDisk = 1
	b.tells("space again", "💾 Space again: ", " it stopped 1 torrent:", "too big")
	b.press("sa")
	b.app.wg.Wait()
	if got := b.answered(); got != "Started: too big" {
		t.Errorf("starting it again: %q", got)
	}
	b.wait("the big torrent to download again", func() bool { return b.torrent(big).State == rtapi.Leeching })
	b.quiet("once it runs again")
	b.has("/del "+strings.ToLower(big.hash), "Deleted: too big")

	// A folder whose files are there already, next to one that is not the
	// torrent's. rTorrent finds them when it checks the torrent.
	show := swarm.torrent(t, "Some Show", false, testFile{"episode 1.mkv", 40_000}, testFile{"extras/sub/readme.txt", 33})
	show.write(t, b.root)
	stray := filepath.Join(b.root, "Some Show", "extras", "notes.txt")
	if err := os.WriteFile(stray, []byte("mine"), 0o666); err != nil {
		t.Fatal(err)
	}
	if reply := b.upload(show, ""); !strings.Contains(reply, "> Some Show") {
		t.Fatalf("adding the show: %q", reply)
	}
	b.wait("the show to be checked", func() bool { return b.torrent(show).State == rtapi.Seeding })
	b.drainEvents()
	hash := strings.ToLower(show.hash)
	b.has("/files "+hash, "2 files, 39.1 KiB", "1. ✅ episode 1.mkv\n39.1 KiB · 100% · 📥", "2. ✅ extras/sub/readme.txt")
	b.press("fo:1")
	b.press("fp:1:skip")
	if files, err := b.rt.Files(show.hash); err != nil || len(files) != 2 || files[1].Priority != rtapi.FileSkip || files[0].Priority != rtapi.FileNormal {
		t.Errorf("after skipping the second file: %+v, %v", files, err)
	}
	b.say("/get " + hash + " 1")
	b.app.wg.Wait()
	if sent := b.telegram.documents; len(sent) != 1 || sent[0].filename != "episode 1.mkv" || sent[0].content != string(show.data[0]) {
		t.Errorf("/get sent %d files", len(sent))
	}

	// One that its tracker deleted, with nothing on disk.
	gone := swarm.torrent(t, "deleted by its tracker", true, testFile{"", 5000})
	gone.refuse("Torrent not registered with this tracker")
	b.upload(gone, "")
	b.wait("the tracker's refusal", func() bool { return b.torrent(gone).State == rtapi.Error })
	b.tells("the refusal", "⚠️ Error: deleted by its tracker\n", "Torrent not registered with this tracker")
	b.quiet("while the refusal stays")
	b.has("/errors", "> deleted by its tracker\n", "not registered")
	b.has("/unregistered", "> deleted by its tracker\n")
	b.checkup(1, "⚠️ Trackers deleted 1 torrent: see /unregistered")

	// Labels, stopping, starting, checking, limits.
	b.has("/setlabel "+hash+` 100% "TV" & more`, "Some Show")
	if got := labelOf(b.torrent(show)); got != `100% "TV" & more` {
		t.Errorf("the label is %q", got)
	}
	b.has("/stop "+hash, "Stopped: Some Show")
	b.wait("the show to stop", func() bool { return b.torrent(show).State == rtapi.Complete })
	b.has("/search is:stopped", "> Some Show")
	b.has("/start "+hash, "Started: Some Show")
	b.wait("the show to start", func() bool { return b.torrent(show).State == rtapi.Seeding })
	b.has("/check "+hash, "Checking: Some Show")
	b.wait("the check", func() bool { return b.torrent(show).State == rtapi.Seeding })
	b.has("/limit down 1.5M up 300K", "↓ 1.5 MiB/s ↑ 300.0 KiB/s")
	if stats, err := b.rt.Stats(); err != nil || stats.ThrottleDown != 3<<19 || stats.ThrottleUp != 300<<10 {
		t.Errorf("limits are %+v, %v", stats, err)
	}
	b.has("/limit off", "↓ unlimited ↑ unlimited")

	// Data moves to another folder, and rTorrent goes on seeding it from there
	// without checking it again.
	b.moves(film.hash+" films/2160p", "Move Film é 2160p.mkv from movies/new to films/2160p?\n\nNo torrent has data in films/2160p yet.",
		"Moved Film é 2160p.mkv to films/2160p.")
	b.seedsFrom(film, "films/2160p")
	film.leech(t, "127.0.0.1:"+stats.Port)
	b.wait("the film to be uploaded from its new place", func() bool { return b.torrent(film).UpTotal >= 2*film.size() })
	b.moves(hash+` "tv shows"`, "Move Some Show from the download folder to tv shows?\n\nNo torrent has data in tv shows yet.", "Moved Some Show to tv shows.")
	b.seedsFrom(show, "tv shows")
	if there := b.onDisk("tv shows"); !slices.Equal(there, []string{"tv shows/Some Show/episode 1.mkv", "tv shows/Some Show/extras/notes.txt", "tv shows/Some Show/extras/sub/readme.txt"}) {
		t.Errorf("the show moved as %q", there)
	}
	// rTorrent's own look at the disk, before it moves anything.
	if err := os.MkdirAll(filepath.Join(b.root, "taken", "Some Show"), 0o777); err != nil {
		t.Fatal(err)
	}
	// It made the other one's file when it started it.
	b.moves(hash+" "+gone.hash+" taken", "Move 2 torrents to taken?",
		"Moved deleted by its tracker to taken.\n\nNot moved:\n• Some Show: there is something at "+b.root+"/taken/Some Show already")
	b.seedsFrom(show, "tv shows")
	b.moves(gone.hash+" .", "Move deleted by its tracker from taken to the download folder?", "Moved deleted by its tracker to the download folder.")
	b.moves(hash+" .", "Move Some Show from tv shows to the download folder?", "Moved Some Show to the download folder.")
	b.seedsFrom(show, "")
	b.wait("the tracker to refuse it again", func() bool { return b.torrent(gone).State == rtapi.Error })
	b.has("/doctor", "The data of ", " is there, beneath "+b.root)
	b.quiet("after moving data")

	b.sameAsEverything()

	// A rule that labels what is private.
	b.has("/rules add ours label=ours is:private", "It would do this to 2 torrents now")
	b.press("ru:on")
	b.app.wg.Wait()
	if got := labelOf(b.torrent(film)); got != "ours" {
		t.Errorf("the rule gave the film the label %q", got)
	}
	// And one that sorts what is done into a folder.
	b.has("/rules add sort move=movies/new label:ours is:finished", "It would do this to 1 torrent now:\n• Film é 2160p.mkv")
	b.press("ru:on")
	b.app.wg.Wait()
	if got := lastEdit(t, b.telegram).text; !strings.HasSuffix(got, "Moved Film é 2160p.mkv to movies/new.") {
		t.Errorf("turning on the rule that moves: %q", got)
	}
	b.seedsFrom(film, "movies/new")
	b.app.checkRules(b.ctx, time.Now().Add(rulesInterval))
	if got := b.answered(); got != "" {
		t.Errorf("with nothing to do, the rules said %q", got)
	}

	// One that is stopped, which rTorrent does not open when it starts.
	asleep := swarm.torrent(t, "asleep.mkv", false, testFile{"", 50_000})
	asleep.write(t, b.root)
	b.upload(asleep, "")
	b.wait("the sleeping torrent to be checked", func() bool { return b.torrent(asleep).State == rtapi.Seeding })
	b.has("/stop "+asleep.hash, "Stopped: asleep.mkv")
	b.wait("it to stop", func() bool { return b.torrent(asleep).State == rtapi.Complete })

	// Limits for a while hold when rTorrent restarts, which forgets them.
	limits := func(when string, down, up uint64) {
		t.Helper()
		b.app.checkLimits(t.Context(), time.Now())
		if stats, err := b.rt.Stats(); err != nil || stats.ThrottleDown != down || stats.ThrottleUp != up {
			t.Errorf("%s, the limits are %+v, %v", when, stats, err)
		}
	}
	b.has("/limit up 3M", "↓ unlimited ↑ 3.0 MiB/s")
	b.has("/limit down 5M up 2M for 1h", "↓ 5.0 MiB/s ↑ 2.0 MiB/s", "⏳ ↓ 5.0 MiB/s until ", "then unlimited", "then 3.0 MiB/s")
	limits("for a while", 5<<20, 2<<20)

	// The tracker moves. Its torrents follow once it takes one of them at its new
	// address, and stay there however often rTorrent restarts.
	old, moved := swarm.tracker.URL, swarm.second.URL
	retrack := func(outcome string) {
		t.Helper()
		b.has("/retrack "+old+" "+moved, "Have 4 torrents use the tracker at "+moved+" instead of "+old+"?")
		b.press("rt:go")
		b.app.wg.Wait()
		if got := lastEdit(t, b.telegram).text; !strings.Contains(got, outcome) {
			t.Errorf("/retrack: got %q\nwant %q in it", got, outcome)
		}
	}
	addresses := func(when, want string, torrents ...*swarmTorrent) {
		t.Helper()
		for _, torrent := range torrents {
			trackers, err := b.rt.GetTrackers(torrent.hash)
			trackers = slices.DeleteFunc(trackers, func(tracker rtapi.Tracker) bool { return !tracker.Enabled || tracker.Address == "dht://" })
			if err != nil || len(trackers) != 1 || trackers[0].Address != want+"/announce" {
				t.Errorf("%s, %s announces to %+v, %v, want %s", when, torrent.name, trackers, err, want)
			}
		}
	}
	swarm.shut(moved, "Invalid passkey")
	retrack(moved + " does not take it:\n• Film é 2160p.mkv: Invalid passkey\n\nSo no tracker was changed.")
	addresses("after a refusal", old, film, show, gone, asleep)
	b.wait("the old tracker to answer again", func() bool { return b.torrent(film).State == rtapi.Seeding })
	swarm.shut(moved, "")
	swarm.shut(old, "This tracker has moved")
	swarm.home = moved
	retrack("Changed the tracker of 4 torrents to " + moved + ".\n")
	if got := lastEdit(t, b.telegram).text; !strings.Contains(got, "\n\nThe tracker takes Film é 2160p.mkv. ") {
		t.Errorf("/retrack: got %q", got)
	}
	addresses("after changing trackers", moved, film, show, gone, asleep)
	b.has("/trackers", "127.0.0.2: 4 torrents")
	b.has("/info "+film.hash, "\nTracker: 127.0.0.2", "\nAnnounced: ")
	for _, when := range []string{"after a restart", "after another restart"} {
		b.restart(film, show, gone, asleep)
		addresses(when, moved, film, show, gone, asleep)
		b.announced(film)
		b.announced(show)
		b.wait("the tracker to refuse the deleted torrent", func() bool { return b.torrent(gone).State == rtapi.Error })
		if state := b.torrent(film).State; state != rtapi.Seeding {
			t.Errorf("%s, the film is in the state %s", when, state)
		}
		b.drainEvents()
	}

	limits("after a restart", 5<<20, 2<<20)
	b.has("/limit back", "↓ unlimited ↑ 3.0 MiB/s")
	limits("in the end", 0, 3<<20)
	b.has("/limit off", "↓ unlimited ↑ unlimited")

	b.has("/files "+asleep.hash, "1 file, 48.8 KiB.", "1. ✅ asleep.mkv\n48.8 KiB · 100%")
	b.say("/get " + asleep.hash)
	if sent := b.telegram.documents; len(sent) != 2 || sent[1].filename != "asleep.mkv" || sent[1].content != string(asleep.data[0]) {
		t.Errorf("/get of a file that rTorrent has not opened: %d files were sent", len(sent))
	}

	// Links lead to the same data, however rTorrent names it.
	b.app.links = newLinks(linkBase, "")
	links := linkIn(b.say("/link " + show.hash))
	if len(links) != 2 {
		t.Fatalf("the show has the links %q", links)
	}
	if page := visit(b.app, "GET", links[0]).Body.String(); strings.Count(page, "<li>") != len(show.files) {
		t.Errorf("the page of the show's files is %s", page)
	}
	if got := visit(b.app, "GET", linkIn(b.say("/link " + film.hash))[0], "Range", "bytes=100-"); got.Code != 206 || !bytes.Equal(got.Body.Bytes(), film.data[0][100:]) {
		t.Errorf("the link to the film gives %d with %d bytes", got.Code, got.Body.Len())
	}

	// The bot compares the data with the hashes in rTorrent's session, and has
	// rTorrent repair what a disk lost.
	b.scrubs("✅ Film é 2160p.mkv: all 43 pieces are right, 683.6 KiB in ", film)
	b.scrubs("✅ Some Show: all 3 pieces are right, 39.1 KiB in ", show)
	b.scrubs("✅ asleep.mkv: all 4 pieces are right, 48.8 KiB in ", asleep)
	b.scrubs("❔ deleted by its tracker could not be read: nothing of it has finished downloading", gone)
	episode := filepath.Join(b.root, "Some Show", "episode 1.mkv")
	spoil(t, episode, 20_000)
	b.scrubs("🩹 Some Show: 1 of 3 pieces is wrong, in episode 1.mkv\n\n"+repairAdvice, show)
	b.drainEvents()
	press(b.app, master, b.last.messageID, "sf:"+show.hash)
	if answer := lastAnswer(t, b.telegram); !strings.HasPrefix(answer.text, "rTorrent checks it now") {
		t.Fatalf("repairing it: %q", answer.text)
	}
	b.wait("the show to be checked for its repair", func() bool { return b.torrent(show).State != rtapi.Hashing })
	b.quiet("while the show is repaired")
	b.app.checkRepairs(b.ctx)
	if got := b.answered(); got != "🔧 16.0 KiB of Some Show is wrong or missing, and rTorrent downloads it again." {
		t.Errorf("once it is checked: %q", got)
	}
	b.wait("the show to download", func() bool { return b.torrent(show).State == rtapi.Leeching })
	b.quiet("while the show downloads again")
	show.release()
	if stats, err = b.rt.Stats(); err != nil {
		t.Fatal(err)
	}
	swarm.offer(t, show, "127.0.0.1:"+stats.Port)
	b.wait("the show to be whole again", func() bool { return b.torrent(show).Completed == show.size() })
	b.app.checkRepairs(b.ctx)
	if got := b.answered(); got != "✅ Repaired: Some Show\nAll 3 pieces are right" {
		t.Errorf("in the end: %q", got)
	}
	if got := contentOf(t, episode); !bytes.Equal(got, show.data[0]) {
		t.Error("the episode is not what it was")
	}
	b.quiet("after the repair")
	b.has("/scrub every 30d", "is read once in 30 days", "No damage is known")
	b.answered()
	b.has("/scrub now", "🧽 Read the data of all finished torrents since ", ": 3 torrents, 771.5 KiB. All of it is right.")
	b.has("/scrub off", "Every 30 days: ")
	b.has("/deldata "+asleep.hash+" confirm", "Deleted with data: asleep.mkv")

	// Data goes with its torrent, and nothing else does. The tracker hears of it,
	// and so of all that was uploaded.
	b.announced(show)
	before := show.stopped()
	b.has("/deldata "+hash+" confirm", "Deleted with data: Some Show")
	b.wait("the tracker to hear that the show stopped", func() bool { return show.stopped() > before })
	if left := b.onDisk("Some Show"); !slices.Equal(left, []string{"Some Show/extras/notes.txt"}) {
		t.Errorf("deldata left %q of the show", left)
	}
	b.has("/leftovers", "Some Show")
	b.has("/del "+strings.ToLower(gone.hash), "Deleted: deleted by its tracker")
	// A second torrent of the same file keeps the first one's data.
	twin := swarm.torrentOf(t, "Film é 2160p.mkv", false, film.files, film.data)
	b.upload(twin, "movies/new")
	b.wait("the twin to be checked", func() bool { return b.torrent(twin).State == rtapi.Seeding })
	b.moves(twin.hash+" both", "Move Film é 2160p.mkv from movies/new to both?\n\nWith the same data, and so moving along:\n• Film é 2160p.mkv",
		"Moved 2 torrents to both.\n• Film é 2160p.mkv\n• Film é 2160p.mkv")
	b.seedsFrom(twin, "both")
	b.seedsFrom(film, "both")
	b.has("/deldata "+strings.ToLower(film.hash)+" confirm", "deldata: ", "Film é 2160p.mkv")
	if got := contentOf(t, filepath.Join(b.root, "both", film.name)); !bytes.Equal(got, film.data[0]) || !b.loaded(film) || !b.loaded(twin) {
		t.Error("deldata of one of two torrents that share their data did not leave both as they were")
	}
	b.announced(film)
	before = film.stopped()
	b.has("/del "+strings.ToLower(film.hash), "Deleted: Film")
	b.wait("the tracker to hear that the film stopped", func() bool { return film.stopped() > before })
	b.has("/deldata "+strings.ToLower(twin.hash)+" confirm", "Deleted with data: Film é 2160p.mkv")
	if _, err := os.Stat(filepath.Join(b.root, "both", film.name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the film is still there: %v", err)
	}
	b.has("/list", "list: No torrents")

	// A tracker's feed gets releases, of which a rule adds one.
	b.has("/watch add shows "+swarm.tracker.URL+"/rss?passkey=SECRETKEY new show 1080p once=episode l=tv", "There are no releases now")
	first, second := swarm.torrent(t, "New.Show.S01E01.1080p", true, testFile{"", 20_000}), swarm.torrent(t, "New.Show.S01E01.REPACK.1080p", true, testFile{"", 20_000})
	swarm.publish(swarm.torrent(t, "New.Show.S01E01.720p", true, testFile{"", 20_000}), first, second)
	for range 2 {
		b.app.checkWatches(b.ctx)
		b.app.wg.Wait()
	}
	if got := b.answered(); !strings.HasPrefix(got, "Added: <") || !strings.HasSuffix(got, "> New.Show.S01E01.1080p") || !b.loaded(first) || b.loaded(second) {
		t.Errorf("of the feed's releases, the rule added %q", got)
	}
	if got := labelOf(b.torrent(first)); got != "tv" {
		t.Errorf("the rule gave its release the label %q", got)
	}
	b.has("/watch", "shows: feed ", ": new show 1080p, label tv, each episode once\n    added 1 release, the last ")
	b.has("/del "+strings.ToLower(first.hash), "Deleted: New.Show")
	if strings.Contains(b.logs.String(), "SECRETKEY") {
		t.Error("the feed's key is in the log")
	}
}

// A realBench is the bot over a real rTorrent, and a fake Telegram.
type realBench struct {
	t        *testing.T
	ctx      context.Context
	app      *application
	telegram *fakeTelegram
	rt       *rtapi.Rtorrent
	root     string // rTorrent's download directory
	watcher  *watcher
	logs     *bytes.Buffer
	last     sentMessage // the last message sent, whose buttons press presses
}

func newRealBench(t *testing.T, address string) *realBench {
	t.Helper()
	client, err := rtapi.NewClient(address)
	if err != nil {
		t.Fatal(err)
	}
	logs := new(bytes.Buffer)
	telegramFake := &fakeTelegram{sent: make(chan sentMessage, 100)}
	b := &realBench{t: t, ctx: context.Background(), telegram: telegramFake, rt: client, watcher: &watcher{}, logs: logs}
	root, why, pending := chooseDataRoot(b.ctx, config{rtorrentAddress: address}, client)
	if root == "" || pending {
		t.Fatalf("no data root: %s", why.text)
	}
	b.root = root
	b.app = &application{
		bot: newTestBot(t, telegramFake, "123:SECRET"), httpClient: telegramFake, rtorrent: client,
		logger: log.New(logs, "", 0), token: "123:SECRET", masters: principals{ids: map[int64]struct{}{master: {}}},
		noLive: true, state: &state{path: filepath.Join(t.TempDir(), "state.json")}, lowDisk: 1, stallAfter: time.Hour,
		addTimeout: 20 * time.Second, addPollInterval: 100 * time.Millisecond,
	}
	b.app.setDataRoot(root, why)
	subscribe(t, b.app, 111, eventCompleted, eventErrors, eventStalled, eventDisk, eventRtorrent)
	b.app.checkEvents(b.ctx, b.watcher, time.Now())
	t.Cleanup(func() {
		b.app.wg.Wait()
		if t.Failed() {
			t.Logf("the bot's log:\n%s", logs)
		}
	})
	return b
}

// say sends the bot a message, and returns what it answers.
func (b *realBench) say(text string) string {
	b.t.Helper()
	command(b.app, text)
	b.app.wg.Wait()
	return b.answered()
}

// answered returns the messages sent since the last look.
func (b *realBench) answered() string {
	var texts []string
	for {
		select {
		case message := <-b.telegram.sent:
			b.last = message
			texts = append(texts, message.text)
		default:
			return strings.Join(texts, "\n")
		}
	}
}

// has fails unless the bot's answer to text contains each of wants.
func (b *realBench) has(text string, wants ...string) {
	b.t.Helper()
	got := b.say(text)
	for _, want := range wants {
		if !strings.Contains(got, want) {
			b.t.Errorf("%s: got %q\nwant %q in it", text, got, want)
		}
	}
}

// upload sends the bot a .torrent file, and returns what it answers.
func (b *realBench) upload(torrent *swarmTorrent, caption string) string {
	b.t.Helper()
	b.telegram.mu.Lock()
	b.telegram.file = torrent.metainfo
	b.telegram.mu.Unlock()
	b.app.handle(b.ctx, &models.Update{Message: &models.Message{
		From: &models.User{ID: master}, Chat: models.Chat{ID: 111, Type: models.ChatTypePrivate}, Caption: caption,
		Document: &models.Document{FileID: "file", FileName: "x.torrent", FileSize: int64(len(torrent.metainfo))},
	}})
	b.app.wg.Wait()
	return b.answered()
}

// press presses a button of the last message.
func (b *realBench) press(data string) {
	b.t.Helper()
	press(b.app, master, b.last.messageID, data)
	if answer := lastAnswer(b.t, b.telegram); answer.alert {
		b.t.Errorf("pressing %s: %s", data, answer.text)
	}
}

// moves asks the bot to move torrents, checks its question, says yes, and
// checks what it says came of it.
func (b *realBench) moves(arguments, question, outcome string) {
	b.t.Helper()
	b.has("/move "+arguments, question)
	b.press("mv:go")
	b.app.wg.Wait()
	if got := lastEdit(b.t, b.telegram).text; got != outcome {
		b.t.Errorf("/move %s: got %q\nwant %q", arguments, got, outcome)
	}
}

// scrubs has the bot read a torrent's data, and fails unless what it says then
// begins with want.
func (b *realBench) scrubs(want string, torrent *swarmTorrent) {
	b.t.Helper()
	b.has("/scrub "+torrent.hash, "🧽 Reading "+torrent.name)
	b.last = lastEdit(b.t, b.telegram)
	if !strings.HasPrefix(b.last.text, want) {
		b.t.Errorf("/scrub: got %q\nwant %q", b.last.text, want)
	}
}

// spoil changes a byte of a file, and nothing that shows it did.
func spoil(t *testing.T, path string, at int64) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	one := make([]byte, 1)
	if _, err := file.ReadAt(one, at); err != nil {
		t.Fatal(err)
	}
	one[0] ^= 1
	if _, err := file.WriteAt(one, at); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// seedsFrom fails unless rTorrent seeds a torrent from a folder inside its
// download directory, with all of its data there.
func (b *realBench) seedsFrom(torrent *swarmTorrent, folder string) {
	b.t.Helper()
	if now := b.torrent(torrent); now.State != rtapi.Seeding || now.Completed != torrent.size() || now.Path != filepath.Join(b.root, folder, torrent.name) {
		b.t.Errorf("rTorrent does not seed it from %s: %+v", folder, *now)
	}
	for i, file := range torrent.files {
		if got := contentOf(b.t, filepath.Join(b.root, folder, torrent.name, file.path)); !bytes.Equal(got, torrent.data[i]) {
			b.t.Errorf("%s has %d bytes in %s, other than its %d", filepath.Join(torrent.name, file.path), len(got), folder, file.size)
		}
	}
}

// wait waits for something rTorrent does by itself.
func (b *realBench) wait(what string, done func() bool) {
	b.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			torrents, err := b.rt.List(rtapi.ListOptions{Trackers: true})
			b.t.Logf("%v", err)
			for _, torrent := range torrents {
				b.t.Logf("%+v", *torrent)
			}
			b.t.Fatalf("waited a minute for %s", what)
		}
	}
}

// torrent returns what rTorrent says of a torrent now.
func (b *realBench) torrent(of *swarmTorrent) *rtapi.Torrent {
	b.t.Helper()
	torrent, err := b.rt.GetTorrent(of.hash)
	if err != nil {
		b.t.Fatalf("%s: %v", of.name, err)
	}
	return torrent
}

// call has rTorrent run a command that rtapi has no method for, over SCGI, and
// returns its answer. The first argument is what the command is about.
func (b *realBench) call(command string, arguments ...string) string {
	b.t.Helper()
	body := `<?xml version="1.0"?><methodCall><methodName>` + command + `</methodName><params>`
	for _, argument := range arguments {
		body += `<param><value><string>` + argument + `</string></value></param>`
	}
	body += `</params></methodCall>`
	header := "CONTENT_LENGTH\x00" + strconv.Itoa(len(body)) + "\x00SCGI\x001\x00"
	conn, err := net.Dial("unix", os.Getenv("RTELEGRAM_TEST_RTORRENT"))
	if err != nil {
		b.t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "%d:%s,%s", len(header), header, body)
	answer, err := io.ReadAll(conn)
	if err != nil || !bytes.Contains(answer, []byte("<methodResponse>")) || bytes.Contains(answer, []byte("<fault>")) {
		b.t.Fatalf("%s: %q, %v", command, answer, err)
	}
	return string(answer)
}

// announced waits until a torrent's tracker has answered it since it started,
// before which rTorrent does not tell a tracker that a torrent stops.
func (b *realBench) announced(torrent *swarmTorrent) {
	b.t.Helper()
	b.wait("the tracker to answer "+torrent.name, func() bool {
		answer := b.call("t.success_counter", torrent.hash+":t0")
		return !strings.Contains(answer, ">0</i8>") && !strings.Contains(answer, ">0</i4>")
	})
}

// checkup asks /doctor, which has to find so many things to look at, besides an
// rTorrent that has known faults, and to say what says has.
func (b *realBench) checkup(things int, says ...string) {
	b.t.Helper()
	version, err := b.rt.GetVersion()
	if err != nil {
		b.t.Fatal(err)
	}
	if faults := knownFaults(version); faults != "" {
		things++
		says = append(says, "⚠️ "+faults)
	}
	first := "🩺 Everything looks fine."
	if things > 0 {
		first = "🩺 " + plural(things, "thing") + " to look at:"
	}
	b.has("/doctor", append([]string{first}, says...)...)
}

func (b *realBench) loaded(torrent *swarmTorrent) bool {
	b.t.Helper()
	hashes, err := b.rt.Hashes()
	if err != nil {
		b.t.Fatal(err)
	}
	return slices.Contains(hashes, torrent.hash)
}

// tells checks for events, and fails unless the bot tells of just one, with
// each of wants.
func (b *realBench) tells(what string, wants ...string) {
	b.t.Helper()
	b.app.checkEvents(b.ctx, b.watcher, time.Now())
	got := b.answered()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			b.t.Errorf("of %s, the bot told %q\nwant %q in it", what, got, want)
		}
	}
}

// quiet checks for events, and fails if there is any.
func (b *realBench) quiet(when string) {
	b.t.Helper()
	b.app.checkEvents(b.ctx, b.watcher, time.Now())
	if got := b.answered(); got != "" {
		b.t.Errorf("%s, the bot told %q", when, got)
	}
}

// drainEvents checks for events, whatever they are.
func (b *realBench) drainEvents() {
	b.app.checkEvents(b.ctx, b.watcher, time.Now())
	b.t.Logf("told %q", b.answered())
}

// sameAsEverything checks that searches, which have rTorrent choose and
// describe no more than they need, find what they would among everything.
func (b *realBench) sameAsEverything() {
	b.t.Helper()
	all, err := b.rt.List(rtapi.ListOptions{Trackers: true})
	if err != nil {
		b.t.Fatal(err)
	}
	for state := range torrentStates {
		b.sameSearch(all, "is:"+state)
		b.sameSearch(all, "-is:"+state)
	}
	for _, query := range []string{
		"film", "-film", `"some show"|film`, "label:movies", "label:-", "tracker:127.0.0.1", "-tracker:127.0.0.1", "folder:movies", "message:registered",
		"ratio>=1", "size>30K", "left>0", "uploaded>0", "upspeed>0", "downspeed>0", "age<1d", "seeded<1d", "is:error|active", "is:stopped|error",
		"sort:name", "sort:-size", "sort:age limit:2", "sort:-ratio", "is:private sort:-upload",
	} {
		b.sameSearch(all, query)
	}
}

func (b *realBench) sameSearch(all rtapi.Torrents, query string) {
	b.t.Helper()
	filter, err := parseFilter(query)
	if err != nil {
		b.t.Errorf("%s: %v", query, err)
		return
	}
	want := shortNames(filter.apply(slices.Clone(all), time.Now()))
	found, _, err := b.app.listTorrents(b.ctx, 111, listSpec{kind: "search", query: query}, 0)
	if got := shortNames(found); err != nil || got != want {
		b.t.Errorf("a search for %s found %q, %v, want %q", query, got, err, want)
	}
	// What is typed after the bot's name finds the same, in an order of its own.
	var names []string
	for _, result := range typed(b.t, b.app, b.telegram, "sender", query, "").results {
		names = append(names, result.Title)
	}
	slices.Sort(names)
	for _, torrent := range found {
		if at, ok := slices.BinarySearch(names, torrent.Name); ok {
			names = slices.Delete(names, at, at+1)
		} else {
			b.t.Errorf("typing %s does not find %s", query, torrent.Name)
		}
	}
	if len(names) > 0 {
		b.t.Errorf("typing %s finds %q as well", query, names)
	}
}

// counted counts traffic, and fails unless it is what was transferred since
// the first count. A peer may send a block or two twice.
func (b *realBench) counted(when string, up, down uint64) {
	b.t.Helper()
	const slack = 64 << 10
	usage, err := b.app.countTraffic(b.ctx, time.Now())
	if err != nil || usage.Up < up || usage.Up > up+slack || usage.Down < down || usage.Down > down+slack {
		b.t.Errorf("%s, counted %+v, %v, want %d up and %d down", when, usage, err, up, down)
	}
}

// restart stops rTorrent and starts it again, and checks what the bot says
// meanwhile, and that the torrents, their dates, and the traffic counted are
// as before.
func (b *realBench) restart(torrents ...*swarmTorrent) {
	b.t.Helper()
	script := os.Getenv("RTELEGRAM_TEST_CONTROL")
	if script == "" {
		b.t.Log("rTorrent is not restarted: RTELEGRAM_TEST_CONTROL is not set")
		return
	}
	control := func(action string) {
		b.t.Helper()
		if output, err := exec.Command("bash", script, action).CombinedOutput(); err != nil {
			b.t.Fatalf("%s rTorrent: %v\n%s", action, err, output)
		}
	}
	b.drainEvents()
	usage, err := b.app.countTraffic(b.ctx, time.Now())
	if err != nil {
		b.t.Fatal(err)
	}
	before := make([]*rtapi.Torrent, len(torrents))
	for i, torrent := range torrents {
		before[i] = b.torrent(torrent)
	}

	control("stop")
	now := time.Now()
	b.app.checkEvents(b.ctx, b.watcher, now)
	b.app.checkEvents(b.ctx, b.watcher, now.Add(downAfter))
	if got := b.answered(); !strings.HasPrefix(got, "🔴 rTorrent is not answering: ") || strings.Contains(got, "\n") {
		b.t.Errorf("while rTorrent is stopped, the bot told %q", got)
	} else {
		b.t.Log(got)
	}
	b.has("/list", "list: rTorrent is not answering")
	b.has("/status", "🔴 rTorrent is not answering: ")

	control("start")
	b.wait("the torrents after the restart", func() bool {
		hashes, err := b.rt.Hashes()
		return err == nil && len(hashes) == len(before)
	})
	b.app.checkEvents(b.ctx, b.watcher, now.Add(2*downAfter))
	if got := b.answered(); got != "🟢 rTorrent is answering again, after 2m. It restarted." {
		b.t.Errorf("after the restart, the bot told %q", got)
	}
	b.wait("the torrents that run to be opened", func() bool {
		return !slices.ContainsFunc(torrents, func(torrent *swarmTorrent) bool { now := b.torrent(torrent); return now.Active && now.Path == "" })
	})
	for i, torrent := range torrents {
		now := b.torrent(torrent)
		if !before[i].Active {
			before[i].Path = "" // it is not opened
		}
		if was := before[i]; now.Started != was.Started || now.Finished != was.Finished || now.UpTotal != was.UpTotal || now.Label != was.Label || now.Path != was.Path {
			b.t.Errorf("after the restart, %+v\nwas %+v", *now, *was)
		}
	}
	b.counted("after the restart", usage.Up, usage.Down)
}

// onDisk lists the files beneath folder in rTorrent's download directory.
func (b *realBench) onDisk(folder string) []string {
	var files []string
	filepath.WalkDir(filepath.Join(b.root, folder), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			relative, _ := filepath.Rel(b.root, path)
			files = append(files, filepath.ToSlash(relative))
		}
		return nil
	})
	return files
}

func contentOf(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	}
	return content
}

// A swarm is a tracker, and a peer that has every torrent's data.
type swarm struct {
	mu       sync.Mutex
	torrents map[string]*swarmTorrent // by info-hash, as bytes
	feed     []*swarmTorrent          // what the tracker's feed lists
	events   []string                 // what rTorrent did, for when the test fails
	closed   map[string]string        // what the tracker says to all at an address, instead of an answer
	tracker  *httptest.Server
	second   *httptest.Server // the same tracker at another address
	home     string           // the tracker's address in new torrents
	peer     net.Listener
}

// shut has the tracker refuse every torrent at one of its addresses, or none any
// more, without a reason.
func (s *swarm) shut(address, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed[strings.TrimPrefix(address, "http://")] = reason
}

// note keeps what rTorrent did.
func (s *swarm) note(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, time.Now().Format("15:04:05.000 ")+fmt.Sprintf(format, args...))
}

// A testFile is a file of a torrent: its path in the torrent's folder, or ""
// for a torrent that is one file, and its size.
type testFile struct {
	path string
	size int
}

type swarmTorrent struct {
	name     string
	hash     string // in hexadecimal
	info     [20]byte
	metainfo []byte
	files    []testFile
	data     [][]byte // of each file
	pieces   int

	mu       sync.Mutex
	refusal  string        // what the tracker says, when it refuses the torrent
	asked    bool          // whether rTorrent asked the peer for data
	stops    int           // how often the tracker heard that it stopped
	gate     chan struct{} // the peer sends data once this is closed
	released sync.Once
}

const testPieceLength = 16 << 10

func newSwarm(t *testing.T) *swarm {
	t.Helper()
	host := cmp.Or(os.Getenv("RTELEGRAM_TEST_PEER"), "127.0.0.1")
	peer, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	s := &swarm{torrents: make(map[string]*swarmTorrent), closed: make(map[string]string), peer: peer}
	tracker := http.NewServeMux()
	tracker.HandleFunc("/announce", s.announce)
	tracker.HandleFunc("/rss", s.list)
	tracker.HandleFunc("/get/{hash}", s.give)
	s.tracker, s.second = httptest.NewServer(tracker), httptest.NewUnstartedServer(tracker)
	s.home = s.tracker.URL
	s.second.Listener.Close()
	if s.second.Listener, err = net.Listen("tcp4", "127.0.0.2:0"); err != nil {
		t.Fatal(err)
	}
	s.second.Start()
	go func() {
		for {
			conn, err := peer.Accept()
			if err != nil {
				return
			}
			go s.seed(conn, nil)
		}
	}()
	t.Cleanup(func() {
		peer.Close()
		s.mu.Lock()
		for _, torrent := range s.torrents {
			torrent.release()
		}
		if t.Failed() {
			t.Logf("what the tracker and the peer saw:\n%s", strings.Join(s.events, "\n"))
		}
		s.mu.Unlock()
		s.tracker.Close()
		s.second.Close()
	})
	return s
}

// announce answers rTorrent's announces, as a tracker does.
func (s *swarm) announce(w http.ResponseWriter, request *http.Request) {
	s.mu.Lock()
	torrent, closed := s.torrents[request.URL.Query().Get("info_hash")], s.closed[request.Host]
	s.mu.Unlock()
	if torrent == nil {
		s.note("announce of an unknown torrent: %s", request.URL)
		http.Error(w, "no such torrent", http.StatusNotFound)
		return
	}
	s.note("announce of %s at %s: %s, port %s, left %s, from %s", torrent.name, request.Host, cmp.Or(request.URL.Query().Get("event"), "an update"),
		request.URL.Query().Get("port"), request.URL.Query().Get("left"), request.RemoteAddr)
	torrent.mu.Lock()
	refusal := cmp.Or(closed, torrent.refusal)
	if request.URL.Query().Get("event") == "stopped" {
		torrent.stops++
	}
	torrent.mu.Unlock()
	if refusal != "" {
		fmt.Fprintf(w, "d14:failure reason%d:%se", len(refusal), refusal)
		return
	}
	address := s.peer.Addr().(*net.TCPAddr)
	peers := binary.BigEndian.AppendUint16(address.IP.To4(), uint16(address.Port))
	fmt.Fprintf(w, "d8:intervali1800e5:peers6:%se", peers)
}

// publish has the tracker's feed list torrents.
func (s *swarm) publish(torrents ...*swarmTorrent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.feed = torrents
}

// list answers with the tracker's feed.
func (s *swarm) list(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?><rss version="2.0"><channel><title>Tracker</title>`)
	for _, torrent := range s.feed {
		fmt.Fprintf(w, `<item><title>%s</title><link>/details/%s</link><guid>%[2]s</guid><enclosure url="/get/%[2]s?passkey=SECRETKEY" length="%[3]d" type="application/x-bittorrent"/></item>`,
			torrent.name, torrent.hash, len(torrent.metainfo))
	}
	fmt.Fprint(w, `</channel></rss>`)
}

// give answers with a .torrent file.
func (s *swarm) give(w http.ResponseWriter, request *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, torrent := range s.torrents {
		if torrent.hash == request.PathValue("hash") {
			w.Write(torrent.metainfo)
			return
		}
	}
	http.NotFound(w, request)
}

// torrent makes a torrent of files with random data.
func (s *swarm) torrent(t *testing.T, name string, private bool, files ...testFile) *swarmTorrent {
	t.Helper()
	data := make([][]byte, len(files))
	source := rand.New(rand.NewPCG(uint64(len(name)), 1))
	for i, file := range files {
		data[i] = make([]byte, file.size)
		for j := range data[i] {
			data[i][j] = byte(source.Uint32())
		}
	}
	return s.torrentOf(t, name, private, files, data)
}

func (s *swarm) torrentOf(t *testing.T, name string, private bool, files []testFile, data [][]byte) *swarmTorrent {
	t.Helper()
	metainfo, sum := describe(s.home+"/announce", name, private, testPieceLength, files, data)
	torrent := &swarmTorrent{
		name: name, files: files, data: data, info: sum, hash: strings.ToUpper(hex.EncodeToString(sum[:])),
		metainfo: metainfo, gate: make(chan struct{}),
	}
	torrent.pieces = (int(torrent.size()) + testPieceLength - 1) / testPieceLength
	s.mu.Lock()
	defer s.mu.Unlock()
	s.torrents[string(sum[:])] = torrent
	return torrent
}

// describe returns the .torrent file of a torrent, and the hash of its info
// dictionary. A file in a folder .pad is padding.
func describe(tracker, name string, private bool, pieceLength int, files []testFile, data [][]byte) (metainfo []byte, hash [sha1.Size]byte) {
	var pieces []byte
	for piece := range slices.Chunk(bytes.Join(data, nil), pieceLength) {
		sum := sha1.Sum(piece)
		pieces = append(pieces, sum[:]...)
	}
	text := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	var info strings.Builder
	info.WriteString("d")
	if files[0].path == "" {
		fmt.Fprintf(&info, "6:lengthi%de", files[0].size)
	} else {
		info.WriteString("5:filesl")
		for _, file := range files {
			info.WriteString("d")
			if strings.HasPrefix(file.path, ".pad/") {
				info.WriteString("4:attr1:p")
			}
			fmt.Fprintf(&info, "6:lengthi%de4:pathl", file.size)
			for part := range strings.SplitSeq(file.path, "/") {
				info.WriteString(text(part))
			}
			info.WriteString("ee")
		}
		info.WriteString("e")
	}
	fmt.Fprintf(&info, "4:name%s12:piece lengthi%de6:pieces%s", text(name), pieceLength, text(string(pieces)))
	if private {
		info.WriteString("7:privatei1e")
	}
	info.WriteString("e")
	return []byte("d8:announce" + text(tracker) + "4:info" + info.String() + "e"), sha1.Sum([]byte(info.String()))
}

func (s *swarmTorrent) size() uint64 {
	total := 0
	for _, file := range s.files {
		total += file.size
	}
	return uint64(total)
}

// write writes the torrent's files beneath dir.
func (s *swarmTorrent) write(t *testing.T, dir string) {
	t.Helper()
	for i, file := range s.files {
		path := filepath.Join(dir, s.name, filepath.FromSlash(file.path))
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, s.data[i], 0o666); err != nil {
			t.Fatal(err)
		}
	}
}

// refuse has the tracker refuse the torrent.
func (s *swarmTorrent) refuse(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusal = reason
}

// requested reports whether rTorrent asked the peer for the torrent's data,
// which the peer sends only once release is called.
func (s *swarmTorrent) requested() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked
}

// stopped is how often the tracker heard that the torrent stopped.
func (s *swarmTorrent) stopped() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stops
}

func (s *swarmTorrent) release() { s.released.Do(func() { close(s.gate) }) }

// The messages of the peer protocol used here.
const (
	peerUnchoke    = 1
	peerInterested = 2
	peerBitfield   = 5
	peerRequest    = 6
	peerPiece      = 7
)

func handshake(info [20]byte, id string) []byte {
	return slices.Concat([]byte("\x13BitTorrent protocol"), make([]byte, 8), info[:], []byte(id))
}

func peerMessage(kind byte, payload []byte) []byte {
	return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(len(payload)+1)), []byte{kind}, payload)
}

// nextPeerMessage reads a message, and skips those that keep the connection
// alive.
func nextPeerMessage(conn io.Reader) (kind byte, payload []byte, err error) {
	for {
		var length uint32
		if err := binary.Read(conn, binary.BigEndian, &length); err != nil {
			return 0, nil, err
		}
		if length == 0 {
			continue
		}
		if length > 1<<20 {
			return 0, nil, fmt.Errorf("a message of %d bytes", length)
		}
		message := make([]byte, length)
		_, err := io.ReadFull(conn, message)
		return message[0], message[1:], err
	}
}

// offer connects to rTorrent, to give it the data of a torrent. rTorrent itself
// does not connect to a peer again that it met in the last ten minutes.
func (s *swarm) offer(t *testing.T, torrent *swarmTorrent, address string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", address, 10*time.Second)
	if err != nil {
		t.Fatalf("connecting to rTorrent: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	go s.seed(conn, torrent)
}

// seed gives rTorrent the data of a torrent: that which it asks for, when it
// connected, and that which is offered.
func (s *swarm) seed(conn net.Conn, offered *swarmTorrent) {
	defer conn.Close()
	greet := func(torrent *swarmTorrent) { conn.Write(handshake(torrent.info, "-TS0001-seederseeder")) }
	if offered != nil {
		greet(offered)
	}
	hello := make([]byte, 68)
	if n, err := io.ReadFull(conn, hello); err != nil {
		s.note("a connection that ends after %d bytes: %v", n, err)
		return
	}
	s.mu.Lock()
	torrent := s.torrents[string(hello[28:48])]
	s.mu.Unlock()
	if torrent == nil {
		s.note("a handshake that names no torrent: %q", hello)
		return
	}
	s.note("a peer connection for %s", torrent.name)
	if offered == nil {
		greet(torrent)
	}
	conn.Write(peerMessage(peerBitfield, torrent.bitfield()))
	all := bytes.Join(torrent.data, nil)
	for {
		kind, payload, err := nextPeerMessage(conn)
		if err != nil {
			s.note("the peer connection for %s ends: %v", torrent.name, err)
			return
		}
		switch {
		case kind == peerInterested:
			conn.Write(peerMessage(peerUnchoke, nil))
		case kind == peerRequest && len(payload) == 12:
			torrent.mu.Lock()
			torrent.asked = true
			torrent.mu.Unlock()
			<-torrent.gate
			begin := binary.BigEndian.Uint32(payload)*testPieceLength + binary.BigEndian.Uint32(payload[4:])
			length := binary.BigEndian.Uint32(payload[8:])
			if uint64(begin)+uint64(length) > uint64(len(all)) {
				return
			}
			conn.Write(peerMessage(peerPiece, slices.Concat(payload[:8], all[begin:begin+length])))
		}
	}
}

// bitfield says that a peer has every piece.
func (s *swarmTorrent) bitfield() []byte {
	field := make([]byte, (s.pieces+7)/8)
	for i := range s.pieces {
		field[i/8] |= 0x80 >> (i % 8)
	}
	return field
}

// leech connects to rTorrent, downloads the torrent's data from it, and stays
// connected until the test ends.
func (s *swarmTorrent) leech(t *testing.T, address string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", address, 10*time.Second)
	if err != nil {
		t.Fatalf("connecting to rTorrent: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(time.Minute))
	conn.Write(handshake(s.info, "-TL0001-leecherleech"))
	hello := make([]byte, 68)
	if _, err := io.ReadFull(conn, hello); err != nil || !bytes.Equal(hello[28:48], s.info[:]) {
		t.Fatalf("rTorrent's handshake: %q, %v", hello, err)
	}
	conn.Write(peerMessage(peerInterested, nil))
	all := bytes.Join(s.data, nil)
	got := make([]byte, len(all))
	for unchoked := false; !unchoked; {
		kind, _, err := nextPeerMessage(conn)
		if err != nil {
			t.Fatalf("waiting for rTorrent to unchoke: %v", err)
		}
		unchoked = kind == peerUnchoke
	}
	for begin := 0; begin < len(all); begin += testPieceLength {
		request := binary.BigEndian.AppendUint32(nil, uint32(begin/testPieceLength))
		request = binary.BigEndian.AppendUint32(request, 0)
		request = binary.BigEndian.AppendUint32(request, uint32(min(testPieceLength, len(all)-begin)))
		conn.Write(peerMessage(peerRequest, request))
		for {
			kind, payload, err := nextPeerMessage(conn)
			if err != nil {
				t.Fatalf("downloading from rTorrent: %v", err)
			}
			if kind == peerPiece && len(payload) > 8 {
				at := binary.BigEndian.Uint32(payload)*testPieceLength + binary.BigEndian.Uint32(payload[4:])
				copy(got[at:], payload[8:])
				break
			}
		}
	}
	if !bytes.Equal(got, all) {
		t.Error("rTorrent uploaded something else")
	}
	conn.SetDeadline(time.Time{})
}
