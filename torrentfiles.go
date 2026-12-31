package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

const (
	filesPageSize = 10
	// maxCutPath is how much of a path a list of files shows, so that a page
	// of them always fits a message.
	maxCutPath = 250
	// filesPerRow is how many file buttons share a row.
	filesPerRow = 5
	// maxUploadSize is Telegram's limit on files a bot sends.
	maxUploadSize = 50_000_000
)

var priorityNames = map[rtapi.FilePriority]string{rtapi.FileSkip: "skip", rtapi.FileNormal: "download", rtapi.FileHigh: "download first"}
var priorityMarks = map[rtapi.FilePriority]string{rtapi.FileSkip: "⬜", rtapi.FileNormal: "✅", rtapi.FileHigh: "⭐"}

// priorityChoice is a priority a file's card offers, with the name its
// button sends.
type priorityChoice struct {
	name, label string
	priority    rtapi.FilePriority
}

var priorityChoices = []priorityChoice{{"skip", "⬜ Skip", rtapi.FileSkip}, {"normal", "✅ Download", rtapi.FileNormal}, {"high", "⭐ First", rtapi.FileHigh}}

func filePercent(file rtapi.File) string {
	if file.Chunks == 0 {
		return "100%"
	}
	return fmt.Sprintf("%.0f%%", float64(file.CompletedChunks)*100/float64(file.Chunks))
}

// cutStart is path without its start, when it is longer than limit as
// telegramLength measures: the end tells files apart.
func cutStart(path string, limit int) string {
	extra := telegramLength(path) - limit
	if extra <= 0 {
		return path
	}
	return "…" + strings.TrimPrefix(path, telegramPrefix(path, extra+2))
}

// canSend reports whether /get could send a file of a torrent: finished,
// small enough, and inside -data-root.
func (a *application) canSend(torrent *rtapi.Torrent, file rtapi.File) bool {
	_, err := a.checkUpload(torrent, file)
	return err == nil
}

// fileMatches returns the files whose paths contain every word of filter,
// ignoring case, or all of them for an empty filter.
func fileMatches(files []rtapi.File, filter string) []rtapi.File {
	words := strings.Fields(strings.ToLower(filter))
	if len(words) == 0 {
		return files
	}
	var matches []rtapi.File
	for _, file := range files {
		name := strings.ToLower(file.Path)
		if !slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(name, word) }) {
			matches = append(matches, file)
		}
	}
	return matches
}

// renderFiles renders a page of a torrent's files, or of those matching
// filter. The text describes each file, and a numbered button per file opens
// its card, so the rows stay even however long the names are.
func (a *application) renderFiles(torrent *rtapi.Torrent, files []rtapi.File, filter string, page int, back bool) (string, *models.InlineKeyboardMarkup, int) {
	var text strings.Builder
	var rows [][]models.InlineKeyboardButton
	matches := fileMatches(files, filter)
	pages := max(1, (len(matches)+filesPageSize-1)/filesPageSize)
	page = min(max(page, 0), pages-1)
	fmt.Fprintf(&text, "%s\n", cutText(torrent.Name, maxCutPath))
	if len(files) == 0 {
		text.WriteString("No files yet; rTorrent is still fetching the torrent's metadata.")
	} else {
		var size, skipped uint64
		skips := 0
		for _, file := range files {
			size += file.Size
			if file.Priority == rtapi.FileSkip {
				skips++
				skipped += file.Size
			}
		}
		fmt.Fprintf(&text, "%s, %s", plural(len(files), "file"), formatBytes(size))
		if skips > 0 {
			fmt.Fprintf(&text, "; %d skipped, %s", skips, formatBytes(skipped))
		}
		text.WriteString(".")
		if filter != "" {
			verb := "match"
			if len(matches) == 1 {
				verb = "matches"
			}
			fmt.Fprintf(&text, " %d %s %q.", len(matches), verb, filter)
		}
		if len(matches) > 0 {
			text.WriteString("\nTap a number to skip, prioritize, or send that file.\n")
		}
	}
	var row []models.InlineKeyboardButton
	for _, file := range matches[page*filesPageSize : min(len(matches), (page+1)*filesPageSize)] {
		fmt.Fprintf(&text, "\n%d. %s %s\n%s · %s", file.Index+1, priorityMarks[file.Priority], cutStart(file.Path, maxCutPath), formatBytes(file.Size), filePercent(file))
		if a.canSend(torrent, file) {
			text.WriteString(" · 📥")
		}
		row = append(row, button(priorityMarks[file.Priority]+" "+strconv.Itoa(file.Index+1), "fo:"+strconv.Itoa(file.Index)))
		if len(row) == filesPerRow {
			rows, row = append(rows, row), nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	if pages > 1 {
		var nav []models.InlineKeyboardButton
		if page > 1 {
			nav = append(nav, button("⏮", "pg:0"))
		}
		if page > 0 {
			nav = append(nav, button("◀", "pg:"+strconv.Itoa(page-1)))
		}
		nav = append(nav, button(fmt.Sprintf("%d/%d", page+1, pages), "noop"))
		if page < pages-1 {
			nav = append(nav, button("▶", "pg:"+strconv.Itoa(page+1)))
		}
		if page < pages-2 {
			nav = append(nav, button("⏭", "pg:"+strconv.Itoa(pages-1)))
		}
		rows = append(rows, nav)
	}
	if len(matches) > 0 {
		skip, download := "⬜ Skip all", "✅ Download all"
		if filter != "" {
			skip, download = "⬜ Skip these", "✅ Download these"
		}
		rows = append(rows, []models.InlineKeyboardButton{button(skip, "fp:skip"), button(download, "fp:normal")})
	}
	if a.links != nil && a.dataRootPath() != "" && slices.ContainsFunc(matches, rtapi.File.Complete) {
		label := "🔗 Link to all"
		if filter != "" {
			label = "🔗 Link to these"
		}
		rows = append(rows, []models.InlineKeyboardButton{button(label, "fk:all")})
	}
	if back {
		rows = append(rows, []models.InlineKeyboardButton{button("« Back", "back")})
	}
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: rows}, page
}

// renderFile renders one file's card: what it is, buttons that choose its
// priority, and a 📥 button when it can be sent, or why it cannot.
func (a *application) renderFile(torrent *rtapi.Torrent, file rtapi.File, count int) (string, *models.InlineKeyboardMarkup) {
	var text strings.Builder
	fmt.Fprintf(&text, "%s\nFile %d of %d in %s\n%s · %s done\nPriority: %s %s",
		cutStart(file.Path, 4*maxCutPath), file.Index+1, count, cutText(torrent.Name, maxCutPath), formatBytes(file.Size), filePercent(file), priorityMarks[file.Priority], priorityNames[file.Priority])
	var choices []models.InlineKeyboardButton
	for _, choice := range priorityChoices {
		label := choice.label
		if choice.priority == file.Priority {
			label = "• " + label
		}
		choices = append(choices, button(label, "fp:"+strconv.Itoa(file.Index)+":"+choice.name))
	}
	rows := [][]models.InlineKeyboardButton{choices}
	_, unsendable := a.checkUpload(torrent, file)
	switch {
	case unsendable == nil:
		rows = append(rows, []models.InlineKeyboardButton{button("📥 Send", "fg:"+strconv.Itoa(file.Index))})
	case a.dataRootPath() == "":
		text.WriteString("\nSending files is off; see -data-root.")
	case !file.Complete():
		text.WriteString("\nIt can be sent once it has downloaded.")
	case file.Size > maxUploadSize && a.links == nil:
		text.WriteString("\nIt is too large to send: Telegram lets bots send up to 50 MB.")
	case file.Size > maxUploadSize:
		text.WriteString("\nIt is too large to send, since Telegram lets bots send up to 50 MB, but a link leads to it.")
	default:
		text.WriteString("\nIt cannot be sent: " + unsendable.Error() + ".")
	}
	if a.links != nil && a.dataRootPath() != "" && file.Complete() {
		rows = append(rows, []models.InlineKeyboardButton{button("🔗 Link", "fk:"+strconv.Itoa(file.Index))})
	}
	rows = append(rows, []models.InlineKeyboardButton{button("« Files", "fl")})
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// files answers /files HASH [WORDS] with the torrent's files, or those whose
// paths contain every word.
func (a *application) files(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) == 0 {
		a.send(ctx, chatID, "files: use files HASH [WORDS]")
		return
	}
	torrents, err := a.selected(ctx, arguments[:1], false)
	if err != nil {
		a.send(ctx, chatID, "files: "+plainError(err))
		return
	}
	torrent := torrents[0]
	files, err := a.rtorrent.FilesContext(ctx, torrent.Hash)
	if err != nil {
		a.send(ctx, chatID, "files: "+plainError(err))
		return
	}
	filter := strings.Join(arguments[1:], " ")
	text, keyboard, page := a.renderFiles(torrent, files, filter, 0, false)
	a.sendScreen(ctx, chatID, text, keyboard, &screen{files: torrent.Hash, filter: filter, page: page})
}

// redrawFiles shows a torrent's files in an existing message: the card of
// the file scr.file names, or else a page of the list.
func (a *application) redrawFiles(ctx context.Context, key screenKey, scr *screen, toast string) (string, bool) {
	torrent, err := a.rtorrent.GetTorrentContext(ctx, scr.files)
	if err != nil {
		return plainError(err), true
	}
	files, err := a.rtorrent.FilesContext(ctx, scr.files)
	if err != nil {
		return plainError(err), true
	}
	next := *scr
	var text string
	var keyboard *models.InlineKeyboardMarkup
	if index := scr.file - 1; index >= 0 && index < len(files) {
		text, keyboard = a.renderFile(torrent, files[index], len(files))
	} else {
		next.file = 0
		text, keyboard, next.page = a.renderFiles(torrent, files, scr.filter, scr.page, scr.parent != nil)
	}
	if err := a.editScreen(ctx, key, text, keyboard); err != nil {
		return plainError(err), true
	}
	a.remember(key, &next)
	return toast, false
}

// pressFilePriority sets one file's priority, from its card, or that of
// every file the list shows.
func (a *application) pressFilePriority(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	files, err := a.rtorrent.FilesContext(ctx, scr.files)
	if err != nil {
		return plainError(err), true
	}
	priorities := make(map[int]rtapi.FilePriority)
	var toast string
	switch choice {
	case "skip", "normal":
		priority := map[string]rtapi.FilePriority{"skip": rtapi.FileSkip, "normal": rtapi.FileNormal}[choice]
		matches := fileMatches(files, scr.filter)
		for _, file := range matches {
			priorities[file.Index] = priority
		}
		toast = fmt.Sprintf("%s: %s", plural(len(matches), "file"), priorityNames[priority])
	default:
		indexText, name, _ := strings.Cut(choice, ":")
		index, err := strconv.Atoi(indexText)
		chosen := slices.IndexFunc(priorityChoices, func(c priorityChoice) bool { return c.name == name })
		if err != nil || index < 0 || index >= len(files) || chosen < 0 {
			return "This button no longer applies.", true
		}
		priorities[index] = priorityChoices[chosen].priority
		toast = path.Base(files[index].Path) + ": " + priorityNames[priorityChoices[chosen].priority]
	}
	if err := a.rtorrent.SetFilePrioritiesContext(ctx, scr.files, priorities); err != nil {
		return plainError(err), true
	}
	return a.redrawFiles(ctx, key, scr, toast)
}

// get answers /get HASH [N] by sending a finished file. A single-file
// torrent needs no N; a multi-file one shows its files to choose from.
func (a *application) get(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) == 0 || len(arguments) > 2 {
		a.send(ctx, chatID, "get: use get HASH [FILE NUMBER]")
		return
	}
	torrents, err := a.selected(ctx, arguments[:1], false)
	if err != nil {
		a.send(ctx, chatID, "get: "+plainError(err))
		return
	}
	torrent := torrents[0]
	files, err := a.rtorrent.FilesContext(ctx, torrent.Hash)
	if err != nil {
		a.send(ctx, chatID, "get: "+plainError(err))
		return
	}
	index := 0
	switch {
	case len(arguments) == 2:
		number, err := strconv.Atoi(arguments[1])
		if err != nil || number < 1 || number > len(files) {
			a.send(ctx, chatID, fmt.Sprintf("get: file number must be between 1 and %d", len(files)))
			return
		}
		index = number - 1
	case len(files) != 1:
		text, keyboard, page := a.renderFiles(torrent, files, "", 0, false)
		a.sendScreen(ctx, chatID, "Files marked 📥 can be sent.\n\n"+text, keyboard, &screen{files: torrent.Hash, page: page})
		return
	}
	file := files[index]
	if _, err := a.checkUpload(torrent, file); err != nil {
		if errors.As(err, new(tooLargeToSend)) && a.links != nil {
			if text, keyboard, linkErr := a.linkTo(torrent, files, index, ""); linkErr == nil {
				a.sendScreen(ctx, chatID, err.Error()+", so here is a link to it instead.\n\n"+text, keyboard, nil)
				return
			}
		}
		a.send(ctx, chatID, "get: "+plainError(err))
		return
	}
	a.send(ctx, chatID, fmt.Sprintf("Sending %s (%s)…", path.Base(file.Path), formatBytes(file.Size)))
	a.uploadLater(ctx, chatID, torrent, file)
}

// pressGet sends the file a 📥 button names.
func (a *application) pressGet(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	torrent, err := a.rtorrent.GetTorrentContext(ctx, scr.files)
	if err != nil {
		return plainError(err), true
	}
	files, err := a.rtorrent.FilesContext(ctx, scr.files)
	if err != nil {
		return plainError(err), true
	}
	index, err := strconv.Atoi(choice)
	if err != nil || index < 0 || index >= len(files) {
		return "This button no longer applies.", true
	}
	if _, err := a.checkUpload(torrent, files[index]); err != nil {
		return plainError(err), true
	}
	a.uploadLater(ctx, key.chatID, torrent, files[index])
	return "Sending " + path.Base(files[index].Path) + "…", false
}

// uploadLater sends a file in the background, so the bot goes on answering
// while a large file crosses a slow uplink, and says if it fails. Files go
// one at a time.
func (a *application) uploadLater(ctx context.Context, chatID int64, torrent *rtapi.Torrent, file rtapi.File) {
	a.launch(ctx, func(uploadCtx context.Context) {
		a.uploadMu.Lock()
		defer a.uploadMu.Unlock()
		if err := a.upload(uploadCtx, chatID, torrent, file); err != nil && uploadCtx.Err() == nil {
			a.send(uploadCtx, chatID, "get: "+plainError(err))
		}
	})
}

// fileLocation returns where a torrent's file is on this machine, or "" when
// that is not known.
func (a *application) fileLocation(torrent *rtapi.Torrent, file rtapi.File) string {
	location := a.dataPath(torrent)
	if location != "" && torrent.MultiFile {
		location = filepath.Join(location, filepath.FromSlash(file.Path))
	}
	return location
}

// checkUpload reports why a file cannot be sent, if it cannot, and returns
// its path inside -data-root.
func (a *application) checkUpload(torrent *rtapi.Torrent, file rtapi.File) (string, error) {
	if file.Complete() && file.Size > maxUploadSize && a.dataRootPath() != "" {
		return "", tooLargeToSend{file}
	}
	return a.finished(torrent, file)
}

// tooLargeToSend is why Telegram does not take a file.
type tooLargeToSend struct{ file rtapi.File }

func (e tooLargeToSend) Error() string {
	return fmt.Sprintf("%s is %s, more than the 50 MB Telegram lets bots send", e.file.Path, formatBytes(e.file.Size))
}

// finished returns the path inside -data-root of a file that has downloaded, or
// why it cannot be read there. It looks at the file through the data root, so
// symbolic links cannot lead outside.
func (a *application) finished(torrent *rtapi.Torrent, file rtapi.File) (string, error) {
	if a.dataRootPath() == "" {
		return "", errors.New("sending files is off; set -data-root to the directory on this machine where rTorrent keeps data")
	}
	if !file.Complete() {
		return "", fmt.Errorf("%s has not finished downloading", file.Path)
	}
	location := a.fileLocation(torrent, file)
	if location == "" {
		return "", a.unlocated(torrent)
	}
	relative, err := containedRelative(a.dataRootPath(), location)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(a.dataRootPath())
	if err != nil {
		return "", fmt.Errorf("open data root: %w", err)
	}
	defer root.Close()
	info, err := root.Stat(relative)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", file.Path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not the file that rTorrent downloaded", file.Path)
	}
	return relative, nil
}

// upload sends one finished file of a torrent from disk, after checking it
// again, since it may have changed while waiting its turn.
func (a *application) upload(ctx context.Context, chatID int64, torrent *rtapi.Torrent, file rtapi.File) error {
	relative, err := a.checkUpload(torrent, file)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(a.dataRootPath())
	if err != nil {
		return fmt.Errorf("open data root: %w", err)
	}
	defer root.Close()
	// Sent as replies are, it follows a group that became a supergroup, and
	// goes to the chat itself when its forum topic is gone.
	_, err = a.post(ctx, chatID, func(chatID int64, thread int) error {
		content, err := root.Open(relative)
		if err != nil {
			return err
		}
		defer content.Close()
		info, err := content.Stat()
		if err != nil {
			return err
		}
		ctx, data := withFile(ctx, content, info.Size())
		_, err = a.bot.SendDocument(ctx, &telegram.SendDocumentParams{
			ChatID:          chatID,
			MessageThreadID: thread,
			Document:        &models.InputFileUpload{Filename: path.Base(file.Path), Data: data},
		})
		return err
	})
	if err != nil {
		a.logger.Printf("[ERROR] Send file: %s", err)
	}
	return err
}
