package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

func (a *application) receiveTorrent(ctx context.Context, chatID int64, message *models.Message, caption string) {
	if message == nil || message.Document == nil {
		return
	}
	document := message.Document
	if document.FileSize > maxTorrentFileSize {
		a.send(ctx, chatID, fmt.Sprintf("receiver: torrent file exceeds the %s limit", formatBytes(maxTorrentFileSize)))
		return
	}
	data, err := a.downloadTelegramFile(ctx, document.FileID)
	if err != nil {
		a.send(ctx, chatID, "receiver: "+redact(a.token, err.Error()))
		return
	}
	if _, err := torrentInfoHash(data); err != nil {
		a.send(ctx, chatID, fmt.Sprintf("receiver: %s is not a valid torrent file: %s", document.FileName, err))
		return
	}
	directory, label := processOptions(caption)
	if directory, err = a.downloadDirectory(ctx, directory); err != nil {
		a.send(ctx, chatID, "receiver: "+plainError(err))
		return
	}
	options := rtapi.DotTorrentWithOptions{Name: document.FileName, Dir: directory, Label: encodeLabel(label)}
	if err := a.addData(ctx, chatID, "receiver", document.FileName, data, options); err != nil {
		a.addFailed(ctx, chatID, "receiver", err)
	}
}

// addData loads a .torrent file's bytes into rTorrent, then confirms in the
// background that the torrent appeared, with replies that begin with label. It
// returns an error, and reports nothing, when rTorrent did not take the file.
func (a *application) addData(ctx context.Context, chatID int64, label, name string, data []byte, options rtapi.DotTorrentWithOptions) error {
	hash, err := torrentInfoHash(data)
	if err != nil {
		return fmt.Errorf("%s is not a valid torrent file: %w", name, err)
	}
	before, err := a.loadedHashes(ctx)
	if err != nil {
		return err
	}
	if before[hash] {
		return alreadyLoaded{name}
	}
	options.Stopped = a.addStopped
	if err := a.loadData(ctx, data, &options); err != nil {
		return err
	}
	a.launch(ctx, func(confirmCtx context.Context) {
		a.confirmAdded(confirmCtx, chatID, label, name, hash, before)
	})
	return nil
}

// requestLimit is the largest request rTorrent is asked to take, enough for
// a .torrent file of maxTorrentFileSize, which grows by a third on its way.
const requestLimit = 32 << 20

// loadData hands rTorrent a .torrent file's bytes. By default rTorrent takes
// requests of 512 KiB, which a .torrent file over some 380 KB, as of a
// torrent with many small pieces, exceeds; it is asked to take more then.
func (a *application) loadData(ctx context.Context, data []byte, options *rtapi.DotTorrentWithOptions) error {
	err := a.rtorrent.DownloadRawContext(ctx, data, options)
	if !errors.Is(err, rtapi.ErrRequestTooLarge) {
		return err
	}
	a.logger.Printf("[INFO] A .torrent file of %s is more than rTorrent takes, so its limit is raised to %s until it restarts (network.xmlrpc.size_limit.set in rtorrent.rc raises it for good)",
		formatBytes(uint64(len(data))), formatBytes(requestLimit))
	if limitErr := a.rtorrent.SetRequestLimitContext(ctx, requestLimit); limitErr != nil {
		a.logger.Printf("[ERROR] Raising rTorrent's request limit: %s", limitErr)
	} else {
		err = a.rtorrent.DownloadRawContext(ctx, data, options)
	}
	if errors.Is(err, rtapi.ErrRequestTooLarge) {
		return fmt.Errorf("the file, %s, is larger than this rTorrent accepts; before version 0.10 it takes some 1.5 MB. "+
			"Add the torrent's link instead, or put the file in rTorrent's watch directory", formatBytes(uint64(len(data))))
	}
	return err
}

// torrentInfoHash returns the upper-case hex SHA-1 of a .torrent file's info
// dictionary, which is the hash rTorrent lists the torrent under.
func torrentInfoHash(data []byte) (string, error) {
	if len(data) == 0 || data[0] != 'd' {
		return "", errors.New("not a bencoded dictionary")
	}
	for i := 1; i < len(data) && data[i] != 'e'; {
		key, valueStart, err := bencodeString(data, i)
		if err != nil {
			return "", err
		}
		valueEnd, err := bencodeEnd(data, valueStart, 0)
		if err != nil {
			return "", err
		}
		if key == "info" {
			if data[valueStart] != 'd' {
				return "", errors.New("info is not a dictionary")
			}
			sum := sha1.Sum(data[valueStart:valueEnd])
			return strings.ToUpper(hex.EncodeToString(sum[:])), nil
		}
		i = valueEnd
	}
	return "", errors.New("no info dictionary")
}

// bencodeString decodes the byte string at data[i:] and returns it with the
// index just past it.
func bencodeString(data []byte, i int) (string, int, error) {
	colon := bytes.IndexByte(data[i:], ':')
	if colon <= 0 {
		return "", 0, errors.New("malformed string")
	}
	length, err := strconv.Atoi(string(data[i : i+colon]))
	start := i + colon + 1
	if err != nil || length < 0 || length > len(data)-start {
		return "", 0, errors.New("malformed string")
	}
	return string(data[start : start+length]), start + length, nil
}

// bencodeEnd returns the index just past the bencoded value at data[i:].
func bencodeEnd(data []byte, i, depth int) (int, error) {
	if i >= len(data) {
		return 0, errors.New("truncated")
	}
	if depth > 64 {
		return 0, errors.New("nested too deeply")
	}
	switch c := data[i]; {
	case c == 'i':
		end := bytes.IndexByte(data[i:], 'e')
		if end < 0 {
			return 0, errors.New("malformed integer")
		}
		return i + end + 1, nil
	case c == 'l' || c == 'd':
		for i++; i < len(data) && data[i] != 'e'; {
			var err error
			if i, err = bencodeEnd(data, i, depth+1); err != nil {
				return 0, err
			}
		}
		if i >= len(data) {
			return 0, errors.New("truncated")
		}
		return i + 1, nil
	case c >= '0' && c <= '9':
		_, end, err := bencodeString(data, i)
		return end, err
	}
	return 0, fmt.Errorf("unexpected byte %q", data[i])
}

// downloadTelegramFile fetches a file sent to the bot, trying again after
// failures that a moment may cure.
func (a *application) downloadTelegramFile(ctx context.Context, fileID string) ([]byte, error) {
	var file *models.File
	if err := a.retryTelegram(ctx, func() (err error) {
		file, err = a.bot.GetFile(ctx, &telegram.GetFileParams{FileID: fileID})
		return err
	}); err != nil {
		return nil, fmt.Errorf("get Telegram file: %w", a.redactError(err))
	}
	if file.FileSize > maxTorrentFileSize {
		return nil, fmt.Errorf("torrent file exceeds the %s limit", formatBytes(maxTorrentFileSize))
	}
	var data []byte
	if err := a.retryTelegram(ctx, func() (err error) {
		data, err = a.fetch(ctx, a.bot.FileDownloadLink(file), maxTorrentFileSize+1)
		return err
	}); err != nil {
		return nil, fmt.Errorf("download Telegram file: %w", a.redactError(err))
	}
	if len(data) > maxTorrentFileSize {
		return nil, fmt.Errorf("torrent file exceeds the %s limit", formatBytes(maxTorrentFileSize))
	}
	if len(data) == 0 {
		return nil, errors.New("telegram returned an empty torrent file")
	}
	return data, nil
}

// passingError is a failure that a moment may cure.
type passingError struct{ error }

func (e passingError) Unwrap() error { return e.error }

// fetch returns what is at address, up to limit bytes of it.
func (a *application) fetch(ctx context.Context, address string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New("malformed address")
	}
	response, err := a.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		err := fmt.Errorf("the server answered %s", response.Status)
		if response.StatusCode >= http.StatusInternalServerError {
			return nil, passingError{err}
		}
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit))
	if err != nil {
		return nil, passingError{err}
	}
	return data, nil
}

// downloadDirectory confines a caption's download directory to the download
// root, so a caption cannot make rTorrent write anywhere else on its host. The
// root is -download-root, or rTorrent's default directory when that is unset.
func (a *application) downloadDirectory(ctx context.Context, requested string) (string, error) {
	if requested == "" {
		return "", nil
	}
	root, err := a.downloadRootPath(ctx)
	if err != nil {
		return "", err
	}
	return confineDirectory(root, requested)
}

func (a *application) downloadRootPath(ctx context.Context) (string, error) {
	if a.downloadRoot != "" {
		return a.downloadRoot, nil
	}
	stats, err := a.rtorrent.StatsContext(ctx)
	if err != nil {
		return "", err
	}
	return stats.Directory, nil
}

// confineDirectory places a relative directory under root and accepts an
// absolute one only inside root. Paths are slash-separated because rTorrent
// interprets them on its own host.
func confineDirectory(root, requested string) (string, error) {
	if !path.IsAbs(root) {
		return "", fmt.Errorf("download directories are disabled: the download root %q is not absolute; set -download-root", root)
	}
	root = path.Clean(root)
	directory := requested
	if !path.IsAbs(directory) {
		directory = path.Join(root, directory)
	}
	directory = path.Clean(directory)
	if root != "/" && directory != root && !strings.HasPrefix(directory, root+"/") {
		return "", fmt.Errorf("%s is outside the download root %s; set -download-root to allow it", requested, root)
	}
	return directory, nil
}

// processOptions reads an upload caption's d=DIRECTORY and l=LABEL options.
// As in earlier versions, one other word is the directory if it contains a
// slash and the label otherwise. Two or more other words are a note, and are
// ignored rather than becoming a label.
func processOptions(caption string) (directory, label string) {
	words, directory, label := addOptions([]string{caption})
	if len(words) == 1 {
		switch {
		case strings.ContainsAny(words[0], `/\`):
			if directory == "" {
				directory = words[0]
			}
		case label == "":
			label = words[0]
		}
	}
	return directory, label
}
