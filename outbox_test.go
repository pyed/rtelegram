package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
)

// received describes the messages sent since the last time, as "CHAT TEXT".
func received(telegramFake *fakeTelegram) string {
	var messages []string
	for {
		select {
		case message := <-telegramFake.sent:
			messages = append(messages, fmt.Sprintf("%d %s", message.chatID, message.text))
		default:
			return strings.Join(messages, ", ")
		}
	}
}

// outboxApp is an application whose sends are not retried at once, with a
// clock that starts at 14:00, and its log.
func outboxApp(t *testing.T) (*application, *fakeTelegram, func(minutes int) time.Time, *bytes.Buffer) {
	app, telegramFake, _ := buttonApp(t, nil)
	app.retryDelay = time.Microsecond
	logs := &bytes.Buffer{}
	app.logger = log.New(logs, "", 0)
	return app, telegramFake, func(minutes int) time.Time {
		return time.Date(2026, 10, 5, 14, minutes, 0, 0, time.UTC)
	}, logs
}

// A chat that cannot be reached holds up its own messages only, and gets them
// in order once it can be.
func TestMessagesWaitForTheirChat(t *testing.T) {
	app, telegramFake, at, _ := outboxApp(t)
	ctx := context.Background()
	telegramFake.failing = map[int64]bool{1: true}
	app.tell(ctx, at(0), notice{ChatID: 1, Text: "a"}, notice{ChatID: 2, Text: "b"}, notice{ChatID: 1, Text: "c"}, notice{ChatID: 2, Text: "d"})
	if got := received(telegramFake); got != "2 b, 2 d" {
		t.Fatalf("while chat 1 fails: %s", got)
	}
	attempts := telegramFake.sendAttempts
	app.tell(ctx, at(1), notice{ChatID: 1, Text: "e"}, notice{ChatID: 2, Text: "f"})
	if got := received(telegramFake); got != "2 f" {
		t.Fatalf("a minute later: %s", got)
	}
	// Only the first of chat 1's messages was tried, so none passes another.
	if tried := telegramFake.sendAttempts - attempts; tried != 1+telegramFake.triesOfAFailure(app) {
		t.Errorf("%d sends were tried", tried)
	}
	telegramFake.failing = nil
	app.checkOutbox(ctx, at(10))
	if got := received(telegramFake); got != "1 a, 1 c, 1 e" || len(app.outbox.waiting) != 0 {
		t.Fatalf("once chat 1 answers: %s, %d wait", got, len(app.outbox.waiting))
	}
}

// A message that goes out at once leaves nothing to save: writing the state for
// each would only keep a NAS's disks awake.
func TestMessagesThatDoNotWaitAreNotSaved(t *testing.T) {
	app, telegramFake, at, _ := outboxApp(t)
	app.state.path = filepath.Join(t.TempDir(), "state.json")
	app.tell(context.Background(), at(0), notice{ChatID: 1, Text: "a"})
	app.checkOutbox(context.Background(), at(1))
	if got := received(telegramFake); got != "1 a" || exists(t, app.state.path) {
		t.Errorf("sent %q, and saved the state: %t", got, exists(t, app.state.path))
	}
}

// triesOfAFailure is how many times a send that keeps failing is tried.
func (f *fakeTelegram) triesOfAFailure(app *application) int {
	before := f.sendAttempts
	app.sendText(context.Background(), 1, "never arrives")
	return f.sendAttempts - before
}

// Tries come a minute apart, then two, and so on up to fifteen.
func TestTriesToSendComeLessAndLessOften(t *testing.T) {
	app, telegramFake, at, _ := outboxApp(t)
	ctx := context.Background()
	telegramFake.failing = map[int64]bool{1: true}
	app.tell(ctx, at(0), notice{ChatID: 1, Text: "a"})
	var tries []int
	for minute := 1; minute <= 62; minute++ {
		before := telegramFake.sendAttempts
		app.checkOutbox(ctx, at(minute))
		if telegramFake.sendAttempts != before {
			tries = append(tries, minute)
		}
	}
	if got := fmt.Sprint(tries); got != "[1 3 7 15 30 45 60]" {
		t.Errorf("tried at minutes %s", got)
	}
	// A clock set back an hour does not make it wait an hour.
	before := telegramFake.sendAttempts
	app.checkOutbox(ctx, at(1))
	if telegramFake.sendAttempts == before {
		t.Error("nothing was tried after the clock was set back")
	}
	// What is sent makes the next failure start over.
	telegramFake.failing = nil
	app.checkOutbox(ctx, at(120))
	if got := received(telegramFake); got != "1 a" {
		t.Fatalf("sent %s", got)
	}
	telegramFake.failing = map[int64]bool{1: true}
	app.tell(ctx, at(121), notice{ChatID: 1, Text: "b"})
	telegramFake.failing = nil
	app.checkOutbox(ctx, at(122))
	if got := received(telegramFake); got != "1 b" {
		t.Errorf("a minute after a new failure: %s", got)
	}
}

// Messages follow a group that became a supergroup, those behind the one that
// found out included.
func TestMessagesFollowAMovedChat(t *testing.T) {
	app, telegramFake, at, _ := outboxApp(t)
	ctx := context.Background()
	telegramFake.migrated = map[int64]int64{-5: -100005}
	telegramFake.failing = map[int64]bool{-100005: true}
	subscribe(t, app, -5, eventErrors)
	app.tell(ctx, at(0), notice{ChatID: -5, Text: "a", Event: eventErrors}, notice{ChatID: -5, Text: "b", Event: eventErrors})
	telegramFake.failing = nil
	attempts := telegramFake.sendAttempts
	app.checkOutbox(ctx, at(1))
	if got := received(telegramFake); got != "-100005 a, -100005 b" || telegramFake.sendAttempts != attempts+2 {
		t.Fatalf("sent %s in %d requests", got, telegramFake.sendAttempts-attempts)
	}
}

// A chat that has blocked the bot gets nothing more, and is unsubscribed only
// when it was a notification that it refused.
func TestMessagesToAGoneChatAreDropped(t *testing.T) {
	app, telegramFake, at, logs := outboxApp(t)
	ctx := context.Background()
	telegramFake.forbidden = map[int64]bool{1: true}
	subscribe(t, app, 1, eventErrors)
	subscribed := func() bool {
		found := false
		app.state.read(func(data *stateData) { _, found = data.Notify[1] })
		return found
	}
	app.tell(ctx, at(0), notice{ChatID: 1, Text: "what a rule did"})
	if len(app.outbox.waiting) != 0 || !subscribed() {
		t.Fatalf("%d wait, subscribed %v", len(app.outbox.waiting), subscribed())
	}
	app.tell(ctx, at(0), notice{ChatID: 1, Text: "an error", Event: eventErrors})
	if len(app.outbox.waiting) != 0 || subscribed() || !strings.Contains(logs.String(), "stopped notifying chat 1") {
		t.Fatalf("%d wait, subscribed %v, log %q", len(app.outbox.waiting), subscribed(), logs)
	}
	// What Telegram refuses for good is not tried again, nor does it hold up
	// what comes after it.
	telegramFake.refused = map[int64]string{2: "Bad Request: TOPIC_CLOSED"}
	app.tell(ctx, at(0), notice{ChatID: 2, Text: "a"}, notice{ChatID: 3, Text: "b"})
	if got := received(telegramFake); got != "3 b" || len(app.outbox.waiting) != 0 {
		t.Fatalf("sent %s, %d wait", got, len(app.outbox.waiting))
	}
}

// So many messages wait, the newest.
func TestTheOutboxIsBounded(t *testing.T) {
	app, telegramFake, at, logs := outboxApp(t)
	ctx := context.Background()
	telegramFake.failing = map[int64]bool{1: true}
	var notices []notice
	for i := range maxNotices + 2 {
		notices = append(notices, notice{ChatID: 1, Text: fmt.Sprint("message ", i)})
	}
	app.tell(ctx, at(0), notices...)
	app.tell(ctx, at(0), notice{ChatID: 1, Text: "the last"})
	if len(app.outbox.waiting) != maxNotices || app.outbox.waiting[0].Text != "message 3" || app.outbox.waiting[maxNotices-1].Text != "the last" ||
		!strings.Contains(logs.String(), "dropped 2 messages that could not be sent, the oldest") || !strings.Contains(logs.String(), "dropped 1 message that could not be sent, the oldest") {
		t.Fatalf("%d wait, the first %q, log %q", len(app.outbox.waiting), app.outbox.waiting[0].Text, logs)
	}
	app.checkOutbox(ctx, at(0).Add(maxNoticeAge+time.Minute))
	if len(app.outbox.waiting) != 0 || !strings.Contains(logs.String(), "dropped 100 messages that could not be sent for a day") {
		t.Fatalf("%d wait after a day, log %q", len(app.outbox.waiting), logs)
	}
}

// What waits outlives a restart, with its buttons and its age.
func TestTheOutboxOutlivesARestart(t *testing.T) {
	app, telegramFake, at, _ := outboxApp(t)
	ctx := context.Background()
	telegramFake.failing = map[int64]bool{1: true}
	details := [][]models.InlineKeyboardButton{{button("ℹ Details", "t:"+strings.Repeat("A", 40))}}
	subscribe(t, app, 1, eventCompleted)
	app.tell(ctx, at(0), notice{ChatID: 1, Text: "done", Event: eventCompleted, Buttons: details}, notice{ChatID: 1, Text: "by a rule", Thread: 7})

	app = restarted(t, app)
	app.resumeOutbox()
	telegramFake.failing = nil
	app.checkOutbox(ctx, at(60))
	first, second := nextSent(t, telegramFake), nextSent(t, telegramFake)
	if first.text != "done" || strings.Join(buttonTexts(first.buttons), ",") != "ℹ Details=t:"+strings.Repeat("A", 40) || second.text != "by a rule" || second.threadID != 7 {
		t.Fatalf("sent %+v and %+v", first, second)
	}
	app = restarted(t, app)
	app.resumeOutbox()
	app.checkOutbox(ctx, at(90))
	if got := received(telegramFake); got != "" {
		t.Fatalf("sent again after another restart: %s", got)
	}

	telegramFake.failing = map[int64]bool{1: true}
	app.tell(ctx, at(0), notice{ChatID: 1, Text: "old"})
	telegramFake.failing = nil
	app = restarted(t, app)
	app.resumeOutbox()
	app.checkOutbox(ctx, at(0).Add(maxNoticeAge+time.Minute))
	if got := received(telegramFake); got != "" || len(app.outbox.waiting) != 0 {
		t.Fatalf("a day later: %s, %d wait", got, len(app.outbox.waiting))
	}
}
