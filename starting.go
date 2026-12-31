package main

import (
	"context"
	"path"
	"slices"
	"strings"

	"github.com/pyed/rtapi"
)

// rTorrent does not say so when it cannot start a torrent: it answers as if it
// had, and the torrent stays stopped. Its folder cannot be made, for example,
// or its data cannot be read. So the bot looks at the torrents it started,
// makes a folder that is missing, and says which do not run, and why.

// startFields are what tells whether a torrent runs, and why it does not.
const startFields = rtapi.FieldName | rtapi.FieldState | rtapi.FieldSize | rtapi.FieldAdded | rtapi.FieldFinished | rtapi.FieldPath

// startLooks is how many times torrents that were started are looked at while
// rTorrent checks the data of some, which comes first. That is quick when
// there is none yet, or nothing changed. A longer check keeps no reply waiting:
// the torrent starts after it.
const startLooks = 4

// start answers /start HASH... and /start all. The latter starts every torrent
// that does not run, but for those whose data is missing: when only a disk is
// not mounted, rTorrent would download all of it again.
func (a *application) start(ctx context.Context, chatID int64, references []string) {
	if !namesAll(references) {
		torrents, err := a.selected(ctx, references, false)
		if err != nil {
			a.send(ctx, chatID, "start: "+plainError(err))
			return
		}
		a.send(ctx, chatID, a.started(ctx, torrents))
		return
	}
	inactive, err := a.rtorrent.ListContext(ctx, rtapi.ListOptions{Where: rtapi.IsInactive, Fields: startFields})
	if err != nil {
		a.send(ctx, chatID, "start: "+plainError(err))
		return
	}
	var parts []string
	if torrents := filterTorrents(inactive, func(torrent *rtapi.Torrent) bool { return !dataMissing(torrent) }); len(torrents) > 0 {
		parts = append(parts, a.started(ctx, torrents))
	}
	if missing := filterTorrents(inactive, dataMissing); len(missing) > 0 {
		parts = append(parts, "Left "+plural(len(missing), "torrent")+" whose data is missing, since rTorrent would download it again:"+
			namesOf(missing)+"\nIf the data is back, or to download it again, start them with ☰ in /errors.")
	}
	if len(parts) == 0 {
		parts = []string{"start: no torrent is stopped"}
	}
	a.send(ctx, chatID, strings.Join(parts, "\n\n"))
}

// startOutOfSpace starts the torrents that rTorrent stopped for lack of space.
func (a *application) startOutOfSpace(ctx context.Context, chatID int64) (toast string, alert bool) {
	errored, err := a.torrentsIn(ctx, "error", startFields)
	if err != nil {
		return plainError(err), true
	}
	torrents := filterTorrents(errored, outOfSpace)
	if len(torrents) == 0 {
		return "No torrent is stopped for lack of space any more.", true
	}
	a.send(ctx, chatID, a.started(ctx, torrents))
	return "", false
}

// started starts torrents, and says what came of it.
func (a *application) started(ctx context.Context, torrents rtapi.Torrents) string {
	idle, err := a.startTorrents(ctx, torrents)
	switch {
	case err != nil:
		a.logger.Printf("start: %s", err)
		return mutationError("start", torrents, err)
	case len(idle) == 0 && len(torrents) <= maxBulkNames:
		return "Started: " + pluralNames(torrents)
	}
	return startText(torrents, idle)
}

// startText says which of torrents run now that they were started, and why the
// idle ones do not.
func startText(torrents rtapi.Torrents, idle map[*rtapi.Torrent]string) string {
	running := filterTorrents(torrents, func(torrent *rtapi.Torrent) bool { _, ok := idle[torrent]; return !ok })
	var parts []string
	if len(running) > 0 {
		parts = append(parts, "Started "+plural(len(running), "torrent")+"."+namesOf(running))
	}
	if len(idle) > 0 {
		parts = append(parts, plural(len(idle), "torrent")+" did not start:"+reasons(torrents, idle))
	}
	return strings.Join(parts, "\n\n")
}

// startTorrents starts torrents, and returns those that do not run then, and
// why.
func (a *application) startTorrents(ctx context.Context, torrents rtapi.Torrents) (map[*rtapi.Torrent]string, error) {
	if err := a.rtorrent.StartContext(ctx, torrents...); err != nil {
		return nil, err
	}
	return a.notRunning(ctx, torrents), nil
}

// notRunning looks at torrents that rTorrent was told to start, and returns
// those that do not run, and why, once it has started those again whose folder
// it could make.
func (a *application) notRunning(ctx context.Context, torrents rtapi.Torrents) map[*rtapi.Torrent]string {
	idle, err := a.idle(ctx, torrents)
	if ready := a.makeFolders(ctx, idle); len(ready) > 0 {
		if err = a.rtorrent.StartContext(ctx, ready...); err == nil {
			idle, err = a.idle(ctx, torrents)
		}
	}
	if err != nil && ctx.Err() == nil {
		a.logger.Printf("[ERROR] look at the torrents that were started: %s", err)
	}
	reasons := make(map[string]string, len(idle))
	for _, torrent := range idle {
		reasons[torrent.Hash] = whyIdle(torrent)
	}
	why := make(map[*rtapi.Torrent]string, len(idle))
	for _, torrent := range torrents {
		if reason, ok := reasons[torrent.Hash]; ok {
			why[torrent] = reason
		}
	}
	return why
}

// idle returns those of torrents, as they are now, that rTorrent neither runs
// nor is about to, once it has checked their data.
func (a *application) idle(ctx context.Context, torrents rtapi.Torrents) (rtapi.Torrents, error) {
	hashes := hashesOf(torrents)
	pause := a.addPollInterval / 5
	for look := 1; ; look++ {
		var current rtapi.Torrents
		var err error
		if len(hashes) > maxAskedOneByOne {
			current, err = a.rtorrent.ListContext(ctx, rtapi.ListOptions{Where: rtapi.IsInactive, Fields: startFields})
			current = bulkTargets(current, hashes)
		} else {
			current, err = a.rtorrent.GetTorrentsContext(ctx, hashes...)
		}
		if err != nil {
			return nil, err
		}
		if look == startLooks || !slices.ContainsFunc(current, stateIs(rtapi.Hashing)) || !waitFor(ctx, pause) {
			return filterTorrents(current, stopped), nil
		}
		pause *= 2
	}
}

// makeFolders has rTorrent make the folders of torrents that never ran, and
// returns those whose folder is there now. rTorrent itself makes only the last
// part of a path, and so does not start a torrent added to a folder in one that
// does not exist. A torrent that ran before had its folder: when that is gone,
// its disk may not be mounted, and a new one would have rTorrent download to
// another disk.
func (a *application) makeFolders(ctx context.Context, torrents rtapi.Torrents) rtapi.Torrents {
	torrents = filterTorrents(torrents, func(torrent *rtapi.Torrent) bool { return torrent.Started == 0 && torrent.Finished == 0 })
	if len(torrents) == 0 {
		return nil
	}
	root, err := a.downloadRootPath(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logger.Printf("[ERROR] ask for the download directory: %s", err)
		}
		return nil
	}
	root = path.Clean(root)
	made := make(map[string]bool)
	return filterTorrents(torrents, func(torrent *rtapi.Torrent) bool {
		folder, ok := strings.CutPrefix(torrentFolder(torrent), strings.TrimSuffix(root, "/")+"/")
		if !ok || folder == "" {
			return false
		}
		if _, tried := made[folder]; !tried {
			err := a.rtorrent.MakeDirectoryContext(ctx, root, folder)
			if err != nil && ctx.Err() == nil {
				a.logger.Printf("[ERROR] have rTorrent make the folder %s in %s: %s", folder, root, err)
			}
			made[folder] = err == nil
		}
		return made[folder]
	})
}

// whyIdle says why a torrent that was started does not run, as far as rTorrent
// says.
func whyIdle(torrent *rtapi.Torrent) string {
	if text, own := errorText(torrent); own {
		return withHint(text)
	}
	folder := torrentFolder(torrent)
	if folder == "" {
		folder = "its folder"
	}
	return "rTorrent does not say why. Does " + folder + " exist, and may rTorrent write to it?"
}

// stopped reports whether rTorrent neither runs a torrent nor checks its data,
// whatever the reason.
func stopped(torrent *rtapi.Torrent) bool {
	return !torrent.Active && torrent.State != rtapi.Hashing
}
