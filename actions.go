package main

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

// plainError is the text of an error of rTorrent's, of Telegram's, or of
// rtelegram's own, for a chat.
func plainError(err error) string {
	var fault *rtapi.XMLRPCFault
	var failed *telegramError
	switch {
	case errors.Is(err, context.Canceled):
		return "rtelegram was told to stop"
	case errors.As(err, &failed):
		return failed.plain
	case errors.Is(err, rtapi.ErrNotFound):
		return "it is no longer loaded"
	case errors.As(err, &fault):
		return "rTorrent refused: " + strings.TrimSuffix(fault.Message, ".")
	case unanswered(err):
		return "rTorrent is not answering: " + outage(err)
	}
	return strings.TrimPrefix(err.Error(), "rtapi: ")
}

// unanswered reports whether err says that rTorrent could not be reached, took
// too long, or went away before it had answered. It may have done what it was
// asked all the same.
func unanswered(err error) bool {
	return errors.Is(err, rtapi.ErrNoAnswer) && !errors.Is(err, context.Canceled)
}

// outage says why rTorrent did not answer, for a message that says it did
// not. Where rTorrent is stays out of it: not everyone in a chat needs to know.
func outage(err error) string {
	var web *rtapi.HTTPError
	if errors.As(err, &web) && !errors.Is(err, context.DeadlineExceeded) {
		return "its web server says " + web.Status
	}
	return withoutAddress(err)
}

// withoutAddress says why a request failed, but not where it went.
func withoutAddress(err error) string {
	var name *net.DNSError
	var network *net.OpError
	var request *url.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "it took too long"
	case errors.As(err, &name):
		return "looking up its name: " + name.Err
	case errors.As(err, &network):
		for errors.As(network.Err, &network) { // through a proxy
		}
		return network.Err.Error()
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "it closed the connection"
	case errors.As(err, &request):
		return request.Err.Error()
	}
	return strings.TrimPrefix(err.Error(), "rtapi: ")
}

// refusal is plainError for a message that says rTorrent refused.
func refusal(err error) string {
	return strings.TrimPrefix(plainError(err), "rTorrent refused: ")
}

// mutationError says how far a change of torrents got before err, and why it
// got no further.
func mutationError(action string, torrents rtapi.Torrents, err error) string {
	var batch *rtapi.BatchError
	if len(torrents) <= 1 {
		return action + ": " + plainError(err)
	}
	if !errors.As(err, &batch) {
		return action + ": " + plainError(err) + "; it may have reached some of the torrents, so look before trying again"
	}
	unconfirmed := bulkTargets(torrents, batch.Unconfirmed)
	refused := make(map[*rtapi.Torrent]string, len(batch.Failed))
	for _, torrent := range torrents {
		if reason, ok := batch.Failed[torrent.Hash]; ok {
			refused[torrent] = refusal(reason)
		}
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s: done for %d of %s.", action, len(torrents)-len(refused)-len(unconfirmed), plural(len(torrents), "torrent"))
	if len(refused) > 0 {
		fmt.Fprintf(&text, "\n\nrTorrent refused %d:%s", len(refused), reasons(torrents, refused))
	}
	if len(unconfirmed) > 0 {
		fmt.Fprintf(&text, "\n\nIt is not known whether it reached %d, so look before trying again (%s):%s",
			len(unconfirmed), plainError(batch.Err), namesOf(unconfirmed))
	}
	return text.String()
}

// isLink reports whether word is a link /add takes.
func isLink(word string) bool {
	word = strings.ToLower(word)
	return strings.HasPrefix(word, "magnet:?") || strings.HasPrefix(word, "http://") || strings.HasPrefix(word, "https://")
}

// infoHash matches a torrent's hash on its own, as sites print it.
var infoHash = regexp.MustCompile(`^(?i)([0-9a-f]{40}|[a-z2-7]{32})$`)

// add answers /add LINK... [l=LABEL] [d=DIRECTORY]. A torrent's hash on its
// own stands for its magnet link.
func (a *application) add(ctx context.Context, chatID int64, arguments []string) {
	links, directory, label := addOptions(arguments)
	a.addLinks(ctx, chatID, links, directory, label)
}

// addLinks adds links, in a directory and with a label unless those are "".
func (a *application) addLinks(ctx context.Context, chatID int64, links []string, directory, label string) {
	if len(links) == 0 {
		a.send(ctx, chatID, "add: needs at least one URL")
		return
	}
	for i, link := range links {
		if infoHash.MatchString(link) {
			links[i] = "magnet:?xt=urn:btih:" + link
		} else if scheme, rest, ok := strings.Cut(link, ":"); ok {
			// Phones write the first letter of a message in capitals, and then
			// rTorrent takes the link for a file's name.
			links[i] = strings.ToLower(scheme) + ":" + rest
		}
	}
	directory, err := a.downloadDirectory(ctx, directory)
	if err != nil {
		a.send(ctx, chatID, "add: "+plainError(err))
		return
	}
	options := rtapi.DotTorrentWithOptions{Dir: directory, Label: encodeLabel(label)}
	// Confirming a link can take a while, so it happens off the update loop.
	// Links are handled in order so that a new torrent is not credited to the
	// wrong link.
	a.launch(ctx, func(addCtx context.Context) {
		for _, link := range links {
			if err := a.addLink(addCtx, chatID, "add", link, "", options); err != nil {
				a.addFailed(addCtx, chatID, "add", err)
			}
		}
	})
}

// addOptions takes the l=LABEL and d=DIRECTORY options out of words.
func addOptions(words []string) (rest []string, directory, label string) {
	for _, word := range quotedFields(strings.Join(words, " ")) {
		if value, ok := strings.CutPrefix(word, "d="); ok {
			directory = value
		} else if value, ok := strings.CutPrefix(word, "l="); ok {
			label = value
		} else {
			rest = append(rest, word)
		}
	}
	return rest, directory, label
}

// alreadyLoaded says that rTorrent already has a torrent to add.
type alreadyLoaded struct{ name string }

func (e alreadyLoaded) Error() string { return e.name + " is already loaded" }

// addFailed tells a chat, and the log, that nothing was added.
func (a *application) addFailed(ctx context.Context, chatID int64, label string, err error) {
	text := label + ": " + redact(a.token, plainError(err))
	if !errors.As(err, new(alreadyLoaded)) {
		a.logger.Print(text)
	}
	a.send(ctx, chatID, text)
}

// addLink loads a URL or magnet link into rTorrent and reports, prefixed with
// label, whether the torrent appeared. name, when given, is used in replies
// instead of a name taken from the link. It returns an error, and reports
// nothing, when rTorrent was not given the link.
func (a *application) addLink(ctx context.Context, chatID int64, label, source, name string, options rtapi.DotTorrentWithOptions) error {
	hash, magnetName := magnetInfo(source)
	if name == "" {
		name = magnetName
	}
	if name == "" {
		name = sourceName(source)
	}
	before, err := a.loadedHashes(ctx)
	if err != nil {
		return err
	}
	if before[hash] {
		return alreadyLoaded{name}
	}
	options.Link, options.Stopped = source, a.addStopped
	if err := a.rtorrent.DownloadWithOptionsContext(ctx, &options); err != nil && !a.loadedAnyway(ctx, err, hash) {
		return err
	}
	a.confirmAdded(ctx, chatID, label, name, hash, before)
	return nil
}

// loadedAnyway reports whether rTorrent did as it was asked although it did not
// answer, with err, a request to load a torrent: once it answers again, it is
// done with that. Without a hash to look for, only waiting for the torrent
// tells.
func (a *application) loadedAnyway(ctx context.Context, err error, hash string) bool {
	if !unanswered(err) {
		return false
	}
	loaded, err := a.loadedHashes(ctx)
	return err == nil && (hash == "" || loaded[hash])
}

func (a *application) loadedHashes(ctx context.Context) (map[string]bool, error) {
	hashes, err := a.rtorrent.HashesContext(ctx)
	if err != nil {
		return nil, err
	}
	loaded := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		loaded[strings.ToUpper(hash)] = true
	}
	return loaded, nil
}

// confirmAdded reports the torrent rTorrent loaded for a request, and why it
// does not run if it does not, or that none appeared. rTorrent acknowledges
// links before it fetches or parses them, so the acknowledgement alone does not
// mean anything was added.
func (a *application) confirmAdded(ctx context.Context, chatID int64, label, name, hash string, before map[string]bool) {
	deadline := time.Now().Add(a.addTimeout)
	var lastErr error
	for {
		added, hashes, err := a.findAdded(ctx, hash, before)
		lastErr = err
		if added != nil {
			title := added.Name
			if strings.HasSuffix(title, ".meta") {
				// rTorrent names a magnet link's torrent by its hash until it
				// has the metadata.
				title = name + " (fetching its details from peers)"
			}
			text := fmt.Sprintf("Added: <%s> %s", torrentRef(added, prefixesOf(hashes)), title)
			if !a.addStopped && !added.Active {
				if why := a.notRunning(ctx, rtapi.Torrents{added})[added]; why != "" {
					text += "\n\n⚠️ It did not start: " + why
				}
			}
			text += a.tooLarge(ctx, added)
			// Its button needs nothing remembered, so it takes no screen.
			a.sendScreen(ctx, chatID, text, detailsKeyboard(added.Hash), nil)
			return
		}
		if !time.Now().Before(deadline) || !waitFor(ctx, a.addPollInterval) {
			break
		}
	}
	switch {
	case ctx.Err() != nil:
		a.send(ctx, chatID, fmt.Sprintf("%s: rtelegram was told to stop before it saw whether rTorrent loaded %s", label, name))
	case lastErr != nil:
		a.send(ctx, chatID, label+": "+plainError(lastErr))
	default:
		a.send(ctx, chatID, fmt.Sprintf("%s: rTorrent did not load %s within %s; the link or file may be invalid, or rTorrent may still be fetching it",
			label, name, a.addTimeout))
	}
}

// tooLarge warns of a torrent that needs more space than is free where it goes.
// How much it needs shows once rTorrent has looked for data that is there.
func (a *application) tooLarge(ctx context.Context, torrent *rtapi.Torrent) string {
	if torrent.State != rtapi.Leeching {
		return ""
	}
	spaces, err := a.rtorrent.FreeDiskSpacesContext(ctx, torrent.Hash)
	if err != nil || spaces[0] == 0 || torrent.Left <= spaces[0] {
		return ""
	}
	return fmt.Sprintf("\n\n⚠️ It needs %s, and only %s is free where it goes.", formatBytes(torrent.Left), formatBytes(spaces[0]))
}

// detailsKeyboard is a button that opens a torrent's card.
func detailsKeyboard(hash string) *models.InlineKeyboardMarkup {
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{button("ℹ Details", "t:"+hash)}}}
}

// findAdded returns the torrent with hash or, when the hash is not known in
// advance, the newest torrent that was not loaded before; nil if there is none
// yet. It also returns the hashes of every loaded torrent. Listing hashes and
// then fetching only the new torrent keeps polling cheap in large libraries.
func (a *application) findAdded(ctx context.Context, hash string, before map[string]bool) (*rtapi.Torrent, []string, error) {
	hashes, err := a.rtorrent.HashesContext(ctx)
	if err != nil {
		return nil, nil, err
	}
	var added []string
	for _, current := range hashes {
		if upper := strings.ToUpper(current); upper == hash || hash == "" && !before[upper] {
			added = append(added, current)
		}
	}
	if len(added) == 0 {
		return nil, hashes, nil
	}
	torrents, err := a.rtorrent.GetTorrentsContext(ctx, added...)
	if err != nil {
		return nil, nil, err
	}
	var newest *rtapi.Torrent
	for _, torrent := range torrents {
		if newest == nil || torrent.Age > newest.Age {
			newest = torrent
		}
	}
	return newest, hashes, nil
}

// magnetInfo returns the upper-case info-hash and display name of a magnet
// link. The hash is empty when source is not a magnet link with a BitTorrent v1
// info-hash, and the name is empty when source is not a magnet link at all.
func magnetInfo(source string) (hash, name string) {
	link, err := url.Parse(source)
	if err != nil || !strings.EqualFold(link.Scheme, "magnet") {
		return "", ""
	}
	query := link.Query()
	for _, topic := range query["xt"] {
		value, ok := strings.CutPrefix(strings.ToLower(topic), "urn:btih:")
		if !ok {
			continue
		}
		var raw []byte
		switch len(value) {
		case 40:
			raw, err = hex.DecodeString(value)
		case 32:
			raw, err = base32.StdEncoding.DecodeString(strings.ToUpper(value))
		default:
			continue
		}
		if err == nil && len(raw) == 20 {
			hash = strings.ToUpper(hex.EncodeToString(raw))
			break
		}
	}
	name = query.Get("dn")
	switch {
	case name != "":
	case hash != "":
		name = "magnet " + strings.ToLower(hash[:7])
	default:
		name = "magnet link"
	}
	return hash, name
}

// sourceName names a link in replies without echoing its query string, which
// often holds a tracker passkey.
func sourceName(source string) string {
	if link, err := url.Parse(source); err == nil && link.Scheme != "" {
		if base := path.Base(link.Path); base != "." && base != "/" {
			return base
		}
		if link.Host != "" {
			return link.Host
		}
	}
	return path.Base(source)
}

// selected returns the torrents that references, the starts of their hashes,
// name, or every torrent for "all" when allowAll is set. It lists only hashes
// to tell which are meant, and then asks for those torrents alone, as cards
// show them: describing thousands of torrents keeps rTorrent from its peers.
func (a *application) selected(ctx context.Context, references []string, allowAll bool) (rtapi.Torrents, error) {
	if allowAll && namesAll(references) {
		torrents, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Fields: rtapi.FieldName})
		if err == nil && len(torrents) == 0 {
			err = errors.New("no torrents are loaded")
		}
		return torrents, err
	}
	if len(references) == 0 {
		return nil, errNoReference
	}
	hashes, err := a.rtorrent.HashesContext(ctx)
	if err != nil {
		return nil, err
	}
	chosen, err := selectHashes(hashes, references)
	if err != nil {
		return nil, err
	}
	torrents, err := a.rtorrent.GetTorrentsContext(ctx, chosen...)
	if err != nil {
		return nil, err
	}
	for i, hash := range chosen {
		if i == len(torrents) || torrents[i].Hash != hash {
			return nil, fmt.Errorf("%s: %s", strings.ToLower(hash[:min(len(hash), 8)]), plainError(rtapi.ErrNotFound))
		}
	}
	return torrents, nil
}

// namesAll reports whether references stand for every torrent.
func namesAll(references []string) bool {
	return len(references) == 1 && strings.EqualFold(references[0], "all")
}

// changeTorrents answers a command that changes the torrents references name:
// it applies change to them and says what it did, as "Stopped: NAMES".
func (a *application) changeTorrents(ctx context.Context, chatID int64, action, done string, references []string, allowAll bool,
	change func(context.Context, ...*rtapi.Torrent) error) {
	torrents, err := a.selected(ctx, references, allowAll)
	if err != nil {
		a.send(ctx, chatID, action+": "+plainError(err))
		return
	}
	if err := change(ctx, torrents...); err != nil {
		a.logger.Printf("%s: %s", action, err)
		a.send(ctx, chatID, mutationError(action, torrents, err))
		return
	}
	if len(torrents) > maxBulkNames {
		a.send(ctx, chatID, fmt.Sprintf("%s %s.%s", done, plural(len(torrents), "torrent"), namesOf(torrents)))
		return
	}
	a.send(ctx, chatID, done+": "+pluralNames(torrents))
}

func (a *application) stop(ctx context.Context, chatID int64, references []string) {
	a.changeTorrents(ctx, chatID, "stop", "Stopped", references, true, a.rtorrent.StopContext)
}

func (a *application) check(ctx context.Context, chatID int64, references []string) {
	a.changeTorrents(ctx, chatID, "check", "Checking", references, true, a.rtorrent.CheckContext)
}

// announce answers /announce: the torrents tell their trackers now that they
// are here, and ask for peers, rather than when they are next due.
func (a *application) announce(ctx context.Context, chatID int64, references []string) {
	a.changeTorrents(ctx, chatID, "announce", "Announced", references, true, a.rtorrent.AnnounceContext)
}

// removalReferences refuses hash prefixes shorter than lists show, for the
// commands that remove torrents: a prefix that is unique now may name another
// torrent once torrents come and go, and a removal cannot be undone.
func removalReferences(references []string) error {
	for _, reference := range references {
		if len(trimReference(reference)) < minPrefixLength {
			return fmt.Errorf("give at least %d characters of a hash to remove its torrent, as lists show them; %q is too short", minPrefixLength, reference)
		}
	}
	return nil
}

func (a *application) del(ctx context.Context, chatID int64, references []string) {
	if err := removalReferences(references); err != nil {
		a.send(ctx, chatID, "del: "+plainError(err))
		return
	}
	a.changeTorrents(ctx, chatID, "del", "Deleted", references, false, a.remove)
}

// deldata deletes a torrent and its data. "deldata HASH" asks with buttons,
// and "deldata HASH confirm" deletes straight away.
func (a *application) deldata(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) > 0 {
		if err := removalReferences(arguments[:1]); err != nil {
			a.send(ctx, chatID, "deldata: "+plainError(err))
			return
		}
	}
	switch {
	case len(arguments) == 2 && strings.EqualFold(arguments[1], "confirm"):
		message, _ := a.deleteWithData(ctx, arguments[0])
		a.send(ctx, chatID, message)
	case len(arguments) == 1:
		if a.dataRootPath() == "" {
			a.send(ctx, chatID, "deldata: deldata is off; set -data-root to the directory on this machine where rTorrent keeps data")
			return
		}
		torrents, err := a.selected(ctx, arguments, false)
		if err != nil {
			a.send(ctx, chatID, "deldata: "+plainError(err))
			return
		}
		a.sendCard(ctx, chatID, torrents[0], "deldata")
	default:
		a.send(ctx, chatID, "deldata: use deldata HASH, or deldata HASH confirm")
	}
}

// deleteWithData removes a torrent and deletes its data, with the safeguards
// of removing many (removeTorrentsWithData). It returns what happened, and
// whether rTorrent may have removed the torrent.
func (a *application) deleteWithData(ctx context.Context, reference string) (string, bool) {
	if a.dataRootPath() == "" {
		return "deldata: deldata is off; set -data-root to the directory on this machine where rTorrent keeps data", false
	}
	torrents, err := a.selected(ctx, []string{reference}, false)
	if err != nil {
		return "deldata: " + plainError(err), false
	}
	torrent := torrents[0]
	r := a.removeTorrentsWithData(ctx, []string{torrent.Hash})
	switch {
	case r.refused != "":
		return "deldata: " + r.refused, false
	case r.unchecked != nil:
		return fmt.Sprintf("deldata: rTorrent was asked to remove %s, but the torrents could not be listed afterwards (%s), so its data was not deleted. Check the list before trying again.",
			torrent.Name, plainError(r.unchecked)), true
	case len(r.targets) == 0:
		return "deldata: " + torrent.Name + " is no longer loaded", false
	}
	target := r.targets[0]
	if reason, ok := r.kept[target]; ok {
		return "deldata: " + reason, false
	}
	if reason, ok := r.dataKept[target]; ok {
		return fmt.Sprintf("Removed %s from rTorrent, but kept its data: %s", target.Name, reason), true
	}
	if left, ok := r.leftovers[target]; ok {
		return "Deleted with data: " + target.Name + "\n" + strings.ToUpper(left[:1]) + left[1:] + ".", true
	}
	return "Deleted with data: " + target.Name, true
}

func (a *application) sort(ctx context.Context, chatID int64, arguments []string) {
	if len(arguments) == 0 {
		a.send(ctx, chatID, "sort: [rev] name|downrate|uprate|size|ratio|age|upload")
		return
	}
	reverse := strings.EqualFold(arguments[0], "rev")
	if reverse {
		arguments = arguments[1:]
	}
	if len(arguments) != 1 {
		a.send(ctx, chatID, "sort: [rev] name|downrate|uprate|size|ratio|age|upload")
		return
	}
	key := strings.ToLower(arguments[0])
	orders, ok := sortings[key]
	if !ok {
		a.send(ctx, chatID, "sort: unknown sorting method")
		return
	}
	sorting, direction := orders[0], ""
	if reverse {
		sorting, direction = orders[1], "reversed "
	}
	reply := "sort: by " + direction + key
	err := a.state.update(func(data *stateData) {
		if data.Sorts == nil {
			data.Sorts = make(map[int64]rtapi.Sorting)
		}
		data.Sorts[chatID] = sorting
	})
	if err != nil {
		a.logger.Printf("[ERROR] sort: %s", err)
		reply += " (not saved, so a restart will forget it: " + err.Error() + ")"
	}
	a.send(ctx, chatID, reply)
}

// sortings maps the sort command's keys to rtapi's ascending and descending
// orders.
var sortings = map[string][2]rtapi.Sorting{
	"name":     {rtapi.ByName, rtapi.ByNameRev},
	"downrate": {rtapi.ByDownRate, rtapi.ByDownRateRev},
	"uprate":   {rtapi.ByUpRate, rtapi.ByUpRateRev},
	"size":     {rtapi.BySize, rtapi.BySizeRev},
	"ratio":    {rtapi.ByRatio, rtapi.ByRatioRev},
	"age":      {rtapi.ByAge, rtapi.ByAgeRev},
	"upload":   {rtapi.ByUpTotal, rtapi.ByUpTotalRev},
}
