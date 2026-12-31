package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// A bug in one check or background job is logged, without the token, and ends
// nothing else.
func TestABugEndsOnlyWhatMetIt(t *testing.T) {
	var logs bytes.Buffer
	app := &application{logger: log.New(&logs, "", 0), token: "123:SECRET"}
	if app.guard("the test", func() { panic("no such 123:SECRET thing") }) {
		t.Error("guard says that what panicked finished")
	}
	if text := logs.String(); !strings.Contains(text, "[ERROR] the test met a bug") || !strings.Contains(text, "no such [REDACTED] thing") ||
		!strings.Contains(text, "TestABugEndsOnlyWhatMetIt") || strings.Contains(text, "SECRET") {
		t.Errorf("log = %q, want the bug and where it was, without the token", text)
	}
	if !app.guard("the test", func() {}) {
		t.Error("guard says that what finished did not")
	}

	app.launch(context.Background(), func(context.Context) { panic("in the background") })
	app.wg.Wait() // hangs, or the panic ends the test, unless both are dealt with
	if !strings.Contains(logs.String(), "in the background") {
		t.Errorf("log = %q, want the background job's bug", logs.String())
	}

	// A check that meets a bug is made again when it is next due.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	checks := 0
	app.every(ctx, time.Millisecond, "the check", func(context.Context) {
		if checks++; checks == 3 {
			cancel()
		}
		panic("every time")
	})
	if checks != 3 {
		t.Errorf("checked %d times, want until the context ended", checks)
	}
}

// A message or button that meets a bug is answered, and the chat's next
// message is handled.
func TestAChatOutlivesABug(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, handlerTorrents())
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		app.wg.Wait()
	}()
	var broken atomic.Int32
	broken.Store(2)
	app.now = func() time.Time {
		if broken.Add(-1) >= 0 {
			panic("the clock is broken")
		}
		return time.Now()
	}
	from, chat := models.User{ID: master}, models.Chat{ID: 111, Type: models.ChatTypePrivate}
	app.dispatch(ctx, &models.Update{Message: &models.Message{From: &from, Chat: chat, Text: "digest"}})
	if got := nextSent(t, telegramFake).text; !strings.HasPrefix(got, "Something went wrong inside rtelegram, so this was not done") {
		t.Fatalf("a message that met a bug = %q", got)
	}
	app.screens.put(screenKey{111, 5}, &screen{list: &listSpec{kind: "search", query: "deb"}})
	app.dispatch(ctx, &models.Update{CallbackQuery: &models.CallbackQuery{ID: "query", From: from, Data: "pg:0", Message: models.MaybeInaccessibleMessage{
		Type: models.MaybeInaccessibleMessageTypeMessage, Message: &models.Message{ID: 5, Chat: chat},
	}}})
	app.dispatch(ctx, &models.Update{Message: &models.Message{From: &from, Chat: chat, Text: "help"}})
	if got := nextSent(t, telegramFake).text; got != helpText {
		t.Fatalf("the message after = %q", got)
	}
	telegramFake.mu.Lock()
	defer telegramFake.mu.Unlock()
	if answer := lastAnswer(t, telegramFake); !answer.alert || !strings.HasPrefix(answer.text, "Something went wrong inside rtelegram.") {
		t.Fatalf("a button that met a bug = %+v", answer)
	}
}

// Errors that come again and again are logged once an hour, with how many
// came meanwhile, whatever numbers in them change.
func TestRepeatedErrorsAreLoggedOnceAnHour(t *testing.T) {
	var errors errorLog
	at := func(minutes int) time.Time { return time.Date(2026, 10, 5, 14, minutes, 0, 0, time.UTC) }
	for _, step := range []struct {
		text    string
		minutes int
		want    string
	}{
		{"dial tcp 10.0.0.2:50012: timeout", 0, "dial tcp 10.0.0.2:50012: timeout"},
		{"dial tcp 10.0.0.2:50013: timeout", 1, ""},
		{"no such host", 2, "no such host"},
		{"dial tcp 10.0.0.2:50014: timeout", 59, ""},
		{"dial tcp 10.0.0.2:50015: timeout", 60, "dial tcp 10.0.0.2:50015: timeout (and 2 more like it since 14:00)"},
		{"dial tcp 10.0.0.2:50016: timeout", 61, ""},
		{"no such host", 90, "no such host"},
	} {
		if got := errors.line(step.text, at(step.minutes)); got != step.want {
			t.Errorf("%s at minute %d = %q, want %q", step.text, step.minutes, got, step.want)
		}
	}
	// What it remembers stays small, whatever errors come.
	for i := range 10 * maxErrorKindsLogged {
		kind := strings.Repeat("x", i)
		if got := errors.line(kind, at(0)); got != kind {
			t.Fatalf("error kind %d = %q, want it logged", i, got)
		}
		if len(errors.kinds) > maxErrorKindsLogged {
			t.Fatalf("remembers %d kinds of error", len(errors.kinds))
		}
	}
}

// When Telegram gives the bot's messages to another program, the log says
// what to do about it.
func TestConflictsWithAnotherProgramAreExplained(t *testing.T) {
	for _, test := range []struct{ answer, want string }{
		{"Conflict: terminated by other getUpdates request; make sure that only one bot instance is running", "stop the other copy of rtelegram"},
		{"Conflict: can't use getUpdates method while webhook is active; use deleteWebhook to delete the webhook first", "go to a webhook another program set"},
	} {
		var logs bytes.Buffer
		app := &application{logger: log.New(&logs, "", 0), token: "123:SECRET"}
		err := fmt.Errorf("error get updates for 123:SECRET, %w, %s", telegram.ErrorConflict, test.answer)
		for range 5 {
			app.telegramFailed(err)
		}
		if text := logs.String(); !strings.Contains(text, test.want) || !strings.Contains(text, test.answer) || strings.Contains(text, "SECRET") || strings.Count(text, "\n") != 1 {
			t.Errorf("log for %q = %q", test.answer, text)
		}
	}
}

// The bot waits for the network at startup, and gives up only on a token
// Telegram refuses.
func TestStartupWaitsForTelegram(t *testing.T) {
	newApp := func(replies ...telegramReply) (*application, *fakeTelegram, *bytes.Buffer) {
		telegramFake := &fakeTelegram{getMe: replies}
		logs := new(bytes.Buffer)
		return &application{bot: newTestBot(t, telegramFake, "123:SECRET"), logger: log.New(logs, "", 0), token: "123:SECRET", retryDelay: time.Millisecond}, telegramFake, logs
	}
	down := telegramReply{}
	busy := telegramReply{http.StatusBadGateway, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`}

	app, telegramFake, logs := newApp(down, down, busy)
	if _, err := app.identify(context.Background()); err == nil || tokenRefused(err) || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("while the network is down: %v", err)
	}
	if name, err := app.awaitTelegram(context.Background()); name != "rtelegram_bot" || err != nil {
		t.Fatalf("once Telegram answers: %q, %v", name, err)
	}
	if asked := len(telegramFake.methods); asked != 4 {
		t.Errorf("asked Telegram %d times, want until it answered", asked)
	}
	if strings.Contains(logs.String(), "SECRET") || strings.Count(logs.String(), "[WARN] Telegram: ") != 2 {
		t.Errorf("log = %q, want each kind of failure once", logs)
	}

	for _, refusal := range []telegramReply{
		{http.StatusUnauthorized, `{"ok":false,"error_code":401,"description":"Unauthorized"}`},
		{http.StatusNotFound, `{"ok":false,"error_code":404,"description":"Not Found"}`},
	} {
		app, _, _ := newApp(down, refusal)
		if _, err := app.identify(context.Background()); tokenRefused(err) {
			t.Fatalf("a network failure counts as a refused token: %v", err)
		}
		if _, err := app.awaitTelegram(context.Background()); !tokenRefused(err) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("refused with %d: %v", refusal.status, err)
		}
	}

	app, _, _ = newApp(slices.Repeat([]telegramReply{down}, 1000)...)
	app.retryDelay = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := app.awaitTelegram(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("shutting down while waiting: %v", err)
	}
}

// The checks run side by side with commands. This finds nothing without
// -race, as CI runs it.
func TestTheChecksRunSideBySide(t *testing.T) {
	app, telegramFake, _ := buttonApp(t, handlerTorrents())
	telegramFake.sent = nil
	subscribe(t, app, 111, eventCompleted, eventErrors, eventStalled, eventDisk, eventRtorrent)
	app.state.update(func(data *stateData) { data.Status = map[int64]statusMessage{111: {Message: 1}} })
	ctx := context.Background()
	w := &watcher{}
	var wait sync.WaitGroup
	for _, check := range []func(){
		func() { app.checkEvents(ctx, w, time.Now()) },
		func() { app.checkStatus(ctx, time.Now()) },
		func() { app.countTraffic(ctx, time.Now()) },
		func() { command(app, "list") },
	} {
		wait.Go(func() {
			for range 20 {
				check()
			}
		})
	}
	wait.Wait()
}

// A message from someone who is not a master meets a bug like any other.
func TestABugAnsweringAStrangerIsHeld(t *testing.T) {
	app, _, _ := buttonApp(t, nil)
	var logs bytes.Buffer
	app.logger = log.New(&logs, "", 0)
	app.masters = principals{ids: map[int64]struct{}{setupMaster: {}}}
	app.bot = nil // so that telling them their ID panics
	app.dispatch(context.Background(), &models.Update{Message: &models.Message{
		From: &models.User{ID: 8}, Chat: models.Chat{ID: 8, Type: models.ChatTypePrivate}, Text: "/whoami",
	}})
	if !strings.Contains(logs.String(), "[ERROR] a stranger's message met a bug in rtelegram") {
		t.Errorf("logged %q", logs.String())
	}
}

// A longLock is for one at a time, like any lock, and whoever waits for it does
// not hold up the time of a test.
func TestLongLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lock longLock
		if !lock.TryLock() || lock.TryLock() {
			t.Fatal("a free lock was refused, or one that is held was given")
		}
		lock.Unlock()
		began, inside := time.Now(), 0
		var waiting sync.WaitGroup
		for range 5 {
			waiting.Go(func() {
				lock.Lock()
				defer lock.Unlock()
				if inside++; inside != 1 {
					t.Errorf("%d have the lock", inside)
				}
				time.Sleep(time.Hour)
				inside--
			})
		}
		waiting.Wait()
		if took := time.Since(began); took != 5*time.Hour {
			t.Errorf("five who need it for an hour each took %s", took)
		}
		defer func() {
			if recover() == nil {
				t.Error("a lock that nobody has was given back")
			}
		}()
		lock.Unlock()
	})
}

// How long things last once the bot is told to stop.
func TestLifetimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type key struct{}
		run, stop := context.WithCancel(context.Background())
		run, end := withLifetimes(run)
		ctx := context.WithValue(run, key{}, "kept")
		asked, saying := asAsked(ctx), toSay(ctx)
		own, sayingOfAsked := asOwn(asked), toSay(asked)
		derived, cancel := context.WithCancel(asked)
		defer cancel()
		alive := func() string {
			synctest.Wait()
			var ends strings.Builder
			for i, ctx := range []context.Context{ctx, own, asked, derived, saying, sayingOfAsked} {
				if ctx.Err() == nil {
					ends.WriteByte("rOaDsS"[i])
				} else if ctx.Err() != context.Canceled {
					t.Errorf("%d ended with %v", i, ctx.Err())
				}
				if ctx.Value(key{}) != "kept" {
					t.Errorf("%d lost its values", i)
				}
			}
			return ends.String()
		}
		time.Sleep(time.Hour)
		if got := alive(); got != "rOaDsS" {
			t.Errorf("while it runs, only %s last", got)
		}
		stop()
		if got := alive(); got != "aDsS" {
			t.Errorf("told to stop, %s last", got)
		}
		time.Sleep(askedGrace - time.Millisecond)
		if got := alive(); got != "aDsS" {
			t.Errorf("before the grace is over, %s last", got)
		}
		time.Sleep(time.Millisecond)
		if got := alive(); got != "sS" {
			t.Errorf("after it, %s last", got)
		}
		time.Sleep(sayGrace)
		if got := alive(); got != "" {
			t.Errorf("in the end, %s last", got)
		}
		end()

		// A bot that ends before that leaves nothing behind.
		run, stop = context.WithCancel(context.Background())
		run, end = withLifetimes(run)
		asked, saying = asAsked(run), toSay(run)
		end()
		if asked.Err() == nil || saying.Err() == nil || run.Err() != nil {
			t.Errorf("after the end: %v, %v, %v", asked.Err(), saying.Err(), run.Err())
		}
		stop()
		// Without lifetimes, a context stays what it is.
		if ctx := context.Background(); asOwn(ctx) != ctx || asAsked(ctx) != ctx || toSay(ctx) != ctx {
			t.Error("a context without lifetimes changes")
		}
	})
}
