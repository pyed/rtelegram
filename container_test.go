package main

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readText(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.FromSlash(name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(content), "\r\n", "\n")
}

// The container is built with the Go version that go.mod names and CI tests,
// so a security release of Go reaches all of them.
func TestTheContainerUsesTheSameGoAsReleases(t *testing.T) {
	version := regexp.MustCompile(`(?m)^toolchain go(\S+)$`).FindStringSubmatch(readText(t, "go.mod"))
	if version == nil {
		t.Fatal("go.mod names no toolchain")
	}
	if want := "FROM golang:" + version[1] + "-alpine AS build\n"; !strings.Contains(readText(t, "Dockerfile"), want) {
		t.Errorf("Dockerfile lacks %q", want)
	}
	for _, line := range regexp.MustCompile(`(?m)^.*(?:go-version(?:-input)?: |matrix\.go == )(.*)$`).FindAllStringSubmatch(readText(t, ".github/workflows/ci.yml"), -1) {
		if value := strings.Trim(line[1], `'"`); value != version[1] && value != "${{ matrix.go }}" {
			t.Errorf("CI uses Go %s where go.mod names %s: %s", value, version[1], strings.TrimSpace(line[0]))
		}
	}
}

// The compose example is a configuration that rtelegram takes: every variable
// it sets is a setting, with a value that passes.
func TestTheComposeExampleIsAConfiguration(t *testing.T) {
	values := make(map[string]string)
	for _, line := range regexp.MustCompile(`(?m)^      (RT_[A-Z_]+): (.*)$`).FindAllStringSubmatch(readText(t, "compose.example.yaml"), -1) {
		values[line[1]] = strings.Trim(line[2], `"`)
	}
	state := regexp.MustCompile(`(?m)^ENV (RT_STATE)=(\S+)$`).FindStringSubmatch(readText(t, "Dockerfile"))
	if len(values) != 5 || state == nil {
		t.Fatalf("the example sets %v, and the image %v", values, state)
	}
	values[state[1]] = state[2]
	if path.Dir(values["RT_TOKEN_FILE"]) != "/run/secrets" || path.Dir(values["RT_STATE"]) != "/state" {
		t.Errorf("values = %v", values)
	}
	// These name places in the container.
	local := t.TempDir()
	values["RT_TOKEN_FILE"], values["RT_DATA_ROOT"] = filepath.Join(local, "token"), local
	if err := os.WriteFile(values["RT_TOKEN_FILE"], []byte("123:SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	asked := make(map[string]bool)
	cfg, err := parseConfig(nil, func(name string) string { asked[name] = true; return values[name] }, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for name := range values {
		if !asked[name] {
			t.Errorf("%s is not a setting", name)
		}
	}
	if cfg.token != "123:SECRET" || !cfg.masters.setup() || cfg.rtorrentAddress != "rtorrent:5000" || cfg.statePath != "/state/state.json" || cfg.dataRoot != local {
		t.Errorf("config = %+v", cfg)
	}
}
