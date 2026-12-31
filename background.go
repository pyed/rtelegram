package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	telegram "github.com/go-telegram/bot"
	"github.com/pyed/rtapi"
)

// launch runs fn in the background; shutdown waits for it.
func (a *application) launch(ctx context.Context, fn func(context.Context)) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.guard("background work", func() { fn(ctx) })
	}()
}

// guard runs fn, and logs a panic in it instead of letting it end the bot, so
// that a bug costs the command or check that met it and nothing else. It
// reports whether fn finished.
func (a *application) guard(what string, fn func()) (finished bool) {
	defer func() {
		if cause := recover(); cause != nil {
			a.logger.Printf("[ERROR] %s met a bug in rtelegram, which goes on without it. Please report this: %s\n%s",
				what, redact(a.token, fmt.Sprint(cause)), debug.Stack())
		}
	}()
	fn()
	return true
}

// every runs check now, and then again an interval after each time it
// finishes, until ctx ends.
func (a *application) every(ctx context.Context, interval time.Duration, what string, check func(context.Context)) {
	for {
		a.guard(what, func() { check(ctx) })
		if !waitFor(ctx, interval) {
			return
		}
	}
}

// clock returns the current time; tests replace it with a.now.
func (a *application) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *application) wait(ctx context.Context) bool {
	return waitFor(ctx, a.interval)
}

func waitFor(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// maxListAge is how old the watcher's list may be for other checks to go by
// it: a little over the default time between its checks.
const maxListAge = 40 * time.Second

// A torrentList is a brief list of every torrent, and when it was asked for.
type torrentList struct {
	torrents rtapi.Torrents
	at       time.Time
}

// relist asks rTorrent for a brief list of every torrent, for the watcher,
// and keeps it for the other checks that come round (recentList), which so
// ask for none of their own: writing a list of thousands keeps rTorrent from
// its peers for a while.
func (a *application) relist(ctx context.Context) (rtapi.Torrents, error) {
	at := time.Now()
	torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Brief: true})
	if err != nil {
		return nil, err
	}
	a.listMu.Lock()
	defer a.listMu.Unlock()
	a.lastList = torrentList{torrents, at}
	return torrents, nil
}

// recentList returns the watcher's last list, if it is at most maxListAge
// old. Others read it too, so what it holds must not be changed.
func (a *application) recentList() (torrentList, bool) {
	a.listMu.Lock()
	defer a.listMu.Unlock()
	if a.lastList.at.IsZero() || time.Since(a.lastList.at) > maxListAge {
		return torrentList{}, false
	}
	return a.lastList, true
}

const (
	// repeatEvery is how often an error that keeps coming is logged again.
	repeatEvery = time.Hour
	// maxErrorKindsLogged bounds the kinds of error an errorLog remembers.
	maxErrorKindsLogged = 100
)

// An errorLog holds back errors that come again and again, as every few
// seconds while the network is down: each kind is logged when it first comes,
// and then every repeatEvery while it lasts.
type errorLog struct {
	mu    sync.Mutex
	kinds map[string]*loggedError
}

type loggedError struct {
	logged time.Time
	held   int // how many came since
}

// digits differ between errors that are otherwise the same, as the local
// ports of failed connections do.
var digits = regexp.MustCompile(`\d+`)

// line returns the line to log for an error at now, or "" when it is one
// that was logged lately.
func (l *errorLog) line(text string, now time.Time) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	kind := digits.ReplaceAllString(text, "#")
	known := l.kinds[kind]
	if known != nil && now.Sub(known.logged) < repeatEvery {
		known.held++
		return ""
	}
	if l.kinds == nil || known == nil && len(l.kinds) >= maxErrorKindsLogged {
		l.kinds = make(map[string]*loggedError)
	}
	l.kinds[kind] = &loggedError{logged: now}
	if known != nil && known.held > 0 {
		return fmt.Sprintf("%s (and %d more like it since %s)", text, known.held, known.logged.Format("15:04"))
	}
	return text
}

// telegramFailed logs a failure to receive messages from Telegram, which the
// library reports each time it tries, saying what can be done about the ones
// that do not end by themselves.
func (a *application) telegramFailed(err error) {
	text := redact(a.token, err.Error())
	if errors.Is(err, telegram.ErrorConflict) {
		if strings.Contains(strings.ToLower(text), "webhook") {
			text = "this bot's messages go to a webhook another program set, so rtelegram does not get them; give rtelegram a bot of its own, from @BotFather: " + text
		} else {
			text = "another program receives this bot's messages, so rtelegram misses some; stop the other copy of rtelegram, or give each a bot of its own: " + text
		}
	}
	if line := a.telegramErrors.line(text, a.clock()); line != "" {
		a.logger.Printf("[ERROR] Telegram: %s", line)
	}
}

// maxAuthorizeWait is the longest wait between tries to reach Telegram at
// startup.
const maxAuthorizeWait = time.Minute

// tokenRefused reports whether Telegram said that it has no bot with this
// token, which trying again does not change.
func tokenRefused(err error) bool {
	return errors.Is(err, telegram.ErrorUnauthorized) || errors.Is(err, telegram.ErrorNotFound)
}

// identify asks Telegram for the bot's username, which also checks its token.
func (a *application) identify(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	me, err := a.bot.GetMe(ctx)
	if err != nil {
		return "", a.redactError(err)
	}
	return me.Username, nil
}

// awaitTelegram asks Telegram for the bot's username until it answers, longer
// apart each time: the network may be up only a while after the bot, as when
// a NAS starts. It fails when Telegram refuses the token, or ctx ends.
func (a *application) awaitTelegram(ctx context.Context) (string, error) {
	delay := cmp.Or(a.retryDelay, time.Second)
	for {
		if !waitFor(ctx, delay) {
			return "", ctx.Err()
		}
		username, err := a.identify(ctx)
		if err == nil || tokenRefused(err) {
			return username, err
		}
		if line := a.telegramErrors.line(err.Error(), a.clock()); line != "" {
			a.logger.Printf("[WARN] Telegram: %s", line)
		}
		delay = min(2*delay, maxAuthorizeWait)
	}
}
