package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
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
)

const (
	// maxFeedSize is how much an indexer may answer to a search, or a feed
	// may have. A release takes a kilobyte or two, and Prowlarr and Jackett can
	// ask dozens of trackers at once.
	maxFeedSize = 16 << 20
	// releaseRequestTimeout is how long an indexer or a tracker may take.
	// Prowlarr waits up to 100 seconds for each of its trackers.
	releaseRequestTimeout = 2 * time.Minute
	// leastRelease is the size from which the length of a feed's enclosure is
	// taken for that of the release. By the letter of RSS it is that of the
	// .torrent file, which some trackers do say.
	leastRelease = 1 << 20
	// maxComplaint is how much is read of an answer that says what is wrong.
	maxComplaint = 64 << 10
	// unknownSeeders is how many seeders a release has when nobody says.
	unknownSeeders = -1
)

// releaseClient gets what indexers and trackers serve, over network, or over the
// real one when that is nil.
func releaseClient(network http.RoundTripper) *http.Client {
	return &http.Client{
		Transport: network,
		Timeout:   releaseRequestTimeout,
		// Some downloads redirect to a magnet link; hand that back instead of
		// following it.
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if request.URL.Scheme == "magnet" {
				return http.ErrUseLastResponse
			}
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

// fetchRelease returns what is at address, of at most limit bytes, or the link
// itself when it redirects to a magnet link. The addresses of indexers and
// trackers hold their users' keys, so errors, which begin with who, do not
// quote them.
func fetchRelease(ctx context.Context, network http.RoundTripper, who, address string, limit int) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New(who + ": bad URL")
	}
	// Trackers refuse programs that do not say what they are.
	request.Header.Set("User-Agent", "rtelegram/"+version+" (+https://github.com/pyed/rtelegram)")
	response, err := releaseClient(network).Do(request)
	if err != nil {
		return nil, unfetched(who, address, err)
	}
	defer response.Body.Close()
	if location := response.Header.Get("Location"); strings.HasPrefix(location, "magnet:") {
		return []byte(location), nil
	}
	if response.StatusCode != http.StatusOK {
		why := ""
		if body, _ := io.ReadAll(io.LimitReader(response.Body, maxComplaint)); len(body) > 0 {
			why = withoutKeys(complaint(body), address)
		}
		return nil, errors.New(strings.TrimSuffix(who+": HTTP "+response.Status+": "+cutText(why, maxCutTitle), ": "))
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil {
		return nil, unfetched(who, address, err)
	}
	if len(body) > limit {
		return nil, fmt.Errorf("%s: its answer is larger than %s", who, formatBytes(uint64(limit)))
	}
	return body, nil
}

// complaint is what a server says is wrong, when it does so for programs:
// Prowlarr's API in JSON, and Torznab endpoints in XML.
func complaint(body []byte) string {
	var answer struct{ Message string }
	if json.Unmarshal(body, &answer) == nil {
		return answer.Message
	}
	if feed, err := decodeFeed(body); err == nil {
		return feed.Description
	}
	return ""
}

// unfetched says why nothing came from address.
func unfetched(who, address string, err error) error {
	var failed net.Error
	if errors.As(err, &failed) && failed.Timeout() {
		return errors.New(who + ": it took too long to answer")
	}
	return errors.New(who + ": " + withoutKeys(withoutAddress(err), address))
}

// withoutKeys is text about address without what in that can be a key: errors
// quote a server's answers, which can have it.
func withoutKeys(text, address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return text
	}
	secrets := []string{}
	if password, set := parsed.User.Password(); set {
		secrets = append(secrets, password)
	}
	for _, values := range parsed.Query() {
		secrets = append(secrets, values...)
	}
	for _, secret := range append(secrets, strings.Split(parsed.Path, "/")...) {
		if len(secret) >= 8 {
			text = redact(secret, text)
		}
	}
	return text
}

// hostOf names an address by its host.
func hostOf(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return "the address"
}

// isFeedAddress reports whether a word is the address of a feed.
func isFeedAddress(word string) bool {
	return strings.HasPrefix(word, "https://") || strings.HasPrefix(word, "http://")
}

// readFeed returns the releases in the RSS or Atom feed at address, as
// trackers have them for programs.
func readFeed(ctx context.Context, network http.RoundTripper, address string) ([]searchResult, error) {
	who := hostOf(address)
	body, err := fetchRelease(ctx, network, who, address, maxFeedSize)
	if err != nil {
		return nil, err
	}
	feed, err := decodeFeed(body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", who, err)
	}
	switch feed.XMLName.Local {
	case "rss", "rdf", "feed":
		return feed.releases(address), nil
	case "error": // an indexer's
		return nil, fmt.Errorf("%s: %s", who, withoutKeys(feed.Description, address))
	}
	return nil, fmt.Errorf("%s: %w", who, errNoFeed)
}

// A releaseFeed is an indexer's answer, or a tracker's RSS or Atom feed. It is
// read with all names in lower case and whatever their namespaces: trackers
// have several ways to say the same.
type releaseFeed struct {
	XMLName     xml.Name
	Description string     `xml:"description,attr"` // of an indexer's <error>
	Items       []feedItem `xml:"channel>item"`
	Beside      []feedItem `xml:"item"`  // where RSS 1.0 has them
	Entries     []feedItem `xml:"entry"` // what Atom calls them
}

type feedItem struct {
	Titles []string `xml:"title"`
	GUID   string   `xml:"guid"`
	ID     string   `xml:"id"` // Atom's
	Links  []struct {
		Text string `xml:",chardata"`
		feedFile
	} `xml:"link"`
	Enclosures []feedFile `xml:"enclosure"`
	feedDetails
	Torrent  feedDetails `xml:"torrent"` // where ezRSS has them
	Prowlarr string      `xml:"prowlarrindexer"`
	Jackett  string      `xml:"jackettindexer"`
	Attrs    []struct {  // Torznab's
		Name  string `xml:"name,attr"`
		Value string `xml:"value,attr"`
	} `xml:"attr"`
}

// A feedFile is what a feed links to: an RSS enclosure, or an Atom link.
type feedFile struct {
	URL    string `xml:"url,attr"`
	Href   string `xml:"href,attr"`
	Type   string `xml:"type,attr"`
	Length string `xml:"length,attr"`
}

// feedDetails are what trackers add to RSS. All is read as text: a size that is
// empty or written in another form must not hide a feed's releases.
type feedDetails struct {
	Magnet  string `xml:"magneturi"`
	Hash    string `xml:"infohash"`
	Size    string `xml:"size"`
	Content string `xml:"contentlength"`
	Seeders string `xml:"seeders"`
	Seeds   string `xml:"seeds"`
}

// errNoFeed says that something else came in place of a feed.
var errNoFeed = errors.New("what is there is not a feed")

// decodeFeed reads XML that a program wrote, but often not an XML library.
func decodeFeed(body []byte) (*releaseFeed, error) {
	if webPage(body) {
		return nil, fmt.Errorf("%w but a web page; does it want a login?", errNoFeed)
	}
	text, err := feedText(body)
	if err != nil {
		return nil, err
	}
	decoder := xml.NewDecoder(strings.NewReader(text))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil } // feedText saw to it
	decoder.Strict = false                                                                           // links have an & that is not written &amp;
	feed := new(releaseFeed)
	if err := xml.NewTokenDecoder(lowerNames{decoder}).Decode(feed); err != nil {
		return nil, fmt.Errorf("%w: %w", errNoFeed, err)
	}
	return feed, nil
}

// lowerNames reads XML with the names of elements in lower case: trackers
// write contentLength and contentlength.
type lowerNames struct{ *xml.Decoder }

func (r lowerNames) Token() (xml.Token, error) {
	token, err := r.Decoder.Token()
	switch element := token.(type) {
	case xml.StartElement:
		element.Name.Local = strings.ToLower(element.Name.Local)
		return element, err
	case xml.EndElement:
		element.Name.Local = strings.ToLower(element.Name.Local)
		return element, err
	}
	return token, err
}

// webPage reports whether a file is a web page, as trackers answer with to
// those who are not logged in.
func webPage(body []byte) bool {
	start := strings.ToLower(string(bytes.TrimSpace(bytes.TrimPrefix(body[:min(len(body), 200)], []byte("\uFEFF")))))
	return strings.HasPrefix(start, "<!doctype html") || strings.HasPrefix(start, "<html")
}

var feedEncoding = regexp.MustCompile(`(?i)^\s*<\?xml[^>]*\sencoding\s*=\s*["']([^"']+)["']`)

// The characters from 0x80 on of two code pages that feeds still come in, up
// to where Latin-1 and the Cyrillic alphabet continue them.
const (
	windows1252 = "€\u0081‚ƒ„…†‡ˆ‰Š‹Œ\u008dŽ\u008f\u0090‘’“”•–—˜™š›œ\u009džŸ"
	windows1251 = "ЂЃ‚ѓ„…†‡€‰Љ‹ЊЌЋЏђ‘’“”•–—\u0098™љ›њќћџ\u00a0ЎўЈ¤Ґ¦§Ё©Є«¬\u00ad®Ї°±Ііґµ¶·ё№є»јЅѕї"
)

// feedText returns a feed as the text it is, without the characters XML does
// not allow, of which one would end the feed there.
func feedText(body []byte) (string, error) {
	encoding := "utf-8"
	if match := feedEncoding.FindSubmatch(body); match != nil {
		encoding = strings.ToLower(string(match[1]))
	}
	var text string
	switch encoding {
	case "utf-8", "utf8", "us-ascii", "ascii":
		text = string(body)
	case "iso-8859-1", "latin1", "windows-1252", "cp1252":
		text = fromCodePage(body, []rune(windows1252), '\u00a0')
	case "windows-1251", "cp1251":
		text = fromCodePage(body, []rune(windows1251), 'А')
	default:
		return "", fmt.Errorf("the feed is in %s, which rtelegram does not read", encoding)
	}
	// This also puts a replacement character for each byte that is no text.
	return strings.Map(func(r rune) rune {
		if r < ' ' && r != '\t' && r != '\n' && r != '\r' || r == '\uFFFE' || r == '\uFFFF' {
			return -1
		}
		return r
	}, text), nil
}

// fromCodePage reads text of one byte a character. page has those from 0x80 on,
// and next is the first of the rest, which are in a row.
func fromCodePage(body []byte, page []rune, next rune) string {
	var text strings.Builder
	for _, b := range body {
		switch at := int(b) - 0x80; {
		case at < 0:
			text.WriteByte(b)
		case at < len(page):
			text.WriteRune(page[at])
		default:
			text.WriteRune(next + rune(at-len(page)))
		}
	}
	return text.String()
}

// releases returns what a feed at base lists, without what has no title or
// nothing to download.
func (feed *releaseFeed) releases(base string) []searchResult {
	address, _ := url.Parse(base)
	var results []searchResult
	for _, item := range slices.Concat(feed.Items, feed.Beside, feed.Entries) {
		result := searchResult{
			GUID:     strings.TrimSpace(cmp.Or(item.GUID, item.ID)),
			Link:     item.link(),
			InfoHash: strings.TrimSpace(cmp.Or(item.Hash, item.Torrent.Hash)),
			Size:     cmp.Or(feedSize(item.Size), feedSize(item.Content), feedSize(item.Torrent.Size), feedSize(item.Torrent.Content)),
			Seeders:  seeders(item.Seeders, item.Seeds, item.Torrent.Seeders, item.Torrent.Seeds),
			Indexer:  cmp.Or(item.Prowlarr, item.Jackett),
		}
		for _, title := range item.Titles {
			// Trackers escape twice, or use HTML's entities.
			result.Title = cmp.Or(result.Title, strings.Join(strings.Fields(html.UnescapeString(title)), " "))
		}
		for _, attr := range item.Attrs {
			switch attr.Name {
			case "seeders":
				result.Seeders = seeders(attr.Value)
			case "infohash":
				result.InfoHash = attr.Value
			case "magneturl":
				result.Link = cmp.Or(attr.Value, result.Link) // a magnet needs no download from the indexer
			case "size":
				result.Size = cmp.Or(result.Size, feedSize(attr.Value))
			}
		}
		for _, file := range item.files() {
			if length := feedSize(file.Length); length >= leastRelease {
				result.Size = cmp.Or(result.Size, length)
			}
		}
		if result.Title == "" || result.Link == "" {
			continue
		}
		if address != nil && !strings.HasPrefix(result.Link, "magnet:") {
			// Some links are relative.
			if link, err := address.Parse(result.Link); err == nil {
				result.Link = link.String()
			}
		}
		results = append(results, result)
	}
	return results
}

// files are what an item encloses, in RSS or in Atom.
func (item feedItem) files() []feedFile {
	files := slices.Clone(item.Enclosures)
	for _, link := range item.Links {
		if link.Href != "" {
			files = append(files, link.feedFile)
		}
	}
	return files
}

// link returns where an item's .torrent file is, or its magnet link, or "". An
// item may also link to a web page about it, and enclose a picture.
func (item feedItem) link() string {
	var torrents, others []string
	add := func(link, kind string) {
		link = strings.ReplaceAll(strings.TrimSpace(link), "&amp;", "&") // some are escaped twice
		file, _, _ := strings.Cut(link, "?")
		switch {
		case link == "":
		case strings.HasPrefix(link, "magnet:") || strings.Contains(kind, "bittorrent") || strings.EqualFold(path.Ext(file), ".torrent"):
			torrents = append(torrents, link)
		case kind == "" || strings.HasPrefix(kind, "application/") && !strings.Contains(kind, "html"):
			others = append(others, link)
		}
	}
	for _, file := range item.files() {
		add(cmp.Or(file.URL, file.Href), strings.ToLower(file.Type))
	}
	for _, link := range item.Links {
		add(link.Text, "")
	}
	add(item.Magnet, "")
	add(item.Torrent.Magnet, "")
	if links := append(torrents, others...); len(links) > 0 {
		return links[0]
	}
	return ""
}

// feedSize reads a size in bytes, or one such as 1.4 GiB. It returns 0 for
// anything else.
func feedSize(text string) uint64 {
	text = strings.TrimSpace(text)
	size, err := strconv.ParseFloat(text, 64)
	if err != nil {
		bytes, sizeErr := parseSize(strings.ReplaceAll(text, " ", ""))
		size, err = float64(bytes), sizeErr
	}
	if err != nil || !(size > 0 && size < 1<<62) {
		return 0
	}
	return uint64(size)
}

// seeders reads the first of texts that is a number of seeders.
func seeders(texts ...string) int {
	for _, text := range texts {
		if count, err := strconv.Atoi(strings.TrimSpace(text)); err == nil && count >= 0 {
			return count
		}
	}
	return unknownSeeders
}
