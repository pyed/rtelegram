package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pyed/rtapi"
)

func formatBytes(bytes uint64) string {
	const unit = uint64(1024)
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exponent := unit, 0
	for quotient := bytes / unit; quotient >= unit && exponent < 5; quotient /= unit {
		div *= unit
		exponent++
	}
	return fmt.Sprintf("%.1f %ciB", float64(bytes)/float64(div), "KMGTPE"[exponent])
}

// minPrefixLength is the fewest characters of a hash that lists show.
const minPrefixLength = 3

// hashPrefixes maps each lowercase hash to the prefix lists show for it; see
// prefixesOf.
func hashPrefixes(torrents rtapi.Torrents) map[string]string {
	hashes := make([]string, len(torrents))
	for i, torrent := range torrents {
		hashes[i] = torrent.Hash
	}
	return prefixesOf(hashes)
}

// prefixesOf maps each of hashes, in lower case, to the prefix lists show for
// it. Every prefix has the same length: the fewest characters that tell all
// the hashes apart, and at least minPrefixLength, so the length grows with
// the library. Once sorted, a hash shares its longest common prefix with a
// neighbour, so comparing neighbours keeps this O(n log n).
func prefixesOf(all []string) map[string]string {
	hashes := make([]string, 0, len(all))
	for _, hash := range all {
		if hash = strings.ToLower(strings.TrimSpace(hash)); hash != "" {
			hashes = append(hashes, hash)
		}
	}
	slices.Sort(hashes)
	hashes = slices.Compact(hashes)
	length := minPrefixLength
	for i := 1; i < len(hashes); i++ {
		length = max(length, commonPrefixLength(hashes[i-1], hashes[i])+1)
	}
	result := make(map[string]string, len(hashes))
	for _, hash := range hashes {
		result[hash] = hash[:min(length, len(hash))]
	}
	return result
}

func commonPrefixLength(left, right string) int {
	n := 0
	for n < len(left) && n < len(right) && left[n] == right[n] {
		n++
	}
	return n
}

func torrentRef(torrent *rtapi.Torrent, prefixes map[string]string) string {
	if torrent == nil {
		return "unknown"
	}
	hash := strings.ToLower(strings.TrimSpace(torrent.Hash))
	if prefix := prefixes[hash]; prefix != "" {
		return prefix
	}
	return hash
}

// trimReference is the start of a hash as typed, or copied from a list with
// its angle brackets, in the form references are compared in.
func trimReference(reference string) string {
	reference = strings.ToLower(strings.TrimSpace(reference))
	return strings.TrimSuffix(strings.TrimPrefix(reference, "<"), ">")
}

var errNoReference = errors.New("at least one torrent hash is required")

// resolveHash returns the one of hashes that starts with reference, which may
// be as short as one character.
func resolveHash(hashes []string, reference string) (string, error) {
	reference = trimReference(reference)
	if reference == "" {
		return "", errors.New("a torrent hash prefix is required")
	}
	match, matches := "", 0
	for _, hash := range hashes {
		if len(hash) >= len(reference) && strings.EqualFold(hash[:len(reference)], reference) {
			match = hash
			matches++
		}
	}
	switch matches {
	case 0:
		return "", fmt.Errorf("no torrent matches hash prefix %q", reference)
	case 1:
		return match, nil
	}
	return "", fmt.Errorf("hash prefix %q matches %d torrents; give more of the hash", reference, matches)
}

// selectHashes returns the hashes references name, each once.
func selectHashes(hashes, references []string) ([]string, error) {
	selected := make([]string, 0, len(references))
	for _, reference := range references {
		hash, err := resolveHash(hashes, reference)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(selected, hash) {
			selected = append(selected, hash)
		}
	}
	return selected, nil
}

func trackerHost(tracker *url.URL) string {
	if tracker == nil || tracker.Hostname() == "" {
		return "unknown"
	}
	return tracker.Hostname()
}

// hashesOf returns torrents' hashes.
func hashesOf(torrents rtapi.Torrents) []string {
	hashes := make([]string, len(torrents))
	for i, torrent := range torrents {
		hashes[i] = torrent.Hash
	}
	return hashes
}

// hashSet makes hashes quick to look up.
func hashSet(hashes []string) map[string]bool {
	set := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		set[hash] = true
	}
	return set
}

// stateOf is the state the bot shows a torrent in. rTorrent goes on calling a
// torrent leeching once it has every file it was told to download, while its
// other files are skipped; it only seeds then.
func stateOf(torrent *rtapi.Torrent) string {
	if torrent.State == rtapi.Leeching && torrent.Partial {
		return rtapi.Seeding
	}
	return torrent.State
}

// What the ways the bot shows torrents read of them. Lists ask rTorrent for
// that alone: the longer it writes, the longer it keeps its peers waiting,
// which thousands of torrents make felt.
const (
	// detailFields are what formatTorrent shows.
	detailFields = rtapi.FieldName | rtapi.FieldState | rtapi.FieldSize | rtapi.FieldSpeed | rtapi.FieldTotals
	// downloadFields are what formatDownload shows, and the name.
	downloadFields = rtapi.FieldName | rtapi.FieldSize | rtapi.FieldSpeed
	// errorFields are what errors are told with, and tell which of them mean
	// that a tracker deleted the torrent.
	errorFields = rtapi.FieldName | rtapi.FieldState | rtapi.FieldPrivate
	// dataPathFields are what dataPath reads.
	dataPathFields = rtapi.FieldName | rtapi.FieldPath
)

// sortFields are the parts of torrents that sorting them compares.
func sortFields(sorting rtapi.Sorting) rtapi.Fields {
	switch sorting {
	case rtapi.ByName, rtapi.ByNameRev:
		return rtapi.FieldName
	case rtapi.ByDownRate, rtapi.ByDownRateRev, rtapi.ByUpRate, rtapi.ByUpRateRev:
		return rtapi.FieldSpeed
	case rtapi.BySize, rtapi.BySizeRev:
		return rtapi.FieldSize
	case rtapi.ByRatio, rtapi.ByRatioRev, rtapi.ByUpTotal, rtapi.ByUpTotalRev:
		return rtapi.FieldTotals
	case rtapi.ByAge, rtapi.ByAgeRev, rtapi.ByAdded, rtapi.ByAddedRev:
		return rtapi.FieldAdded
	}
	return rtapi.FieldHash
}

func formatTorrent(torrent *rtapi.Torrent, reference string) string {
	text := fmt.Sprintf("<%s> %s\n%s %s (%s) ↓ %s ↑ %s R: %.2f",
		reference, torrent.Name, stateOf(torrent), formatBytes(torrent.Completed), torrent.Percent,
		formatBytes(torrent.DownRate), formatBytes(torrent.UpRate), torrent.Ratio)
	if torrent.ETA > 0 {
		text += " ETA: " + formatETA(torrent)
	}
	return text
}

// progressBar draws how much of what a torrent downloads it has.
func progressBar(torrent *rtapi.Torrent) string {
	const steps = 10
	filled := 0
	if total := torrent.Completed + torrent.Left; total > 0 {
		filled = int(steps * float64(torrent.Completed) / float64(total))
	}
	return strings.Repeat("▓", filled) + strings.Repeat("░", steps-filled)
}

// formatDownload describes a download: how much it has of what it downloads,
// without the files it skips, how fast it goes, and how long the rest takes.
func formatDownload(torrent *rtapi.Torrent) string {
	if strings.HasSuffix(torrent.Name, ".meta") {
		return "Fetching its details from peers"
	}
	total := torrent.Completed + torrent.Left
	percent := 0.0
	if total > 0 {
		percent = 100 * float64(torrent.Completed) / float64(total)
	}
	left := "not moving"
	if torrent.ETA > 0 {
		left = formatETA(torrent) + " left"
	}
	return fmt.Sprintf("%s %.1f%% of %s · ↓ %s/s · %s", progressBar(torrent), percent, formatBytes(total), formatBytes(torrent.DownRate), left)
}

// formatTorrentInfo is the text of a torrent's card. Fields that say nothing,
// as for a torrent not from GetTorrent, are left out.
func formatTorrentInfo(torrent *rtapi.Torrent) string {
	var info strings.Builder
	size := formatBytes(torrent.Completed)
	if torrent.Completed < torrent.Size {
		size += " of " + formatBytes(torrent.Size)
	}
	fmt.Fprintf(&info, "%s\n%s %s (%s) ↓ %s ↑ %s R: %.2f UP: %s",
		torrent.Name, stateOf(torrent), size, torrent.Percent,
		formatBytes(torrent.DownRate), formatBytes(torrent.UpRate), torrent.Ratio, formatBytes(torrent.UpTotal))
	if torrent.Completed < torrent.Size && !torrent.Partial {
		fmt.Fprintf(&info, "\n%s %s left, ETA: %s", progressBar(torrent), formatBytes(torrent.Left), formatETA(torrent))
	}
	if wanted := torrent.Completed + torrent.Left; wanted < torrent.Size {
		fmt.Fprintf(&info, "\nSkipping %s of its files", formatBytes(torrent.Size-wanted))
	}
	if torrent.Peers > 0 {
		fmt.Fprintf(&info, "\nPeers: %d connected, %d of them seeds", torrent.Peers, torrent.Seeds)
	}
	fmt.Fprintf(&info, "\nAdded: %s", timeFromUnix(torrent.Added()))
	if torrent.Finished > 0 {
		fmt.Fprintf(&info, "\nFinished: %s, %s ago", timeFromUnix(torrent.Finished), formatSpan(time.Since(time.Unix(int64(torrent.Finished), 0))))
	}
	fmt.Fprintf(&info, "\nTracker: %s", trackerHost(torrent.Tracker))
	if torrent.TrackerCount > 1 {
		fmt.Fprintf(&info, ", the first of %d", torrent.TrackerCount)
	}
	info.WriteString(announcedText(torrent, time.Now()))
	if folder := torrentFolder(torrent); folder != "" {
		info.WriteString("\nFolder: " + folder)
	}
	if label := labelOf(torrent); label != "" {
		info.WriteString("\nLabel: " + label)
	}
	info.WriteString("\nHash: " + strings.ToLower(torrent.Hash))
	if text, _ := errorText(torrent); text != "" {
		info.WriteString("\n" + withHint(cutText(text, maxCardMessage)))
	}
	if unregistered(torrent) {
		info.WriteString("\nIts tracker no longer has it.")
	}
	return info.String()
}

// announcedText says when a torrent was last announced to the tracker it goes by,
// and is next, and what that tracker knows of its peers.
func announcedText(torrent *rtapi.Torrent, now time.Time) string {
	tracker := torrent.MainTracker
	if tracker == nil {
		return ""
	}
	if !tracker.Enabled {
		return ", which is disabled"
	}
	var parts []string
	since := ""
	if tracker.Answered > 0 {
		parts, since = append(parts, formatSpan(now.Sub(time.Unix(int64(tracker.Answered), 0)))+" ago"), " since"
	}
	if tracker.Failures > 0 {
		parts = append(parts, plural(tracker.Failures, "failure")+since)
	}
	if wait := time.Unix(int64(tracker.Next), 0).Sub(now); tracker.Busy {
		parts = append(parts, "again now")
	} else if torrent.Active && wait > 0 {
		parts = append(parts, "next in "+formatSpan(wait))
	}
	var text string
	if len(parts) > 0 {
		text = "\nAnnounced: " + strings.Join(parts, ", ")
	}
	if tracker.Scraped > 0 {
		text += fmt.Sprintf("\nSwarm: %s, %s", plural(tracker.Seeders, "seed"), plural(tracker.Leechers, "leecher"))
	}
	return text
}

// torrentFolder is the folder a torrent was added to, as rTorrent sees it,
// or "" when that is not known.
func torrentFolder(torrent *rtapi.Torrent) string {
	folder := filepath.ToSlash(torrent.Directory)
	if folder != "" && torrent.MultiFile {
		folder = path.Dir(folder)
	}
	return folder
}

func timeFromUnix(seconds uint64) string {
	return time.Unix(int64(seconds), 0).Format("2006-01-02 15:04")
}

const oneDay = 24 * time.Hour

func formatETA(torrent *rtapi.Torrent) string {
	switch {
	case torrent.Partial, torrent.Size > 0 && torrent.Completed >= torrent.Size:
		return "done"
	case torrent.ETA == 0:
		return "unknown" // stalled, or the size is not known yet
	case torrent.ETA > uint64(365*oneDay/time.Second):
		return "over a year"
	}
	return formatSpan(time.Duration(torrent.ETA) * time.Second)
}

// formatSpan writes a length of time in its two largest units: 3d4h, 2h5m,
// or 1m30s, and in days alone from 10 days on.
func formatSpan(d time.Duration) string {
	units := []struct {
		length time.Duration
		name   string
	}{{oneDay, "d"}, {time.Hour, "h"}, {time.Minute, "m"}, {time.Second, "s"}}
	for i, unit := range units[:len(units)-1] {
		if d < unit.length {
			continue
		}
		text := fmt.Sprintf("%d%s", d/unit.length, unit.name)
		if rest := d % unit.length / units[i+1].length; rest > 0 && d < 10*oneDay {
			text += fmt.Sprintf("%d%s", rest, units[i+1].name)
		}
		return text
	}
	return fmt.Sprintf("%ds", max(d, 0)/time.Second)
}

const (
	// maxCutName and maxCutMessage are how much of a name and a message a
	// page shows when whole ones do not fit a message.
	maxCutName    = 150
	maxCutMessage = 150
	// maxCardMessage is how much of a tracker's message, which can be any
	// length, a message about one torrent shows.
	maxCardMessage = 1000
)

// cutText is text cut to limit, as telegramLength measures.
func cutText(text string, limit int) string {
	if telegramLength(text) <= limit {
		return text
	}
	return telegramPrefix(text, limit-1) + "…"
}

// cutLong returns torrents with their names and messages cut, for a page that
// would otherwise be too long for a message.
func cutLong(torrents rtapi.Torrents) rtapi.Torrents {
	cut := make(rtapi.Torrents, len(torrents))
	for i, torrent := range torrents {
		short := *torrent
		short.Name, short.Message = cutText(torrent.Name, maxCutName), cutText(torrent.Message, maxCutMessage)
		cut[i] = &short
	}
	return cut
}

func deletionRelative(root, target string) (string, error) {
	if root == "" {
		return "", errors.New("deldata is off; set -data-root to the directory on this machine where rTorrent keeps data")
	}
	return containedRelative(root, target)
}

// containedRelative returns target relative to root, when target is strictly
// inside root.
func containedRelative(root, target string) (string, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(target) {
		return "", errors.New("data root and torrent path must be absolute")
	}
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return "", fmt.Errorf("compare data path with configured root: %w", err)
	}
	if relative == "." || relative == "" || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("torrent data path is not strictly inside the configured data root")
	}
	return relative, nil
}

// dataPath returns where a torrent keeps its data, as rTorrent sees it, or ""
// when rTorrent has not said; a.dataPath returns where that is on this
// machine. Path, d.base_path, is where that was when rTorrent last opened the
// torrent, if it has: after its directory changed while it was closed, only its
// file's name is right. The file of a single-file torrent that was never opened
// is named after the torrent, unless libtorrent has to replace a '/' in the name.
func dataPath(torrent *rtapi.Torrent) string {
	name := torrent.Name
	switch {
	case torrent.Directory == "":
		return torrent.Path
	case torrent.MultiFile:
		return torrent.Directory
	case torrent.Path != "":
		name = path.Base(filepath.ToSlash(torrent.Path))
	case name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`):
		return ""
	}
	return filepath.Join(torrent.Directory, name)
}

func validateTorrentData(rootPath, targetPath string) (*os.Root, string, error) {
	relative, err := deletionRelative(rootPath, targetPath)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, "", fmt.Errorf("open data root: %w", err)
	}
	info, err := root.Lstat(relative)
	if err != nil {
		root.Close()
		return nil, "", fmt.Errorf("validate torrent data path: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		root.Close()
		return nil, "", errors.New("torrent data path must not be a symbolic link")
	}
	return root, relative, nil
}

func pluralNames(torrents rtapi.Torrents) string {
	names := make([]string, len(torrents))
	for i, torrent := range torrents {
		names[i] = torrent.Name
	}
	return strings.Join(names, ", ")
}

func parseCount(tokens []string, fallback, total int) (int, error) {
	n := fallback
	if len(tokens) > 0 {
		var err error
		n, err = strconv.Atoi(tokens[0])
		if err != nil || n <= 0 {
			return 0, errors.New("argument must be a positive number")
		}
	}
	return min(n, total), nil
}
