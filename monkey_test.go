package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"
)

var (
	monkeys     = flag.Int("monkeys", 4, "how many monkeys use the bot")
	monkeySeed  = flag.Uint64("monkey-seed", 1, "the seed of the first monkey, which a failure names")
	monkeySteps = flag.Int("monkey-steps", 60, "how much each does")
)

// Monkeys use the whole bot at random, as no test with a purpose does: they
// send commands with sense and without, and files, tap any button there ever
// was, and answer any message, as masters and as strangers. Meanwhile torrents
// finish, fail, and vanish, requests take their time or get lost, rTorrent and
// Telegram fail, disks lose data, and the bot is restarted, or dies. All of it
// happens on a virtual clock, so that days pass in seconds. After each step they
// look whether what must always hold still does:
//
//   - No torrent that rTorrent has loses data, nor does any file go that is no
//     torrent's.
//   - Nothing panics or hangs, every tap is answered once, and every command.
//   - Strangers get nothing, and nobody any secret.
//   - Telegram refuses nothing the bot sends.
//   - The bot ends in time when it is told to, and the file with its state has
//     all that it knew.
//   - When nothing went wrong, the log has no error, trackers hear of every
//     torrent that stops or goes, and none stays stopped that nobody stopped.
//   - Once nothing happens any more, the bot has little to say.
//
// To let more of them go further, or one go again:
//
//	go test -run TestMonkeys . -args -monkeys 500 -monkey-steps 300
//	go test -run TestMonkeys . -args -monkeys 1 -monkey-seed 42
//
// What happens at the same time goes in any order, so that a seed does not
// always lead to the same.
func TestMonkeys(t *testing.T) {
	for i := range *monkeys {
		seed := *monkeySeed + uint64(i)
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			// Try a difficult timing in a separate life so the same seed
			// still plays through the same random commands afterwards.
			playMonkey(t, seed, func(m *monkey) {
				switch {
				case !m.calm:
					m.interrupt()
				case m.steady:
					m.queuedTaps()
				default:
					m.opposingRules()
				}
				m.end()
			})
			playMonkey(t, seed, func(m *monkey) {
				for range *monkeySteps {
					m.step()
				}
				m.settle()
			})
		})
	}
}

func playMonkey(t *testing.T, seed uint64, play func(*monkey)) {
	// The virtual clock would wait for goroutines that wait for a
	// connection, so these are made outside, and get their requests
	// without one.
	indexer, tracker := newFakeIndexer(t), newFakeTracker(t)
	synctest.Test(t, func(t *testing.T) {
		m := newMonkey(t, seed, indexer, tracker)
		defer m.kill()
		play(m)
	})
}

const (
	stranger = 666
	// monkeyPatience is how long the bot may take to answer while nothing is
	// wrong, and monkeyEnd how long to end, of which Docker allows 10 seconds.
	monkeyPatience = 3 * time.Minute
	monkeyEnd      = 9 * time.Second
)

// monkeySecrets must not be in anything the bot sends or logs, and
// monkeyPlaces, which are where rTorrent is, only in the log.
var (
	monkeySecrets = []string{passkey, indexerKey, "123:SECRET", "hunter2"}
	monkeyPlaces  = []string{"rtorrent.test", monkeyAddress.IP.String()}
)

type monkey struct {
	*monkeyWorld
	life *life
	// Each monkey has tastes of its own, so that what belongs together meets
	// often: themes, and what it never does.
	themes   []theme
	peaceful bool // it deletes no data, so that none may go
	steady   bool // it stops nothing, so that all has to run in the end
	steps    []string
	messages []*monkeyMessage
	latest   *monkeyMessage // the one that was sent or changed last
	links    []string       // the addresses it gave
	opened   int            // how many of them there were when one was opened last
	taps     int
	owed     []string // the taps of storms, which are answered some time, and once
	tapped   []string // all taps since the power went last, which are answered once
	// What of the fakes' records was looked at.
	edits, photos, documents, answers, typed int
}

// A life is the bot from a start to its end.
type life struct {
	app   *application
	wire  *wire
	stop  context.CancelFunc
	ended chan error
}

// A monkeyMessage is a message of the bot's with all buttons it ever had, since
// a tap may come after they changed.
type monkeyMessage struct {
	chat    int64
	id      int
	photo   bool
	buttons []string
	latest  int // where those it has now begin
}

func newMonkey(t *testing.T, seed uint64, indexer *fakeIndexer, tracker *fakeTracker) *monkey {
	random := rand.New(rand.NewPCG(seed, 0))
	m := &monkey{peaceful: random.IntN(3) == 0, steady: random.IntN(3) == 0}
	m.monkeyWorld = newMonkeyWorld(t, random, indexer, tracker)
	m.monkeyWorld.keeps = m.peaceful
	m.library()
	for range 2 {
		m.themes = append(m.themes, themes[m.random.IntN(len(themes))])
	}
	m.start()
	return m
}

func (m *monkey) chance(percent int) bool { return m.random.IntN(100) < percent }

func (m *monkey) pick(values ...string) string { return values[m.random.IntN(len(values))] }

// step does one thing, looks what came of it, and lets time pass.
func (m *monkey) step() {
	switch n := m.random.IntN(100); {
	case n < 40:
		m.command()
		m.follow()
	case n < 55:
		m.tap()
		m.follow()
	case n < 59:
		m.reply()
	case n < 62:
		m.upload()
	case n < 65:
		m.typeWords()
	case n < 68:
		m.open()
	case n < 70:
		m.babble()
	case n < 90:
		m.note(m.happen())
		m.look()
	case n < 94:
		m.storm()
	default:
		m.restart()
	}
	m.rest()
}

// rest lets time pass: people do several things at once, and then nothing for
// hours.
func (m *monkey) rest() {
	spans := []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second, 3 * time.Second, time.Minute, time.Minute, 20 * time.Minute, 20 * time.Minute, 5 * time.Hour}
	time.Sleep(time.Duration(m.random.Int64N(int64(spans[m.random.IntN(len(spans))]))))
	m.look()
}

// note adds a line to the monkey's story, unless the last one says the same.
func (m *monkey) note(what string) {
	if len(m.steps) == 0 || !strings.HasSuffix(m.steps[len(m.steps)-1], " "+what) {
		m.steps = append(m.steps, time.Now().Format("Mon 15:04:05.000 ")+what)
	}
}

func (m *monkey) fail(format string, arguments ...any) {
	m.t.Helper()
	logs := m.logs.all()
	m.t.Fatalf("%s\nThe last steps were\n    %s\nand the log ends with\n%s", fmt.Sprintf(format, arguments...),
		strings.Join(m.steps[max(len(m.steps)-60, 0):], "\n    "), logs[max(len(logs)-4000, 0):])
}

// start starts the bot, with the state that it, or one before it, left.
func (m *monkey) start() {
	m.t.Helper()
	settings := map[string]string{
		"RT_TOKEN": "123:SECRET", "RT_MASTERS": "7,8", "RT_URL": "http://user:hunter2@rtorrent.test/RPC2", "RT_STATE": m.state, "RT_WATCH_INTERVAL": "5m",
		"RT_DATA_ROOT": m.disk.root, "RT_PATH_MAP": "/downloads=" + m.disk.root, "RT_LINK_URL": linkBase,
		"RT_INDEXER_URL": m.indexer.server.URL + "/api", "RT_INDEXER_KEY": indexerKey,
	}
	if m.chance(15) { // somebody changed something
		without := m.pick("RT_DATA_ROOT", "RT_PATH_MAP", "RT_LINK_URL", "RT_INDEXER_URL")
		delete(settings, without)
		m.note("starts without " + without)
	}
	if m.chance(10) {
		settings["RT_NO_LIVE"] = "true"
	}
	ctx, stop := context.WithCancel(context.Background())
	born := &life{wire: newWire(m.monkeyWorld), stop: stop, ended: make(chan error, 1)}
	ready := make(chan struct{})
	in := world{network: born.wire, listen: listenNowhere, before: func(app *application) {
		app.diskSpace, app.spaceTrial, app.readAt = m.free, 3000, m.read
		born.app, born.wire.app = app, app
		close(ready)
	}}
	go func() { born.ended <- runIn(ctx, in, nil, testEnv(settings), m.logs, m.logs) }()
	select {
	case <-ready:
	case err := <-born.ended:
		m.fail("the bot does not start: %v", err)
	}
	m.life = born
}

// end tells the bot to end, and waits until it has.
func (m *monkey) end() {
	m.t.Helper()
	began := time.Now()
	m.life.stop()
	select {
	case err := <-m.life.ended:
		if err != nil {
			m.fail("the bot ends with %s", err)
		}
		if took := time.Since(began); took > monkeyEnd {
			m.fail("it takes %s to end", took)
		}
	case <-time.After(time.Hour):
		m.fail("it does not end:\n%s", stacks())
	}
	if m.fineSince(began) {
		var known []byte
		m.life.app.state.read(func(data *stateData) { known, _ = json.MarshalIndent(data, "", "  ") })
		if saved, err := os.ReadFile(m.state); err != nil || string(saved) != string(known)+"\n" {
			m.fail("it ends without saving all it knows (%v):\n%s", err, differ(string(saved), string(known)))
		}
	}
	m.life = nil
	m.look()
}

// differ shows where two texts begin to differ.
func differ(a, b string) string {
	first, second := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := range min(len(first), len(second)) {
		if first[i] != second[i] {
			return fmt.Sprintf("line %d: %s\nand not %s", i+1, strings.Join(first[i:min(i+5, len(first))], "\n"), strings.Join(second[i:min(i+5, len(second))], "\n"))
		}
	}
	return fmt.Sprintf("one has %d lines, the other %d", len(first), len(second))
}

// kill ends what is left of a monkey that found something.
func (m *monkey) kill() {
	if m.life != nil {
		m.life.stop()
		<-m.life.ended
	}
}

// restart ends the bot, properly or by a power cut, after which its state is what
// was on the disk, and starts it again at once, or after a while.
func (m *monkey) restart() {
	if m.chance(30) {
		m.note("the power goes")
		m.look()
		m.owed, m.tapped = nil, nil // what was asked last may be lost, or done again
		m.stateful()
		saved, err := os.ReadFile(m.state)
		m.life.wire.cut()
		m.life.stop()
		<-m.life.ended
		m.life = nil
		m.excuse() // those that were about to move or go stay stopped
		if err == nil {
			err = os.WriteFile(m.state, saved, 0o600)
		} else if os.IsNotExist(err) {
			err = os.RemoveAll(m.state)
		}
		if err != nil {
			m.t.Fatal(err)
		}
		if news := m.logs.news(); strings.Contains(news, "met a bug") { // what else went wrong then is no news
			m.fail("a bug: %s", news)
		}
		m.look()
	} else {
		m.note("the bot is stopped")
		m.end()
	}
	if m.chance(30) {
		time.Sleep(time.Duration(m.random.Int64N(int64(10 * oneDay))))
		// Telegram drops updates after a day. A tap that expired before
		// the bot got it cannot be answered.
		expired := m.mail.expire()
		m.owed = slices.DeleteFunc(m.owed, func(tap string) bool { return expired[tap] })
	}
	m.note("and started")
	m.stateful()
	m.start()
}

// settle ends all that is wrong, after which all is well before long.
func (m *monkey) settle() {
	m.note("all is well again")
	m.recover()
	time.Sleep(2 * time.Hour)
	m.look()
	rules := 0
	m.life.app.state.read(func(data *stateData) { rules = len(data.Rules) })
	time.Sleep(4 * time.Hour)
	synctest.Wait()
	if said, most := len(m.telegram.sent), 10+4*rules; said > most {
		m.look()
		m.fail("in 4 hours in which nothing happens, it sends %d messages", said)
	}
	m.look()
	if halted := m.halted(); m.calm && m.steady && len(halted) > 0 {
		m.fail("nobody stopped %q", halted)
	}
	for _, tap := range m.owed {
		if answers := m.telegram.answered(tap); m.calm && len(answers) != 1 {
			m.fail("%s is answered %d times: %q", tap, len(answers), answers)
		}
	}
	waiting := 0
	m.life.app.state.read(func(data *stateData) { waiting = len(data.Outbox) })
	if waiting > 0 {
		m.fail("%d messages wait though Telegram works", waiting)
	}
	for tries := 0; !m.life.app.bulkMu.TryLock(); tries++ {
		if tries == 60 { // rather than that a rule is at work right now
			m.fail("nothing can be done with many torrents any more")
		}
		time.Sleep(10 * time.Second)
	}
	m.life.app.bulkMu.Unlock()
	m.end()
	if _, err := loadState(m.state); err != nil {
		m.fail("the state cannot be read: %s", err)
	}
	if testing.Verbose() {
		m.t.Logf("The story of this monkey:\n    %s", strings.Join(m.steps, "\n    "))
	}
}

// look checks what must always hold.
func (m *monkey) look() {
	m.t.Helper()
	synctest.Wait()
	news := m.logs.news()
	if strings.Contains(news, "met a bug") {
		m.fail("a bug: %s", news)
	}
	stopping := false
	for line := range strings.Lines(news) {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "[INFO] ") {
			stopping = strings.HasSuffix(line, "[INFO] Told to stop") || stopping && !strings.Contains(line, "[INFO] rtelegram ")
		}
		if strings.Contains(line, "Bad Request") && !slices.ContainsFunc([]string{
			"thread not found", "message to edit not found", "upgraded to a supergroup", // which happen
			"there is no text in the message to edit", // no picture has the button that was tapped
		}, func(known string) bool { return strings.Contains(line, known) }) {
			m.fail("Telegram refuses something: %s", line)
		}
		// What people asked for gets so much time after the stop, and no more.
		cut := stopping && strings.Contains(line, "context canceled")
		if strings.Contains(line, "[ERROR]") && m.calm && !cut && !m.excuses(line) {
			m.fail("though nothing went wrong, there is an error: %s", line)
		}
	}
	m.wasAway = m.unmounted != ""
	said := m.said()
	for _, text := range said {
		for _, place := range monkeyPlaces {
			if strings.Contains(text, place) {
				m.fail("it says where rTorrent is: %s", text)
			}
		}
	}
	for _, text := range append(said, news) {
		for _, secret := range monkeySecrets {
			if strings.Contains(text, secret) {
				m.fail("a secret is told: %s", text)
			}
		}
		if !utf8.ValidString(text) {
			m.fail("%q is no text", text)
		}
	}
	for _, link := range m.links {
		if secret := strings.TrimPrefix(link, linkBase+"/"); len(secret) < len(link) && strings.Contains(news, secret[:min(len(secret), 20)]) {
			m.fail("the log has a link: %s", news)
		}
	}
	for _, tap := range m.tapped {
		if answers := m.telegram.answered(tap); m.calm && len(answers) > 1 {
			m.fail("%s was answered again: %q", tap, answers)
		}
	}
	if lost := m.lost(); lost != "" {
		m.fail("%s", lost)
	}
	if wrong := m.trackersOff(); wrong != "" {
		m.fail("%s", wrong)
	}
	if untold := m.untold(); m.calm && len(untold) > 0 {
		m.fail("trackers did not hear that %q stopped", untold)
	}
}

// excuses reports whether an error is no fault of the bot's though nothing went
// wrong.
func (m *monkey) excuses(line string) bool {
	_, gone, _ := strings.Cut(line, "there is no data at /downloads/")
	return strings.Contains(line, "there is no text in the message to edit") || // no picture has the button that was tapped
		gone != "" && slices.ContainsFunc(m.hidden, func(path string) bool { return strings.HasPrefix(path+"/", gone+"/") }) ||
		strings.Contains(line, "no indexer is configured") || // somebody took it away
		strings.Contains(line, "there is something at ") || // of a torrent that is gone
		strings.Contains(line, "cannot make the folder") || // whose name this system does not take
		// Somebody else checked it, or removed it, since it was to move.
		strings.Contains(line, "moving the data of ") && (strings.Contains(line, "rTorrent is checking the data of ") ||
			strings.Contains(line, "does not have the torrent") || strings.Contains(line, "Could not find info-hash.")) ||
		// When its disk goes while it moves, rTorrent makes new files in its place.
		m.wasAway && (strings.Contains(line, "there is no data at ") || strings.Contains(line, "moving the data of ") && strings.Contains(line, "Bad return code"))
}

// said returns what the bot said since the last look, and keeps the buttons.
func (m *monkey) said() (texts []string) {
	f := m.telegram
	hears := func(what string, id int, text string) {
		if texts = append(texts, text); text != "" {
			m.note(fmt.Sprintf("    %s %d: %s", what, id, strings.ReplaceAll(cutText(text, 160), "\n", " / ")))
		}
	}
	for range len(f.sent) {
		sent := <-f.sent
		hears("says", sent.messageID, sent.text)
		if sent.chatID == stranger {
			m.fail("a stranger is told %q", sent.text)
		}
		m.latest = &monkeyMessage{chat: sent.chatID, id: sent.messageID, buttons: dataIn(sent.buttons)}
		m.messages = append(m.messages, m.latest)
		m.links = append(m.links, linkIn(sent.text)...)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, edit := range f.edits[m.edits:] {
		hears("changes", edit.messageID, edit.text)
		for _, message := range m.messages {
			if message.chat == edit.chatID && message.id == edit.messageID {
				message.latest = len(message.buttons)
				message.buttons = append(message.buttons, dataIn(edit.buttons)...)
				m.latest = message
			}
		}
	}
	for _, photo := range f.photos[m.photos:] {
		hears("shows", photo.messageID, photo.caption)
		m.latest = &monkeyMessage{chat: photo.chatID, id: photo.messageID, photo: true, buttons: dataIn(photo.buttons)}
		m.messages = append(m.messages, m.latest)
	}
	for _, document := range f.documents[m.documents:] {
		if utf8.ValidString(document.content) && strings.HasSuffix(document.filename, ".txt") {
			texts = append(texts, document.content)
		}
	}
	for _, answer := range f.answers[m.answers:] {
		hears("answers a tap", 0, answer.text)
	}
	for _, typed := range f.typed[m.typed:] {
		texts = append(texts, fmt.Sprint(typed.results))
	}
	m.edits, m.photos, m.documents, m.answers, m.typed = len(f.edits), len(f.photos), len(f.documents), len(f.answers), len(f.typed)
	return texts
}

func dataIn(buttons [][]models.InlineKeyboardButton) (data []string) {
	for _, button := range slices.Concat(buttons...) {
		if button.CallbackData != "" {
			data = append(data, button.CallbackData)
		}
	}
	return data
}

// deliver has Telegram pass an update on to the bot, and waits until it is
// handled, or for as long as that may take. Something else may happen
// meanwhile. It fails when nothing went wrong and it is not handled then.
func (m *monkey) deliver(what string, kind string, update map[string]any, handled func() bool) {
	m.t.Helper()
	m.note(what)
	m.mail.post(kind, update)
	began, happens := time.Now(), m.chance(20)
	for !handled() {
		if happens && m.chance(20) {
			m.note("  meanwhile, " + m.happen())
			happens = false
		}
		if waited := time.Since(began); waited > monkeyPatience {
			if m.fineSince(began.Add(-10 * time.Minute)) {
				m.fail("that is not answered in %s:\n%s", waited, stacks())
			}
			break
		}
		time.Sleep(time.Duration(1 + m.random.Int64N(int64(100*time.Millisecond))))
		synctest.Wait()
	}
	m.look()
}

// unknown is for what gets no answer.
func after(span time.Duration) func() bool {
	until := time.Now().Add(span)
	return func() bool { return !time.Now().Before(until) }
}

// A person is somebody who uses the bot, or tries to.
func person(id int64) map[string]any { return map[string]any{"id": id, "first_name": "x"} }

// place is where somebody says something: in private, or in a topic of a group,
// where commands name the bot.
func (m *monkey) place() (chat map[string]any, thread int) {
	if m.chance(70) {
		return map[string]any{"id": 111, "type": "private"}, 0
	}
	id := int64(-100)
	if m.migrated {
		id = -200
	}
	return map[string]any{"id": id, "type": "supergroup"}, m.random.IntN(3)
}

func message(from int64, chat map[string]any, thread int, text string) map[string]any {
	message := map[string]any{"message_id": 1, "date": time.Now().Unix(), "from": person(from), "chat": chat, "text": text}
	if thread != 0 {
		message["message_thread_id"], message["is_topic_message"] = thread, true
	}
	return message
}

// theme is mostly one that this monkey likes.
func (m *monkey) theme() theme {
	if m.chance(70) {
		return m.themes[m.random.IntN(len(m.themes))]
	}
	return themes[m.random.IntN(len(themes))]
}

// likely picks a command.
func (m *monkey) likely() string {
	for {
		if template := m.pick(m.theme().commands...); !m.refuses(template) {
			return template
		}
	}
}

// happen has something happen in the world.
func (m *monkey) happen() string {
	if m.chance(40) {
		m.touched()
		events := m.theme().events
		return events[m.random.IntN(len(events))](m.monkeyWorld)
	}
	return m.event()
}

// refuses reports whether a command or a button is against a monkey's nature.
func (m *monkey) refuses(what string) bool {
	return m.peaceful && strings.Contains(what, "deldata") || m.steady && (strings.Contains(what, "stop") || what == "ba:stop" || what == "a:stop")
}

// someone is who does something, and where: mostly a master, or else a stranger,
// who may be in a chat of their own with the bot.
func (m *monkey) someone(strange int) (from int64, chat map[string]any, thread int) {
	chat, thread = m.place()
	if !m.chance(strange) {
		return master, chat, thread
	}
	if m.chance(60) {
		return stranger, map[string]any{"id": stranger, "type": "private"}, 0
	}
	return stranger, chat, thread
}

func (m *monkey) command() {
	template := m.likely()
	text := m.fill(template)
	from, chat, thread := m.someone(5)
	if chat["type"] != "private" {
		command, rest, _ := strings.Cut(text, " ")
		text = "/" + command + "@rtelegram_bot " + rest
	} else if m.chance(30) {
		text = "/" + text
	}
	what := fmt.Sprintf("%d in %v sends %q", from, chat["id"], cutText(text, 300))
	before := m.life.wire.tried()
	switch {
	case from == stranger:
		m.deliver(what, "message", message(from, chat, thread, text), after(time.Second))
	case strings.Contains(template, "{junk}") || strings.HasPrefix(template, "{link}"):
		m.deliver(what, "message", message(from, chat, thread, text), after(5*time.Second))
	default:
		m.deliver(what, "message", message(from, chat, thread, text), func() bool { return m.life.wire.tried() > before })
	}
}

// confirmations are the buttons that do what was asked about.
var confirmations = []string{"bc", "y:del", "y:deldata", "mv:go", "ru:on", "rt:go"}

// follow goes on with what the bot last said, as people mostly do.
func (m *monkey) follow() {
	for m.latest != nil && m.chance(70) {
		message := m.latest
		buttons := slices.DeleteFunc(slices.Clone(message.buttons[message.latest:]), m.refuses)
		has := func(verb string) bool {
			return slices.ContainsFunc(buttons, func(button string) bool { return strings.HasPrefix(button, verb) })
		}
		switch {
		case len(m.links) > m.opened && m.chance(60):
			m.open()
			continue
		case has("lb:") && m.chance(30):
			m.answer(message, m.fill("{label}"))
			continue
		case has("mv:0") && m.chance(30):
			m.answer(message, m.fill("{folder}"))
			continue
		case len(buttons) == 0:
			return
		}
		button := m.pick(buttons...)
		if at := slices.IndexFunc(buttons, func(button string) bool { return slices.Contains(confirmations, button) }); at >= 0 && m.chance(80) {
			button = buttons[at]
		}
		time.Sleep(time.Duration(m.random.Int64N(int64(3 * time.Second))))
		m.press(message, master, button)
	}
}

// tap taps a button, mostly one that a late message has now.
func (m *monkey) tap() {
	with := slices.DeleteFunc(slices.Clone(m.messages), func(message *monkeyMessage) bool { return len(message.buttons) == 0 })
	if len(with) == 0 {
		return
	}
	message := with[len(with)-1-min(int(m.random.ExpFloat64()*4), len(with)-1)]
	buttons := message.buttons[message.latest:]
	if len(buttons) == 0 || m.chance(10) {
		buttons = message.buttons
	}
	button := m.pick(buttons...)
	if m.chance(3) { // what no button says
		button = m.pick("", "x", ":", "pg:-1", "pg:x", "pg:99999999999999999999", "t:", "t:zzz", "a:", "a:x", "fo:-5", "fo:99", "fp:x", "ba:", "y:", "lb:-1", "lo:99", "to:x", "mv:", "mv:99", "rt:x", "ru:", "wa:x", "sb:x", "sf:", "gh:x", "sv:x", "nt:", "nt:x", "lm:x", "fd:-1", "fd:99", "fg:x", "fk:x", "rs:", "gr", "back", "all", "n", "bk:x")
	}
	if m.refuses(button) {
		return
	}
	from := int64(master)
	if m.chance(5) {
		from = stranger
	}
	m.press(message, from, button)
	if m.chance(10) { // twice, as nervous people do
		m.press(message, from, button)
	}
}

func (m *monkey) press(on *monkeyMessage, from int64, button string) {
	m.taps++
	id := "tap " + strconv.Itoa(m.taps)
	m.tapped = append(m.tapped, id)
	pressed := message(1, map[string]any{"id": on.chat, "type": "private"}, 0, "what it said")
	pressed["message_id"] = on.id
	if on.photo {
		pressed["photo"] = []map[string]any{{"file_id": "x", "file_unique_id": "x", "width": 1, "height": 1}}
	}
	if m.chance(2) { // it is too old for Telegram to pass on
		pressed = map[string]any{"message_id": on.id, "date": 0, "chat": pressed["chat"]}
	}
	answers := func() []string { return m.telegram.answered(id) }
	m.deliver(fmt.Sprintf("%d taps %s on %d", from, button, on.id), "callback_query",
		map[string]any{"id": id, "from": person(from), "chat_instance": "x", "data": button, "message": pressed}, func() bool { return len(answers()) > 0 })
	if texts := answers(); len(texts) > 1 && m.fineSince(time.Now().Add(-monkeyPatience)) {
		m.fail("the tap is answered %d times: %q", len(texts), texts)
	} else if from == stranger && len(texts) > 0 && texts[0] != "Only the bot's owners can use these buttons." {
		m.fail("a stranger's tap is answered with %q", texts)
	}
}

// reply answers a message, as with a label or a folder.
func (m *monkey) reply() {
	if len(m.messages) == 0 {
		return
	}
	to := m.latest
	if m.chance(40) {
		to = m.messages[len(m.messages)-1-min(int(m.random.ExpFloat64()*4), len(m.messages)-1)]
	}
	m.answer(to, m.fill(m.pick("{label}", "{folder}", "{junk}", "/list", "{word}")))
}

func (m *monkey) answer(to *monkeyMessage, text string) {
	answer := message(master, map[string]any{"id": to.chat, "type": "private"}, 0, text)
	answer["reply_to_message"] = map[string]any{"message_id": to.id, "date": 1, "chat": answer["chat"], "from": person(1)}
	m.deliver(fmt.Sprintf("answers %d with %q", to.id, cutText(text, 300)), "message", answer, after(5*time.Second))
}

// upload sends a file.
func (m *monkey) upload() {
	r := m.releases[m.random.IntN(len(m.releases))]
	data := r.metainfo
	if m.chance(30) {
		data = []byte(m.pick("", "d", "de", "d4:infoe", "d4:infod4:name1:xee", string(data[:len(data)/2]), "<html>"))
	}
	m.telegram.mu.Lock()
	m.telegram.file, m.telegram.fileSize = data, len(data)
	m.telegram.mu.Unlock()
	caption := m.fill(m.pick("", "l={label}", "d={folder}", "{junk}", "l={label} d={folder}"))
	from, chat, thread := int64(master), map[string]any{"id": 111, "type": "private"}, 0
	if m.chance(5) {
		from, chat, thread = m.someone(100)
	}
	sent := message(from, chat, thread, "")
	delete(sent, "text")
	sent["caption"], sent["document"] = caption, map[string]any{"file_id": "file", "file_unique_id": "x", "file_name": r.name + ".torrent", "file_size": len(data)}
	what, before := fmt.Sprintf("%d in %v uploads %s with %q", from, chat["id"], r.name, cutText(caption, 300)), m.life.wire.tried()
	if from == stranger {
		m.deliver(what, "message", sent, after(5*time.Second))
		return
	}
	m.deliver(what, "message", sent, func() bool { return m.life.wire.tried() > before })
}

// typeWords types after the bot's name.
func (m *monkey) typeWords() {
	text := m.fill(m.pick("", "{word}", "{filter}", "{junk}", "is:", "ratio>"))
	from, _, _ := m.someone(20)
	m.deliver(fmt.Sprintf("%d types %q", from, cutText(text, 300)), "inline_query", map[string]any{"id": fmt.Sprintf("typed by %d", from), "from": person(from), "query": text,
		"offset": m.pick("", "", "10", "-5", "x", "99999"), "chat_type": m.pick("sender", "private", "group", "")}, after(5*time.Second))
	m.telegram.mu.Lock()
	told := slices.ContainsFunc(m.telegram.typed, func(answer typedAnswer) bool { return answer.id == fmt.Sprintf("typed by %d", stranger) })
	m.telegram.mu.Unlock()
	if told {
		m.fail("what a stranger types is answered")
	}
}

// open opens a link, or something like it.
func (m *monkey) open() {
	m.opened = len(m.links)
	if len(m.links) == 0 || m.life.app.links == nil {
		return
	}
	address := m.links[len(m.links)-1-min(int(m.random.ExpFloat64()*3), len(m.links)-1)]
	if !strings.HasPrefix(address, linkBase) {
		return
	}
	address += m.pick("", "", "", "play.m3u8", "1/x", "2/x", "3/", "0/x", "99/x", "-1/x", "../", "/", "1/../../x", "%2e%2e/%2e%2e/notes.txt", "x")
	m.note("opens " + address)
	answer := visit(m.life.app, m.pick("GET", "GET", "HEAD", "POST"), address, "Range", m.pick("", "bytes=0-5", "bytes=9999999-", "x"))
	if body := answer.Body.String(); strings.Contains(body, "this is ") || strings.Contains(body, passkey) {
		m.fail("a link leads to %s", body)
	}
	m.look()
}

// babble has Telegram pass on what the bot has no use for.
func (m *monkey) babble() {
	chat, thread := m.place()
	update := message(master, chat, thread, "list")
	kind := "message"
	switch m.random.IntN(8) {
	case 0:
		delete(update, "from") // of an admin who posts as the group
	case 1:
		delete(update, "text")
		update["sticker"] = map[string]any{"file_id": "x", "file_unique_id": "x", "type": "regular", "width": 1, "height": 1, "is_animated": false, "is_video": false}
	case 2:
		delete(update, "text")
		update["new_chat_title"] = "x"
	case 3:
		kind = "edited_message"
	case 4:
		kind = "channel_post"
	case 5:
		delete(update, "text")
		update["pinned_message"] = map[string]any{"message_id": 5, "date": 0, "chat": chat}
	case 6:
		delete(update, "text")
		update["new_chat_members"] = []map[string]any{person(1), person(master)}
	case 7:
		kind, update = "my_chat_member", map[string]any{"chat": chat, "from": person(master), "date": 1, "old_chat_member": map[string]any{"status": "left", "user": person(1)}, "new_chat_member": map[string]any{"status": "member", "user": person(1)}}
	}
	m.deliver("something else comes: "+kind, kind, update, after(time.Second))
}

func (m *monkey) postCommand(text string) {
	m.note("sends " + text)
	m.mail.post("message", message(master, map[string]any{"id": 111, "type": "private"}, 0, text))
}

// queuedTaps stops the bot while taps wait on one chat. Sometimes the
// poll that would confirm them never reaches Telegram.
func (m *monkey) queuedTaps() {
	m.postCommand("/list")
	time.Sleep(3 * time.Second)
	m.look()
	if m.latest == nil {
		m.fail("no list to tap")
	}
	for range 6 + m.random.IntN(3) {
		m.postTap(m.latest, master, "noop")
	}
	m.mail.mu.Lock()
	m.mail.hold = m.chance(50)
	m.mail.mu.Unlock()
	time.Sleep(time.Duration(410+m.random.IntN(200)) * time.Millisecond)
	m.end()
	m.mail.hold = false
	m.start()
	time.Sleep(5 * time.Second)
	m.look()
	for _, tap := range m.owed {
		if count := len(m.telegram.answered(tap)); count != 1 {
			m.fail("after the restart %s has %d answers", tap, count)
		}
	}
}

// opposingRules gives two rules the same torrent before anyone else can
// change it. They must leave it alone once each has undone the other.
func (m *monkey) opposingRules() {
	filter := fmt.Sprintf(`"Thing %02d"`, m.random.IntN(14))
	for _, rule := range []string{"one stop", "two start"} {
		m.postCommand("/rules add " + rule + " " + filter)
		time.Sleep(3 * time.Second)
		m.look()
		if m.latest == nil || !slices.Contains(m.latest.buttons, "ru:on") {
			m.fail("no question about turning on %s", rule)
		}
		m.postTap(m.latest, master, "ru:on")
		time.Sleep(3 * time.Second)
		m.look() // consume edits of this draft before the next one arrives
	}
	time.Sleep(2 * time.Hour)
	m.look()
	stops := m.rtorrent.countCalls("d.stop")
	time.Sleep(time.Hour)
	if later := m.rtorrent.countCalls("d.stop"); stops < 2 || later != stops {
		m.fail("the opposing rules stopped the torrent %d times in two hours and %d times in three", stops, later)
	}
}

// repair starts a repair while rTorrent is already checking the torrent.
// The disk comes back with the right data, but Telegram is down when the
// bot has the news. The torrent should run on and the notice should follow.
func (m *monkey) repair() {
	torrent := m.single()
	hash := torrent.Hash
	at := beneath(torrent.Directory, torrent.Name)
	data, err := os.ReadFile(m.path(at))
	if err != nil {
		m.t.Fatal(err)
	}
	data[m.random.IntN(len(data))] ^= 1
	m.write(at, data)
	m.accept(m.folders())
	m.postCommand("/scrub " + hash)
	time.Sleep(5 * time.Second)
	m.look()
	on := m.latest
	if on == nil || !slices.Contains(on.buttons, "sf:"+hash) {
		m.fail("no offer to repair %s", at)
	}
	m.postCommand("/check " + hash)
	time.Sleep(3 * time.Second)
	m.postTap(on, master, "sf:"+hash)
	time.Sleep(3 * time.Second)
	m.note("Telegram goes down while rTorrent checks " + at)
	m.mu.Lock()
	m.skies["telegram"] = sky{down: true}
	m.mu.Unlock()
	m.rtorrent.set(func(f *fakeRtorrent) {
		m.fetchAll(f, torrent)
		m.checked(f, torrent)
	})
	time.Sleep(2 * time.Minute)
	waiting := func() (n int) {
		m.life.app.state.read(func(data *stateData) { n = len(data.Outbox) })
		return n
	}
	if waiting() == 0 {
		m.fail("no notice about the repair waits for Telegram")
	}
	m.note(m.recover())
	time.Sleep(maxOutboxWait + 2*outboxInterval)
	if waiting() != 0 {
		m.fail("the repair notice still waits though Telegram works")
	}
	if halted := m.halted(); len(halted) != 0 {
		m.fail("repair left %q stopped", halted)
	}
}

// interrupt starts with one failure at a point that is hard to hit by
// chance. No other client or rule has had time to change the torrents yet.
func (m *monkey) interrupt() {
	time.Sleep(time.Second)
	switch m.random.IntN(6) {
	case 0:
		m.mu.Lock()
		m.skies["web"] = sky{errs: 100}
		m.mu.Unlock()
		m.postCommand("/watch add feed " + m.tracker.address())
	case 1:
		// Make sure at least one torrent has only this tracker, so the
		// bot tries it before changing the others.
		m.rtorrent.set(func(f *fakeRtorrent) {
			for _, torrent := range f.torrents {
				if torrent.Tracker.Host == "tracker.example" {
					torrent.TrackerCount = 1
					break
				}
			}
		})
		m.postCommand("/retrack tracker.example new.example")
		time.Sleep(2 * time.Second)
		m.look()
		if m.latest == nil || !slices.Contains(m.latest.buttons, "rt:go") {
			m.fail("no question about changing trackers")
		}
		m.note("rTorrent refuses to add the first new tracker")
		m.rtorrent.set(func(f *fakeRtorrent) { f.refuseOnce = "d.tracker.insert" })
		m.postTap(m.latest, master, "rt:go")
		time.Sleep(5 * time.Second)
		m.look()
		if calls := m.rtorrent.called("d.tracker.insert"); len(calls) != 1 {
			m.fail("it tried to add trackers %d times despite a refusal on the trial torrent", len(calls))
		}
	case 2:
		m.note("rTorrent refuses to erase a torrent after stopping it")
		var hash string
		m.rtorrent.set(func(f *fakeRtorrent) {
			f.refuseOnce = "d.erase"
			hash = f.torrents[m.random.IntN(len(f.torrents))].Hash
		})
		m.postCommand("/del " + hash)
		time.Sleep(10 * time.Second)
		if halted := m.halted(); len(halted) != 0 {
			m.fail("a refused removal left %q stopped", halted)
		}
	case 3:
		if m.peaceful || m.life.app.dataRootPath() == "" || len(m.life.app.paths) == 0 {
			return
		}
		// The bot stops after the erase, and the next request for the
		// remaining torrents takes longer than the command's grace time.
		erased, release := make(chan struct{}), make(chan struct{})
		torrent := m.single()
		hash, file := torrent.Hash, m.rtorrent.onDisk(torrent.Path)
		m.rtorrent.set(func(f *fakeRtorrent) {
			see := f.onCall
			f.onCall = func(method string) {
				see(method)
				if method == "d.erase" {
					f.onCall, f.stall = see, release
					close(erased)
				}
			}
		})
		m.postCommand("/deldata " + hash + " confirm")
		select {
		case <-erased:
		case <-time.After(time.Minute):
			m.fail("rTorrent was never asked to remove %s", hash)
		}
		m.note("the bot stops while the list is delayed")
		time.AfterFunc(askedGrace+time.Second/2, func() { close(release) })
		m.end()
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			m.fail("a removal left %s behind (%v)", file, err)
		}
		m.start()
	case 4:
		if m.life.app.dataRootPath() != "" && len(m.life.app.paths) != 0 {
			m.repair()
		}
	case 5:
		// The command just fits in Telegram. Quoting its argument in
		// the answer puts that over the limit.
		const command = "/rules del "
		m.postCommand(command + strings.Repeat("x", maxTelegramMessage-len(command)))
	}
	time.Sleep(5 * time.Second)
	m.look()
	m.recover()
}

// postTap taps without waiting for the answer.
func (m *monkey) postTap(on *monkeyMessage, from int64, button string) {
	m.note("  taps " + button)
	m.taps++
	id := "tap " + strconv.Itoa(m.taps)
	m.owed = append(m.owed, id)
	m.tapped = append(m.tapped, id)
	m.mail.post("callback_query", map[string]any{"id": id, "from": person(from), "chat_instance": "x", "data": button,
		"message": map[string]any{"message_id": on.id, "date": 1, "chat": map[string]any{"id": on.chat, "type": "private"}}})
}

// storm has much happen at once, in the middle of which the bot may end.
func (m *monkey) storm() {
	m.note("a storm:")
	for i := range 4 + m.random.IntN(12) {
		if len(m.messages) > 0 && m.chance(40) {
			on := m.messages[m.random.IntN(len(m.messages))]
			if len(on.buttons) == 0 {
				continue
			}
			if button := m.pick(on.buttons...); !m.refuses(button) {
				m.postTap(on, master+int64(i%2), button)
			}
			continue
		}
		text := m.fill(m.likely())
		m.note("  sends " + cutText(text, 100))
		m.mail.post("message", message(master+int64(i%2), map[string]any{"id": 111 + i%3, "type": "private"}, 0, text))
	}
	time.Sleep(time.Duration(m.random.Int64N(int64(5 * time.Second))))
	m.note("  meanwhile, " + m.happen())
	m.look()
	if m.chance(50) {
		time.Sleep(time.Duration(m.random.Int64N(int64(5 * time.Second))))
		m.restart()
	}
}

var monkeyWords = []string{"show", "film", "s01", "thing", "New", "ünï", "zzz", "1080p"}

// A theme is what some monkeys have a taste for: commands that belong together,
// and what happens in the world that they are about.
type theme struct {
	commands []string
	events   []func(*monkeyWorld) string
}

// themes have all that monkeys send. Words in braces are something else each
// time.
var themes = []theme{
	{[]string{ // looking
		"list", "list {word}", "active", "down", "seeding", "paused", "checking", "errors", "unregistered", "labels", "labels {label}", "latest", "latest {n}",
		"head", "head {n}", "tail", "tail {n}", "search", "search {filter}", "search {filter}", "search {filter}", "info {refs}", "info {refs}", "info {refs}",
		"stats", "count", "speed", "sort {sort}", "sort rev {sort}", "whoami", "version", "help", "{junk}", "{word} {junk}", "search {junk}",
	}, []func(*monkeyWorld) string{(*monkeyWorld).refusal, (*monkeyWorld).welcome, (*monkeyWorld).vanish}},
	{[]string{ // adding
		"add {link}", "add {link} l={label} d={folder}", "add {link} {link}", "{link}", "{link} l={label}", "find {word}", "find {word}", "find {word} l={label} d={folder}", "down", "latest",
	}, []func(*monkeyWorld) string{(*monkeyWorld).publish, (*monkeyWorld).vanish}},
	{[]string{ // watching for releases
		"watch", "watch", "watch add {name} {word}", "watch add {name} {word}", "watch add {name} {word} {option} {option}", "watch add {name} {feed} {word}", "watch add {name} {feed} {option}",
		"watch edit {name} {option}", "watch edit {name} {option}", "watch edit {name} {word}", "watch del {name}", "watch add {name}", "watch {name}", "watch add {junk}",
	}, []func(*monkeyWorld) string{(*monkeyWorld).publish, (*monkeyWorld).publish, (*monkeyWorld).publish, (*monkeyWorld).vanish}},
	{[]string{ // rules
		"rules", "rules", "rules add {name} tell {filter}", "rules add {name} {action} {filter}", "rules add {name} {action} {filter}", "rules add {name} stop {filter}", "rules add {name} start {filter}",
		"rules add {name} deldata max=5 {filter}", "rules add {name} deldata keep={keep} max=5 {filter}", "rules add {name} deldata keep={keep} sort:age", "rules add {name} move={folder} {filter}",
		"rules add {name} label={label} {filter}", "rules del {name}", "rules {name}", "rules add {junk}", "rules add one stop thing", "rules add two start thing",
	}, []func(*monkeyWorld) string{(*monkeyWorld).refusal, (*monkeyWorld).welcome, (*monkeyWorld).freeSpace}},
	{[]string{ // files
		"files {refs}", "files {refs} {word}", "get {refs}", "get {refs} {n}", "get {refs} {n}", "link {refs}", "link {refs}", "link {refs} {word}", "link {refs} {n}", "info {refs}", "leftovers",
	}, []func(*monkeyWorld) string{(*monkeyWorld).unmount}},
	{[]string{ // changing
		"start {refs}", "start all", "start", "stop {refs}", "stop all", "check {refs}", "check all", "announce {refs}", "announce all", "setlabel {refs} {label}", "setlabel {refs} {junk}", "search {filter}", "list", "errors", "paused",
	}, []func(*monkeyWorld) string{(*monkeyWorld).refusal, (*monkeyWorld).restarts, (*monkeyWorld).unmount}},
	{[]string{ // moving and removing
		"del {refs}", "deldata {refs}", "deldata {refs}", "move {refs} {folder}", "move {refs} {folder}", "move {refs}", "move {refs} {junk}", "leftovers", "list", "search {filter}",
	}, []func(*monkeyWorld) string{(*monkeyWorld).unmount, (*monkeyWorld).vanish}},
	{[]string{ // reading data
		"scrub", "scrub", "scrub {refs}", "scrub every {n}d", "scrub every 7d", "scrub off", "check {refs}", "info {refs}",
	}, []func(*monkeyWorld) string{(*monkeyWorld).damage, (*monkeyWorld).damage, (*monkeyWorld).unmount}},
	{[]string{ // trackers
		"trackers", "trackers", "retrack", "retrack {host} {host}", "retrack tracker.example new.example", "retrack tracker.example new.example", "retrack tracker.example https://new.example/{key}/announce",
		"unregistered", "errors", "announce {refs}", "announce all", "info {refs}",
	}, []func(*monkeyWorld) string{(*monkeyWorld).mood, (*monkeyWorld).mood, (*monkeyWorld).refusal, (*monkeyWorld).welcome}},
	{[]string{ // speed
		"speed", "limit", "limit", "limit down {rate} up {rate}", "limit down {rate} for {span}", "limit up {rate} until {time}", "limit back", "limit off",
		"quiet", "quiet {time}-{time} down {rate} up {rate}", "quiet {time}-{time} up {rate}", "quiet off", "status",
	}, []func(*monkeyWorld) string{(*monkeyWorld).limit, (*monkeyWorld).restarts}},
	{[]string{ // what the bot tells on its own
		"status", "status", "status off", "traffic", "traffic {n}", "graph", "graph {n}", "graph", "notify", "notify on", "notify off", "digest", "digest {time} {often}", "digest now", "digest off", "doctor", "doctor",
	}, []func(*monkeyWorld) string{(*monkeyWorld).freeSpace, (*monkeyWorld).restarts, (*monkeyWorld).refusal}},
}

var inBraces = regexp.MustCompile(`\{\w+\}`)

// fill puts something in the place of each word in braces.
func (m *monkey) fill(template string) string {
	return inBraces.ReplaceAllStringFunc(template, func(word string) string {
		switch word {
		case "{word}":
			return m.pick(monkeyWords...)
		case "{refs}":
			refs := []string{m.reference()}
			for m.chance(25) {
				refs = append(refs, m.reference())
			}
			return strings.Join(refs, " ")
		case "{n}":
			return m.pick("1", "2", "3", "7", "30", "0", "-1", "1000", "99999999999999999999", "x", "1.5")
		case "{label}":
			return m.pick("tv", "movies", "keep", "-", `"tv shows"`, "фильмы", "a/b", "%20", `"`, strings.Repeat("l", 300))
		case "{folder}":
			return m.pick("tv", "movies", "new", "new/deep/er", ".", "/downloads", "/downloads/many/", "../up", "/etc", "~", `"with space"`, "$(x)", "tv/../../up", "nested/a")
		case "{filter}":
			return m.filter()
		case "{action}":
			action := m.pick("tell", "tell", "stop", "start", "del", "del max=3", "deldata", "deldata max=2", "deldata keep={keep}", "label={label}", "move={folder}", "jump")
			if m.refuses(action) {
				action = "tell"
			}
			return m.fill(action)
		case "{keep}":
			free, total, err := m.disk.free(m.disk.root)
			if err != nil {
				m.t.Fatal(err)
			}
			return strconv.FormatUint(min(free+m.random.Uint64N(60<<10), total)>>10, 10) + "K"
		case "{name}":
			return m.pick("one", "one", "one", "one", "two", "two", "two", "ünï", strings.Repeat("n", 60), strings.Repeat("ß", 30), strings.Repeat("n", 61))
		case "{option}":
			return m.pick("max=2G", "min=1M", "not=cam", "once", "once=episode", "seeds=3", "seeds=x", "l=tv", "d=new", "d=/etc", "max=", "1080p")
		case "{feed}":
			return m.tracker.address()
		case "{key}":
			return passkey
		case "{link}":
			return m.pick(m.magnet(m.releases[m.random.IntN(len(m.releases))]), m.magnet(m.releases[m.random.IntN(len(m.releases))]), "magnet:?xt=urn:btih:zz", "https://x.invalid/a.torrent?passkey="+passkey, "http://")
		case "{rate}":
			return m.pick("0", "off", "5M", "100K", "-1", "x", "1.5G", "99999999999T")
		case "{span}":
			return m.pick("2h", "30m", "1d", "0m", "99y", "x")
		case "{time}":
			return m.pick("00:00", "07:30", "14:05", "18:00", "23:59", "24:00", "7", "x")
		case "{often}":
			return m.pick("", "daily", "weekly", "monthly", "x")
		case "{host}":
			return m.pick("tracker.example", "other.example", "new.example", "https://new.example/"+passkey+"/announce", "https://tracker.example/"+passkey, "silent.example", "x")
		case "{sort}":
			return m.pick("name", "downrate", "uprate", "size", "ratio", "age", "upload", "x")
		case "{junk}":
			return m.junk()
		}
		m.t.Errorf("what is %s?", word)
		return word
	})
}

// reference names a torrent, or one that is gone, or none.
func (m *monkey) reference() string {
	hashes := []string{"zzz", "a", "all", ""}
	m.rtorrent.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			hashes = append(hashes, torrent.Hash)
		}
	})
	for _, r := range m.releases[:3] {
		hashes = append(hashes, r.hash)
	}
	hash := strings.ToLower(m.pick(hashes...))
	return hash[:min(len(hash), m.random.IntN(6)+3)]
}

func (m *monkey) filter() string {
	var terms []string
	for range 1 + m.random.IntN(2) {
		term := m.pick("show", "thing", "-film", "1080p|720p", "label:tv", "label:-", "-label:keep", "tracker:example", "tracker:other|linux", "folder:/many", "message:unreg",
			"is:seeding", "is:downloading", "is:stopped", "is:error", "is:unregistered", "is:finished", "is:private", "is:active", "-is:error", "is:seeding|complete",
			"ratio>1", "ratio<3", "size>5K", "size<1M", "age>30d", "seeded>7d", "uploaded>10K", "left>0", "sort:-size", "sort:upload", "limit:3", "lable:x", "ratio>x", `"a b"`)
		terms = append(terms, term)
	}
	return strings.Join(terms, " ")
}

// junk is text that is no command.
func (m *monkey) junk() string {
	switch m.random.IntN(5) {
	case 0:
		return m.pick("", "/", "//", "@", "/@rtelegram_bot", "/list@OtherBot", `"`, `""`, "\n", "a\nb\nc", "\x00", "\u202eabc", "l=", "d=", "=", ":", "-", "|", "is:", "%", "%zz", "\\", "$x", "${x}")
	case 1:
		return strings.Repeat(m.pick("x", "ß", "✨", "👨‍👩‍👧 ", "a "), 1+m.random.IntN(2000))
	}
	runes := make([]rune, 1+m.random.IntN(40))
	for i := range runes {
		for runes[i] = rune(m.random.IntN(0x800)); m.chance(5); {
			runes[i] = rune(m.random.IntN(utf8.MaxRune))
		}
	}
	return strings.ToValidUTF8(string(runes), "?")
}

// monkeyLog is what the bot logs.
type monkeyLog struct {
	mu   sync.Mutex
	text bytes.Buffer
	seen int
}

func (l *monkeyLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *monkeyLog) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func (l *monkeyLog) news() string {
	text := l.all()
	news := text[l.seen:]
	l.seen = len(text)
	return news
}

// A mailbox holds what Telegram has for the bot, until the bot says that it got
// it.
type mailbox struct {
	mu      sync.Mutex
	last    int
	waiting []mail
	hold    bool          // the next confirmation is stuck on the way to Telegram
	news    chan struct{} // is closed when more comes
}

type mail struct {
	id   int
	text string
	at   time.Time
	tap  string
}

// expire drops old updates while the bot is away and returns their tap IDs.
func (b *mailbox) expire() map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	expired := make(map[string]bool)
	b.waiting = slices.DeleteFunc(b.waiting, func(m mail) bool {
		if time.Since(m.at) < oneDay {
			return false
		}
		if m.tap != "" {
			expired[m.tap] = true
		}
		return true
	})
	return expired
}

func (b *mailbox) post(kind string, update map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.last++
	text, err := json.Marshal(map[string]any{"update_id": b.last, kind: update})
	if err != nil {
		panic(err)
	}
	tap, _ := update["id"].(string)
	b.waiting = append(b.waiting, mail{b.last, string(text), time.Now(), tap})
	close(b.news)
	b.news = make(chan struct{})
}

// fetch does what getUpdates does.
func (b *mailbox) fetch(ctx context.Context, offset int, patience time.Duration) (string, error) {
	timeout := time.After(patience)
	for {
		b.mu.Lock()
		if b.hold && offset > b.last {
			b.mu.Unlock()
			<-ctx.Done()
			return "", ctx.Err()
		}
		b.waiting = slices.DeleteFunc(b.waiting, func(m mail) bool { return m.id < offset })
		var texts []string
		for _, m := range b.waiting {
			texts = append(texts, m.text)
		}
		news := b.news
		b.mu.Unlock()
		if len(texts) > 0 {
			return `{"ok":true,"result":[` + strings.Join(texts, ",") + `]}`, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timeout:
			return `{"ok":true,"result":[]}`, nil
		case <-news:
		}
	}
}

// find returns where a file is that was beneath the root at path: there, or, when
// it may have moved, wherever one of its name has its data. It is "" when it is
// gone.
func (d *fakeDisk) find(path string, data []byte, moves bool) (found string) {
	holds := func(path string) bool {
		got, err := os.ReadFile(path)
		return err == nil && bytes.Equal(got, data)
	}
	if holds(filepath.Join(d.root, filepath.FromSlash(path))) {
		return path
	}
	if !moves {
		return ""
	}
	filepath.WalkDir(d.root, func(at string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() == filepath.Base(path) && holds(at) {
			found, _ = filepath.Rel(d.root, at)
			return fs.SkipAll
		}
		return nil
	})
	return filepath.ToSlash(found)
}
