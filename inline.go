package main

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// Search as you type: "@bot words" in the message field lists the torrents that
// match while the words are typed, and a tap on one sends /info for it, which the
// bot answers with its card. Telegram calls this inline mode, and has it off
// until someone turns it on, which /search offers to do.

const (
	// maxTyped is how many results Telegram takes at a time. It asks for more as
	// they are scrolled through.
	maxTyped = 50
	// typedAge is how long a list of all torrents answers queries, of which one
	// comes with nearly every letter.
	typedAge = 10 * time.Second
	// typedFields are what results show of torrents, and what sorts them.
	typedFields = rtapi.FieldName | rtapi.FieldAdded | hasAllFields

	typedPlaceholder = "Search torrents"
)

// A typedList is the list of all torrents that answers what is typed, the newest
// first, and what it knows of them.
type typedList struct {
	mu       sync.Mutex
	at       time.Time
	fields   rtapi.Fields
	trackers bool
	torrents rtapi.Torrents
	prefixes map[string]string
}

// answerTyped answers what someone types after the bot's name with the torrents
// that match. Only masters get an answer, and only where the bot can see what
// they pick.
func (a *application) answerTyped(ctx context.Context, query *models.InlineQuery) {
	if !a.masters.authorized(query.From) {
		return
	}
	answer := &telegram.AnswerInlineQueryParams{
		InlineQueryID: query.ID, Results: []models.InlineQueryResult{}, IsPersonal: true, CacheTime: int(typedAge / time.Second),
	}
	// "private" is a chat with someone else; the one with the bot is "sender".
	if query.ChatType != "private" && query.ChatType != "channel" {
		a.findTyped(ctx, query, answer)
	}
	if _, err := a.bot.AnswerInlineQuery(ctx, answer); err != nil {
		a.logger.Printf("[ERROR] Answer what is typed: %s", redact(a.token, err.Error()))
	}
}

// findTyped puts the torrents that match what is typed into an answer, or what
// went wrong.
func (a *application) findTyped(ctx context.Context, query *models.InlineQuery, answer *telegram.AnswerInlineQueryParams) {
	command := func(name string) string {
		if query.ChatType == "sender" {
			return "/" + name
		}
		return "/" + name + "@" + a.botUsername // a group may have other bots
	}
	failed := func(err error, details, name string) {
		answer.DisableCache = true
		answer.Results = append(answer.Results, typedResult("error", "⚠️ "+plainError(err), details, command(name)))
	}
	filter, err := typedFilter(query.Query)
	if err != nil {
		failed(err, "Tap to see what to write", "search")
		return
	}
	torrents, prefixes, err := a.typedTorrents(ctx, filter)
	if err != nil {
		failed(err, "Tap to have the bot look into it", "doctor")
		return
	}
	now := a.clock()
	found := filter.apply(torrents, now)
	start, _ := strconv.Atoi(query.Offset)
	start = min(max(start, 0), len(found))
	end := min(start+maxTyped, len(found))
	for _, torrent := range found[start:end] {
		answer.Results = append(answer.Results, typedResult(torrent.Hash, torrent.Name, typedDetails(torrent, now), command("info")+" "+torrentRef(torrent, prefixes)))
	}
	if end < len(found) {
		answer.NextOffset = strconv.Itoa(end)
	}
}

// typedFilter reads what is typed so far as a filter. Its last word may not be a
// term yet, as "label:" and "ratio>" are not, and is left out until it is.
func typedFilter(text string) (*filter, error) {
	typed, err := parseFilter(text)
	if err == nil {
		return typed, nil
	}
	text = strings.TrimSpace(text)
	if text = strings.TrimSpace(text[:max(strings.LastIndexByte(text, ' '), 0)]); text == "" {
		return &filter{}, nil
	}
	return parseFilter(text)
}

// typedTorrents returns all torrents with what a filter reads of them, as they
// were up to typedAge ago.
func (a *application) typedTorrents(ctx context.Context, filter *filter) (rtapi.Torrents, map[string]string, error) {
	list, now, fields := &a.typed, a.clock(), typedFields|filter.fields
	list.mu.Lock()
	defer list.mu.Unlock()
	if now.Sub(list.at) >= typedAge || list.fields&fields != fields || filter.trackers && !list.trackers {
		torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: fields, Trackers: filter.trackers})
		if err != nil {
			return nil, nil, err
		}
		torrents.Sort(rtapi.ByAddedRev)
		list.at, list.fields, list.trackers, list.torrents, list.prefixes = now, fields, filter.trackers, torrents, hashPrefixes(torrents)
	}
	return list.torrents, list.prefixes, nil
}

// typedDetails tells in a line how a torrent stands.
func typedDetails(torrent *rtapi.Torrent, now time.Time) string {
	size := formatBytes(torrent.Size)
	if !hasAll(torrent) {
		size = torrent.Percent + " of " + size
	}
	details := stateOf(torrent) + " · " + size
	if seconds, known := since(torrent.Added(), now); known {
		details += " · added " + formatSpan(time.Duration(seconds)*time.Second) + " ago"
	}
	return details
}

// typedResult is a line of an answer, which sends command when it is tapped.
func typedResult(id, title, details, command string) *models.InlineQueryResultArticle {
	return &models.InlineQueryResultArticle{
		ID: id, Title: cutText(title, maxCutName), Description: details, InputMessageContent: &models.InputTextMessageContent{MessageText: command},
	}
}

// searchHelp says what /search takes, and offers to search as you type.
func (a *application) searchHelp(ctx context.Context, chatID int64) {
	me, err := a.bot.GetMe(ctx)
	if err != nil {
		a.send(ctx, chatID, "search: give "+filterUsage)
		return
	}
	text, keyboard := a.typingOffer(me.SupportsInlineQueries)
	a.sendScreen(ctx, chatID, text, keyboard, nil)
}

// typingOffer is what searchHelp says. on says that Telegram has the bot search
// as you type; without it, Telegram takes no button that starts it.
func (a *application) typingOffer(on bool) (string, *models.InlineKeyboardMarkup) {
	text, offer := "search: give "+filterUsage+"\n\n", button("🔎 Turn on search as you type", "in:on")
	if on {
		text += "Or search as you type: write @" + a.botUsername + " and the words in the message field, and tap what you were looking for."
		offer = models.InlineKeyboardButton{Text: "🔎 Search as you type", SwitchInlineQueryCurrentChat: new(string)}
	} else {
		text += "The bot can also search as you type @" + a.botUsername + " and the words in the message field. Telegram has that off until you turn it on. Only the bot's masters get results."
	}
	return text, &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{offer}}}
}

// turnOnTyping has Telegram let the bot search as you type.
func (a *application) turnOnTyping(ctx context.Context, key screenKey) (string, bool) {
	placeholder := typedPlaceholder
	if _, err := a.bot.SetMySettings(ctx, &telegram.SetMySettingsParams{SupportsInlineQueries: telegram.True(), InlineQueryPlaceholder: &placeholder}); err != nil {
		a.logger.Printf("[ERROR] Turn on search as you type: %s", redact(a.token, err.Error()))
		return "Telegram did not turn it on. Send /setinline to @BotFather to do it there.", true
	}
	text, keyboard := a.typingOffer(true)
	a.editScreen(ctx, key, text, keyboard) // logs its own failure
	return "Search as you type is on", false
}
