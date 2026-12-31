package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pyed/rtapi"
)

// nonSettings are the flags that act rather than configure, so a config file
// cannot hold them and -install does not save them.
var nonSettings = map[string]bool{"config": true, "doctor": true, "install": true, "uninstall": true, "version": true}

// applyConfigFile sets the flags named in the config file at path, except
// those already given on the command line. Each line is a flag name and its
// value, as "url = /run/rtorrent.sock"; blank lines and lines starting with #
// are ignored.
func applyConfigFile(fs *flag.FlagSet, path string) error {
	given := givenFlags(fs, true)
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("-config: %w", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		name, value, ok := strings.Cut(text, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" {
			return fmt.Errorf("%s:%d: expected a setting, such as url = /run/rtorrent.sock", path, line)
		}
		if fs.Lookup(name) == nil || nonSettings[name] {
			return fmt.Errorf("%s:%d: %q is not a setting; see rtelegram -help", path, line, name)
		}
		if given[name] {
			continue
		}
		if err := fs.Set(name, value); err != nil {
			return fmt.Errorf("%s:%d: %s: %w", path, line, name, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("-config: %w", err)
	}
	return nil
}

// environmentName is the variable that sets a flag: RT_LOW_DISK for low-disk.
func environmentName(name string) string {
	return "RT_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// applyEnvironment sets the settings that neither the command line nor the
// config file gave from the environment, and reports whether it set any.
func applyEnvironment(fs *flag.FlagSet, getenv func(string) string) (applied bool, err error) {
	given := givenFlags(fs, false)
	fs.VisitAll(func(f *flag.Flag) {
		value := getenv(environmentName(f.Name))
		if value == "" || err != nil || given[f.Name] || nonSettings[f.Name] {
			return
		}
		if setErr := fs.Set(f.Name, value); setErr != nil {
			err = fmt.Errorf("%s: %w", environmentName(f.Name), setErr)
			return
		}
		applied = true
	})
	return applied, err
}

// givenFlags are the flags set so far, which win over what comes after; one
// set to nothing is among them if empty is set. The token and the file it is
// in are one setting.
func givenFlags(fs *flag.FlagSet, empty bool) map[string]bool {
	given := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { given[f.Name] = empty || f.Value.String() != "" })
	token := false
	for _, name := range []string{"token", "token-file"} {
		token = token || given[name] && fs.Lookup(name).Value.String() != ""
	}
	given["token"], given["token-file"] = token, token
	return given
}

// configText renders settings as a config file.
func configText(settings map[string]string) (string, error) {
	names := make([]string, 0, len(settings))
	for name := range settings {
		names = append(names, name)
	}
	slices.Sort(names)
	var text strings.Builder
	text.WriteString("# rtelegram settings: a flag name and its value per line (see rtelegram -help).\n" +
		"# This file holds the bot token, so only its owner may read it.\n")
	for _, name := range names {
		value := settings[name]
		if strings.ContainsAny(value, "\r\n") {
			return "", fmt.Errorf("the %s setting cannot be saved: it spans lines", name)
		}
		fmt.Fprintf(&text, "%s = %s\n", name, value)
	}
	return text.String(), nil
}

// writePrivateFile replaces the file at path with content readable only by
// its owner, creating its directory if needed. When uid is not -1, the file
// and the directories it creates are given to uid and gid.
func writePrivateFile(path, content string, uid, gid int) error {
	dir := filepath.Dir(path)
	if err := mkdirOwned(dir, uid, gid); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".rtelegram-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.WriteString(content)
	if err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(temp.Name(), 0o600)
	}
	if err == nil && uid != -1 {
		err = os.Chown(temp.Name(), uid, gid)
	}
	if err == nil {
		err = os.Rename(temp.Name(), path)
	}
	if err == nil {
		syncDir(dir)
	}
	return err
}

// mkdirOwned creates dir and its missing parents, giving the ones it creates
// to uid and gid unless uid is -1.
func mkdirOwned(dir string, uid, gid int) error {
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if parent := filepath.Dir(dir); parent != dir {
		if err := mkdirOwned(parent, uid, gid); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if uid != -1 {
		return os.Chown(dir, uid, gid)
	}
	return nil
}

// chooseDataRoot returns the local directory beneath which /get, /scrub, and deldata
// may read and delete data, and what there is to say about it, in the log and
// to /doctor. Without -data-root it is rTorrent's download directory, when
// rTorrent runs on this machine and that directory exists here: rTorrent
// reports paths on its own machine, which mean nothing, or something else, on
// another. pending reports that rTorrent did not answer, so it is worth asking
// again.
func chooseDataRoot(ctx context.Context, cfg config, rtorrent *rtapi.Rtorrent) (root string, why finding, pending bool) {
	switch cfg.dataRoot {
	case dataRootOff:
		return "", finding{neutral, "/get, /scrub, and deldata are off (-data-root off)"}, false
	case "":
	default:
		return cfg.dataRoot, finding{fine, "/get, /scrub, and deldata work beneath " + cfg.dataRoot}, false
	}
	if len(cfg.paths) == 0 && !localAddress(cfg.rtorrentAddress) {
		return "", finding{neutral, "/get, /scrub, and deldata are off: rTorrent runs on another machine or in a container. If this machine can reach its data, set -data-root to where, and -path-map if the paths differ"}, false
	}
	stats, err := rtorrent.StatsContext(ctx)
	if err != nil {
		return "", finding{doubtful, "/get, /scrub, and deldata are off until rTorrent answers and says where it keeps data (" + plainError(err) + "), or set -data-root"}, true
	}
	if dir := localDirectory(cfg.paths.local(stats.Directory)); dir != "" {
		return dir, finding{fine, "/get, /scrub, and deldata work beneath rTorrent's download directory, " + dir + " (set -data-root to change it, or -data-root off)"}, false
	}
	if len(cfg.paths) > 0 {
		return "", finding{doubtful, fmt.Sprintf("/get, /scrub, and deldata are off: -path-map does not lead from rTorrent's download directory %q to a directory here; set -data-root", stats.Directory)}, false
	}
	return "", finding{doubtful, fmt.Sprintf("/get, /scrub, and deldata are off: rTorrent's download directory %q is not a directory here; set -data-root", stats.Directory)}, false
}

// dataRootRetry is how often rtelegram asks rTorrent for its download
// directory, for the data root, until rTorrent answers.
const dataRootRetry = 30 * time.Second

// resolveDataRoot asks rTorrent for its download directory every retry until
// it answers, and then makes the data root it chooses the bot's: rTorrent may
// start after rtelegram, as after a reboot.
func (a *application) resolveDataRoot(ctx context.Context, cfg config, retry time.Duration) {
	for waitFor(ctx, retry) {
		root, why, pending := chooseDataRoot(ctx, cfg, a.rtorrent)
		if pending {
			continue
		}
		a.setDataRoot(root, why)
		a.logger.Printf("[INFO] rTorrent answered: %s", why.text)
		return
	}
}

// setDataRoot has /get, /scrub, and deldata work beneath root, or not at all when it is
// "", for the reason why gives.
func (a *application) setDataRoot(root string, why finding) {
	a.dataRootMu.Lock()
	defer a.dataRootMu.Unlock()
	a.dataRoot, a.dataRootWhy = root, why
}

// dataRootPath is the directory beneath which /get, /scrub, and deldata work, or ""
// while they are off. It is set at most once after startup, when rTorrent
// first says where it keeps data, and never changes after.
func (a *application) dataRootPath() string {
	a.dataRootMu.RLock()
	defer a.dataRootMu.RUnlock()
	return a.dataRoot
}

// securityWarnings says, for the log, what in cfg lets others control
// rTorrent or read a secret.
func securityWarnings(cfg config) []string {
	var warnings []string
	address := cfg.rtorrentAddress
	if parsed, err := url.Parse(address); err == nil && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https")) {
		if strings.EqualFold(parsed.Scheme, "http") && parsed.User != nil && !localAddress(address) {
			warnings = append(warnings, "rTorrent's password crosses the network readably over http://; use https://")
		}
	} else if host, port, err := net.SplitHostPort(address); err == nil && !strings.ContainsAny(host+port, `/\`) {
		warnings = append(warnings, fmt.Sprintf("rTorrent's SCGI port %s takes commands, which can run programs as rTorrent's user, from anyone who can "+
			"connect to it, other users of this machine included; a socket file (network.scgi.open_local) can be kept to rTorrent's user", address))
	}
	if parsed, err := url.Parse(cfg.indexerURL); err == nil && strings.EqualFold(parsed.Scheme, "http") && !localAddress(cfg.indexerURL) {
		warnings = append(warnings, "the indexer's API key crosses the network readably over http://; use https://")
	}
	if parsed, err := url.Parse(cfg.linkURL); err == nil && parsed.Scheme == "http" && publicAddress(parsed.Hostname()) {
		warnings = append(warnings, "links to files, and what they lead to, cross the internet readably over http://; use a VPN, or a proxy with https://")
	}
	return warnings
}

// publicAddress reports whether host is an IP address on the internet, rather
// than one on a home network or a VPN. Of a name, it cannot tell.
func publicAddress(host string) bool {
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsGlobalUnicast() && !address.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(address)
}

// localAddress reports whether address reaches rTorrent on this machine: a
// socket path, or a loopback host.
func localAddress(address string) bool {
	host := ""
	if parsed, err := url.Parse(address); err == nil && (strings.EqualFold(parsed.Scheme, "http") || strings.EqualFold(parsed.Scheme, "https")) {
		host = parsed.Hostname()
	} else if splitHost, _, err := net.SplitHostPort(address); err == nil {
		host = splitHost
	} else {
		return true // an SCGI socket path
	}
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// localDirectory returns dir, cleaned, if it is an absolute path to a
// directory on this machine, and "" otherwise.
func localDirectory(dir string) string {
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return filepath.Clean(dir)
}
