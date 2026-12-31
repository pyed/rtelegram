package main

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pyed/rtapi"
)

// errorText says what is wrong with a torrent in the state Error, and whether
// rTorrent itself says so rather than a tracker. It closes torrents without a
// message for some errors, and a tracker's can take the place of its own.
func errorText(torrent *rtapi.Torrent) (text string, own bool) {
	text = strings.TrimSpace(torrent.Message)
	own = text != "" && !strings.HasPrefix(text, "Tracker: [")
	if !own && torrent.State == rtapi.Error && !torrent.Active {
		return closedSilently, true
	}
	return text, own
}

// closedSilently is said of a torrent that rTorrent closed without a message, or
// with one that is gone: a tracker's answer, as to the torrent having stopped,
// takes its place.
const closedSilently = "Closed by rTorrent: the disk is nearly full, or the data cannot be read. Start again once that is solved."

// missingData is how rTorrent's message begins when data that was complete is
// not all there.
const missingData = "Download registered as completed"

// dataMissing reports whether rTorrent stopped a torrent since its data, which
// was complete, is not all there, as when its disk is not mounted.
func dataMissing(torrent *rtapi.Torrent) bool {
	return torrent.State == rtapi.Error && !torrent.Active && strings.HasPrefix(torrent.Message, missingData)
}

// noSpace is how rTorrent begins the message of a torrent that it stopped since
// its disk was all but full, as close_low_diskspace has it do.
const noSpace = "Low diskspace"

// outOfSpace reports whether rTorrent stopped a torrent for lack of space, or a
// download without saying why, which is most likely the same. It does not start
// them again by itself.
func outOfSpace(torrent *rtapi.Torrent) bool {
	if torrent.State != rtapi.Error || torrent.Active {
		return false
	}
	why, _ := errorText(torrent)
	return strings.HasPrefix(why, noSpace) || why == closedSilently && torrent.Left > 0
}

// errorHints are what errors of rTorrent's own mean, and what to do about them,
// by how they begin.
var errorHints = []struct{ message, hint string }{
	{missingData, "The data is missing: is its disk mounted? Start again once it is, and rTorrent finds the data; started without it, rTorrent downloads it again."},
	{noSpace, "Start again once the disk has room."},
}

// withHint is an error, with what it means when there is more to say.
func withHint(message string) string {
	for _, hint := range errorHints {
		if strings.HasPrefix(message, hint.message) {
			return message + " " + hint.hint
		}
	}
	return message
}

// errorKey is what errors are grouped by: the tracker, and its message. The
// tracker of rTorrent's own is "".
type errorKey struct{ tracker, message string }

func errorKeyOf(torrent *rtapi.Torrent) errorKey {
	text, own := errorText(torrent)
	if own {
		return errorKey{message: text}
	}
	return errorKey{trackerHost(torrent.Tracker), text}
}

func compareErrorKeys(x, y errorKey) int {
	return cmp.Or(cmp.Compare(x.tracker, y.tracker), cmp.Compare(x.message, y.message))
}

// errorGroups lists errored torrents by tracker and message, a line each
// starting "\n• ": torrents that share both are counted together, largest
// group first, up to maxErrorKinds groups.
func errorGroups(errored rtapi.Torrents) string {
	groups := make(map[errorKey]rtapi.Torrents)
	for _, torrent := range errored {
		key := errorKeyOf(torrent)
		groups[key] = append(groups[key], torrent)
	}
	kinds := slices.SortedFunc(maps.Keys(groups), func(x, y errorKey) int {
		return cmp.Or(cmp.Compare(len(groups[y]), len(groups[x])), compareErrorKeys(x, y))
	})
	var text strings.Builder
	for _, key := range kinds[:min(len(kinds), maxErrorKinds)] {
		count, name := len(groups[key]), cutText(groups[key][0].Name, maxCutName)
		message := withHint(cutText(key.message, maxCutMessage))
		switch {
		case key.tracker == "" && count == 1:
			fmt.Fprintf(&text, "\n• %s: %s", name, message)
		case key.tracker == "":
			fmt.Fprintf(&text, "\n• %d torrents: %s", count, message)
		case count == 1:
			fmt.Fprintf(&text, "\n• %s: %s (%s)", key.tracker, message, name)
		default:
			fmt.Fprintf(&text, "\n• %s, %d torrents: %s", key.tracker, count, message)
		}
	}
	if more := len(kinds) - maxErrorKinds; more > 0 {
		fmt.Fprintf(&text, "\n• and %d other kinds of error", more)
	}
	return text.String()
}

// renderTorrentErrors lists torrents with what is wrong with each, and says
// once what errors that need it mean.
func renderTorrentErrors(torrents rtapi.Torrents, prefixes map[string]string) string {
	var output strings.Builder
	for _, torrent := range torrents {
		text, _ := errorText(torrent)
		fmt.Fprintf(&output, "<%s> %s\n%s\n\n", torrentRef(torrent, prefixes), torrent.Name, text)
	}
	for _, hint := range errorHints {
		if slices.ContainsFunc(torrents, func(torrent *rtapi.Torrent) bool { return strings.HasPrefix(torrent.Message, hint.message) }) {
			fmt.Fprintf(&output, "💡 %s: %s\n\n", hint.message, hint.hint)
		}
	}
	return output.String()
}
