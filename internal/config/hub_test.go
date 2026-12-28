package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func loadHub(t *testing.T, content string) (*HubConfig, error) {
	t.Helper()
	t.Setenv("KULA_HUB_DIRECTORY", t.TempDir())
	path := filepath.Join(t.TempDir(), "hub.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadHub(path, true)
}

// TestHubIsNotOpenByAccident: a hub acts with the passwords of every instance,
// so one that other hosts reach has a login, unless its operator says that
// something in front of it has.
func TestHubIsNotOpenByAccident(t *testing.T) {
	const user = `, password_hash: "ab", password_salt: "cd"`
	for content, want := range map[string]string{
		"":                         "",
		"web: {listen: '::1'}":     "",
		"web: {listen: localhost}": "",
		"web: {unix_socket: /run/kula-hub/hub.sock, listen: ''}": "",
		"web: {listen: ''}":                                                "web.auth is off",
		"web: {listen: 0.0.0.0}":                                           "web.auth is off",
		"web: {listen: 192.0.2.1}":                                         "web.auth is off",
		"web: {listen: 0.0.0.0, open_access: true}":                        "",
		"web: {listen: 0.0.0.0, auth: {enabled: true}}":                    "hash-password",
		"web: {listen: 0.0.0.0, auth: {enabled: true" + user + "}}":        "",
		"web: {auth: {enabled: true, users: [{username: a" + user + "}]}}": "",
		// What Kula refuses of the same settings, and what a hub has not got.
		"web: {max_websocket_conns: 0}":               "max_websocket_conns",
		"web: {base_path: 'a b'}":                     "base_path",
		"web: {tls: {enabled: true, cert: /a.pem}}":   "tls",
		"web: {security: {allowed_hosts: ['a b']}}":   "allowed_hosts",
		"web: {port: 0}":                              "web.port",
		"instances: {ca_file: ca.pem}":                "absolute",
		"web: {security: {origin_validation: false}}": "origin_validation",
		"collection: {interval: 1s}":                  "collection",
	} {
		_, err := loadHub(t, content)
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", content, err, want)
		}
	}
	if _, err := LoadHub(filepath.Join(t.TempDir(), "none.yaml"), true); err == nil {
		t.Error("a config file that was named and does not exist is passed over")
	}
}

// TestHubExampleConfigShowsTheDefaults: as Kula's own.
func TestHubExampleConfigShowsTheDefaults(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "cmd", "kula-hub", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	example, want := DefaultHubConfig(), DefaultHubConfig()
	if err := decodeStrict(data, example); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(example, want) {
		t.Errorf("the example is\n%+v\nthe defaults are\n%+v", example, want)
	}
}

func TestHubEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KULA_HUB_DIRECTORY", dir)
	t.Setenv("KULA_HUB_PORT", "8080")
	t.Setenv("KULA_HUB_LISTEN", "::1")
	cfg, err := LoadHub(filepath.Join(dir, "none.yaml"), false)
	if err != nil || cfg.Storage.Directory != dir || cfg.Web.Port != 8080 || cfg.Web.Listen != "::1" {
		t.Errorf("got %+v, %v", cfg, err)
	}
	if cfg, err := loadHub(t, "web: {lang: {default: zh}}"); err != nil || cfg.Web.Lang.Default != "zh-Hans" {
		t.Errorf("the old name of zh-Hans: got %+v, %v", cfg, err)
	}
	t.Setenv("KULA_HUB_PORT", "http")
	if _, err := LoadHub(filepath.Join(dir, "none.yaml"), false); err == nil {
		t.Error("a port that is not a number is taken")
	}
}
