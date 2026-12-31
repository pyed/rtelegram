package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pyed/rtapi"
)

func TestTrackerChanges(t *testing.T) {
	const key = "/s3cret/announce?a=%2F&b"
	for _, test := range []struct{ from, to, address, want string }{
		// A host alone leaves everything else as it is.
		{"old.org", "new.org", "http://old.org" + key, "http://new.org" + key},
		{"OLD.org", "New.org", "https://old.ORG:2710" + key, "https://New.org:2710" + key},
		{"old.org", "new.org:8080", "http://old.org:2710" + key, "http://new.org:8080" + key},
		{"old.org", "new.org", "udp://old.org:1337", "udp://new.org:1337"},
		{"old.org", "new.org", "http://me:word@old.org/x@y", "http://me:word@new.org/x@y"},
		{"old.org", "[2001:db8::1]", "http://old.org:80?x", "http://[2001:db8::1]:80?x"},
		{"old.org", "new.org", "http://old.org#x", "http://new.org#x"},
		// With a scheme, the port is what that says.
		{"old.org", "https://new.org", "http://old.org:2710" + key, "https://new.org" + key},
		{"old.org", "HTTPS://new.org:8443/", "http://old.org" + key, "https://new.org:8443" + key},
		{"http://old.org", "https://old.org", "http://old.org" + key, "https://old.org" + key},
		// A port, or a scheme, chooses.
		{"old.org:2710", "new.org", "http://old.org:2710/", "http://new.org:2710/"},
		{"old.org:2710", "new.org", "http://old.org:2711/", ""},
		{"old.org:2710", "new.org", "http://old.org/", ""},
		{"old.org:80", "new.org", "http://old.org/", "http://new.org/"},
		{"old.org:443", "new.org", "https://old.org/", "https://new.org/"},
		{"old.org:443", "new.org", "http://old.org/", ""},
		{"http://old.org", "new.org", "https://old.org/", ""},
		{"http://old.org", "new.org", "http://old.org/", "http://new.org/"},
		// A whole address takes the place of all.
		{"old.org", "http://new.org/key", "udp://old.org:1337/x", "http://new.org/key"},
		{"old.org", "HTTP://new.org/?key", "http://old.org/", "http://new.org/?key"},
		{"http://old.org/one", "http://old.org/two", "http://old.org/one", "http://old.org/two"},
		{"http://old.org/one", "http://old.org/two", "http://old.org/three", ""},
		{"http://old.org/one", "http://old.org/two", "http://old.org/ONE", ""},
		{"HTTP://old.org/one", "new.org", "http://old.org/one", "http://new.org/one"},
		{"http://a:b@old.org", "http://c:d@old.org", "http://a:b@old.org", "http://c:d@old.org"},
		// Others stay.
		{"old.org", "new.org", "http://tracker.old.org/", ""},
		{"old.org", "new.org", "http://old.org.example/", ""},
		{"old.org", "new.org", "http://new.org/?old.org", ""},
		{"old.org", "new.org", "dht://", ""},
		{"old.org", "new.org", "", ""},
	} {
		change, err := parseTrackerChange(test.from, test.to)
		if err != nil {
			t.Errorf("%s to %s: %v", test.from, test.to, err)
			continue
		}
		want, changes := test.want, test.want != ""
		if !changes {
			want = test.address
		}
		if got := change.next(test.address); got != want || change.changes(test.address) != changes {
			t.Errorf("%s to %s: %s became %s, want %s", test.from, test.to, test.address, got, want)
		}
	}
	for _, test := range []struct{ from, to, says string }{
		{"", "new.org", "OLD is neither a host"},
		{"old.org", "http:///s3cret", "NEW is neither a host"},
		{"old.org", "new.org/s3cret", "NEW is an address without the http://"},
		{"old.org?s3cret", "new.org", "OLD is an address without the http://"},
		{"old.org", "s3cret@new.org", "NEW is an address without the http://"},
		{"old.org", "ftp://new.org/s3cret", "NEW has to begin with http://"},
		{"dht://old.org", "new.org", "OLD has to begin with http://"},
		{"old.org", "http://new.org:s3cret/", "NEW is neither a host"},
		{"old.org", "http://new.org/s3cret\x7f", "NEW is neither a host"},
		{"old.org", "udp://new.org/s3cret", "NEW needs a port"},
	} {
		if _, err := parseTrackerChange(test.from, test.to); err == nil || !strings.HasPrefix(err.Error(), test.says) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s to %s: %v, want %s", test.from, test.to, err, test.says)
		}
	}
}

// A retrackBench has torrents whose tracker moves from old.example to
// new.example.
type retrackBench struct {
	*testing.T
	app      *application
	telegram *fakeTelegram
	rtorrent *fakeRtorrent
	logs     *bytes.Buffer
	// asked are the torrents that a tracker was asked about, with its host.
	asked []string
}

const oldKeyPath = "/s3cret/announce"

func newRetrackBench(t *testing.T, torrents ...*rtapi.Torrent) *retrackBench {
	t.Helper()
	bench := &retrackBench{T: t, logs: &bytes.Buffer{}}
	bench.app, bench.telegram, bench.rtorrent = buttonApp(t, torrents)
	bench.app.logger = log.New(bench.logs, "", 0)
	bench.app.trackerPatience = 2 * time.Second
	bench.answers(nil)
	t.Cleanup(func() {
		if strings.Contains(bench.logs.String(), "s3cret") {
			t.Errorf("the log has the passkey: %s", bench.logs)
		}
	})
	return bench
}

// tracked is a torrent named after its hash, with a tracker at each of hosts.
func (b *retrackBench) tracked(letter, state string, hosts ...string) *rtapi.Torrent {
	b.Helper()
	torrent := &rtapi.Torrent{Name: "torrent " + letter, Hash: strings.Repeat(letter, 40), State: state, Size: 10, Completed: 10}
	var trackers []rtapi.Tracker
	for i, host := range hosts {
		address := "http://" + host + oldKeyPath
		if host == "dht://" {
			address = host
		}
		trackers = append(trackers, rtapi.Tracker{Address: address, Enabled: true, Group: i})
	}
	torrent.Tracker, _ = url.Parse(trackers[0].Address)
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.torrents = append(f.torrents, torrent)
		f.setTrackers(torrent, trackers)
	})
	return torrent
}

// answers sets what the tracker at new.example has against torrents, by name;
// "silent" is no answer.
func (b *retrackBench) answers(refusals map[string]string) {
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.tracker = func(host string, torrent *rtapi.Torrent) (string, bool) {
			b.asked = append(b.asked, torrent.Name+" at "+host)
			refusal := refusals[torrent.Name]
			if host != "new.example" {
				refusal = ""
			}
			return refusal, refusal != "silent"
		}
	})
}

// uses tells which trackers torrents have, by the last letters of their names:
// "A=old B=new".
func (b *retrackBench) uses() string {
	var uses []string
	b.rtorrent.set(func(f *fakeRtorrent) {
		for _, torrent := range f.torrents {
			hosts := strings.NewReplacer("http://", "", "https://", "", ".example", "", oldKeyPath, "", "/other", "*").Replace(f.usesTrackers(torrent))
			uses = append(uses, strings.TrimPrefix(torrent.Name, "torrent ")+"="+strings.ReplaceAll(hosts, " ", "+"))
		}
	})
	return strings.Join(uses, " ")
}

// press taps a button under the message, waits for what it does, and returns the
// message then.
func (b *retrackBench) press(message sentMessage, data string) sentMessage {
	b.Helper()
	press(b.app, master, message.messageID, data)
	b.app.wg.Wait()
	edited := lastEdit(b.T, b.telegram)
	if strings.Contains(edited.text, "s3cret") {
		b.Errorf("the message has the passkey: %s", edited.text)
	}
	return edited
}

func (b *retrackBench) ask(text string) sentMessage {
	b.Helper()
	command(b.app, text)
	message := nextSent(b.T, b.telegram)
	if strings.Contains(message.text, "s3cret") {
		b.Errorf("the message has the passkey: %s", message.text)
	}
	return message
}

func TestRetrack(t *testing.T) {
	b := newRetrackBench(t)
	b.tracked("A", rtapi.Seeding, "old.example", "other.example")
	b.tracked("B", rtapi.Stopped, "old.example")
	b.tracked("C", rtapi.Leeching, "old.example", "dht://")
	b.tracked("D", rtapi.Seeding, "other.example")
	b.tracked("E", rtapi.Leeching, "old.example").Name = "torrent E.meta"
	b.tracked("F", rtapi.Seeding, "old.example")
	b.app.state.data.Rules = []torrentRule{{Name: "clean up", Action: bulkDel, Filter: "ratio>2 -tracker:old", Paused: true}, {Name: "other", Action: bulkStop, Filter: "old.example", Paused: true}}

	question := b.ask("retrack old.example https://new.example")
	if want := "Have 4 torrents use the tracker at https://new.example instead of http://old.example?\n• torrent A\n• torrent B\n• torrent C\n• torrent F\n\n" +
		"Not these magnet links, until rTorrent has their details:\n• torrent E.meta\n\nOne of them tries it first. The others follow only if the tracker takes it."; question.text != want {
		t.Errorf("it asks %q\nwant    %q", question.text, want)
	}
	if got := buttonTexts(question.buttons); !slices.Equal(got, []string{"✅ Change=rt:go", "Cancel=rt:no"}) {
		t.Errorf("the buttons are %q", got)
	}
	if got := b.uses(); got != "A=old+other B=old C=old+dht:// D=other E.meta=old F=old" {
		t.Errorf("before the answer, %s", got)
	}

	// One that has gone meanwhile, or has come, is not touched.
	b.rtorrent.set(func(f *fakeRtorrent) { f.torrents = slices.Delete(f.torrents, 5, 6) })
	b.tracked("G", rtapi.Seeding, "old.example")
	done := b.press(question, "rt:go")
	if want := "Changed the tracker of 3 torrents to https://new.example.\n• torrent A\n• torrent B\n• torrent C\n\n" +
		"The tracker takes torrent C. rTorrent asks it about each of the others when that is next due, mostly within the hour. /errors shows any that it refuses.\n\n" +
		"Rules that name the old tracker name new.example as well now: clean up\n\nTo go back: /retrack https://new.example http://old.example"; done.text != want {
		t.Errorf("it says %q\nwant   %q", done.text, want)
	}
	if len(done.buttons) != 0 || !slices.Equal(done.code, []string{"/retrack https://new.example http://old.example"}) {
		t.Errorf("with the buttons %v, a tap copies %q", done.buttons, done.code)
	}
	if got := b.uses(); got != "A=new+other B=new C=new+dht:// D=other E.meta=old G=old" {
		t.Errorf("after it, %s", got)
	}
	if want := []string{"torrent C at new.example"}; !slices.Equal(b.asked, want) {
		t.Errorf("it announced %q, want %q", b.asked, want)
	}
	var steps []string
	for _, edit := range b.telegram.edits {
		steps = append(steps, strings.SplitN(edit.text, "\n", 2)[0])
	}
	if want := []string{"Working on it…", "Asking https://new.example about torrent C first…", "https://new.example takes torrent C. Changing the others…", "Changed the tracker of 3 torrents to https://new.example."}; !slices.Equal(steps, want) {
		t.Errorf("meanwhile it said %q", steps)
	}
	b.rtorrent.set(func(f *fakeRtorrent) {
		if got := string(f.metainfo[strings.Repeat("B", 40)]); !strings.HasPrefix(got, "d8:announce35:https://new.example/s3cret/announce4:info") {
			t.Errorf("the .torrent file of B is %s", got)
		}
	})
	if got := []string{b.app.state.data.Rules[0].Filter, b.app.state.data.Rules[1].Filter}; !slices.Equal(got, []string{"ratio>2 -tracker:old|new.example", "old.example"}) {
		t.Errorf("the rules are for %q", got)
	}

	// Its buttons are gone, and going back works the same way.
	press(b.app, master, question.messageID, "rt:go")
	if answer := lastAnswer(t, b.telegram); !strings.Contains(answer.text, "expired") {
		t.Errorf("a second tap: %+v", answer)
	}
	b.asked = nil
	back := b.press(b.ask(done.code[0]), "rt:go")
	if !strings.HasPrefix(back.text, "Changed the tracker of 3 torrents to http://old.example.") || strings.Contains(back.text, "Rules") {
		t.Errorf("going back: %q", back.text)
	}
	if got := b.uses(); got != "A=old+other B=old C=old+dht:// D=other E.meta=old G=old" {
		t.Errorf("after going back, %s", got)
	}
	if logs := b.logs.String(); logs != "" {
		t.Errorf("it logged %s", logs)
	}
}

func TestRetrackOneTorrent(t *testing.T) {
	b := newRetrackBench(t)
	b.tracked("A", rtapi.Seeding, "old.example")
	question := b.ask("retrack http://old.example" + oldKeyPath + " http://old.example/other/announce")
	if want := "Have torrent A use the address you gave, at http://old.example, instead of the one at http://old.example?\n\nIt goes back to the old one if the tracker does not take it."; question.text != want {
		t.Errorf("it asks %q, want %q", question.text, want)
	}
	done := b.press(question, "rt:go")
	// How to go back would tell the passkey.
	if want := "Changed the tracker of torrent A to http://old.example.\n\nThe tracker takes it."; done.text != want {
		t.Errorf("it says %q, want %q", done.text, want)
	}
	if got := b.uses(); got != "A=old*/announce" {
		t.Errorf("after it, %s", got)
	}
}

func TestRetrackIsAskedFirst(t *testing.T) {
	b := newRetrackBench(t)
	b.tracked("A", rtapi.Seeding, "old.example")
	b.tracked("B", rtapi.Seeding, "new.example")
	b.tracked("C", rtapi.Seeding, "tracker.old.example")
	question := b.ask("retrack old.example new.example")
	if done := b.press(question, "rt:no"); done.text != "No tracker was changed." || len(done.buttons) != 0 {
		t.Errorf("after Cancel: %+v", done)
	}
	press(b.app, master, question.messageID, "rt:go")
	if answer := lastAnswer(t, b.telegram); !strings.Contains(answer.text, "expired") {
		t.Errorf("after Cancel, Change: %+v", answer)
	}
	press(b.app, master, b.ask("list").messageID, "rt:go")
	if answer := lastAnswer(t, b.telegram); answer.text != "This button no longer applies." {
		t.Errorf("under a list: %+v", answer)
	}
	question = b.ask("retrack old.example new.example")
	press(b.app, master, question.messageID, "rt:maybe")
	if answer := lastAnswer(t, b.telegram); answer.text != "This button no longer applies." || !answer.alert {
		t.Errorf("another button: %+v", answer)
	}
	for text, want := range map[string]string{
		"retrack":                               retrackUsage,
		"retrack old.example":                   retrackUsage,
		"retrack old.example new.example third": retrackUsage,
		"retrack old.example new.example/x":     "retrack: NEW is an address without the http://, https://, or udp:// that it begins with",
		"retrack example.org new.example":       "No torrent uses a tracker at example.org. /trackers lists those there are.",
		"retrack t.old.example new.example":     "No torrent uses a tracker at t.old.example. Did you mean one of these?\n• old.example: 1 torrent\n• tracker.old.example: 1 torrent",
		"retrack http://new.example/1 a.org":    "No torrent uses that address at new.example. Did you mean one of these?\n• new.example: 1 torrent",
		"retrack new.example new.example":       "Nothing to change: 1 torrent at new.example already have that address.",
	} {
		if got := b.ask(text); got.text != want || len(got.buttons) > 0 {
			t.Errorf("%s: %q, want %q", text, got.text, want)
		}
	}
	b.rtorrent.set(func(f *fakeRtorrent) { f.torrents[0].Name += ".meta" })
	if got := b.ask("retrack old.example new.example"); got.text != "Only magnet links use it so far. Ask again once rTorrent has their details:\n• torrent A.meta" {
		t.Errorf("of a magnet link: %q", got.text)
	}
	if got := b.uses(); got != "A.meta=old B=new C=tracker.old" || len(b.asked) > 0 {
		t.Errorf("in the end, %s, and it announced %q", got, b.asked)
	}
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.multicall2": true} })
	if got := b.ask("retrack old.example new.example"); got.text != "retrack: rTorrent refused: refused" {
		t.Errorf("without an answer: %q", got.text)
	}
}

// Addresses that differ have a key of their own, or are of different kinds.
func TestRetrackToOneAddress(t *testing.T) {
	b := newRetrackBench(t)
	torrent := b.tracked("B", rtapi.Stopped, "old.example") // which comes second, by its name
	b.tracked("A", rtapi.Seeding, "old.example")
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.setTrackers(torrent, []rtapi.Tracker{{Address: "https://old.example/s3cret", Enabled: true}, {Address: "udp://old.example:1", Enabled: true}, {Address: "http://old.example/off"}})
	})
	question := b.ask("retrack old.example http://new.example/s3cret")
	if want := "Have 2 torrents use the address you gave, at http://new.example, instead of the one at http://old.example and https://old.example and udp://old.example:1?\n• torrent A\n• torrent B\n\n" +
		"⚠️ They have 3 different addresses there, and would all get the same one. That is wrong if each has a key of its own.\n\nOne of them tries it first."; !strings.HasPrefix(question.text, want) {
		t.Errorf("it asks %q, want %q", question.text, want)
	}
	// With only the host given, each keeps its own.
	question = b.ask("retrack old.example new.example")
	if strings.Contains(question.text, "⚠️") || !strings.Contains(question.text, " at http://new.example and https://new.example and udp://new.example:1 instead of ") {
		t.Errorf("it asks %q", question.text)
	}
	done := b.press(question, "rt:go")
	if strings.Contains(done.text, "To go back") {
		t.Errorf("it says %q", done.text)
	}
	b.rtorrent.set(func(f *fakeRtorrent) {
		if got := f.usesTrackers(torrent); got != "https://new.example/s3cret udp://new.example:1" {
			t.Errorf("B has %s", got)
		}
	})
}

// A torrent that the new tracker does not take goes back to the old one, and the
// others stay with it.
func TestRetrackThatIsRefused(t *testing.T) {
	const back = "\n\nSo no tracker was changed. Look at the new address again, or change it anyway."
	for _, test := range []struct {
		name    string
		answers map[string]string
		asked   string // about which it asks the new tracker
		says    string
	}{
		{"for good", map[string]string{"torrent A": "Invalid passkey"}, "A", "http://new.example does not take it:\n• torrent A: Invalid passkey"},
		{"in silence", map[string]string{"torrent A": "silent"}, "A", "http://new.example does not take it:\n• torrent A: no answer within 0s"},
		{"for want of a tracker", map[string]string{"torrent A": "[Couldn't connect to server]"}, "A", "http://new.example does not take it:\n• torrent A: Couldn't connect to server"},
		{"without a reason", map[string]string{"torrent A": "[]"}, "A", "http://new.example does not take it:\n• torrent A: it does not say why"},
		// This may be about the torrent alone.
		{"as unknown", map[string]string{"torrent A": "Unregistered torrent", "torrent B": "Torrent not found", "torrent C": "unregistered torrent"}, "ABC",
			"http://new.example does not take it:\n• torrent A: Unregistered torrent\n• torrent B: Torrent not found\n• torrent C: unregistered torrent"},
		{"at last for good", map[string]string{"torrent A": "Unregistered torrent", "torrent B": "Your account is banned"}, "AB",
			"http://new.example does not take it:\n• torrent A: Unregistered torrent\n• torrent B: Your account is banned"},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := newRetrackBench(t)
			for _, letter := range []string{"A", "B", "C", "D"} {
				b.tracked(letter, rtapi.Seeding, "old.example")
			}
			b.app.state.data.Rules = []torrentRule{{Name: "films", Action: bulkStop, Filter: "tracker:old.example", Paused: true}}
			b.app.trackerPatience = 100 * time.Millisecond
			b.answers(test.answers)
			refused := b.press(b.ask("retrack old.example new.example"), "rt:go")
			if refused.text != test.says+back || !slices.Equal(buttonTexts(refused.buttons), []string{"Change anyway=rt:go", "Leave it=rt:no"}) {
				t.Errorf("it says %q with %q, want %q", refused.text, buttonTexts(refused.buttons), test.says+back)
			}
			if got := b.uses(); got != "A=old B=old C=old D=old" {
				t.Errorf("after it, %s", got)
			}
			var want []string
			for _, letter := range test.asked {
				want = append(want, "torrent "+string(letter)+" at new.example", "torrent "+string(letter)+" at old.example")
			}
			if !slices.Equal(b.asked, want) {
				t.Errorf("it announced %q, want %q", b.asked, want)
			}
			if got := b.app.state.data.Rules[0].Filter; got != "tracker:old.example" {
				t.Errorf("the rule is for %s", got)
			}

			// It can be done all the same.
			b.asked = nil
			done := b.press(refused, "rt:go")
			if want := "Changed the tracker of 4 torrents to http://new.example.\n• torrent A\n• torrent B\n• torrent C\n• torrent D\n\n" +
				"rTorrent asks it when each is next due, mostly within the hour. /errors shows any that it refuses.\n\nRules that name the old tracker name new.example as well now: films\n\n" +
				"To go back: /retrack http://new.example http://old.example"; done.text != want {
				t.Errorf("it says %q, want %q", done.text, want)
			}
			if got := b.uses(); got != "A=new B=new C=new D=new" || len(b.asked) > 0 {
				t.Errorf("after doing it anyway, %s, and it announced %q", got, b.asked)
			}
		})
	}
}

// Only a torrent that has no other tracker tells what the new one says, and one
// that the old one refused comes last.
func TestWhichTorrentTriesATracker(t *testing.T) {
	refused := func(torrent *rtapi.Torrent, why string) {
		torrent.State, torrent.Message = rtapi.Error, `Tracker: [Failure reason "`+why+`"]`
	}
	b := newRetrackBench(t)
	b.tracked("A", rtapi.Stopped, "old.example")
	b.tracked("B", rtapi.Seeding, "old.example", "other.example")
	question := b.ask("retrack old.example new.example")
	if !strings.HasSuffix(question.text, "\n\nNone of them can try it first, as none runs with only this tracker.") {
		t.Errorf("it asks %q", question.text)
	}
	if done := b.press(question, "rt:go"); !strings.Contains(done.text, "\n\nrTorrent asks it when each is next due") || len(b.asked) > 0 {
		t.Errorf("it announced %q, and says %q", b.asked, done.text)
	}

	b = newRetrackBench(t)
	refused(b.tracked("A", rtapi.Error, "old.example"), "Unregistered torrent")
	refused(b.tracked("B", rtapi.Error, "old.example"), "Invalid passkey")
	b.tracked("C", rtapi.Error, "old.example").Message = "Tracker: [Timeout was reached]"
	b.answers(map[string]string{"torrent A": "Torrent not found", "torrent B": "Torrent not found", "torrent C": "Torrent not found"})
	b.app.trackerPatience = 100 * time.Millisecond
	b.press(b.ask("retrack old.example new.example"), "rt:go")
	tried := slices.DeleteFunc(b.asked, func(asked string) bool { return !strings.HasSuffix(asked, "new.example") })
	if want := []string{"torrent C at new.example", "torrent B at new.example", "torrent A at new.example"}; !slices.Equal(tried, want) {
		t.Errorf("it tried %q, want %q", tried, want)
	}

	// The second that it takes speaks for all.
	b = newRetrackBench(t)
	b.tracked("A", rtapi.Seeding, "old.example")
	b.tracked("B", rtapi.Seeding, "old.example")
	b.answers(map[string]string{"torrent A": "Torrent not found"})
	b.app.trackerPatience = 2 * time.Second
	if done := b.press(b.ask("retrack old.example new.example"), "rt:go"); !strings.Contains(done.text, "The tracker takes torrent B.") || b.uses() != "A=new B=new" {
		t.Errorf("it says %q, and %s", done.text, b.uses())
	}
}

// What an earlier try left of the new tracker does not count as its answer.
func TestRetrackAfterAnEarlierTry(t *testing.T) {
	b := newRetrackBench(t)
	torrent := b.tracked("A", rtapi.Seeding, "old.example")
	hour := uint64(time.Now().Add(-time.Hour).Unix())
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.setTrackers(torrent, append(f.trackersOf(torrent), rtapi.Tracker{Address: "http://new.example" + oldKeyPath, Answers: 3, Answered: hour, Failures: 2, Failed: hour}))
	})
	b.answers(map[string]string{"torrent A": "silent"})
	b.app.trackerPatience = 100 * time.Millisecond
	if refused := b.press(b.ask("retrack old.example new.example"), "rt:go"); !strings.Contains(refused.text, "no answer within") {
		t.Errorf("in silence it says %q", refused.text)
	}
	b.answers(map[string]string{"torrent A": "no"})
	b.app.trackerPatience = 2 * time.Second
	if refused := b.press(b.ask("retrack old.example new.example"), "rt:go"); !strings.Contains(refused.text, "torrent A: no\n") {
		t.Errorf("refused, it says %q", refused.text)
	}
	b.answers(nil)
	if done := b.press(b.ask("retrack old.example new.example"), "rt:go"); !strings.Contains(done.text, "The tracker takes it.") {
		t.Errorf("taken, it says %q", done.text)
	}
}

// The old tracker's answer, late as it may be, does not count as the new one's.
func TestRetrackWhenTheOldTrackerAnswers(t *testing.T) {
	b := newRetrackBench(t)
	torrent := b.tracked("A", rtapi.Seeding, "old.example")
	b.answers(map[string]string{"torrent A": "silent"})
	b.app.trackerPatience = 100 * time.Millisecond
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.tracker.insert" {
				trackers := slices.Clone(f.trackersOf(torrent))
				trackers[0].Answered = uint64(time.Now().Unix())
				f.setTrackers(torrent, trackers)
			}
		}
	})
	if refused := b.press(b.ask("retrack old.example new.example"), "rt:go"); !strings.Contains(refused.text, "no answer within") {
		t.Errorf("it says %q", refused.text)
	}
}

// A torrent goes back to the address it used, not to one that was disabled.
func TestRetrackBackToWhatWasUsed(t *testing.T) {
	b := newRetrackBench(t)
	torrent := b.tracked("A", rtapi.Seeding, "old.example")
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.setTrackers(torrent, append(f.trackersOf(torrent), rtapi.Tracker{Address: "udp://old.example:1"}))
	})
	b.answers(map[string]string{"torrent A": "no"})
	b.press(b.ask("retrack old.example http://new.example/s3cret/announce"), "rt:go")
	if got := b.uses(); got != "A=old" {
		t.Errorf("after a refusal, %s", got)
	}
}

func TestRetrackInTrouble(t *testing.T) {
	bench := func() (*retrackBench, sentMessage) {
		b := newRetrackBench(t)
		for _, letter := range []string{"A", "B", "C"} {
			b.tracked(letter, rtapi.Seeding, "old.example")
		}
		return b, b.ask("retrack old.example new.example")
	}
	file := func(letter string) string { return strings.Repeat(letter, 40) + ".torrent" }

	// The first cannot change, so nothing does.
	b, question := bench()
	b.rtorrent.set(func(f *fakeRtorrent) { f.immovable = map[string]string{file("A"): "Read-only file system"} })
	done := b.press(question, "rt:go")
	if want := "No tracker was changed, except perhaps that of torrent A: replace trackers: rTorrent cannot change /session/" + file("A") + ": Read-only file system"; done.text != want || b.uses() != "A=old B=old C=old" {
		t.Errorf("it says %q, and %s, want %q", done.text, b.uses(), want)
	}
	// Another cannot.
	b, question = bench()
	b.rtorrent.set(func(f *fakeRtorrent) { f.immovable = map[string]string{file("B"): "No space left on device"} })
	done = b.press(question, "rt:go")
	if want := "retrack: done for 1 of 2 torrents.\n\nrTorrent refused 1:\n• torrent B: rTorrent cannot change /session/" + file("B") + ": No space left on device\n\n" +
		"Once that is solved, the same command changes the rest."; done.text != want || b.uses() != "A=new B=old C=new" {
		t.Errorf("it says %q, and %s, want %q", done.text, b.uses(), want)
	}
	// None is left by then, or rTorrent does not say.
	b, question = bench()
	b.rtorrent.set(func(f *fakeRtorrent) { f.torrents = nil })
	if done = b.press(question, "rt:go"); done.text != "No tracker was changed: none of those torrents uses the old address any more." {
		t.Errorf("without torrents it says %q", done.text)
	}
	b, question = bench()
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.multicall2": true} })
	if done = b.press(question, "rt:go"); done.text != "No tracker was changed: rTorrent refused: refused" {
		t.Errorf("without a list it says %q", done.text)
	}
	// A tracker that cannot be asked is not taken for one that agrees.
	b, question = bench()
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"d.tracker_announce": true} })
	if done = b.press(question, "rt:go"); !strings.Contains(done.text, "torrent A: rTorrent refused: refused") || b.uses() != "A=old B=old C=old" {
		t.Errorf("when it cannot announce, it says %q, and %s", done.text, b.uses())
	}
	// Rules that would act on the wrong torrents keep the trackers as they are.
	b, question = bench()
	b.app.state.path = t.TempDir() // which is no file
	b.app.state.data.Rules = []torrentRule{{Name: "clean up", Action: bulkDel, Filter: "-tracker:old", Paused: true}}
	if done = b.press(question, "rt:go"); !strings.HasPrefix(done.text, "The other trackers were not changed, since rules that name the old one could not be saved: ") || b.uses() != "A=new B=old C=old" {
		t.Errorf("when rules cannot be saved, it says %q, and %s", done.text, b.uses())
	}
	// Which does not matter when there are none.
	b, question = bench()
	b.app.state.path = t.TempDir()
	if done = b.press(question, "rt:go"); !strings.HasPrefix(done.text, "Changed the tracker of 3 torrents") || b.uses() != "A=new B=new C=new" {
		t.Errorf("without rules, it says %q, and %s", done.text, b.uses())
	}
}

// Torrents that are removed while trackers change are no trouble.
func TestRetrackWhileTorrentsGo(t *testing.T) {
	for _, test := range []struct{ on, gone, want, uses, asked string }{
		{"session.path", "A", "Changed the tracker of 2 torrents to http://new.example.\n• torrent B\n• torrent C\n\nThe tracker takes torrent B. ", "B=new C=new", "torrent B at new.example"},
		{"d.tracker_announce", "A", "Changed the tracker of 2 torrents to http://new.example.\n• torrent B\n• torrent C\n\nThe tracker takes torrent B. ", "B=new C=new", "torrent B at new.example"},
		{"d.tracker_announce", "B", "Changed the tracker of 2 torrents to http://new.example.\n• torrent A\n• torrent C\n\nThe tracker takes torrent A. ", "A=new C=new", "torrent A at new.example"},
		{"d.tracker_announce", "BC", "Changed the tracker of torrent A to http://new.example.\n\nThe tracker takes it.", "A=new", "torrent A at new.example"},
		{"d.tracker_announce t.multicall", "A", "Changed the tracker of 2 torrents to http://new.example.\n• torrent B\n• torrent C\n\nThe tracker takes torrent B. ", "B=new C=new", "torrent A at new.example, torrent B at new.example"},
		{"session.path", "ABC", "No tracker was changed: those torrents are gone.", "", ""},
	} {
		b := newRetrackBench(t)
		for _, letter := range []string{"A", "B", "C"} {
			b.tracked(letter, rtapi.Seeding, "old.example")
		}
		question := b.ask("retrack old.example new.example")
		b.rtorrent.set(func(f *fakeRtorrent) {
			calls := strings.Fields(test.on)
			f.onCall = func(method string) {
				if method == calls[0] {
					calls = calls[1:]
				}
				if len(calls) == 0 {
					f.onCall = nil
					f.torrents = slices.DeleteFunc(f.torrents, func(torrent *rtapi.Torrent) bool { return strings.Contains(test.gone, torrent.Hash[:1]) })
				}
			}
		})
		start := time.Now()
		if done := b.press(question, "rt:go"); !strings.HasPrefix(done.text, test.want) || b.uses() != test.uses || strings.Join(b.asked, ", ") != test.asked {
			t.Errorf("without %s at %s, it says %q, %s, and it asked about %q", test.gone, test.on, done.text, b.uses(), b.asked)
		}
		if took := time.Since(start); took > b.app.trackerPatience/2 {
			t.Errorf("without %s at %s, it waited %s", test.gone, test.on, took)
		}
		if logs := b.logs.String(); logs != "" {
			t.Errorf("without %s at %s, it logged %s", test.gone, test.on, logs)
		}
	}
	// That they are gone does not hide what else is wrong.
	b := newRetrackBench(t)
	for _, letter := range []string{"A", "B", "C"} {
		b.tracked(letter, rtapi.Stopped, "old.example")
	}
	question := b.ask("retrack old.example new.example")
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.immovable = map[string]string{strings.Repeat("B", 40) + ".torrent": "No space left on device"}
		f.onCall = func(method string) {
			if method == "session.path" {
				f.onCall, f.torrents = nil, f.torrents[1:]
			}
		}
	})
	if done := b.press(question, "rt:go"); !strings.HasPrefix(done.text, "retrack: done for 1 of 3 torrents.\n\nrTorrent refused 2:") || b.uses() != "B=old C=new" {
		t.Errorf("with something else wrong, it says %q, and %s", done.text, b.uses())
	}
	plan := &retrackPlan{torrents: slices.Clone(b.rtorrent.torrents)}
	err := &rtapi.BatchError{Err: context.DeadlineExceeded, Failed: map[string]error{plan.torrents[0].Hash: rtapi.ErrNotFound}, Unconfirmed: []string{plan.torrents[1].Hash}}
	if got := plan.withoutGone(err); got != err || len(plan.torrents) != 1 {
		t.Errorf("without an answer about one, it says %v, and goes on with %d", got, len(plan.torrents))
	}

	// All of them may be gone when none was tried first.
	b = newRetrackBench(t)
	b.tracked("A", rtapi.Stopped, "old.example")
	b.tracked("B", rtapi.Stopped, "old.example")
	question = b.ask("retrack old.example new.example")
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "session.path" {
				f.onCall, f.torrents = nil, nil
			}
		}
	})
	if done := b.press(question, "rt:go"); done.text != "No tracker was changed: those torrents are gone." {
		t.Errorf("of stopped torrents that all went, it says %q", done.text)
	}
}

// The message says how far it is, as changing thousands takes minutes.
func TestProgressOfRetracking(t *testing.T) {
	b := newRetrackBench(t)
	const hexDigits = "0123456789ABCDEF"
	for _, digit := range hexDigits {
		b.tracked(string(digit), rtapi.Stopped, "old.example")
	}
	b.rtorrent.set(func(f *fakeRtorrent) {
		for i := range 24 { // more than are changed together
			torrent := *f.torrents[0]
			torrent.Name, torrent.Hash = fmt.Sprintf("more %d", i), fmt.Sprintf("%02X%s", i, strings.Repeat("F", 38))
			f.torrents = append(f.torrents, &torrent)
		}
		f.trackers = nil // which says that each has the one it lists
	})
	b.app.noLive, b.app.interval = false, 5*time.Millisecond
	question := b.ask("retrack old.example new.example")
	stall := make(chan struct{})
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.save_resume" { // the first of them are done
				f.onCall, f.stall = nil, stall
			}
		}
	})
	told := make(chan struct{})
	var once sync.Once
	b.telegram.onEdit = func(text string) {
		if text == "Changing trackers: 25 of 40 torrents…" {
			once.Do(func() { close(told) })
		}
	}
	press(b.app, master, question.messageID, "rt:go")
	select {
	case <-told:
	case <-time.After(5 * time.Second):
		t.Error("it does not say how far it is")
	}
	close(stall)
	b.app.wg.Wait()
	if done := lastEdit(t, b.telegram); !strings.HasPrefix(done.text, "Changed the tracker of 40 torrents to http://new.example.") {
		t.Errorf("in the end it says %q", done.text)
	}
}

// Should the bot stop while a tracker is asked, the torrent goes back.
func TestRetrackWhenTheBotStops(t *testing.T) {
	b := newRetrackBench(t)
	b.tracked("A", rtapi.Seeding, "old.example")
	b.answers(map[string]string{"torrent A": "silent"})
	b.app.trackerPatience = time.Hour
	change, err := parseTrackerChange("old.example", "new.example")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.onCall = func(method string) {
			if method == "d.tracker_announce" {
				time.AfterFunc(10*time.Millisecond, cancel)
			}
		}
	})
	start := time.Now()
	if answer, err := b.app.tryTracker(ctx, change, b.rtorrent.torrents[0]); err != nil || answer == "" || time.Since(start) > 5*time.Second {
		t.Errorf("after %s: %q, %v", time.Since(start), answer, err)
	}
	if got := b.uses(); got != "A=old" {
		t.Errorf("after it, %s", got)
	}
}

func TestRenamingTrackersInFilters(t *testing.T) {
	for filter, want := range map[string]string{
		"tracker:old.example":                        "tracker:old.example|new.org",
		"ratio>2 -tracker:OLD label:tv":              "ratio>2 -tracker:OLD|new.org label:tv",
		"Tracker:other|old tracker:old.example":      "Tracker:other|old|new.org tracker:old.example|new.org",
		"tracker:\"old.example\" x":                  "tracker:\"old.example\"|new.org x",
		"tracker:t.old.example":                      "",
		"tracker:example.org -tracker:other":         "",
		"tracker:old|new.org":                        "",
		"tracker:old|org":                            "",
		"old.example my-tracker:old \"tracker:old\"": "",
		"": "",
	} {
		if want == "" {
			want = filter
		}
		if got := renameTracker(filter, "old.example", "New.org"); !strings.EqualFold(got, want) {
			t.Errorf("%q became %q, want %q", filter, got, want)
		}
		if _, err := parseFilter(want); err != nil && filter != "" && !strings.Contains(filter, "my-tracker") {
			t.Errorf("%q: %v", want, err)
		}
	}
}

// A torrent whose tracker moved has two until rTorrent restarts, of which one is
// disabled, and the other can have deleted it.
func TestUnregisteredAfterRetracking(t *testing.T) {
	b := newRetrackBench(t)
	for _, letter := range []string{"A", "B", "C", "D"} {
		torrent := b.tracked(letter, rtapi.Error, "old.example", "new.example")
		torrent.Private, torrent.Message = true, unregisteredMessage
	}
	b.rtorrent.set(func(f *fakeRtorrent) {
		f.trackers[strings.Repeat("A", 40)][0].Enabled = false
		f.trackers[strings.Repeat("C", 40)][0].Enabled = false
		f.torrents[2].Message = "Tracker: [Timeout was reached]"
		f.setTrackers(f.torrents[3], f.trackers[strings.Repeat("D", 40)][:1])
		f.torrents[3].Private = false
	})
	asks := func(command string) int {
		b.Helper()
		b.rtorrent.set(func(f *fakeRtorrent) { f.calls = nil })
		b.ask(command)
		return len(b.rtorrent.trackerCalls())
	}
	if got := b.ask("unregistered"); !strings.Contains(got.text, "torrent A") || strings.Contains(got.text, "torrent B") || strings.Contains(got.text, "torrent C") {
		t.Errorf("unregistered = %q", got.text)
	}
	if got := b.ask("search is:unregistered"); !strings.Contains(got.text, "torrent A") || strings.Contains(got.text, "torrent B") {
		t.Errorf("search = %q", got.text)
	}
	if got := b.ask("search is:unregistered tracker:new"); !strings.Contains(got.text, "torrent A") || strings.Contains(got.text, "torrent B") {
		t.Errorf("search by tracker = %q", got.text)
	}
	if results := typed(t, b.app, b.telegram, "sender", "is:unregistered", "").results; len(results) != 1 || results[0].Title != "torrent A" {
		t.Errorf("typing finds %+v", results)
	}
	if got := b.ask("info a"); !strings.Contains(got.text, "\nTracker: new.example\n") || !strings.HasSuffix(got.text, "\nIts tracker no longer has it.") {
		t.Errorf("card = %q", got.text)
	}
	torrents, err := b.app.ruleTorrents(t.Context(), []torrentRule{{Filter: "is:unregistered"}})
	if err != nil || countUnregistered(torrents) != 1 {
		t.Errorf("rules find %d, %v", countUnregistered(torrents), err)
	}
	if torrents, err := b.app.torrentsIn(t.Context(), "unregistered", errorFields); err != nil || len(torrents) != 1 {
		t.Errorf("/doctor finds %d, %v", len(torrents), err)
	}
	// It asks only for the trackers of those that it matters for, and once.
	b.rtorrent.set(func(f *fakeRtorrent) { f.torrents[3].Private = true })
	if count, once := asks("errors"), asks("search is:unregistered tracker:new"); count != 2 || once != 4 {
		t.Errorf("it asked for the trackers of %d torrents, and of %d for all of them", count, once)
	}
	// Without them, nothing is taken for deleted.
	b.rtorrent.set(func(f *fakeRtorrent) { f.faults = map[string]bool{"t.multicall": true} })
	if got := b.ask("unregistered"); !strings.Contains(got.text, "refused") {
		t.Errorf("without the trackers: %q", got.text)
	}
}

// Errors that waited for a while count as those that come at once.
func TestUnregisteredThatWaited(t *testing.T) {
	b := newRetrackBench(t)
	for _, letter := range []string{"A", "B", "C", "D", "E", "F"} {
		b.tracked(letter, rtapi.Seeding, "old.example", "new.example").Private = true
		b.rtorrent.set(func(f *fakeRtorrent) { f.trackers[strings.Repeat(letter, 40)][0].Enabled = false })
	}
	subscribe(t, b.app, 111, eventErrors)
	w, now := &watcher{}, time.Now()
	check := func(deleted int) []string {
		b.rtorrent.set(func(f *fakeRtorrent) {
			for _, torrent := range f.torrents[:deleted] {
				torrent.State, torrent.Message = rtapi.Error, unregisteredMessage
			}
		})
		b.app.checkEvents(t.Context(), w, now)
		var told []string
		for len(b.telegram.sent) > 0 {
			message := nextSent(t, b.telegram)
			told = append(told, strings.SplitN(message.text, "\n", 2)[0], strings.Join(buttonTexts(message.buttons), " "))
		}
		return told
	}
	if told := check(0); len(told) > 0 {
		t.Errorf("without errors, it told %q", told)
	}
	if told := check(1); len(told) != 2 || told[0] != "⚠️ Error: torrent A" {
		t.Errorf("of the first, it told %q", told)
	}
	if told := check(6); len(told) > 0 {
		t.Errorf("of the others, it told %q at once", told)
	}
	now = now.Add(errorHold)
	if told := check(6); len(told) != 2 || told[0] != "⚠️ Errors: 5 torrents" || !strings.HasSuffix(told[1], "=un") {
		t.Errorf("of the others, it told %q", told)
	}
}
