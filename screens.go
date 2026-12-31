package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// Screens are bot messages with buttons. The bot remembers what each one
// shows, keyed by chat and message, so a button press can redraw it in place.

const (
	listPageSize = 10
	// maxPageText is how long a page may be, which leaves room in a message
	// for the page number under it.
	maxPageText = maxTelegramMessage - 100
	maxScreens  = 500
	// maxSavedScreens is how many lists and cards still work after a restart.
	maxSavedScreens = 100
	maxButtonRunes  = 40
	maxToastLength  = 200 // as telegramLength measures
)

type screenKey struct {
	chatID    int64
	messageID int
}

// A screen is a paged torrent list or a torrent card.
type screen struct {
	list    *listSpec                   // a paged list
	page    int                         // the list page shown
	hash    string                      // the torrent a card shows
	confirm string                      // "del" or "deldata" while a card asks for confirmation, "label" while it picks a label
	parent  *screen                     // the list page a card was opened from
	files   string                      // the torrent whose files are shown
	filter  string                      // the words the files shown contain
	file    int                         // the file whose card is shown, plus one; 0 for the list
	results []searchResult              // /find results
	addTo   rtapi.DotTorrentWithOptions // where a result goes when it is added
	labels  []string                    // the labels /labels has buttons for; "" is no label
	// trackers are the hosts /trackers has buttons for.
	trackers []string
	picks    []string     // the labels, or folders, a picker offers
	move     *moving      // a question about moving the data of the card's torrent, or the list's
	bulk     *bulkAction  // a list's bulk actions
	rules    []string     // the names of the rules /rules has buttons for
	rule     string       // the rule whose card is shown, by name
	draft    *ruleDraft   // a rule that is to be turned on or not
	watches  []string     // the names of the rules /watch has buttons for
	watch    string       // the watch rule whose card is shown, by name
	dropped  *watchRule   // a watch rule that was deleted, which can be undone
	stop     *atomic.Bool // stops the reading of torrents' data that is shown
	retrack  *retracking  // the question whether to change torrents' trackers
}

// A savedScreen is a list, or a torrent's card, as the state file keeps it.
type savedScreen struct {
	Chat    int64 `json:"chat"`
	Message int   `json:"message"`
	// Hash is the torrent whose card is shown, if any, and the rest the list
	// and its page, or those the card was opened from.
	Hash  string `json:"hash,omitempty"`
	Kind  string `json:"kind,omitempty"`
	Query string `json:"query,omitempty"`
	Count int    `json:"count,omitempty"`
	Page  int    `json:"page,omitempty"`
}

// saved returns what the state file keeps of a screen: a list and its page, or
// a card and the list it was opened from. A question a screen asks, such as
// whether to delete data, is not kept, so nothing it asked can be confirmed
// after a restart; its Cancel button works. Other screens are not kept at all.
func (scr *screen) saved(key screenKey) (savedScreen, bool) {
	list, page := scr.list, scr.page
	switch {
	case scr.bulk != nil:
		list, page = &scr.bulk.spec, scr.bulk.page
	case scr.parent != nil:
		list, page = scr.parent.list, scr.parent.page
	}
	saved := savedScreen{Chat: key.chatID, Message: key.messageID, Hash: scr.hash}
	if list != nil {
		saved.Kind, saved.Query, saved.Count, saved.Page = list.kind, list.query, list.count, page
	}
	return saved, list != nil || scr.hash != ""
}

// screen returns the screen saved was made of, or nil for one this version
// does not know.
func (saved savedScreen) screen() *screen {
	var list *screen
	if _, ok := listKinds[saved.Kind]; ok {
		list = &screen{list: &listSpec{kind: saved.Kind, query: saved.Query, count: saved.Count}, page: saved.Page}
	}
	if saved.Hash == "" {
		return list
	}
	return &screen{hash: saved.Hash, parent: list}
}

// remember notes what a message shows, so that its buttons work. Lists and
// cards work after a restart, too: they are noted in the state, which is saved
// with whatever else changes it next, rather than at each tap.
func (a *application) remember(key screenKey, scr *screen) {
	a.screens.put(key, scr)
	a.saveScreen(key, scr)
}

// forget lets a message's buttons expire.
func (a *application) forget(key screenKey) {
	a.screens.forget(key)
	a.saveScreen(key, nil)
}

// saveScreen notes in the state what a message shows, or, for nil, that it
// shows nothing worth keeping.
func (a *application) saveScreen(key screenKey, scr *screen) {
	a.state.change(func(data *stateData) {
		data.Screens = slices.DeleteFunc(data.Screens, func(saved savedScreen) bool {
			return saved.Chat == key.chatID && saved.Message == key.messageID
		})
		if scr == nil {
			return
		}
		if saved, ok := scr.saved(key); ok {
			data.Screens = append(data.Screens, saved)
			data.Screens = slices.Delete(data.Screens, 0, max(len(data.Screens)-maxSavedScreens, 0))
		}
	})
}

// screenAt returns what a message shows, or nil when that is forgotten.
func (a *application) screenAt(key screenKey) *screen {
	scr := a.screens.get(key)
	if scr == nil {
		a.state.read(func(data *stateData) {
			for _, saved := range data.Screens {
				if saved.Chat == key.chatID && saved.Message == key.messageID {
					scr = saved.screen()
				}
			}
		})
	}
	return scr
}

// screenStore remembers the most recent screens, forgetting the oldest
// beyond maxScreens. Presses on forgotten screens are answered as expired.
type screenStore struct {
	mu      sync.Mutex
	screens map[screenKey]*screen
	order   []screenKey
}

func (s *screenStore) put(key screenKey, scr *screen) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.screens == nil {
		s.screens = make(map[screenKey]*screen)
	}
	if _, ok := s.screens[key]; !ok {
		s.order = append(s.order, key)
		for len(s.order) > maxScreens {
			delete(s.screens, s.order[0])
			s.order = s.order[1:]
		}
	}
	s.screens[key] = scr
}

func (s *screenStore) get(key screenKey) *screen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.screens[key]
}

func (s *screenStore) forget(key screenKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.screens, key)
	s.order = slices.DeleteFunc(s.order, func(k screenKey) bool { return k == key })
}

// listSpec says which torrents a list shows.
type listSpec struct {
	kind  string // a key of listKinds
	query string // list's tracker filter, in lower case, or search's filter
	count int    // how many torrents latest shows
}

// A listKind is what lists of a kind have in common.
type listKind struct {
	label string // prefixes errors
	empty string // the reply when no torrents match
	// fields are the parts of torrents that render, and the list's buttons, read.
	fields rtapi.Fields
	render func(rtapi.Torrents, map[string]string) string
	// filter chooses the torrents a list shows.
	filter func(spec listSpec) (*filter, error)
}

// inState is the filter of a list of the torrents in a state, a key of
// torrentStates.
func inState(name string) func(listSpec) (*filter, error) {
	return func(listSpec) (*filter, error) {
		state := torrentStates[name]
		return &filter{terms: []filterTerm{always(state.holds)}, fields: state.fields, where: state.where}, nil
	}
}

// onTracker is a filter for the torrents whose tracker's host holds chooses.
func onTracker(holds func(host string) bool) *filter {
	return &filter{trackers: true, terms: []filterTerm{always(func(torrent *rtapi.Torrent) bool { return holds(trackerHost(torrent.Tracker)) })}}
}

var listKinds = map[string]listKind{
	"list": {"list", "list: No torrents", rtapi.FieldName, renderTorrentListWithPrefixes, func(spec listSpec) (*filter, error) {
		if spec.query == "" {
			return &filter{}, nil
		}
		return onTracker(func(host string) bool { return strings.Contains(strings.ToLower(host), spec.query) }), nil
	}},
	"down":     {"down", "No downloads", downloadFields, renderDownloads, inState("downloading")},
	"seeding":  {"seeding", "No torrents seeding", rtapi.FieldName, renderTorrentListWithPrefixes, inState("seeding")},
	"checking": {"checking", "No torrents checking", rtapi.FieldName, renderTorrentListWithPrefixes, inState("checking")},
	"paused": {"paused", "No paused torrents", detailFields, renderTorrentDetailsWithPrefixes, func(listSpec) (*filter, error) {
		return &filter{terms: []filterTerm{always(stateIs(rtapi.Stopped))}, fields: rtapi.FieldState, where: &rtapi.IsInactive}, nil
	}},
	"errors":       {"errors", "No errors", errorFields, renderTorrentErrors, inState("error")},
	"unregistered": {"unregistered", "No unregistered torrents", errorFields, renderTorrentErrors, inState("unregistered")},
	// A search's query is a filter.
	"search": {"search", "No matches", rtapi.FieldName, renderTorrentListWithPrefixes, func(spec listSpec) (*filter, error) {
		return parseFilter(spec.query)
	}},
	"latest": {"latest", "latest: No torrents", rtapi.FieldName, renderTorrentListWithPrefixes, func(spec listSpec) (*filter, error) {
		return &filter{sorted: true, sorting: rtapi.ByAddedRev, limit: spec.count, fields: rtapi.FieldAdded}, nil
	}},
	// A label list's query is the label, as it is; "" lists torrents
	// without a label.
	"label": {"labels", "No torrent has this label", rtapi.FieldName, renderTorrentListWithPrefixes, func(spec listSpec) (*filter, error) {
		return &filter{fields: rtapi.FieldLabel, terms: []filterTerm{always(func(torrent *rtapi.Torrent) bool {
			return strings.EqualFold(labelOf(torrent), spec.query)
		})}}, nil
	}},
	// A tracker list's query is the tracker's host, as trackerHost names it.
	"tracker": {"trackers", "No torrent has this tracker", rtapi.FieldName, renderTorrentListWithPrefixes, func(spec listSpec) (*filter, error) {
		return onTracker(func(host string) bool { return host == spec.query }), nil
	}},
}

// emptyText is the reply when no torrents match spec.
func (spec listSpec) emptyText() string {
	if spec.kind == "label" && spec.query == "" {
		return "Every torrent has a label"
	}
	return listKinds[spec.kind].empty
}

// listTorrents returns the torrents spec selects, with what the list shows of
// them and more, and the hash prefixes of every loaded torrent, so that
// references stay unique.
func (a *application) listTorrents(ctx context.Context, chatID int64, spec listSpec, more rtapi.Fields) (rtapi.Torrents, map[string]string, error) {
	kind := listKinds[spec.kind]
	filter, err := kind.filter(spec)
	if err != nil {
		return nil, nil, err
	}
	options := rtapi.ListOptions{Fields: kind.fields | filter.fields | more, Trackers: filter.trackers}
	if filter.where != nil {
		options.Where = *filter.where
	}
	torrents, err := a.torrents(ctx, chatID, options)
	if err != nil {
		return nil, nil, err
	}
	chosen := filter.apply(torrents, a.clock())
	if filter.where == nil {
		return chosen, hashPrefixes(torrents), nil
	}
	if len(chosen) == 0 {
		return nil, nil, nil
	}
	prefixes, err := a.prefixes(ctx)
	return chosen, prefixes, err
}

// prefixes returns the hash prefixes of every loaded torrent.
func (a *application) prefixes(ctx context.Context) (map[string]string, error) {
	hashes, err := a.rtorrent.HashesContext(ctx)
	if err != nil {
		return nil, err
	}
	return prefixesOf(hashes), nil
}

func button(text, data string) models.InlineKeyboardButton {
	return models.InlineKeyboardButton{Text: text, CallbackData: data}
}

// dangerButton is a button that deletes data as soon as it is tapped, which
// Telegram shows in red.
func dangerButton(text, data string) models.InlineKeyboardButton {
	return models.InlineKeyboardButton{Text: text, CallbackData: data, Style: "danger"}
}

func buttonName(name string) string {
	if utf8.RuneCountInString(name) <= maxButtonRunes {
		return name
	}
	return string([]rune(name)[:maxButtonRunes-1]) + "…"
}

// renderList renders one page of a list with a button per torrent, and
// buttons that act on all of them. A list that fits on one page reads
// exactly as it did before buttons.
func (a *application) renderList(spec listSpec, torrents rtapi.Torrents, prefixes map[string]string, page int) (string, *models.InlineKeyboardMarkup, int) {
	pages := (len(torrents) + listPageSize - 1) / listPageSize
	page = min(max(page, 0), pages-1)
	shown := torrents[page*listPageSize : min(len(torrents), (page+1)*listPageSize)]
	text := listKinds[spec.kind].render(shown, prefixes)
	if telegramLength(text) > maxPageText {
		text = listKinds[spec.kind].render(cutLong(shown), prefixes)
	}
	var rows [][]models.InlineKeyboardButton
	for _, torrent := range shown {
		rows = append(rows, []models.InlineKeyboardButton{button(buttonName(torrent.Name), "t:"+torrent.Hash)})
	}
	if pages > 1 {
		text = strings.TrimRight(text, "\n") + fmt.Sprintf("\n\nPage %d of %d, %d torrents", page+1, pages, len(torrents))
		var nav []models.InlineKeyboardButton
		if page > 0 {
			nav = append(nav, button("◀", "pg:"+strconv.Itoa(page-1)))
		}
		nav = append(nav, button(fmt.Sprintf("%d/%d", page+1, pages), "noop"))
		if page < pages-1 {
			nav = append(nav, button("▶", "pg:"+strconv.Itoa(page+1)))
		}
		rows = append(rows, append(nav, button("📄 All", "all")))
	}
	switch {
	case spec.kind == "unregistered":
		removals := []models.InlineKeyboardButton{button(fmt.Sprintf("🗑 Remove all %d", len(torrents)), "bk:"+bulkDel)}
		if a.bulkAllows(spec, bulkDelData) {
			removals = append(removals, button(fmt.Sprintf("💣 Remove all %d + data", len(torrents)), "bk:"+bulkDelData))
		}
		rows = append(rows, removals)
	case len(torrents) > 1:
		rows = append(rows, []models.InlineKeyboardButton{button(fmt.Sprintf("☰ All %d…", len(torrents)), "bk")})
	}
	switch spec.kind {
	case "errors":
		if count := countUnregistered(torrents); count > 0 {
			rows = append(rows, []models.InlineKeyboardButton{button(fmt.Sprintf("🧹 %d unregistered", count), "un")})
		}
	case "label":
		rows = append(rows, []models.InlineKeyboardButton{button("« All labels", "gr")})
	case "tracker":
		rows = append(rows, []models.InlineKeyboardButton{button("« All trackers", "gr")})
	}
	return text, &models.InlineKeyboardMarkup{InlineKeyboard: rows}, page
}

// showList answers a list command with the first page of the list.
func (a *application) showList(ctx context.Context, chatID int64, spec listSpec) {
	kind := listKinds[spec.kind]
	torrents, prefixes, err := a.listTorrents(ctx, chatID, spec, 0)
	if err != nil {
		a.send(ctx, chatID, kind.label+": "+plainError(err))
		return
	}
	if len(torrents) == 0 {
		a.send(ctx, chatID, spec.emptyText())
		return
	}
	text, keyboard, page := a.renderList(spec, torrents, prefixes, 0)
	a.sendScreen(ctx, chatID, text, keyboard, &screen{list: &spec, page: page})
}

// renderCard renders a torrent's details and actions, or the confirmation
// a removal asks for.
func (a *application) renderCard(torrent *rtapi.Torrent, scr *screen) (string, *models.InlineKeyboardMarkup) {
	switch scr.confirm {
	case "del":
		return fmt.Sprintf("Remove %s from rTorrent? Its data stays on disk.", torrent.Name),
			&models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{button("✅ Remove", "y:del"), button("Cancel", "n")}}}
	case "deldata":
		return fmt.Sprintf("Remove %s and delete its data from disk? This cannot be undone.", torrent.Name),
			&models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{dangerButton("💣 Delete data", "y:deldata"), button("Cancel", "n")}}}
	case "label":
		text := "Choose a label for " + torrent.Name + ", or reply to this message with a new one."
		if label := labelOf(torrent); label != "" {
			text += "\nIts label is " + label + "."
		}
		rows := renderLabelPicker(scr.picks, labelOf(torrent) != "")
		return text, &models.InlineKeyboardMarkup{InlineKeyboard: append(rows, []models.InlineKeyboardButton{button("« Back", "n")})}
	}
	toggle := button("⏸ Stop", "a:stop")
	if stopped(torrent) {
		toggle = button("▶ Start", "a:start")
	}
	removals := []models.InlineKeyboardButton{button("🗑 Remove", "a:del")}
	if a.dataRootPath() != "" {
		removals = append(removals, button("💣 Remove + data", "a:deldata"))
	}
	files := []models.InlineKeyboardButton{button("📂 Files", "files")}
	last := []models.InlineKeyboardButton{button("🔄 Refresh", "a:refresh")}
	if scr.parent != nil && scr.parent.list != nil {
		last = append(last, button("« Back", "back"))
	}
	second := []models.InlineKeyboardButton{button("🏷 Label", "a:label"), button("📁 Move", "a:move")}
	if torrent.Active {
		second = append(second, button("📣 Announce", "a:announce")) // others do not
	}
	first := []models.InlineKeyboardButton{toggle, button("🔍 Check", "a:check")}
	if a.dataRootPath() != "" && hasAll(torrent) {
		first = append(first, button("🧽 Scrub", "a:scrub"))
	}
	rows := [][]models.InlineKeyboardButton{first, second, removals}
	if a.links != nil && a.dataRootPath() != "" && torrent.Completed > 0 {
		rows = append(rows, append(files, button("🔗 Link", "a:link")), last)
	} else {
		rows = append(rows, append(files, last...))
	}
	return formatTorrentInfo(torrent), &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// sendScreen sends text with buttons and remembers what it shows. Text too
// long for one message is sent without buttons.
func (a *application) sendScreen(ctx context.Context, chatID int64, text string, keyboard *models.InlineKeyboardMarkup, scr *screen) error {
	_, err := a.postScreen(ctx, chatID, text, keyboard, scr)
	return err
}

// postScreen is sendScreen, and returns the message sent; its ID is 0 when
// the text was too long for buttons. A nil scr is not remembered: its
// buttons need nothing remembered (statelessVerbs).
func (a *application) postScreen(ctx context.Context, chatID int64, text string, keyboard *models.InlineKeyboardMarkup, scr *screen) (screenKey, error) {
	if telegramLength(text) > maxTelegramMessage {
		chatID, _, err := a.sendText(ctx, chatID, text)
		return screenKey{chatID: chatID}, err
	}
	ctx = toSay(ctx)
	var message *models.Message
	chatID, err := a.post(ctx, chatID, func(chatID int64, thread int) (err error) {
		params := &telegram.SendMessageParams{
			ChatID:              chatID,
			MessageThreadID:     thread,
			Text:                text,
			Entities:            copyable(text),
			LinkPreviewOptions:  &models.LinkPreviewOptions{IsDisabled: telegram.True()},
			DisableNotification: silently(ctx),
		}
		if keyboard != nil {
			params.ReplyMarkup = keyboard
		}
		message, err = a.bot.SendMessage(ctx, params)
		return err
	})
	if err != nil {
		a.logger.Printf("[ERROR] Send: %s", err)
		return screenKey{chatID: chatID}, err
	}
	key := screenKey{chatID, message.ID}
	if scr != nil {
		a.remember(key, scr)
	}
	return key, nil
}

// statelessVerbs are the buttons that carry all they need, as notifications'
// do, and so work on messages the bot does not remember: after it restarts,
// or once newer screens have pushed them out. "t:HASH" opens a torrent's card,
// "un" lists the unregistered torrents, "rs:NAME" lists those a rule matches,
// "nt" changes the chat's notifications, "lm" the speed limits, "sr" brings a
// status message up to date, "sv:NAME" sends more about what it shows, "dr"
// has /doctor look again, "sa" starts what was stopped for lack of space,
// "gh:DAYS" sends a graph, "sb" is all that /scrub offers, "sf:HASH" repairs
// damaged data, and "in:on" turns on search as you type.
var statelessVerbs = map[string]bool{"in": true, "t": true, "un": true, "rs": true, "nt": true, "lm": true, "sr": true, "sv": true, "dr": true, "sa": true, "gh": true, "sb": true, "sf": true}

// editScreen replaces a screen's text and buttons; nil keyboard removes them.
func (a *application) editScreen(ctx context.Context, key screenKey, text string, keyboard *models.InlineKeyboardMarkup) error {
	params := &telegram.EditMessageTextParams{
		ChatID:             key.chatID,
		MessageID:          key.messageID,
		Text:               text,
		Entities:           copyable(text),
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: telegram.True()},
	}
	if keyboard != nil {
		params.ReplyMarkup = keyboard
	}
	ctx = toSay(ctx)
	err := a.retryTelegram(ctx, func() error {
		_, err := a.bot.EditMessageText(ctx, params)
		return err
	})
	if err != nil && strings.Contains(err.Error(), "message is not modified") {
		return nil // a refresh with nothing new
	}
	if err != nil {
		err = a.redactError(err)
		a.logger.Printf("[ERROR] Edit: %s", err)
		return err
	}
	return nil
}

// handleCallback answers a button press. Only masters can press buttons,
// and every press is answered so the client stops its spinner.
func (a *application) handleCallback(ctx context.Context, query *models.CallbackQuery) {
	text, alert := a.pressButton(ctx, query)
	a.answer(ctx, query, text, alert)
}

// answer answers a button press with text, in an alert or a toast.
func (a *application) answer(ctx context.Context, query *models.CallbackQuery, text string, alert bool) {
	if _, err := a.bot.AnswerCallbackQuery(toSay(ctx), &telegram.AnswerCallbackQueryParams{
		CallbackQueryID: query.ID, Text: cutText(text, maxToastLength), ShowAlert: alert,
	}); err != nil {
		a.logger.Printf("[ERROR] Answer button: %s", redact(a.token, err.Error()))
	}
}

func (a *application) pressButton(ctx context.Context, query *models.CallbackQuery) (string, bool) {
	if !a.masters.authorized(&query.From) {
		return "Only the bot's owners can use these buttons.", false
	}
	message := query.Message.Message
	if message == nil {
		return "This message is too old to change. Run the command again.", true
	}
	if message.MessageThreadID != 0 {
		ctx = context.WithValue(ctx, messageThreadIDKey{}, message.MessageThreadID)
	}
	key := screenKey{message.Chat.ID, message.ID}
	verb, arg, _ := strings.Cut(query.Data, ":")
	scr := a.screenAt(key)
	if scr == nil && statelessVerbs[verb] {
		scr = &screen{}
	}
	if scr == nil {
		return "These buttons have expired. Run the command again.", true
	}
	switch verb {
	case "noop":
		return "", false
	case "pg":
		page, _ := strconv.Atoi(arg)
		if scr.files != "" {
			next := *scr
			next.page, next.file = page, 0
			return a.redrawFiles(ctx, key, &next, "")
		}
		if scr.list == nil {
			break
		}
		return a.redrawList(ctx, key, *scr.list, page, "")
	case "all":
		if scr.list == nil {
			break
		}
		torrents, prefixes, err := a.listTorrents(ctx, key.chatID, *scr.list, 0)
		if err != nil {
			return plainError(err), true
		}
		if len(torrents) == 0 {
			return a.redrawList(ctx, key, *scr.list, scr.page, "") // which says so
		}
		a.send(ctx, key.chatID, listKinds[scr.list.kind].render(torrents, prefixes))
		return "", false
	case "t":
		parent := *scr
		return a.redrawCard(ctx, key, &screen{hash: arg, parent: &parent}, "")
	case "back":
		if scr.list != nil { // which a restart left of the question asked about it
			return a.redrawList(ctx, key, *scr.list, scr.page, "")
		}
		if scr.bulk != nil {
			return a.redrawList(ctx, key, scr.bulk.spec, scr.bulk.page, "")
		}
		if scr.files != "" && scr.parent != nil {
			return a.redrawCard(ctx, key, scr.parent, "")
		}
		if scr.parent == nil || scr.parent.list == nil {
			break
		}
		return a.redrawList(ctx, key, *scr.parent.list, scr.parent.page, "")
	case "files":
		if scr.hash == "" {
			break
		}
		card := *scr
		return a.redrawFiles(ctx, key, &screen{files: scr.hash, parent: &card}, "")
	case "fo":
		index, err := strconv.Atoi(arg)
		if scr.files == "" || err != nil {
			break
		}
		next := *scr
		next.file = index + 1
		return a.redrawFiles(ctx, key, &next, "")
	case "fl":
		if scr.files == "" {
			break
		}
		next := *scr
		next.file = 0
		return a.redrawFiles(ctx, key, &next, "")
	case "fp":
		if scr.files == "" {
			break
		}
		return a.pressFilePriority(ctx, key, scr, arg)
	case "fg":
		if scr.files == "" {
			break
		}
		return a.pressGet(ctx, key, scr, arg)
	case "fk":
		if scr.files == "" {
			break
		}
		return a.pressLink(ctx, key, scr, arg)
	case "lm":
		return a.pressLimit(ctx, key, arg)
	case "fd":
		if scr.results == nil {
			break
		}
		return a.pressFind(ctx, key, scr, arg)
	case "n":
		if scr.hash == "" {
			break
		}
		next := *scr
		next.confirm, next.picks, next.move = "", nil, nil
		return a.redrawCard(ctx, key, &next, "")
	case "mv":
		return a.pressMove(ctx, key, scr, arg)
	case "rt":
		return a.pressRetrack(ctx, key, scr, arg)
	case "bk":
		return a.pressBulk(ctx, key, scr, arg)
	case "ba":
		return a.pressBulkAction(ctx, key, scr, arg)
	case "bc":
		return a.confirmBulk(ctx, key, scr)
	case "lb":
		return a.pressLabel(ctx, key, scr, arg)
	case "lo":
		if scr.labels == nil {
			break
		}
		return a.pressGroup(ctx, key, "label", scr.labels, arg)
	case "to":
		if scr.trackers == nil {
			break
		}
		return a.pressGroup(ctx, key, "tracker", scr.trackers, arg)
	case "gr":
		if scr.list == nil || scr.list.kind != "label" && scr.list.kind != "tracker" {
			break
		}
		return a.redrawGroups(ctx, key, scr.list.kind)
	case "ru":
		return a.pressRules(ctx, key, scr, arg)
	case "rs":
		return a.showMatches(ctx, key.chatID, arg)
	case "wa":
		return a.pressWatch(ctx, key, scr, arg)
	case "sr":
		return a.pressStatus(ctx, key)
	case "dr":
		return a.pressDoctor(ctx, key)
	case "sa":
		return a.startOutOfSpace(ctx, key.chatID)
	case "sb":
		return a.pressScrub(ctx, key, scr, arg)
	case "sf":
		return a.pressRepair(ctx, key, arg)
	case "in":
		return a.turnOnTyping(ctx, key)
	case "gh":
		return a.pressGraph(ctx, key, len(message.Photo) > 0, arg)
	case "sv":
		if view := statusViews[arg]; view != nil {
			view(a, ctx, key.chatID)
			return "", false
		}
	case "un":
		a.unregisteredList(ctx, key.chatID)
		return "", false
	case "a":
		return a.cardAction(ctx, key, scr, arg)
	case "nt":
		if arg == "on" || arg == "off" || allEvents()[arg] {
			return a.pressNotify(ctx, key, arg)
		}
	case "y":
		return a.confirmRemoval(ctx, key, scr, arg)
	}
	return "This button no longer applies. Run the command again.", true
}

func (a *application) cardAction(ctx context.Context, key screenKey, scr *screen, action string) (string, bool) {
	if scr.hash == "" {
		return "This button no longer applies.", true
	}
	if action == "del" || action == "deldata" {
		next := *scr
		next.confirm = action
		return a.redrawCard(ctx, key, &next, "")
	}
	if action == "move" {
		next := *scr
		next.confirm, next.move = "", &moving{hashes: []string{scr.hash}}
		return a.redrawMove(ctx, key, &next)
	}
	if action == "label" {
		choices, err := a.labelChoices(ctx)
		if err != nil {
			return plainError(err), true
		}
		next := *scr
		next.confirm, next.picks = "label", choices
		return a.redrawCard(ctx, key, &next, "")
	}
	torrent, err := a.rtorrent.GetTorrentContext(ctx, scr.hash)
	if errors.Is(err, rtapi.ErrNotFound) {
		return a.redrawCard(ctx, key, scr, "") // says it is gone
	}
	if err != nil {
		return plainError(err), true
	}
	var toast string
	idle := false
	switch action {
	case "start":
		var why map[*rtapi.Torrent]string
		why, err = a.startTorrents(ctx, rtapi.Torrents{torrent})
		if toast = "Started"; why[torrent] != "" {
			toast, idle = "It did not start: "+why[torrent], true
		}
	case "stop":
		err, toast = a.rtorrent.StopContext(ctx, torrent), "Stopped"
	case "check":
		err, toast = a.rtorrent.CheckContext(ctx, torrent), "Checking"
	case "announce":
		err, toast = a.rtorrent.AnnounceContext(ctx, torrent), "Announced"
	case "scrub":
		err, toast = a.readNow(ctx, key.chatID, rtapi.Torrents{torrent}), "Reading its data"
	case "link":
		err = a.sendLink(ctx, key.chatID, torrent, allFiles, "")
	case "refresh":
		toast = "Updated"
	default:
		return "This button no longer applies.", true
	}
	if err != nil {
		return action + ": " + plainError(err), true
	}
	text, alert := a.redrawCard(ctx, key, scr, toast)
	return text, alert || idle
}

func (a *application) confirmRemoval(ctx context.Context, key screenKey, scr *screen, action string) (string, bool) {
	if scr.hash == "" || scr.confirm != action {
		return "This button no longer applies.", true
	}
	var done string
	switch action {
	case "del":
		torrent, err := a.rtorrent.GetTorrentContext(ctx, scr.hash)
		if err != nil {
			return plainError(err), true
		}
		if err := a.remove(ctx, torrent); err != nil {
			return "Remove: " + plainError(err), true
		}
		done = "Removed: " + torrent.Name
	case "deldata":
		message, ok := a.deleteWithData(ctx, scr.hash)
		if !ok {
			next := *scr
			next.confirm = ""
			a.redrawCard(ctx, key, &next, "")
			return message, true
		}
		done = message
	default:
		return "This button no longer applies.", true
	}
	if scr.parent != nil && scr.parent.list != nil {
		return a.redrawList(ctx, key, *scr.parent.list, scr.parent.page, done)
	}
	a.forget(key)
	a.editScreen(ctx, key, done, nil) // logs its own failure
	return done, false
}

// redrawList shows a page of a list in an existing message.
func (a *application) redrawList(ctx context.Context, key screenKey, spec listSpec, page int, toast string) (string, bool) {
	torrents, prefixes, err := a.listTorrents(ctx, key.chatID, spec, 0)
	if err != nil {
		return plainError(err), true
	}
	if len(torrents) == 0 {
		// After a removal empties the list, say what was removed: "No
		// matches" would read as though the search had found nothing.
		text := spec.emptyText()
		if toast != "" {
			text = toast
		}
		a.forget(key)
		if err := a.editScreen(ctx, key, text, nil); err != nil {
			return plainError(err), true
		}
		return toast, false
	}
	text, keyboard, page := a.renderList(spec, torrents, prefixes, page)
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	a.remember(key, &screen{list: &spec, page: page})
	return toast, false
}

// redrawCard shows a torrent card in an existing message.
func (a *application) redrawCard(ctx context.Context, key screenKey, scr *screen, toast string) (string, bool) {
	torrent, err := a.rtorrent.GetTorrentContext(ctx, scr.hash)
	if err != nil && !errors.Is(err, rtapi.ErrNotFound) {
		// rTorrent did not answer, or failed; the card stays as it was.
		return plainError(err), true
	}
	if err != nil {
		var keyboard *models.InlineKeyboardMarkup
		if scr.parent != nil && scr.parent.list != nil {
			keyboard = &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{button("« Back", "back")}}}
		}
		if editErr := a.editScreen(ctx, key, "This torrent is no longer loaded.", keyboard); editErr != nil {
			return editErr.Error(), true
		}
		a.remember(key, &screen{parent: scr.parent})
		return "This torrent is no longer loaded.", true
	}
	text, keyboard := a.renderCard(torrent, scr)
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	a.remember(key, scr)
	return toast, false
}

// sendCard sends a torrent card as a new message.
func (a *application) sendCard(ctx context.Context, chatID int64, torrent *rtapi.Torrent, confirm string) {
	scr := &screen{hash: torrent.Hash, confirm: confirm}
	text, keyboard := a.renderCard(torrent, scr)
	a.sendScreen(ctx, chatID, text, keyboard, scr)
}
