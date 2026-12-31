package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// What the bot says on its own, as notifications and what rules did, goes
// through its outbox. A message that cannot be sent, as while the network is
// down, waits there with those for the same chat that come after it, and is
// tried again until it is maxNoticeAge old. What waits is kept in the state,
// so a restart of the bot does not lose it.

const (
	outboxInterval = time.Minute
	// maxOutboxWait is the longest wait between tries, which double from
	// outboxInterval.
	maxOutboxWait = 15 * time.Minute
	maxNoticeAge  = 24 * time.Hour
	// maxNotices is how many messages wait; more push out the oldest.
	maxNotices = 100
)

// A notice is a message the bot sends on its own.
type notice struct {
	ChatID int64 `json:"chat"`
	Thread int   `json:"thread,omitempty"` // the forum topic to post in
	// Event is the kind of event the notice tells of: it goes only to a chat
	// that wants those, in the topic /notify was used in. It is "" for
	// notices that /notify does not choose.
	Event string `json:"event,omitempty"`
	Text  string `json:"text"`
	// Buttons need nothing remembered (statelessVerbs).
	Buttons [][]models.InlineKeyboardButton `json:"buttons,omitempty"`
	Silent  bool                            `json:"silent,omitempty"` // it makes no sound
	Since   time.Time                       `json:"since"`
}

func (n notice) equal(other notice) bool {
	return n.ChatID == other.ChatID && n.Text == other.Text && n.Since.Equal(other.Since)
}

type outbox struct {
	mu      sync.Mutex
	waiting []notice // oldest first
	// retryAt is when to try again after a failure, and delay how long the
	// wait until then was.
	retryAt time.Time
	delay   time.Duration
}

// tell sends notices, after any that wait since before.
func (a *application) tell(ctx context.Context, now time.Time, notices ...notice) {
	if len(notices) == 0 {
		return
	}
	a.outbox.mu.Lock()
	defer a.outbox.mu.Unlock()
	for _, n := range notices {
		n.Since = now
		a.outbox.waiting = append(a.outbox.waiting, n)
	}
	a.sendWaiting(ctx, now)
	if extra := len(a.outbox.waiting) - maxNotices; extra > 0 {
		a.logger.Printf("[WARN] dropped %s that could not be sent, the oldest", plural(extra, "message"))
		a.outbox.waiting = slices.Delete(a.outbox.waiting, 0, extra)
	}
	a.keepWaiting()
}

// keepWaiting saves what waits, when that has changed.
func (a *application) keepWaiting() {
	same := false
	a.state.read(func(data *stateData) { same = slices.EqualFunc(data.Outbox, a.outbox.waiting, notice.equal) })
	if same {
		return
	}
	if err := a.state.update(func(data *stateData) { data.Outbox = slices.Clone(a.outbox.waiting) }); err != nil {
		a.logger.Printf("[ERROR] saving the messages that wait to be sent: %s", err)
	}
}

// resumeOutbox takes up what waited when the bot last stopped.
func (a *application) resumeOutbox() {
	a.outbox.mu.Lock()
	defer a.outbox.mu.Unlock()
	a.state.read(func(data *stateData) { a.outbox.waiting = slices.Clone(data.Outbox) })
}

// watchOutbox tries again to send the messages that wait, every minute at
// most, until ctx ends.
func (a *application) watchOutbox(ctx context.Context) {
	a.every(ctx, outboxInterval, "the messages that wait to be sent", func(ctx context.Context) { a.checkOutbox(ctx, a.clock()) })
}

func (a *application) checkOutbox(ctx context.Context, now time.Time) {
	a.outbox.mu.Lock()
	defer a.outbox.mu.Unlock()
	// A clock set back does not make the wait longer.
	if wait := a.outbox.retryAt.Sub(now); wait > 0 && wait <= maxOutboxWait {
		return
	}
	a.sendWaiting(ctx, now)
	a.keepWaiting()
}

// sendWaiting sends what waits in the outbox, whose mutex the caller holds.
// Once a message to a chat fails, those after it wait too, in order.
func (a *application) sendWaiting(ctx context.Context, now time.Time) {
	box := &a.outbox
	var left []notice
	failed := make(map[int64]bool)
	moved := make(map[int64]int64) // chats that turned out to have another ID
	old := 0
	for _, n := range box.waiting {
		if to, ok := moved[n.ChatID]; ok {
			n.ChatID = to
		}
		if now.Sub(n.Since) > maxNoticeAge {
			old++
			continue
		}
		if !failed[n.ChatID] {
			sentTo, settled := a.sendNotice(ctx, n)
			if sentTo != n.ChatID {
				moved[n.ChatID] = sentTo
			}
			if settled {
				continue
			}
			n.ChatID = sentTo
			failed[sentTo] = true
		}
		left = append(left, n)
	}
	if old > 0 {
		a.logger.Printf("[WARN] dropped %s that could not be sent for a day", plural(old, "message"))
	}
	box.waiting = left
	if len(left) == 0 {
		box.delay, box.retryAt = 0, time.Time{}
		return
	}
	box.delay = min(max(2*box.delay, outboxInterval), maxOutboxWait)
	box.retryAt = now.Add(box.delay)
}

// sendNotice sends a notice, and reports whether it is settled: sent, no
// longer wanted, or refused in a way that trying again does not change. It
// also returns the chat it was sent to, which has another ID than the
// notice's once a group has become a supergroup. A chat that has blocked or
// removed the bot is unsubscribed from events.
func (a *application) sendNotice(ctx context.Context, n notice) (chatID int64, settled bool) {
	if n.Event != "" {
		var settings notifySettings
		a.state.read(func(data *stateData) { settings = data.Notify[n.ChatID] })
		if !slices.Contains(settings.Events, n.Event) {
			return n.ChatID, true
		}
		n.Thread = settings.Thread
	}
	if n.Thread != 0 {
		ctx = context.WithValue(ctx, messageThreadIDKey{}, n.Thread)
	}
	ctx = context.WithValue(ctx, silentKey{}, n.Silent)
	chatID, err := n.ChatID, error(nil)
	if len(n.Buttons) == 0 {
		chatID, _, err = a.sendText(ctx, n.ChatID, n.Text)
	} else {
		var key screenKey
		key, err = a.postScreen(ctx, n.ChatID, n.Text, &models.InlineKeyboardMarkup{InlineKeyboard: n.Buttons}, nil)
		chatID = key.chatID
	}
	switch {
	case err == nil:
		return chatID, true
	case chatGone(err):
		if n.Event != "" {
			a.logger.Printf("[INFO] stopped notifying chat %d: %s", chatID, err)
			a.state.update(func(data *stateData) { delete(data.Notify, chatID) })
		}
		return chatID, true
	}
	return chatID, errors.Is(err, telegram.ErrorBadRequest) // which Telegram would refuse again
}
