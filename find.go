package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

const (
	maxFindResults = 8
	// maxCutTitle is how much of a title a result shows, so that all of them
	// fit a message.
	maxCutTitle = 300
)

// An indexer finds releases: a Torznab endpoint, as Jackett and Prowlarr have
// for each tracker, or Prowlarr itself, which asks all of its trackers at once.
type indexer struct {
	endpoint string // without the API key
	key      string
	prowlarr bool
	network  http.RoundTripper // nil is the real one
}

// place tells an indexer from the others that the same program serves.
func (ix *indexer) place() string {
	_, place, _ := strings.Cut(indexerName(ix.endpoint), "/")
	return "/" + place
}

// prowlarrAPI is where Prowlarr's own API is.
const prowlarrAPI = "/api/v1"

// newIndexer returns the indexer at endpoint, which is Prowlarr itself when it
// is the address of its pages, or of its search.
func newIndexer(endpoint, key string) *indexer {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return &indexer{endpoint: endpoint, key: key}
	}
	base, search := strings.CutSuffix(strings.TrimRight(parsed.Path, "/"), prowlarrAPI+"/search")
	if !search && base != "" && !strings.EqualFold(path.Base(base), "prowlarr") {
		return &indexer{endpoint: endpoint, key: key}
	}
	parsed.Path = base + prowlarrAPI
	return &indexer{endpoint: parsed.String(), key: key, prowlarr: true}
}

// A searchResult is one release an indexer found, or a feed lists.
type searchResult struct {
	Title    string
	Indexer  string
	Size     uint64 // 0 when it is not known
	Seeders  int    // unknownSeeders when it is not known
	Link     string // a .torrent download or a magnet link
	GUID     string
	InfoHash string
	fresh    bool // it is new to the watch rule it is shown for
}

// key identifies a result across searches, for watch rules: by info-hash when
// the indexer or a magnet link gives one, so the same release is recognized
// under another title or from another indexer.
func (r searchResult) key() string {
	hash := r.InfoHash
	if hash == "" {
		hash, _ = magnetInfo(r.Link)
	}
	for _, key := range []string{strings.ToUpper(hash), r.GUID, r.Link} {
		if key != "" {
			return key
		}
	}
	return r.Title
}

// search asks the indexer for query, or for its latest releases when query is
// empty.
func (ix *indexer) search(ctx context.Context, query string) ([]searchResult, error) {
	if ix.prowlarr {
		return ix.searchAll(ctx, query)
	}
	feed, err := ix.ask(ctx, "search", query)
	if err != nil {
		return nil, err
	}
	if feed.XMLName.Local == "error" {
		return nil, fmt.Errorf("indexer: %s", redact(ix.key, feed.Description))
	}
	return feed.releases(ix.endpoint), nil
}

// searchAll has Prowlarr ask all of its trackers. It leaves out what the ones
// that fail would have found, and stops asking them for a while.
func (ix *indexer) searchAll(ctx context.Context, query string) ([]searchResult, error) {
	var releases []struct {
		GUID, Title, Indexer, Protocol   string
		DownloadURL, MagnetURL, InfoHash string
		Size                             float64
		Seeders                          *int
	}
	// -2 is what Prowlarr calls all the indexers that have torrents, rather
	// than Usenet's files.
	if err := ix.askProwlarr(ctx, "/search", url.Values{"query": {query}, "type": {"search"}, "indexerIds": {"-2"}}, &releases); err != nil {
		return nil, err
	}
	var results []searchResult
	for _, release := range releases {
		link := cmp.Or(release.DownloadURL, release.MagnetURL)
		if release.Protocol != "torrent" || release.Title == "" || link == "" {
			continue
		}
		result := searchResult{Title: release.Title, Indexer: release.Indexer, Size: uint64(max(0, release.Size)),
			Seeders: unknownSeeders, Link: link, GUID: release.GUID, InfoHash: release.InfoHash}
		if release.Seeders != nil {
			result.Seeders = *release.Seeders
		}
		results = append(results, result)
	}
	return results, nil
}

// askProwlarr reads what Prowlarr's API answers to a request into answer.
func (ix *indexer) askProwlarr(ctx context.Context, call string, query url.Values, answer any) error {
	body, err := ix.get(ctx, call, query)
	if err == nil && json.Unmarshal(body, answer) != nil {
		err = ix.noProwlarr()
	}
	return err
}

func (ix *indexer) noProwlarr() error {
	return errors.New("what answers at " + hostOf(ix.endpoint) + " is not Prowlarr; for another indexer, give the address of its Torznab endpoint")
}

// get asks the indexer for what is at its endpoint, or at call beneath it.
// Errors never include the API key.
func (ix *indexer) get(ctx context.Context, call string, query url.Values) ([]byte, error) {
	address, err := url.Parse(ix.endpoint)
	if err != nil {
		return nil, fmt.Errorf("indexer URL: %w", err)
	}
	if call != "" {
		address = address.JoinPath(call)
	}
	values := address.Query()
	maps.Copy(values, query)
	values.Set("apikey", ix.key)
	address.RawQuery = values.Encode()
	return fetchRelease(ctx, ix.network, "indexer", address.String(), maxFeedSize)
}

// ask has a Torznab endpoint do what function says.
func (ix *indexer) ask(ctx context.Context, function, query string) (*releaseFeed, error) {
	values := url.Values{"t": {function}}
	if query != "" {
		values.Set("q", query)
	}
	body, err := ix.get(ctx, "", values)
	if err != nil {
		return nil, err
	}
	feed, err := decodeFeed(body)
	if err != nil {
		return nil, fmt.Errorf("indexer: %w", err)
	}
	return feed, nil
}

// grab loads a release into rTorrent and confirms it appeared. Magnet links go
// to rTorrent directly; .torrent downloads are fetched by the bot, which can
// reach the indexer and knows its key. fits, unless nil, says what is wrong
// with a release's size, for one whose size only its .torrent file tells. It
// returns an error, and reports nothing, when rTorrent was not given the
// release.
func (a *application) grab(ctx context.Context, chatID int64, label string, result searchResult, options rtapi.DotTorrentWithOptions, fits func(size uint64) error) error {
	link, data, err := result.fetch(ctx, a.network)
	if err != nil {
		return err
	}
	if link != "" {
		return a.addLink(ctx, chatID, label, link, result.Title, options)
	}
	if fits != nil && result.Size == 0 {
		if err := fits(torrentSize(data)); err != nil {
			return err
		}
	}
	options.Name = result.Title
	return a.addData(ctx, chatID, label, result.Title, data, options)
}

// fetch returns a release's magnet link, or else its .torrent file.
func (r searchResult) fetch(ctx context.Context, network http.RoundTripper) (magnet string, torrent []byte, err error) {
	if strings.HasPrefix(r.Link, "magnet:") {
		return r.Link, nil, nil
	}
	data, err := fetchRelease(ctx, network, hostOf(r.Link), r.Link, maxTorrentFileSize)
	switch {
	case err != nil:
		return "", nil, err
	case strings.HasPrefix(string(data[:min(len(data), 10)]), "magnet:"):
		return string(data), nil, nil
	case webPage(data):
		return "", nil, errWebPage{hostOf(r.Link)}
	}
	return "", data, nil
}

// errWebPage says that a web page came in place of a .torrent file.
type errWebPage struct{ host string }

func (e errWebPage) Error() string {
	return e.host + " sent a web page, not a .torrent file"
}

// find answers /find QUERY with the best results as buttons to add.
func (a *application) find(ctx context.Context, chatID int64, arguments []string) {
	if a.indexer == nil {
		a.send(ctx, chatID, "find: no indexer is configured; set -indexer-url and RT_INDEXER_KEY")
		return
	}
	words, directory, label := addOptions(arguments)
	if len(words) == 0 {
		a.send(ctx, chatID, "find: use find QUERY [l=LABEL] [d=DIR]")
		return
	}
	directory, err := a.downloadDirectory(ctx, directory)
	if err != nil {
		a.send(ctx, chatID, "find: "+plainError(err))
		return
	}
	query := strings.Join(words, " ")
	// Indexers can take a while, so search off the update loop.
	a.launch(ctx, func(findCtx context.Context) {
		done := a.typing(findCtx, chatID)
		results, err := a.indexer.search(findCtx, query)
		done()
		if err != nil {
			a.send(findCtx, chatID, "find: "+plainError(err))
			return
		}
		if len(results) == 0 {
			a.send(findCtx, chatID, "find: nothing found for "+query)
			return
		}
		slices.SortStableFunc(results, func(x, y searchResult) int { return cmp.Compare(y.Seeders, x.Seeders) })
		results = results[:min(len(results), maxFindResults)]
		text, keyboard := renderResults("Results for "+cutText(query, maxCutTitle)+". Tap one to add it.", results)
		a.sendScreen(findCtx, chatID, text, keyboard, &screen{results: results,
			addTo: rtapi.DotTorrentWithOptions{Dir: directory, Label: encodeLabel(label)}})
	})
}

// renderResults lists results below a heading, with a button for each.
func renderResults(heading string, results []searchResult) (string, *models.InlineKeyboardMarkup) {
	var text strings.Builder
	text.WriteString(heading + "\n")
	var rows [][]models.InlineKeyboardButton
	for i, result := range results {
		fmt.Fprintf(&text, "\n%d. %s", i+1, cutText(result.Title, maxCutTitle))
		if known := result.known(); known != "" {
			text.WriteString("\n" + known)
		}
		rows = append(rows, []models.InlineKeyboardButton{button(strconv.Itoa(i+1)+". "+buttonName(result.Title), "fd:"+strconv.Itoa(i))})
	}
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// known is what is known of a release besides its title, as "1.4 GiB, 5
// seeders, Some Indexer".
func (r searchResult) known() string {
	var known []string
	if r.Size > 0 {
		known = append(known, formatBytes(r.Size))
	}
	if r.Seeders != unknownSeeders {
		known = append(known, plural(r.Seeders, "seeder"))
	}
	if r.Indexer != "" {
		known = append(known, r.Indexer)
	}
	if r.fresh {
		known = append(known, "new")
	}
	return strings.Join(known, ", ")
}

// pressFind adds the result a button names.
func (a *application) pressFind(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	index, err := strconv.Atoi(choice)
	if err != nil || index < 0 || index >= len(scr.results) {
		return "This button no longer applies.", true
	}
	result := scr.results[index]
	a.launch(ctx, func(grabCtx context.Context) {
		if err := a.grab(grabCtx, key.chatID, "find", result, scr.addTo, nil); err != nil {
			a.addFailed(grabCtx, key.chatID, "find", err)
		}
	})
	return "Adding " + result.Title, false
}

// indexerName names an indexer endpoint in logs without its query string.
func indexerName(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "the indexer"
	}
	return parsed.Host + path.Clean("/"+parsed.Path)
}
