package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

const (
	// telegramTimeout bounds a request to Telegram; getUpdates waits up to a
	// minute for updates, so a little longer than that.
	telegramTimeout = 70 * time.Second
	// uploadTimeout bounds sending a file, which takes minutes on a slow
	// uplink: 50 MB at 1 Mbit/s takes about seven.
	uploadTimeout = 15 * time.Minute
)

// boundedClient gives each request its own deadline, a longer one for sending
// files to Telegram: one timeout for the whole client cut uploads short on slow
// uplinks.
type boundedClient struct {
	client          *http.Client
	clock           *serverClock // is told what the servers' clocks say; may be nil
	request, upload time.Duration
}

func (c boundedClient) Do(request *http.Request) (*http.Response, error) {
	timeout := c.request
	switch path.Base(request.URL.Path) {
	case "sendDocument", "sendPhoto", "editMessageMedia":
		timeout = c.upload
	}
	ctx, cancel := context.WithTimeout(request.Context(), timeout)
	response, err := c.client.Do(request.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	if c.clock != nil {
		c.clock.read(response, time.Now())
	}
	// The deadline holds until the body has been read and closed.
	response.Body = cancelOnClose{response.Body, cancel}
	return response, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// A diskFile is a file that a request to Telegram sends straight from disk. The
// library puts requests together in memory, where one with a file of 50 MB took
// 180 MB, more than some NAS let a container have. So it gets mark for the
// file, and fileSender puts the file in its place.
type diskFile struct {
	mark string
	data io.ReaderAt
	size int64
}

type diskFileKey struct{}

// withFile returns the context for a request that sends a file, and what to
// give the library in place of the file.
func withFile(ctx context.Context, data io.ReaderAt, size int64) (context.Context, io.Reader) {
	file := diskFile{mark: rand.Text(), data: data, size: size}
	return context.WithValue(ctx, diskFileKey{}, file), strings.NewReader(file.mark)
}

// fileSender sends requests to Telegram with the files of withFile in them.
type fileSender struct{ httpDoer }

func (s fileSender) Do(request *http.Request) (*http.Response, error) {
	if file, ok := request.Context().Value(diskFileKey{}).(diskFile); ok && request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		before, after, found := bytes.Cut(body, []byte(file.mark))
		if !found {
			return nil, errors.New("the Telegram library did not put the file into its request")
		}
		request.ContentLength = int64(len(before)) + file.size + int64(len(after))
		request.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(bytes.NewReader(before), io.NewSectionReader(file.data, 0, file.size), bytes.NewReader(after))), nil
		}
		request.Body, _ = request.GetBody()
	}
	return s.httpDoer.Do(request)
}

// chatQueueSize is how many updates of one chat may wait for its handler.
const chatQueueSize = 64

// dispatch passes an update to its chat's queue, so that chats are handled
// side by side, and each chat's updates in order: a slow call to rTorrent, as
// while rTorrent checks a large torrent, holds up only the chat that made it.
// Updates from anyone but the masters are answered at once, and make no queue.
// What is typed after the bot's name belongs to no chat the bot knows, and is
// answered beside all else.
func (a *application) dispatch(ctx context.Context, update *models.Update) {
	if ctx.Err() != nil {
		return // the next life of the bot gets it again
	}
	if update != nil && update.InlineQuery != nil {
		a.launch(asAsked(ctx), func(ctx context.Context) { a.take(ctx, update) })
		return
	}
	chatID, from := updateOrigin(update)
	if !a.masters.authorized(from) {
		a.guard("a stranger's message", func() { a.take(ctx, update) })
		return
	}
	a.queuesMu.Lock()
	queue, ok := a.queues[chatID]
	if !ok {
		if a.queues == nil {
			a.queues = make(map[int64]chan *models.Update)
		}
		queue = make(chan *models.Update, chatQueueSize)
		a.queues[chatID] = queue
		a.launch(ctx, func(ctx context.Context) { a.serveChat(ctx, queue) })
	}
	a.queuesMu.Unlock()
	select {
	case queue <- update:
	case <-ctx.Done():
	}
}

// take handles an update, and remembers that it did.
func (a *application) take(ctx context.Context, update *models.Update) {
	if update != nil {
		now := a.clock()
		a.state.change(func(data *stateData) { data.Taken.follow(takenUpdate{botID(a.token), update.ID, now}) })
	}
	a.handle(ctx, update)
}

// serveChat handles a chat's updates, one at a time, until ctx ends, and then
// those that came before that.
func (a *application) serveChat(ctx context.Context, queue <-chan *models.Update) {
	asked := asAsked(ctx)
	for {
		select {
		case update := <-queue:
			a.serve(asked, update)
		case <-ctx.Done():
			for {
				select {
				case update := <-queue:
					a.serve(asked, update)
				default:
					return
				}
			}
		}
	}
}

// serve handles an update of a chat's. When a message takes a while, the chat
// shows the bot typing.
func (a *application) serve(ctx context.Context, update *models.Update) {
	if update.Message == nil {
		if !a.guard("a button", func() { a.take(ctx, update) }) && update.CallbackQuery != nil {
			a.answer(ctx, update.CallbackQuery, "Something went wrong inside rtelegram. Its log says more.", true)
		}
		return
	}
	ctx = context.WithValue(ctx, messageThreadIDKey{}, update.Message.MessageThreadID)
	done := a.typing(ctx, update.Message.Chat.ID)
	finished := a.guard("a message", func() { a.take(ctx, update) })
	done()
	if !finished {
		a.send(ctx, update.Message.Chat.ID, "Something went wrong inside rtelegram, so this was not done, or not completely. Its log says more.")
	}
}

// typing has a chat show the bot typing from when something takes a while until
// done is called. Telegram shows it for five seconds each time.
func (a *application) typing(ctx context.Context, chatID int64) (done context.CancelFunc) {
	ctx, done = context.WithCancel(ctx)
	thread, _ := ctx.Value(messageThreadIDKey{}).(int)
	a.launch(ctx, func(ctx context.Context) {
		for wait := cmp.Or(a.typingDelay, time.Second); waitFor(ctx, wait); wait = 5 * time.Second {
			_, _ = a.bot.SendChatAction(ctx, &telegram.SendChatActionParams{ChatID: chatID, MessageThreadID: thread, Action: models.ChatActionTyping})
		}
	})
	return done
}

// updateOrigin returns the chat an update comes from, and who sent it.
func updateOrigin(update *models.Update) (int64, *models.User) {
	switch {
	case update == nil:
	case update.Message != nil:
		return update.Message.Chat.ID, update.Message.From
	case update.CallbackQuery != nil:
		from := &update.CallbackQuery.From
		if message := update.CallbackQuery.Message.Message; message != nil {
			return message.Chat.ID, from
		}
		return from.ID, from
	}
	return 0, nil
}

// telegramLength is the length of text as Telegram measures its limits, in
// UTF-16 code units: a character outside the Basic Multilingual Plane, as
// most emoji are, counts twice.
func telegramLength(text string) int {
	length := 0
	for _, r := range text {
		length += max(utf16.RuneLen(r), 1)
	}
	return length
}

// telegramPrefix returns the longest start of text that is at most limit
// long, as telegramLength measures.
func telegramPrefix(text string, limit int) string {
	length := 0
	for i, r := range text {
		if length += max(utf16.RuneLen(r), 1); length > limit {
			return text[:i]
		}
	}
	return text
}

// hashText is how messages write info-hashes: in angle brackets where lists
// name a torrent by the start of its hash, and in full on its card. It is also
// how they write the command that undoes what was done.
var hashText = regexp.MustCompile(`<([0-9A-Fa-f]{1,40})>|\b[0-9A-Fa-f]{40}\b|(?m:^To go back: (.+)$)`)

// maxMarks is how many parts of a message Telegram marks.
const maxMarks = 100

// copyable marks the hashes in a message as code, which a tap copies, so that
// they can be pasted after a command, and a command to go back with. All else
// stays plain text.
func copyable(text string) (marks []models.MessageEntity) {
	offset, measured := 0, 0
	for _, at := range hashText.FindAllStringSubmatchIndex(text, maxMarks) {
		start, end := at[0], at[1]
		if at[2] >= 0 {
			start, end = at[2], at[3] // without the brackets
		} else if at[4] >= 0 {
			start, end = at[4], at[5]
		}
		offset, measured = offset+telegramLength(text[measured:start]), start
		marks = append(marks, models.MessageEntity{Type: models.MessageEntityTypeCode, Offset: offset, Length: telegramLength(text[start:end])})
	}
	return marks
}

// chunkMessage splits text into messages Telegram accepts, each cut after its
// last line break when it has one.
func chunkMessage(text string) []string {
	var chunks []string
	for telegramLength(text) > maxTelegramMessage {
		chunk := telegramPrefix(text, maxTelegramMessage)
		if newline := strings.LastIndexByte(chunk, '\n'); newline > 0 {
			chunk = chunk[:newline+1]
		}
		chunks = append(chunks, chunk)
		text = text[len(chunk):]
	}
	if text != "" {
		chunks = append(chunks, text)
	}
	return chunks
}

func (a *application) send(ctx context.Context, chatID int64, text string) (int, error) {
	_, messageID, err := a.sendText(ctx, chatID, text)
	return messageID, err
}

// sendText is send that also returns the chat the text went to, which is
// not chatID once a group has become a supergroup.
func (a *application) sendText(ctx context.Context, chatID int64, text string) (int64, int, error) {
	ctx = toSay(ctx)
	chunks := chunkMessage(text)
	if len(chunks) == 0 {
		return chatID, 0, errors.New("refusing to send an empty message")
	}
	if len(chunks) > maxMessageChunks {
		chatID, err := a.sendFile(ctx, chatID, text)
		return chatID, 0, err
	}
	messageID := 0
	for _, chunk := range chunks {
		var message *models.Message
		var err error
		chatID, err = a.post(ctx, chatID, func(chatID int64, thread int) (err error) {
			message, err = a.bot.SendMessage(ctx, &telegram.SendMessageParams{
				ChatID:              chatID,
				MessageThreadID:     thread,
				Text:                chunk,
				Entities:            copyable(chunk),
				LinkPreviewOptions:  &models.LinkPreviewOptions{IsDisabled: telegram.True()},
				DisableNotification: silently(ctx),
			})
			return err
		})
		if err != nil {
			a.logger.Printf("[ERROR] Send: %s", err)
			return chatID, 0, err
		}
		messageID = message.ID
	}
	if len(chunks) != 1 {
		return chatID, 0, nil
	}
	return chatID, messageID, nil
}

// sendFile attaches text as a file, for replies too long to read as messages.
func (a *application) sendFile(ctx context.Context, chatID int64, text string) (int64, error) {
	chatID, err := a.post(ctx, chatID, func(chatID int64, thread int) error {
		_, err := a.bot.SendDocument(ctx, &telegram.SendDocumentParams{
			ChatID:              chatID,
			MessageThreadID:     thread,
			Document:            &models.InputFileUpload{Filename: "rtelegram.txt", Data: strings.NewReader(text)},
			Caption:             "This reply is too long for chat messages, so it is attached as a file.",
			DisableNotification: silently(ctx),
		})
		return err
	})
	if err != nil {
		a.logger.Printf("[ERROR] Send file: %s", err)
	}
	return chatID, err
}

// telegramError is a failed Telegram request, with the bot token kept out of
// its texts: the library's, for the log, and a plain one, for chats. It unwraps
// to the library's error, so that failures can be told apart.
type telegramError struct {
	text, plain string
	err         error
}

func (e *telegramError) Error() string { return e.text }
func (e *telegramError) Unwrap() error { return e.err }

// telegramSays finds what Telegram says is wrong in the library's errors, such
// as "bad request, Bad Request: message to edit not found".
var telegramSays = regexp.MustCompile(`^(?:[a-z ]+[,:] |error response from telegram for method \w+, \d+ )(?:[A-Z][A-Za-z ]+: )?(.+)$`)

func (a *application) redactError(err error) error {
	text := redact(a.token, err.Error())
	plain := text
	if errors.As(err, new(*url.Error)) {
		plain = "Telegram is not answering: " + redact(a.token, withoutAddress(err))
	} else if strings.HasPrefix(text, "error decode response body") {
		plain = "Telegram is not answering: something else does, which makes no sense"
	} else if said := telegramSays.FindStringSubmatch(text); said != nil {
		plain = "Telegram refused: " + said[1]
	}
	return &telegramError{text, plain, err}
}

// post makes request, which posts in a chat: the chat it is given, in the
// forum topic of ctx. Rate limits are waited out. When Telegram says a group
// has become a supergroup, which has an ID of its own, what the bot keeps
// for the chat moves to that ID, and the request is made there; when the
// topic is gone, the chat's settings forget it, and the request is made in
// the chat itself. post returns the chat it posted in.
func (a *application) post(ctx context.Context, chatID int64, request func(chatID int64, thread int) error) (int64, error) {
	thread, _ := ctx.Value(messageThreadIDKey{}).(int)
	for attempt := 1; ; attempt++ {
		err := a.retryTelegram(ctx, func() error { return request(chatID, thread) })
		if err == nil {
			return chatID, nil
		}
		if attempt < 3 {
			if to := migratedTo(err); to != 0 && to != chatID {
				a.logger.Printf("[INFO] Chat %d became chat %d, so its settings move there", chatID, to)
				a.moveChat(chatID, to)
				chatID = to
				continue
			}
			if thread != 0 && strings.Contains(strings.ToLower(err.Error()), "message thread not found") {
				a.logger.Printf("[INFO] Topic %d of chat %d is gone, so its messages go to the chat itself", thread, chatID)
				a.forgetTopic(chatID, thread)
				thread = 0
				continue
			}
		}
		return chatID, a.redactError(err)
	}
}

// migrateToChatID finds the new chat ID in Telegram's answer to a request
// to a group that has become a supergroup.
var migrateToChatID = regexp.MustCompile(`"migrate_to_chat_id":\s*(-?\d+)`)

// migratedTo returns the chat that err says a group has become, or 0.
func migratedTo(err error) int64 {
	var migrate *telegram.MigrateError
	if errors.As(err, &migrate) {
		return int64(migrate.MigrateToChatID)
	}
	// Where int has 32 bits, the library cannot decode a supergroup's ID,
	// and its error quotes Telegram's answer instead.
	if match := migrateToChatID.FindStringSubmatch(err.Error()); match != nil {
		to, _ := strconv.ParseInt(match[1], 10, 64)
		return to
	}
	return 0
}

// chatGone reports whether err says the bot can no longer post in a chat:
// it was blocked or removed, or the chat no longer exists.
func chatGone(err error) bool {
	return errors.Is(err, telegram.ErrorForbidden) || strings.Contains(strings.ToLower(err.Error()), "chat not found")
}

// moveChat moves what the bot keeps for chat from to chat to, which from has
// become. What to already has is kept.
func (a *application) moveChat(from, to int64) {
	err := a.state.update(func(data *stateData) {
		moveKey(data.Notify, from, to)
		moveKey(data.Digest, from, to)
		moveKey(data.Sorts, from, to)
		// A status message stays behind in the old chat, as all messages do.
		delete(data.Status, from)
		data.Screens = slices.DeleteFunc(data.Screens, func(saved savedScreen) bool { return saved.Chat == from })
		for i := range data.Watch {
			if data.Watch[i].ChatID == from {
				data.Watch[i].ChatID = to
			}
		}
		for i := range data.Rules {
			if data.Rules[i].ChatID == from {
				data.Rules[i].ChatID = to
			}
		}
		if data.Scrub != nil && data.Scrub.ChatID == from {
			data.Scrub.ChatID = to
		}
		for hash, found := range data.Damaged {
			if found.ChatID == from {
				found.ChatID = to
				data.Damaged[hash] = found
			}
		}
	})
	if err != nil {
		a.logger.Printf("[ERROR] Saving that chat %d became chat %d: %s", from, to, err)
	}
}

func moveKey[V any](m map[int64]V, from, to int64) {
	if value, ok := m[from]; ok {
		delete(m, from)
		if _, taken := m[to]; !taken {
			m[to] = value
		}
	}
}

// forgetTopic makes what posted in a chat's forum topic, which is gone,
// post in the chat itself.
func (a *application) forgetTopic(chatID int64, thread int) {
	err := a.state.update(func(data *stateData) {
		if settings, ok := data.Notify[chatID]; ok && settings.Thread == thread {
			settings.Thread = 0
			data.Notify[chatID] = settings
		}
		if settings, ok := data.Digest[chatID]; ok && settings.Thread == thread {
			settings.Thread = 0
			data.Digest[chatID] = settings
		}
		for i := range data.Watch {
			if data.Watch[i].ChatID == chatID && data.Watch[i].Thread == thread {
				data.Watch[i].Thread = 0
			}
		}
		for i := range data.Rules {
			if data.Rules[i].ChatID == chatID && data.Rules[i].Thread == thread {
				data.Rules[i].Thread = 0
			}
		}
		if data.Scrub != nil && data.Scrub.ChatID == chatID && data.Scrub.Thread == thread {
			data.Scrub.Thread = 0
		}
		for hash, found := range data.Damaged {
			if found.ChatID == chatID && found.Thread == thread {
				found.Thread = 0
				data.Damaged[hash] = found
			}
		}
	})
	if err != nil {
		a.logger.Printf("[ERROR] Saving that topic %d of chat %d is gone: %s", thread, chatID, err)
	}
}

// retryTelegram repeats a Telegram request while Telegram answers 429 Too
// Many Requests, waiting as long as Telegram asks, and a few times, a second
// apart and then longer, after a failure that a moment may cure
// (transientFailure).
func (a *application) retryTelegram(ctx context.Context, request func() error) error {
	delay := cmp.Or(a.retryDelay, time.Second)
	for attempt := 1; ; attempt++ {
		err := request()
		if err == nil || attempt == maxTelegramAttempts {
			return err
		}
		var wait time.Duration
		var limited *telegram.TooManyRequestsError
		switch {
		case errors.As(err, &limited):
			if wait = time.Duration(limited.RetryAfter) * time.Second; wait > maxRetryAfter {
				return err
			}
			a.logger.Printf("[WARN] Telegram rate limit; retrying in %s", wait)
		case transientFailure(err):
			wait = delay << (attempt - 1)
			a.logger.Printf("[WARN] Telegram: %s; retrying in %s", redact(a.token, err.Error()), wait)
		default:
			return err
		}
		if !waitFor(ctx, wait) {
			return err
		}
	}
}

// telegramServerError matches the library's error for an answer with a 5xx
// status, which Telegram gives while it is overloaded or restarting.
var telegramServerError = regexp.MustCompile(`error response from telegram for method \w+, 5\d\d\b`)

// transientFailure reports whether a failed Telegram request is worth trying
// again soon: Telegram answered with a server error, or with a page that is
// not its JSON, as a proxy in front of it does, or the connection failed.
// A timeout is not, since Telegram may have done the request by then.
func transientFailure(err error) bool {
	var netErr net.Error
	if errors.Is(err, context.Canceled) || errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	if errors.As(err, new(passingError)) {
		return true
	}
	var urlErr *url.Error
	text := err.Error()
	if strings.Contains(text, "error decode response body") {
		// A page that is not Telegram's JSON, as a proxy in front of it gives
		// while Telegram is down; not Telegram's own answer that the library
		// could not decode, as a supergroup's ID on 32-bit systems.
		return !strings.Contains(text, `"ok":false`)
	}
	return telegramServerError.MatchString(text) || errors.As(err, &urlErr)
}

func (a *application) edit(ctx context.Context, chatID int64, messageID int, text string) error {
	if messageID == 0 || text == "" || telegramLength(text) > maxTelegramMessage {
		return errors.New("message cannot be edited")
	}
	ctx = toSay(ctx)
	_, err := a.bot.EditMessageText(ctx, &telegram.EditMessageTextParams{
		ChatID:             chatID,
		MessageID:          messageID,
		Text:               text,
		Entities:           copyable(text),
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: telegram.True()},
	})
	if err != nil {
		err = a.redactError(err)
		a.logger.Printf("[ERROR] Edit: %s", err)
		return err
	}
	return nil
}

func (a *application) editChanged(ctx context.Context, chatID int64, messageID int, current *string, next string) error {
	if next == *current {
		return nil
	}
	if err := a.edit(ctx, chatID, messageID, next); err != nil {
		return err
	}
	*current = next
	return nil
}

// getVersion answers /version, asking rTorrent for its version each time:
// it may have been upgraded, or not answered when rtelegram started.
func (a *application) getVersion(ctx context.Context, chatID int64) {
	rtorrentVersion, err := a.rtorrent.GetVersionContext(ctx)
	if err != nil {
		rtorrentVersion = "not answering (" + outage(err) + ")"
	}
	a.send(ctx, chatID, fmt.Sprintf("rTorrent/libtorrent: %s\nrtelegram: %s", rtorrentVersion, version))
}

// torrents lists the torrents that options choose, in chatID's sort order.
func (a *application) torrents(ctx context.Context, chatID int64, options rtapi.ListOptions) (rtapi.Torrents, error) {
	var sorting rtapi.Sorting
	a.state.read(func(data *stateData) { sorting = addedSorting(data.Sorts[chatID]) })
	options.Fields |= sortFields(sorting)
	torrents, err := a.listed(ctx, options)
	if err != nil {
		return nil, err
	}
	torrents.Sort(sorting)
	return torrents, nil
}

// addedSorting is sorting, except that sorting by age, saved as ByAge, sorts
// by when torrents were added: rTorrent resets a torrent's age when it
// restarts.
func addedSorting(sorting rtapi.Sorting) rtapi.Sorting {
	switch sorting {
	case rtapi.ByAge:
		return rtapi.ByAdded
	case rtapi.ByAgeRev:
		return rtapi.ByAddedRev
	}
	return sorting
}
