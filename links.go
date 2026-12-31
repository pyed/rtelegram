package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// /link gives addresses at which a browser or a player finds torrents' finished
// files, however large: Telegram lets a bot send no more than 50 MB. The bot
// serves them itself, at -link-url, by the links it gave out and in no other
// way. Each has a secret in it that nobody can guess, leads to the files of one
// torrent, and works for a week.

const (
	// linkLife is how long a link works after it was last asked for.
	linkLife = 7 * 24 * time.Hour
	// maxLinks is how many links work at a time.
	maxLinks = 1000
	// maxLinkRequests is how many requests are answered at a time. A player
	// that pauses holds one.
	maxLinkRequests = 32
	// linkRetry is how long to wait before listening again when that failed, as
	// it does while the network is not up yet.
	linkRetry = time.Minute
	// linkCheckTimeout is how long /doctor waits for its own link.
	linkCheckTimeout = 5 * time.Second
	// maxCopyText is the longest text Telegram has a button copy.
	maxCopyText = 256
	// allFiles is the file of a share that has every finished one.
	allFiles = -1
	// playlistName is the list of a torrent's videos and music, for players.
	playlistName = "play.m3u8"
)

const linksOff = "links are off; set -link-url to where your devices reach this bot, such as http://192.168.1.10:8750"

// listening opens a port of this machine.
type listening func(ctx context.Context, address string) (net.Listener, error)

func listenHere(ctx context.Context, address string) (net.Listener, error) {
	return new(net.ListenConfig).Listen(ctx, "tcp", address)
}

// links are the links that work.
type links struct {
	open   listening     // nil is listenHere
	base   string        // -link-url, without a slash at its end
	prefix string        // the path of base
	listen string        // where to listen
	probe  string        // the secret of /doctor's link
	busy   chan struct{} // holds one for each request being answered

	mu     sync.Mutex
	shares map[string]*share // by their secrets
	// address is where the bot listens, "" when it does not, and failure why.
	address string
	failure error
}

// A share is what a link leads to.
type share struct {
	hash, name string // the torrent's
	file       int    // the index of the only file, or allFiles
	filter     string // the words that every one of all files has in its path
	files      []sharedFile
	expires    time.Time
	readers    map[string]bool // the hosts that used it
}

type sharedFile struct {
	index    int
	path     string // in the torrent
	size     uint64
	relative string // beneath the data root
}

func newLinks(base, listen string) *links {
	prefix := ""
	if parsed, err := url.Parse(base); err == nil {
		prefix = parsed.Path
	}
	return &links{base: base, prefix: prefix, listen: listen, probe: rand.Text(), busy: make(chan struct{}, maxLinkRequests), shares: make(map[string]*share)}
}

// parseLinkAddress reads -link-url and -link-listen, and returns the first
// without a slash at its end, and where to listen.
func parseLinkAddress(address, listen string) (string, string, error) {
	if address == "" {
		if listen != "" {
			return "", "", errors.New("-link-listen needs -link-url, the address links start with")
		}
		return "", "", nil
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", errors.New("-link-url must be an http:// or https:// address, such as http://192.168.1.10:8750")
	}
	// Telegram makes a link of an address only when its host has a dot in it.
	if host := strings.Trim(parsed.Hostname(), "."); !strings.Contains(host, ".") || strings.Contains(host, ":") {
		return "", "", fmt.Errorf("-link-url: Telegram makes no link of an address at %s; use an IPv4 address, or a name with a dot in it such as nas.local", parsed.Hostname())
	}
	switch {
	case listen != "":
		if _, _, err := net.SplitHostPort(listen); err != nil {
			return "", "", errors.New("-link-listen must be a port such as :8750, or an address and a port such as 127.0.0.1:8750")
		}
	case parsed.Scheme == "https":
		return "", "", errors.New("-link-url is https://, which a proxy has to answer; say with -link-listen where the bot listens for that proxy, such as 127.0.0.1:8750")
	default:
		listen = ":" + cmp.Or(parsed.Port(), "80")
	}
	return strings.TrimRight(address, "/"), listen, nil
}

// watchLinks answers the links until ctx ends.
func (a *application) watchLinks(ctx context.Context) {
	a.every(ctx, linkRetry, "the links to files", a.serveLinks)
}

// serveLinks listens, and answers the links until ctx ends or that fails.
func (a *application) serveLinks(ctx context.Context) {
	open := a.links.open
	if open == nil {
		open = listenHere
	}
	listener, err := open(ctx, a.links.listen)
	if err != nil {
		if a.links.listening("", err) && ctx.Err() == nil {
			a.logger.Printf("[ERROR] links to files do not work: %s", err)
		}
		return
	}
	a.links.listening(listener.Addr().String(), nil)
	a.logger.Printf("[INFO] Links to files begin with %s and are answered on %s", a.links.base, listener.Addr())
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.guard("a link to a file", func() { a.answerLink(w, r) })
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0), // of clients that do not speak HTTP
	}
	defer context.AfterFunc(ctx, func() { server.Close() })()
	err = server.Serve(listener)
	if a.links.listening("", err) && ctx.Err() == nil {
		a.logger.Printf("[ERROR] links to files stopped working: %s", err)
	}
}

// listening notes where the bot listens, or why it does not, and reports
// whether that is news.
func (l *links) listening(address string, failure error) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	news := address != l.address || failure != nil && (l.failure == nil || failure.Error() != l.failure.Error())
	l.address, l.failure = address, failure
	return news
}

// share returns the secret of a link to files, which is that of an earlier link
// to the same ones, so that a player knows them again.
func (l *links) share(wanted share, now time.Time) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	wanted.expires = now.Add(linkLife)
	oldest := ""
	for secret, old := range l.shares {
		switch {
		case !now.Before(old.expires):
			delete(l.shares, secret)
		case old.hash == wanted.hash && old.file == wanted.file && old.filter == wanted.filter:
			wanted.readers = old.readers
			l.shares[secret] = &wanted
			return secret
		case oldest == "" || old.expires.Before(l.shares[oldest].expires):
			oldest = secret
		}
	}
	if len(l.shares) >= maxLinks {
		delete(l.shares, oldest)
	}
	secret := rand.Text()
	wanted.readers = make(map[string]bool)
	l.shares[secret] = &wanted
	return secret
}

// find returns a copy of what the link with secret leads to, and whether reader
// is a host that did not use it before.
func (l *links) find(secret, reader string, now time.Time) (found share, news, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.shares[secret]
	if kept == nil || !now.Before(kept.expires) {
		return share{}, false, false
	}
	if news = !kept.readers[reader] && len(kept.readers) < maxLinkRequests; news {
		kept.readers[reader] = true
	}
	return *kept, news, true
}

// linkTo shares a torrent's file, or all that have finished and match filter
// when index is allFiles, and returns the message with the link.
func (a *application) linkTo(torrent *rtapi.Torrent, files []rtapi.File, index int, filter string) (string, *models.InlineKeyboardMarkup, error) {
	if a.links == nil {
		return "", nil, errors.New(linksOff)
	}
	if index == allFiles {
		if files = fileMatches(files, filter); len(files) == 0 && filter != "" {
			return "", nil, fmt.Errorf("no file of %s matches %q", torrent.Name, filter)
		}
		if len(files) == 1 {
			index = files[0].Index
		}
	}
	shared := share{hash: torrent.Hash, name: torrent.Name, file: index, filter: filter}
	var size uint64
	why := fmt.Errorf("nothing of %s has finished downloading", torrent.Name)
	for _, file := range files {
		if index != allFiles && file.Index != index || index == allFiles && !file.Complete() {
			continue
		}
		relative, err := a.finished(torrent, file)
		if err != nil {
			why = err
			continue
		}
		size += file.Size
		shared.files = append(shared.files, sharedFile{file.Index, file.Path, file.Size, relative})
	}
	if len(shared.files) == 0 {
		return "", nil, why
	}
	slices.SortStableFunc(shared.files, func(x, y sharedFile) int { return naturally(x.path, y.path) })
	address := a.links.base + "/" + a.links.share(shared, a.clock()) + "/"

	var text strings.Builder
	var row []models.InlineKeyboardButton
	add := func(label, address string) {
		text.WriteString(address)
		if len(address) <= maxCopyText {
			row = append(row, models.InlineKeyboardButton{Text: label, CopyText: &models.CopyTextButton{Text: address}})
		}
	}
	if index != allFiles {
		name := path.Base(shared.files[0].path)
		fmt.Fprintf(&text, "🔗 %s, %s\n", cutText(name, maxCutPath), formatBytes(size))
		add("📋 Copy link", address+linkName(name))
		text.WriteString("\n\nOpen it in a browser, or in a player such as VLC.")
	} else {
		count := plural(len(files), "file")
		if len(shared.files) < len(files) {
			count = fmt.Sprintf("%d of %s", len(shared.files), count)
		}
		if filter != "" {
			count += fmt.Sprintf(" matching %q", filter)
		}
		fmt.Fprintf(&text, "🔗 %s: %s, %s\n", cutText(torrent.Name, maxCutPath), count, formatBytes(size))
		add("📋 Copy link", address)
		if playable := len(slices.DeleteFunc(slices.Clone(shared.files), func(file sharedFile) bool { return !plays(file.path) })); playable > 0 {
			fmt.Fprintf(&text, "\n\n▶ What plays of it (%d), one after another, for a player such as VLC:\n", playable)
			add("📋 Copy playlist", address+playlistName)
		}
	}
	text.WriteString("\n\nWhoever has the link can read this. It works for a week, or until the bot restarts.")
	if len(row) == 0 {
		return text.String(), nil, nil
	}
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{row}}, nil
}

// link answers /link HASH [N or WORDS] with a link to a torrent's finished
// files, to the one with that number, or to those whose paths have every word.
func (a *application) link(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) == 0 {
		a.send(ctx, chatID, "link: use link HASH [FILE NUMBER or WORDS]")
		return
	}
	torrents, err := a.selected(ctx, arguments[:1], false)
	if err != nil {
		a.send(ctx, chatID, "link: "+plainError(err))
		return
	}
	index, filter := allFiles, strings.Join(arguments[1:], " ")
	if number, err := strconv.Atoi(filter); err == nil {
		if number < 1 {
			a.send(ctx, chatID, "link: "+filter+" is not a file number, as files HASH shows them")
			return
		}
		index, filter = number-1, ""
	}
	if err := a.sendLink(ctx, chatID, torrents[0], index, filter); err != nil {
		a.send(ctx, chatID, "link: "+plainError(err))
	}
}

// sendLink sends a link to a torrent's file, or to all that match filter.
func (a *application) sendLink(ctx context.Context, chatID int64, torrent *rtapi.Torrent, index int, filter string) error {
	if a.links == nil {
		return errors.New(linksOff)
	}
	files, err := a.rtorrent.FilesContext(ctx, torrent.Hash)
	if err != nil {
		return err
	}
	if index >= len(files) {
		return fmt.Errorf("%s has %s", torrent.Name, plural(len(files), "file"))
	}
	text, keyboard, err := a.linkTo(torrent, files, index, filter)
	if err != nil {
		return err
	}
	return a.sendScreen(ctx, chatID, text, keyboard, nil)
}

// pressLink sends the link that a 🔗 button under a torrent's files asks for.
func (a *application) pressLink(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	index, filter := allFiles, scr.filter
	if choice != "all" {
		filter = ""
		var err error
		if index, err = strconv.Atoi(choice); err != nil || index < 0 {
			return "This button no longer applies.", true
		}
	}
	torrent, err := a.rtorrent.GetTorrentContext(ctx, scr.files)
	if err == nil {
		err = a.sendLink(ctx, key.chatID, torrent, index, filter)
	}
	if err != nil {
		return plainError(err), true
	}
	return "", false
}

// answerLink answers a request for what a link leads to.
func (a *application) answerLink(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("X-Robots-Tag", "noindex")
	select {
	case a.links.busy <- struct{}{}:
		defer func() { <-a.links.busy }()
	default:
		header.Set("Retry-After", "10")
		http.Error(w, "The bot is sending as many files as it can. Try again in a moment.", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		header.Set("Allow", "GET, HEAD")
		http.Error(w, "This only gives files.", http.StatusMethodNotAllowed)
		return
	}
	reader, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		reader = r.RemoteAddr
	}
	// A proxy may leave out the path that it has the bot at.
	secret, rest, below := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, a.links.prefix), "/"), "/")
	if secret == a.links.probe {
		io.WriteString(w, a.links.probe)
		return
	}
	shared, news, ok := a.links.find(secret, reader, a.clock())
	if !ok {
		http.Error(w, "This link does not work, or no longer. Ask the bot for a new one.", http.StatusNotFound)
		return
	}
	if news {
		a.logger.Printf("[INFO] %s opened a link to %s", reader, shared.name)
	}
	switch number, _, _ := strings.Cut(rest, "/"); {
	case shared.file != allFiles:
		a.giveFile(w, r, secret, shared, 0)
	case !below: // the page's links are relative, and so is this, since a proxy may have the bot elsewhere
		header.Set("Location", secret+"/")
		w.WriteHeader(http.StatusMovedPermanently)
	case rest == "":
		header.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
		header.Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, linkPage(shared))
	case rest == playlistName:
		header.Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
		header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": linkName(shared.name) + ".m3u8"}))
		io.WriteString(w, playlist(shared, a.links.base+"/"+secret+"/"))
	default:
		wanted, err := strconv.Atoi(number)
		at := slices.IndexFunc(shared.files, func(file sharedFile) bool { return file.index == wanted-1 })
		if err != nil || at < 0 {
			http.Error(w, "There is no such file.", http.StatusNotFound)
			return
		}
		a.giveFile(w, r, secret, shared, at)
	}
}

// giveFile answers with the file at index at of what a link leads to, or with
// the part of it that a player asks for.
func (a *application) giveFile(w http.ResponseWriter, r *http.Request, secret string, shared share, at int) {
	file := shared.files[at]
	content, info, err := a.openShared(file.relative)
	if err != nil {
		// Its data may have moved since the link was made.
		if file, err = a.locateAgain(r.Context(), secret, shared, at); err == nil {
			content, info, err = a.openShared(file.relative)
		}
	}
	if err != nil {
		http.Error(w, "The file is not there now.", http.StatusNotFound)
		return
	}
	defer content.Close()
	kind, disposition := linkType(file.path)
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": path.Base(file.path)}))
	http.ServeContent(w, r, "", info.ModTime(), content)
}

// openShared opens a file through the data root, so that symbolic links cannot
// lead outside.
func (a *application) openShared(relative string) (*os.File, os.FileInfo, error) {
	root, err := os.OpenRoot(a.dataRootPath())
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	if info, err := root.Stat(relative); err != nil {
		return nil, nil, err
	} else if !info.Mode().IsRegular() {
		return nil, nil, errors.New("not a regular file")
	}
	content, err := root.Open(relative)
	if err != nil {
		return nil, nil, err
	}
	info, err := content.Stat()
	if err != nil {
		content.Close()
		return nil, nil, err
	}
	return content, info, nil
}

// locateAgain asks rTorrent where the file at index at of a share is now, and
// has the link lead there.
func (a *application) locateAgain(ctx context.Context, secret string, shared share, at int) (sharedFile, error) {
	file := shared.files[at]
	torrent, err := a.rtorrent.GetTorrentContext(ctx, shared.hash)
	if err != nil {
		return file, err
	}
	files, err := a.rtorrent.FilesContext(ctx, shared.hash)
	if err != nil {
		return file, err
	}
	if file.index >= len(files) {
		return file, errors.New("there is no such file")
	}
	if file.relative, err = a.finished(torrent, files[file.index]); err != nil {
		return file, err
	}
	a.links.mu.Lock()
	defer a.links.mu.Unlock()
	if kept := a.links.shares[secret]; kept != nil && at < len(kept.files) && kept.files[at].index == file.index {
		// Others may be reading the files that were there.
		kept.files = slices.Clone(kept.files)
		kept.files[at] = file
	}
	return file, nil
}

// examineLinks looks whether links lead to the bot.
func (a *application) examineLinks(ctx context.Context, found *checkup) {
	if a.links == nil {
		return
	}
	if a.dataRootPath() == "" {
		found.note(wrong, "Links to files are on, but need -data-root too: the directory on this machine where rTorrent keeps data")
		return
	}
	a.links.mu.Lock()
	failure := a.links.failure
	a.links.mu.Unlock()
	if failure != nil {
		found.note(wrong, "Links to files do not work, since the bot cannot listen on %s: %s", a.links.listen, failure)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, linkCheckTimeout)
	defer cancel()
	why := "something else answers there"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.links.base+"/"+a.links.probe, nil)
	if err == nil {
		var response *http.Response
		if response, err = a.httpClient.Do(request); err == nil {
			defer response.Body.Close()
			answer, _ := io.ReadAll(io.LimitReader(response.Body, 1<<10))
			if string(answer) == a.links.probe {
				found.note(fine, "Links to files work, at %s", a.links.base)
				return
			}
		}
	}
	if err != nil {
		var asked *url.Error // which has the address, and the secret in it
		if errors.As(err, &asked) {
			err = asked.Err
		}
		why = outage(err)
	}
	found.note(doubtful, "Links to files begin with %s, which does not lead to the bot from here: %s. If they do not open on your devices either, "+
		"check -link-url, and that a firewall lets the port through; a container has to publish it", a.links.base, why)
}

// linkPage lists the files of a share for a browser.
func linkPage(shared share) string {
	var text strings.Builder
	title := html.EscapeString(shared.name)
	fmt.Fprintf(&text, "<!DOCTYPE html>\n<html><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width\"><title>%s</title>\n"+
		"<style>:root{color-scheme:light dark}body{font:1rem/1.5 system-ui,sans-serif;margin:1.5rem auto;max-width:50rem;padding:0 1rem}"+
		"li{margin:.6rem 0;overflow-wrap:anywhere}small{opacity:.7;white-space:nowrap}</style></head>\n<body><h1>%s</h1>\n", title, title)
	if slices.ContainsFunc(shared.files, func(file sharedFile) bool { return plays(file.path) }) {
		fmt.Fprintf(&text, "<p><a href=\"%s\">▶ Play all of it in a player</a></p>\n", playlistName)
	}
	text.WriteString("<ul>\n")
	for _, file := range shared.files {
		fmt.Fprintf(&text, "<li><a href=\"%s\">%s</a> <small>%s</small></li>\n", file.address(), html.EscapeString(file.path), formatBytes(file.size))
	}
	text.WriteString("</ul></body></html>\n")
	return text.String()
}

// playlist lists what plays of a share, for a player, with addresses that begin
// with base.
func playlist(shared share, base string) string {
	var text strings.Builder
	text.WriteString("#EXTM3U\n")
	for _, file := range shared.files {
		if plays(file.path) {
			title := strings.Map(func(r rune) rune {
				if r < ' ' {
					return ' '
				}
				return r
			}, path.Base(file.path))
			fmt.Fprintf(&text, "#EXTINF:-1,%s\n%s%s\n", title, base, file.address())
		}
	}
	return text.String()
}

// address is where a file is below the link to all of a torrent's.
func (f sharedFile) address() string {
	return strconv.Itoa(f.index+1) + "/" + linkName(path.Base(f.path))
}

// linkName is a file's name as a link shows it: with nothing in it that an
// address would have to escape.
func linkName(name string) string {
	const most = 80
	clean := func(text string) string {
		var kept strings.Builder
		for _, r := range text {
			switch {
			case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9', r == '-', r == '.':
				kept.WriteRune(r)
			case !strings.HasSuffix(kept.String(), "_"):
				kept.WriteByte('_')
			}
		}
		return kept.String()
	}
	kind := path.Ext(name)
	if len(kind) > 10 || clean(kind) != kind {
		kind = ""
	}
	name = clean(strings.TrimSuffix(name, kind))
	return cmp.Or(strings.Trim(name[:min(len(name), most)], "._-"), "file") + kind
}

// linkTypes are the kinds of files that browsers and players open. They are
// told of every other file only that it is one, to be saved: a page from a
// torrent is not to run in a browser.
var linkTypes = map[string]string{
	".mkv": "video/x-matroska", ".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".avi": "video/x-msvideo",
	".mov": "video/quicktime", ".ts": "video/mp2t", ".m2ts": "video/mp2t", ".mpg": "video/mpeg", ".mpeg": "video/mpeg",
	".vob": "video/mpeg", ".wmv": "video/x-ms-wmv", ".flv": "video/x-flv", ".ogv": "video/ogg", ".3gp": "video/3gpp",
	".mp3": "audio/mpeg", ".flac": "audio/flac", ".m4a": "audio/mp4", ".m4b": "audio/mp4", ".aac": "audio/aac",
	".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg", ".wav": "audio/wav", ".wma": "audio/x-ms-wma",
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp",
	".pdf": "application/pdf", ".txt": "text/plain; charset=utf-8", ".nfo": "text/plain; charset=utf-8", ".srt": "text/plain; charset=utf-8",
	".ass": "text/plain; charset=utf-8", ".vtt": "text/vtt; charset=utf-8",
}

// linkType returns what a browser is told that a file is, and whether to show
// it ("inline") or to save it ("attachment").
func linkType(name string) (kind, disposition string) {
	if kind = linkTypes[strings.ToLower(path.Ext(name))]; kind != "" {
		return kind, "inline"
	}
	return "application/octet-stream", "attachment"
}

// plays reports whether a file is a video or music.
func plays(name string) bool {
	kind, _ := linkType(name)
	return strings.HasPrefix(kind, "video/") || strings.HasPrefix(kind, "audio/")
}

// naturally compares names as people order them: episode 2 before episode 10,
// whatever the case.
func naturally(x, y string) int {
	number := func(text string) (digits, rest string) {
		end := strings.IndexFunc(text, func(r rune) bool { return r < '0' || r > '9' })
		if end < 0 {
			end = len(text)
		}
		return strings.TrimLeft(text[:end], "0"), text[end:]
	}
	left, right := strings.ToLower(x), strings.ToLower(y)
	for left != "" && right != "" {
		if left[0] >= '0' && left[0] <= '9' && right[0] >= '0' && right[0] <= '9' {
			var a, b string
			a, left = number(left)
			b, right = number(right)
			if order := cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b)); order != 0 {
				return order
			}
			continue
		}
		if left[0] != right[0] {
			return cmp.Compare(left[0], right[0])
		}
		left, right = left[1:], right[1:]
	}
	return cmp.Or(cmp.Compare(len(left), len(right)), cmp.Compare(x, y))
}
