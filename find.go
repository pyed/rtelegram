package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

const (
	maxFindResults = 8
	// maxCutTitle is how much of a title a result shows, so that all of them
	// fit a message.
	maxCutTitle = 300
	// maxSearchResponse is how much an indexer may answer to a search.
	maxSearchResponse     = 4 << 20
	indexerRequestTimeout = 60 * time.Second
)

// indexer searches a Torznab endpoint, as served by Prowlarr or Jackett.
type indexer struct {
	endpoint string // without the API key
	key      string
	client   *http.Client
}

func newIndexer(endpoint, key string) *indexer {
	return &indexer{endpoint: endpoint, key: key, client: &http.Client{
		Timeout: indexerRequestTimeout,
		// Indexers redirect some downloads to magnet links; hand those back
		// instead of following them.
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if request.URL.Scheme == "magnet" {
				return http.ErrUseLastResponse
			}
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}}
}

// A searchResult is one release an indexer found.
type searchResult struct {
	Title    string
	Indexer  string
	Size     uint64
	Seeders  int
	Link     string // a .torrent download or a magnet link
	GUID     string
	InfoHash string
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

type torznabFeed struct {
	XMLName     xml.Name
	Description string `xml:"description,attr"` // set on an <error> root
	Items       []struct {
		Title string `xml:"title"`
		GUID  string `xml:"guid"`
		Link  string `xml:"link"`
		// Sizes are read as text: one an indexer leaves empty or writes in
		// another form must not hide all its results.
		Size      string `xml:"size"`
		Enclosure struct {
			URL    string `xml:"url,attr"`
			Length string `xml:"length,attr"`
		} `xml:"enclosure"`
		Prowlarr string `xml:"prowlarrindexer"`
		Jackett  string `xml:"jackettindexer"`
		Attrs    []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:"value,attr"`
		} `xml:"attr"`
	} `xml:"channel>item"`
}

// feedSize reads a size in bytes, or returns 0 for anything else.
func feedSize(text string) uint64 {
	size, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || !(size > 0 && size < 1<<62) {
		return 0
	}
	return uint64(size)
}

// search asks the indexer for query, or for its latest releases when query is
// empty. Errors never include the API key.
func (ix *indexer) search(ctx context.Context, query string) ([]searchResult, error) {
	endpoint, err := url.Parse(ix.endpoint)
	if err != nil {
		return nil, fmt.Errorf("indexer URL: %w", err)
	}
	values := endpoint.Query()
	values.Set("t", "search")
	if query != "" {
		values.Set("q", query)
	}
	values.Set("apikey", ix.key)
	endpoint.RawQuery = values.Encode()
	body, err := ix.get(ctx, endpoint.String(), maxSearchResponse)
	if err != nil {
		return nil, err
	}
	var feed torznabFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return nil, fmt.Errorf("indexer returned something other than a Torznab feed: %w", err)
	}
	if feed.XMLName.Local == "error" {
		return nil, fmt.Errorf("indexer: %s", redact(ix.key, feed.Description))
	}
	results := make([]searchResult, 0, len(feed.Items))
	for _, item := range feed.Items {
		result := searchResult{Title: item.Title, GUID: item.GUID, Link: cmp.Or(item.Link, item.Enclosure.URL),
			Size: cmp.Or(feedSize(item.Size), feedSize(item.Enclosure.Length)), Indexer: cmp.Or(item.Prowlarr, item.Jackett)}
		for _, attr := range item.Attrs {
			switch attr.Name {
			case "seeders":
				result.Seeders, _ = strconv.Atoi(attr.Value)
			case "infohash":
				result.InfoHash = attr.Value
			case "magneturl":
				result.Link = attr.Value // a magnet needs no download from the indexer
			case "size":
				result.Size = cmp.Or(result.Size, feedSize(attr.Value))
			}
		}
		if result.Title != "" && result.Link != "" {
			results = append(results, result)
		}
	}
	return results, nil
}

// get fetches a URL from the indexer, of at most limit bytes. A redirect to a
// magnet link returns the link itself, prefixed with "magnet:".
func (ix *indexer) get(ctx context.Context, address string, limit int) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New("indexer: bad URL")
	}
	response, err := ix.client.Do(request)
	if err != nil {
		return nil, errors.New("indexer: " + redact(ix.key, err.Error()))
	}
	defer response.Body.Close()
	if location := response.Header.Get("Location"); strings.HasPrefix(location, "magnet:") {
		return []byte(location), nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("indexer: HTTP %s", response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil {
		return nil, errors.New("indexer: " + redact(ix.key, err.Error()))
	}
	if len(body) > limit {
		return nil, fmt.Errorf("indexer: its answer is larger than %s", formatBytes(uint64(limit)))
	}
	return body, nil
}

// grab loads a search result into rTorrent and confirms it appeared. Magnet
// links go to rTorrent directly; .torrent downloads are fetched by the bot,
// which knows the indexer's address and key. It returns an error, and reports
// nothing, when rTorrent was not given the result.
func (a *application) grab(ctx context.Context, chatID int64, label string, result searchResult, options rtapi.DotTorrentWithOptions) error {
	if strings.HasPrefix(result.Link, "magnet:") {
		return a.addLink(ctx, chatID, label, result.Link, result.Title, options)
	}
	data, err := a.indexer.get(ctx, result.Link, maxTorrentFileSize)
	if err != nil {
		return err
	}
	if strings.HasPrefix(string(data), "magnet:") {
		return a.addLink(ctx, chatID, label, string(data), result.Title, options)
	}
	options.Name = result.Title
	return a.addData(ctx, chatID, label, result.Title, data, options)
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
		results, err := a.indexer.search(findCtx, query)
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
		text, keyboard := renderResults(query, results)
		a.sendScreen(findCtx, chatID, text, keyboard, &screen{results: results,
			addTo: rtapi.DotTorrentWithOptions{Dir: directory, Label: encodeLabel(label)}})
	})
}

func renderResults(query string, results []searchResult) (string, *models.InlineKeyboardMarkup) {
	var text strings.Builder
	fmt.Fprintf(&text, "Results for %s. Tap one to add it.\n", cutText(query, maxCutTitle))
	var rows [][]models.InlineKeyboardButton
	for i, result := range results {
		fmt.Fprintf(&text, "\n%d. %s\n%s, %d seeders", i+1, cutText(result.Title, maxCutTitle), formatBytes(result.Size), result.Seeders)
		if result.Indexer != "" {
			text.WriteString(", " + result.Indexer)
		}
		rows = append(rows, []models.InlineKeyboardButton{button(strconv.Itoa(i+1)+". "+buttonName(result.Title), "fd:"+strconv.Itoa(i))})
	}
	return text.String(), &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// pressFind adds the result a button names.
func (a *application) pressFind(ctx context.Context, key screenKey, scr *screen, choice string) (string, bool) {
	index, err := strconv.Atoi(choice)
	if err != nil || index < 0 || index >= len(scr.results) {
		return "This button no longer applies.", true
	}
	result := scr.results[index]
	a.launch(ctx, func(grabCtx context.Context) {
		if err := a.grab(grabCtx, key.chatID, "find", result, scr.addTo); err != nil {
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
