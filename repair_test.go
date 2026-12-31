package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

// repairs has the bot look how far repairs are, and returns what it says.
func (b *dataBench) repairs() []sentMessage {
	b.app.checkRepairs(context.Background())
	return b.said()
}

// checked has rTorrent be done checking a torrent, of which it found that many
// bytes wrong. It has stopped it then.
func (b *dataBench) checked(name string, wrong uint64) {
	b.rtorrent.set(func(f *fakeRtorrent) {
		torrent := b.torrent(name)
		torrent.Completed = torrent.Size - wrong
		if torrent.State = rtapi.Seeding; wrong > 0 {
			torrent.State = rtapi.Stopped
		}
		f.runOf(torrent).started = wrong == 0
	})
}

// finished has rTorrent have downloaded all of a torrent.
func (b *dataBench) finished(name string) {
	b.rtorrent.set(func(f *fakeRtorrent) {
		torrent := b.torrent(name)
		torrent.State, torrent.Completed = rtapi.Seeding, torrent.Size
	})
}

// damaged loads a film with damaged data, and returns the message that says so,
// after the bot has read it, and its torrent.
func (b *dataBench) damaged() (sentMessage, *rtapi.Torrent) {
	b.t.Helper()
	b.films(1, 40)
	b.damage("film0.mkv", 12)
	command(b.app, "scrub every 9d")
	said := b.said()
	if len(said) != 3 || !hasButton(said[1].buttons, "🔧 Repair") {
		b.t.Fatalf("of damage it says %+v", said)
	}
	return said[1], b.torrent("film0.mkv")
}

func TestRepair(t *testing.T) {
	b := newDataBench(t)
	message, film := b.damaged()
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	if answer := lastAnswer(t, b.telegram); !answer.alert || answer.text != "rTorrent checks it now, and then downloads again what is wrong. You will hear how that goes." {
		t.Fatalf("a press says %+v", answer)
	}
	if checks := b.rtorrent.called("d.check_hash"); len(checks) != 1 || checks[0][0] != film.Hash {
		t.Fatalf("rTorrent was told to check %v", checks)
	}
	b.rtorrent.set(func(*fakeRtorrent) { film.State = rtapi.Hashing })
	if said := b.repairs(); said != nil {
		t.Fatalf("while it is checked: %+v", said)
	}
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	if answer := lastAnswer(t, b.telegram); answer.text != "It is being repaired." || b.rtorrent.countCalls("d.check_hash") != 1 {
		t.Errorf("another press says %+v", answer)
	}
	command(b.app, "scrub")
	if screen := b.says(); !strings.Contains(screen.text, "\n• film0.mkv: 1 of 4 pieces is wrong (being repaired)\n") || hasButton(screen.buttons, "🔧 Repair film0.mkv") {
		t.Errorf("shown: %q %v", screen.text, buttonTexts(screen.buttons))
	}

	b.checked("film0.mkv", 10)
	if said := b.repairs(); len(said) != 1 || said[0].text != "🔧 10 B of film0.mkv is wrong or missing, and rTorrent downloads it again." || said[0].chatID != 111 || film.State != rtapi.Leeching {
		t.Fatalf("once it is checked: %+v, and it is %s", said, film.State)
	}
	// What a restart of the bot does not interrupt.
	b.app = restarted(t, b.app)
	b.app.now = func() time.Time { return b.at }
	if said := b.repairs(); said != nil || b.rtorrent.countCalls("d.start") != 1 {
		t.Fatalf("while it downloads: %+v", said)
	}
	b.damage("film0.mkv", 12) // which rTorrent rights
	b.finished("film0.mkv")
	stops := b.rtorrent.countCalls("d.stop") // which starting it took
	// rTorrent goes down just before the bot reads it again.
	transport := b.app.rtorrent.HTTPClient.Transport
	b.app.rtorrent.HTTPClient.Transport = roundTripper(func(request *http.Request) (*http.Response, error) {
		body, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		if content, err := io.ReadAll(body); err != nil || strings.Contains(string(content), "f.multicall") {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}
		return transport.RoundTrip(request)
	})
	if said := b.repairs(); said != nil || b.known()["film0.mkv"].Repair != repairDownloads {
		t.Errorf("when rTorrent goes down: %+v, known %+v", said, b.known())
	}
	b.app.rtorrent.HTTPClient.Transport = transport
	if said := b.repairs(); len(said) != 1 || said[0].text != "✅ Repaired: film0.mkv\nAll 4 pieces are right" || said[0].buttons != nil || film.State != rtapi.Seeding {
		t.Fatalf("in the end: %+v", said)
	}
	if known := b.known(); len(known) != 0 {
		t.Errorf("known: %+v", known)
	}
	if said := b.repairs(); said != nil || b.rtorrent.countCalls("d.stop") != stops {
		t.Errorf("afterwards: %+v", said)
	}
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	if answer := lastAnswer(t, b.telegram); answer.text != "Its data was right when it was last read, or it was not read at all. /scrub HASH reads it now." {
		t.Errorf("a press afterwards says %+v", answer)
	}
}

// What rTorrent says once it has checked a torrent for its repair is no news,
// but any other error is, and so is the same one without a repair.
func TestErrorsOfRepairs(t *testing.T) {
	b := newDataBench(t)
	message, film := b.damaged()
	subscribe(t, b.app, 111, eventErrors)
	w := &watcher{}
	look := func() []sentMessage {
		b.app.checkEvents(context.Background(), w, b.at)
		return b.said()
	}
	fails := func(text string) {
		b.rtorrent.set(func(f *fakeRtorrent) {
			film.State, film.Message, film.Completed = rtapi.Error, text, 30
			f.runOf(film).idle = true
		})
	}
	look()
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	fails(missingData + ", but hash check returned unfinished chunks.")
	if said := look(); said != nil {
		t.Errorf("once it is checked: %+v", said)
	}
	fails("Low diskspace.")
	if said := look(); len(said) != 1 || !strings.HasPrefix(said[0].text, "⚠️ Error: film0.mkv\n") {
		t.Errorf("of another error: %+v", said)
	}
	b.app.state.change(func(data *stateData) { data.Damaged = nil })
	b.rtorrent.set(func(*fakeRtorrent) { film.State, film.Message = rtapi.Leeching, "" })
	look()
	fails(missingData + ", but hash check returned unfinished chunks.")
	if said := look(); len(said) != 1 || !strings.HasPrefix(said[0].text, "⚠️ Error: film0.mkv\n") {
		t.Errorf("without a repair: %+v", said)
	}
}

// Without repairs, rTorrent is not asked.
func TestRepairsAskNothingWithoutAny(t *testing.T) {
	b := newDataBench(t)
	b.damaged()
	requests := len(b.rtorrent.requests)
	if said := b.repairs(); said != nil || len(b.rtorrent.requests) != requests {
		t.Errorf("without a repair, it made %d requests and said %+v", len(b.rtorrent.requests)-requests, said)
	}
}

// A torrent that did not run does not, once it is repaired.
func TestRepairOfAStoppedTorrent(t *testing.T) {
	b := newDataBench(t)
	message, film := b.damaged()
	b.rtorrent.set(func(*fakeRtorrent) { film.State = rtapi.Complete })
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	b.checked("film0.mkv", 10)
	b.repairs()
	b.damage("film0.mkv", 12)
	b.finished("film0.mkv")
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.stop": true} })
	if said := b.repairs(); said != nil || film.State != rtapi.Seeding {
		t.Errorf("when it cannot be stopped: %+v", said)
	}
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = nil })
	if said := b.repairs(); len(said) != 1 || said[0].text != "✅ Repaired: film0.mkv\nAll 4 pieces are right" || film.State != rtapi.Complete {
		t.Errorf("in the end: %+v, and it is %s", said, film.State)
	}

	// One that is still stopped is left alone.
	b.damage("film0.mkv", 12)
	command(b.app, "scrub "+film.Hash)
	b.said()
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	b.damage("film0.mkv", 12)
	stops := b.rtorrent.countCalls("d.stop")
	if said := b.repairs(); len(said) != 1 || !strings.HasPrefix(said[0].text, "✅ Nothing is wrong with film0.mkv any more: ") || b.rtorrent.countCalls("d.stop") != stops {
		t.Errorf("of one that rTorrent finds nothing wrong with: %+v", said)
	}
}

// A torrent that rTorrent was checking when its repair was asked for runs on.
func TestRepairOfATorrentBeingChecked(t *testing.T) {
	b := newDataBench(t)
	message, film := b.damaged()
	b.rtorrent.set(func(*fakeRtorrent) { film.State = rtapi.Hashing })
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	b.checked("film0.mkv", 10)
	b.repairs()
	b.damage("film0.mkv", 12)
	b.finished("film0.mkv")
	if said := b.repairs(); len(said) != 1 || said[0].text != "✅ Repaired: film0.mkv\nAll 4 pieces are right" || film.State != rtapi.Seeding {
		t.Errorf("in the end: %+v, and it is %s", said, film.State)
	}
}

// rTorrent may find nothing wrong, as when it was restarted before it was done.
// The bot does not take its word for it.
func TestRepairThatChangedNothing(t *testing.T) {
	b := newDataBench(t)
	message, film := b.damaged()
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	said := b.repairs()
	if len(said) != 1 || said[0].text != "🩹 Still damaged after its repair: film0.mkv\n1 of 4 pieces is wrong\n\n"+repairAdvice ||
		!slices.Equal(buttonTexts(said[0].buttons), []string{"🔧 Repair=sf:" + film.Hash, "ℹ️ Details=t:" + film.Hash}) {
		t.Fatalf("it says %+v", said)
	}
	if known := b.known(); !reflect.DeepEqual(known, map[string]damage{"film0.mkv": {Name: "film0.mkv", What: "1 of 4 pieces is wrong", Told: true, ChatID: 111}}) {
		t.Errorf("known: %+v", known)
	}
	if said := b.repairs(); said != nil {
		t.Errorf("afterwards: %+v", said)
	}
	// It can be repaired again, from that message, and is right then.
	press(b.app, master, said[0].messageID, "sf:"+film.Hash)
	b.damage("film0.mkv", 12)
	if said := b.repairs(); len(said) != 1 || said[0].text != "✅ Nothing is wrong with film0.mkv any more: rTorrent checked it, and rtelegram read it again. "+
		"If nobody changed its files, bad memory, a cable, or a failing disk may be behind that." || len(b.known()) != 0 {
		t.Errorf("once nothing is wrong: %+v, known %+v", said, b.known())
	}

	// The disk fails to give back what was written to it.
	b.damage("film0.mkv", 12)
	command(b.app, "scrub "+film.Hash)
	b.said()
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	b.checked("film0.mkv", 10)
	b.repairs()
	b.finished("film0.mkv")
	b.app.readAt = func(*os.File, []byte, int64) (int, error) { return 0, syscall.EIO }
	said = b.repairs()
	if len(said) != 1 || said[0].text != "🩹 Still damaged after its repair: film0.mkv\nIts file cannot be read ("+syscall.EIO.Error()+")\n\n"+unreadableAdvice ||
		!slices.Equal(buttonTexts(said[0].buttons), []string{"ℹ️ Details=t:" + film.Hash}) {
		t.Errorf("with a disk that fails: %+v", said)
	}
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	if answer := lastAnswer(t, b.telegram); answer.text != "rTorrent ends when it cannot read a disk, so it is not to check this torrent." || b.rtorrent.countCalls("d.check_hash") != 3 {
		t.Errorf("a press says %+v", answer)
	}
}

func TestRepairsThatFail(t *testing.T) {
	b := newDataBench(t)
	message, film := b.damaged()
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.check_hash": true} })
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	if answer := lastAnswer(t, b.telegram); !answer.alert || answer.text != "rTorrent refused: refused" || b.known()["film0.mkv"].Repair != "" {
		t.Errorf("when it cannot be checked: %+v", answer)
	}
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = nil })
	press(b.app, master, message.messageID, "sf:"+film.Hash)

	// It is not started, as while rTorrent is down, and then is.
	b.checked("film0.mkv", 10)
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.start": true} })
	if said := b.repairs(); said != nil || !strings.Contains(b.logs.String(), "[ERROR] starting film0.mkv to repair it: ") || b.known()["film0.mkv"].Repair != repairChecks {
		t.Errorf("when it cannot be started: %+v, %s", said, b.logs)
	}
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.name": true} })
	if said := b.repairs(); said != nil || b.known()["film0.mkv"].Repair != repairChecks {
		t.Errorf("when rTorrent does not say how it is: %+v", said)
	}
	// It does not run, though it was started.
	film.Started = 1
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults, f.missing = nil, map[string]bool{torrentFolder(film): true} })
	said := b.repairs()
	if len(said) != 1 || !strings.HasPrefix(said[0].text, "🔧 10 B of film0.mkv is wrong or missing, but rTorrent does not start it: ") || b.known()["film0.mkv"].Repair != "" {
		t.Errorf("when it does not run: %+v, known %+v", said, b.known())
	}
	b.rtorrent.set(func(f *fakeRtorrent) { f.missing = nil })

	// The bot cannot read what was repaired.
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	b.checked("film0.mkv", 0)
	metainfo := b.rtorrent.metainfo
	b.rtorrent.set(func(f *fakeRtorrent) { f.metainfo = nil })
	said = b.repairs()
	if len(said) != 1 || said[0].text != "❔ rTorrent has all of film0.mkv now, but rtelegram could not read it again: read .torrent file: rTorrent cannot read /session/"+film.Hash+".torrent" ||
		b.known()["film0.mkv"].Repair != "" {
		t.Errorf("when it cannot be read: %+v, known %+v", said, b.known())
	}
	b.rtorrent.set(func(f *fakeRtorrent) { f.metainfo = metainfo })

	// The bot ends while it reads, and goes on when it runs again.
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	ctx, cancel := context.WithCancel(context.Background())
	b.app.readAt = func(file *os.File, p []byte, off int64) (int, error) {
		cancel()
		return file.ReadAt(p, off)
	}
	b.app.checkRepairs(ctx)
	if said := b.said(); said != nil || b.known()["film0.mkv"].Repair != repairChecks {
		t.Errorf("when the bot ends: %+v, known %+v", said, b.known())
	}
	b.app.readAt = nil

	// The torrent is removed, just when the bot is about to read it.
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "f.multicall" {
				f.torrents = nil
			}
		}
	})
	if said := b.repairs(); said != nil || len(b.rtorrent.torrents) != 0 {
		t.Errorf("when it goes: %+v", said)
	}
	if said := b.repairs(); said != nil || len(b.known()) != 0 {
		t.Errorf("once it is gone: %+v, known %+v", said, b.known())
	}
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	if answer := lastAnswer(t, b.telegram); !strings.HasPrefix(answer.text, "Its data was right") {
		t.Errorf("a press once it is gone says %+v", answer)
	}
	b.app.state.change(func(data *stateData) { data.Damaged = map[string]damage{film.Hash: {Name: "film0.mkv", What: "x"}} })
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	if answer := lastAnswer(t, b.telegram); !answer.alert || answer.text != "It is no longer loaded" {
		t.Errorf("a press for one that is gone says %+v", answer)
	}
}

// How a repair goes is said where it was asked for.
func TestRepairInATopic(t *testing.T) {
	b := newDataBench(t)
	_, film := b.damaged()
	ctx := context.WithValue(context.Background(), messageThreadIDKey{}, 7)
	if text, _ := b.app.pressRepair(ctx, screenKey{-5, 1}, film.Hash); !strings.HasPrefix(text, "rTorrent checks it now") {
		t.Fatalf("a press says %q", text)
	}
	b.checked("film0.mkv", 10)
	if said := b.repairs(); len(said) != 1 || said[0].chatID != -5 || said[0].threadID != 7 {
		t.Errorf("once it is checked: %+v", said)
	}
}

// What a round reads meanwhile does not end a repair unheard.
func TestRoundsLeaveRepairsAlone(t *testing.T) {
	b := newDataBench(t)
	message, film := b.damaged()
	press(b.app, master, message.messageID, "sf:"+film.Hash)
	b.damage("film0.mkv", 12)
	command(b.app, "scrub "+film.Hash)
	b.said()
	if known := b.known()["film0.mkv"]; known.Repair != repairChecks {
		t.Errorf("known once it is right: %+v", known)
	}
	b.damage("film0.mkv", 12)
	b.damage("film0.mkv", 22)
	command(b.app, "scrub "+film.Hash)
	b.said()
	if known := b.known()["film0.mkv"]; known.Repair != repairChecks || known.What != "2 of 4 pieces are wrong" {
		t.Errorf("known when more is wrong: %+v", known)
	}
}
