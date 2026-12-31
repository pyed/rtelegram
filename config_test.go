package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every setting can come from the environment, as containers give them.
func TestEverySettingCanComeFromTheEnvironment(t *testing.T) {
	root := t.TempDir()
	values := map[string]string{
		"RT_TOKEN": "123:SECRET", "RT_MASTERS": "7, 8", "RT_URL": "scgi://rtorrent:5000", "RT_MAX_RESPONSE_MIB": "128",
		"RT_ADD_STOPPED": "true", "RT_LOGFILE": "rtelegram.log", "RT_WATCH_INTERVAL": "45s", "RT_STALL_AFTER": "2h",
		"RT_LOW_DISK": "20G", "RT_INDEXER_URL": "http://prowlarr:9696/1/api", "RT_INDEXER_KEY": "key", "RT_FEED_INTERVAL": "20m",
		"RT_DATA_ROOT": root, "RT_DOWNLOAD_ROOT": "/downloads", "RT_PATH_MAP": "/downloads=" + root, "RT_TIMEZONE": "Asia/Riyadh",
		"RT_STATE": filepath.Join(root, "state.json"), "RT_NO_LIVE": "1", "RT_LINK_URL": "http://10.0.0.2:8750", "RT_LINK_LISTEN": "10.0.0.2:8751",
	}
	cfg, err := parseConfig(nil, testEnv(values), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.token != "123:SECRET" || len(cfg.masters.ids) != 2 || cfg.rtorrentAddress != "scgi://rtorrent:5000" || cfg.maxResponseMiB != 128 ||
		!cfg.addStopped || cfg.logFile != "rtelegram.log" || cfg.watchInterval.Seconds() != 45 || cfg.stallAfter.Hours() != 2 ||
		cfg.lowDisk != 20<<30 || cfg.indexerURL != "http://prowlarr:9696/1/api" || cfg.indexerKey != "key" || cfg.feedInterval.Minutes() != 20 ||
		cfg.dataRoot != root || cfg.downloadRoot != "/downloads" || len(cfg.paths) != 1 || cfg.location.String() != "Asia/Riyadh" ||
		cfg.statePath != filepath.Join(root, "state.json") || !cfg.noLive || cfg.linkURL != "http://10.0.0.2:8750" || cfg.linkListen != "10.0.0.2:8751" {
		t.Fatalf("config = %+v", cfg)
	}
	// -install saves them, since a service does not get this environment.
	if len(cfg.settings) != len(values) || cfg.settings["low-disk"] != "20G" || !cfg.rewriteConfig {
		t.Errorf("settings to save = %v, rewrite %v", cfg.settings, cfg.rewriteConfig)
	}
	// A setting added later must be in this test, and so in the environment.
	values["RT_TOKEN_FILE"] = ""
	settings := 0
	var usage bytes.Buffer
	parseConfig([]string{"-help"}, testEnv(nil), &usage)
	for _, match := range regexp.MustCompile(`(?m)^  -([a-z-]+)`).FindAllStringSubmatch(usage.String(), -1) {
		name := match[1]
		if nonSettings[name] {
			continue
		}
		settings++
		if _, ok := values[environmentName(name)]; !ok {
			t.Errorf("-%s is not tested as %s", name, environmentName(name))
		}
	}
	if settings != len(values) {
		t.Errorf("%d settings, and %d variables tested", settings, len(values))
	}

	// What acts rather than configures cannot.
	cfg, err = parseConfig([]string{"-token", "123:FLAG"}, testEnv(map[string]string{
		"RT_MASTERS": "7", "RT_TOKEN": "123:ENV", "RT_INSTALL": "true", "RT_VERSION": "true", "RT_UNINSTALL": "true", "RT_CONFIG": "missing.conf",
	}), io.Discard)
	if err != nil || cfg.install || cfg.uninstall || cfg.showVersion || cfg.configPath != "" || cfg.token != "123:FLAG" {
		t.Errorf("RT_INSTALL and the like: %+v, %v", cfg, err)
	}

	// A mistake names the variable it is in.
	for name, value := range map[string]string{"RT_WATCH_INTERVAL": "soon", "RT_NO_LIVE": "maybe", "RT_MAX_RESPONSE_MIB": "lots"} {
		_, err := parseConfig(nil, testEnv(map[string]string{"RT_TOKEN": "123:SECRET", "RT_MASTERS": "7", name: value}), io.Discard)
		if err == nil || !strings.HasPrefix(err.Error(), name+": ") {
			t.Errorf("%s=%s: %v", name, value, err)
		}
	}
}

// The token can stay in a file of its own, as Docker keeps secrets.
func TestTokenFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	write := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	file := write("token", "123:FILE\n")
	masters := map[string]string{"RT_MASTERS": "7"}
	with := func(more map[string]string) map[string]string {
		env := map[string]string{"RT_MASTERS": "7"}
		for name, value := range more {
			env[name] = value
		}
		return env
	}
	path := write("rtelegram.conf", "token-file = "+file+"\n")
	for _, test := range []struct {
		name string
		args []string
		env  map[string]string
		want string
		// saved is the setting -install keeps: the file's path, or the token.
		saved string
	}{
		{"by flag, relative", []string{"-token-file", "token"}, masters, "123:FILE", "token-file"},
		{"by environment", nil, with(map[string]string{"RT_TOKEN_FILE": file}), "123:FILE", "token-file"},
		{"by config file", []string{"-config", path}, masters, "123:FILE", "token-file"},
		{"by config file, over a token in the environment", []string{"-config", path}, with(map[string]string{"RT_TOKEN": "123:ENV"}), "123:FILE", "token-file"},
		{"by flag, over a token in the environment", []string{"-token-file", file}, with(map[string]string{"RT_TOKEN": "123:ENV"}), "123:FILE", "token-file"},
		{"a token by flag, over the config file's", []string{"-config", path, "-token", "123:FLAG"}, masters, "123:FLAG", "token"},
		{"both by flag", []string{"-token-file", file, "-token", "123:FLAG"}, masters, "123:FLAG", "token"},
		{"an empty variable beside it", nil, with(map[string]string{"RT_TOKEN_FILE": file, "RT_TOKEN": ""}), "123:FILE", "token-file"},
		{"an empty flag beside it", []string{"-token-file", file, "-token", ""}, masters, "123:FILE", "token-file"},
	} {
		cfg, err := parseConfig(test.args, testEnv(test.env), io.Discard)
		if err != nil || cfg.token != test.want {
			t.Errorf("%s: token %q, %v, want %q", test.name, cfg.token, err, test.want)
			continue
		}
		want := map[string]string{"token": test.want, "token-file": file}[test.saved]
		other := map[string]string{"token": "token-file", "token-file": "token"}[test.saved]
		if _, also := cfg.settings[other]; cfg.settings[test.saved] != want || also {
			t.Errorf("%s: saves %v, want %s = %s and no %s", test.name, cfg.settings, test.saved, want, other)
		}
	}
	if _, err := parseConfig([]string{"-token-file", "missing"}, testEnv(masters), io.Discard); err == nil || !strings.HasPrefix(err.Error(), "-token-file: ") {
		t.Errorf("a missing token file: %v", err)
	}
	if _, err := parseConfig([]string{"-token-file", write("empty", "\n")}, testEnv(masters), io.Discard); err == nil || !strings.Contains(err.Error(), "token is missing") {
		t.Errorf("an empty token file: %v", err)
	}
}

func TestTimezone(t *testing.T) {
	env := testEnv(map[string]string{"RT_TOKEN": "123:SECRET", "RT_MASTERS": "7"})
	if cfg, err := parseConfig([]string{"-timezone", "Europe/Berlin"}, env, io.Discard); err != nil || cfg.location.String() != "Europe/Berlin" {
		t.Errorf("Europe/Berlin = %v, %v", cfg.location, err)
	}
	if cfg, err := parseConfig(nil, env, io.Discard); err != nil || cfg.location != nil {
		t.Errorf("no time zone = %v, %v", cfg.location, err)
	}
	if _, err := parseConfig([]string{"-timezone", "Berlin"}, env, io.Discard); err == nil || !strings.HasPrefix(err.Error(), "-timezone: ") || !strings.Contains(err.Error(), "Europe/Berlin") {
		t.Errorf("Berlin: %v", err)
	}
}

// The command line wins over the config file, and that over the environment.
// A flag given as nothing takes away what the file has, and leaves room for
// the environment, as in earlier versions.
func TestWhichSettingWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rtelegram.conf")
	if err := os.WriteFile(path, []byte("token = 123:FILE\nmasters = 7\nindexer-url = http://file.example/api\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		args []string
		env  map[string]string
		want string
		// rewrite is whether -install has more to save than the file does.
		rewrite bool
	}{
		{"the file's", nil, nil, "http://file.example/api", false},
		{"the file's, over the environment's", nil, map[string]string{"RT_INDEXER_URL": "http://env.example/api"}, "http://file.example/api", false},
		{"another variable beside it", nil, map[string]string{"RT_LOW_DISK": "1G"}, "http://file.example/api", true},
		{"a flag", []string{"-indexer-url", "http://flag.example/api"}, nil, "http://flag.example/api", true},
		{"an empty flag", []string{"-indexer-url", ""}, nil, "", true},
		{"an empty flag, and the environment's", []string{"-indexer-url", ""}, map[string]string{"RT_INDEXER_URL": "http://env.example/api"}, "http://env.example/api", true},
	} {
		cfg, err := parseConfig(append([]string{"-config", path}, test.args...), testEnv(test.env), io.Discard)
		if err != nil || cfg.indexerURL != test.want || cfg.rewriteConfig != test.rewrite {
			t.Errorf("%s: %q, rewrite %v, %v; want %q, %v", test.name, cfg.indexerURL, cfg.rewriteConfig, err, test.want, test.rewrite)
		}
	}
}

func TestAMistakeInThePathMapIsTold(t *testing.T) {
	env := testEnv(map[string]string{"RT_TOKEN": "123:SECRET", "RT_MASTERS": "7"})
	if _, err := parseConfig([]string{"-path-map", "downloads"}, env, io.Discard); err == nil || !strings.HasPrefix(err.Error(), `-path-map: "downloads" is not a rule`) {
		t.Errorf("-path-map downloads: %v", err)
	}
}
