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

const (
	// askedGrace is how long what people asked for may go on once the bot is told
	// to stop, and sayGrace how much longer the bot may say what came of it. Docker
	// kills a container 10 seconds after it told it to stop.
	askedGrace = 5 * time.Second
	sayGrace   = 2 * time.Second
)

// Lifetimes are contexts that end once the bot is told to stop: at once for what
// it does on its own, a little later for what people asked for, so that most of
// it gets done, and last for saying what came of that.
type lifetimes struct{ own, asked, saying context.Context }

type lifetimesKey struct{}

// withLifetimes puts into ctx, which ends when the bot is told to stop, how much
// longer other things last.
func withLifetimes(ctx context.Context) (context.Context, context.CancelFunc) {
	asked, endAsked := outlasting(ctx, askedGrace)
	saying, endSaying := outlasting(ctx, askedGrace+sayGrace)
	ctx = rtapi.WithResumeContext(ctx, saying)
	return context.WithValue(ctx, lifetimesKey{}, lifetimes{ctx, asked, saying}), func() {
		endAsked()
		endSaying()
	}
}

// outlasting returns a context that ends a while after ctx does.
func outlasting(ctx context.Context, longer time.Duration) (context.Context, context.CancelFunc) {
	outlasts, end := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(longer, end) })
	return outlasts, func() {
		stop()
		end()
	}
}

// A withValuesOf is a context with the values of another.
type withValuesOf struct {
	context.Context
	other context.Context
}

func (c withValuesOf) Value(key any) any { return c.other.Value(key) }

// asOwn, asAsked, and toSay return ctx with the end of what the bot does on its
// own, as it does what lasts for as long as it may, of what people asked for, and
// of what the bot says. Outside the bot's run, as in tests, that is ctx itself.
func asOwn(ctx context.Context) context.Context {
	return lifetime(ctx, func(all lifetimes) context.Context { return all.own })
}

func asAsked(ctx context.Context) context.Context {
	return lifetime(ctx, func(all lifetimes) context.Context { return all.asked })
}

func toSay(ctx context.Context) context.Context {
	return lifetime(ctx, func(all lifetimes) context.Context { return all.saying })
}

func lifetime(ctx context.Context, which func(lifetimes) context.Context) context.Context {
	if all, ok := ctx.Value(lifetimesKey{}).(lifetimes); ok {
		return withValuesOf{which(all), ctx}
	}
	return ctx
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

// A longLock is a mutex for what takes a while, as requests do. Whoever waits
// for a sync.Mutex holds up the virtual clock of tests (testing/synctest), so
// that what holds it would never get done; whoever waits for this one does not.
type longLock struct {
	once sync.Once
	held chan struct{} // holds one while someone has the lock
}

func (l *longLock) channel() chan struct{} {
	l.once.Do(func() { l.held = make(chan struct{}, 1) })
	return l.held
}

func (l *longLock) Lock() { l.channel() <- struct{}{} }

// TryLock takes the lock if nobody has it, and reports whether it did.
func (l *longLock) TryLock() bool {
	select {
	case l.channel() <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l *longLock) Unlock() {
	select {
	case <-l.channel():
	default:
		panic("a lock that nobody has is given back")
	}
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
