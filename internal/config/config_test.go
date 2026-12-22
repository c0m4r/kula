package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestMain runs the tests with HOME at an empty directory of their own, and
// fails if one of them wrote there. A config without a storage directory
// falls back from /var/lib/kula to ~/.kula and creates it, so a test that
// loads one must give it a directory of its own (see ownStorage).
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "kula-config-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.Setenv("HOME", home); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	entries, err := os.ReadDir(home)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	if len(entries) > 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		fmt.Fprintf(os.Stderr, "FAIL: the tests wrote %q into HOME: a test that loads a config "+
			"without a storage directory must give it one of its own (ownStorage)\n", names)
		code = 1
	}
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// ownStorage gives a test that loads a config without a storage directory one
// of its own, through KULA_DIRECTORY: the default, /var/lib/kula, falls back
// to ~/.kula, creating it and writing a probe file there.
func ownStorage(t *testing.T) {
	t.Helper()
	t.Setenv("KULA_DIRECTORY", t.TempDir())
}

func TestParseSize(t *testing.T) {
	tests := []struct {
		input    string
		expected int64
		wantErr  bool
	}{
		{"100B", 100, false},
		{"1KB", 1024, false},
		{"100MB", 100 * 1024 * 1024, false},
		{"1GB", 1024 * 1024 * 1024, false},
		{"2.5MB", int64(2.5 * 1024 * 1024), false},
		{"", 0, true},
		{"100XB", 0, true},
		{"abc", 0, true},
		{"-5MB", 0, true},
		{"NaNMB", 0, true},
		{"InfGB", 0, true},
		{"+InfGB", 0, true},
		{"1e100GB", 0, true},
		{"999999999999999999999GB", 0, true},
		{"10MB garbage", 0, true},
		{"10 MB", 10 * 1024 * 1024, false},
		// Exactly 2^63 bytes: float64(math.MaxInt64) rounds up to 2^63,
		// so these used to slip past a > check and convert to the
		// minimum int64. 9223372036854775807B rounds to 2^63 as a
		// float64 too; the largest size that still parses is the
		// float64 just below it.
		{"8589934592GB", 0, true},
		{"8796093022208MB", 0, true},
		{"9007199254740992KB", 0, true},
		{"9223372036854775808B", 0, true},
		{"9223372036854775807B", 0, true},
		{"9223372036854774784B", 9223372036854774784, false},
		{"8589934591GB", 9223372035781033984, false},
		// A space inside the number is not the two-field form.
		{"1 0MB", 0, true},
		{"2 50MB", 0, true},
		{"1. 5GB", 0, true},
		{"1e 3MB", 0, true},
		// A newline is no separator; after the unit it is white space.
		{"10\nMB", 0, true},
		{"10\r\nMB", 0, true},
		{"\n10MB", 0, true},
		{"10MB\n", 10 * 1024 * 1024, false},
		{"10\tMB", 10 * 1024 * 1024, false},
		// Both forms read the same numbers: fmt's binary exponent on a
		// decimal number was read without the space only.
		{"1p4MB", 0, true},
		{"1p4 MB", 0, true},
		{"1e3MB", 1000 * 1024 * 1024, false},
		{"1e3 MB", 1000 * 1024 * 1024, false},
		{".5KB", 512, false},
		{".5 KB", 512, false},
		// No unit, in either form.
		{"10", 0, true},
		{"10 ", 0, true},
		{"1e3", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := parseSize(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Errorf("parseSize(%q) expected error, got nil", tt.input)
				}
				return
			}
			if err != nil {
				t.Errorf("parseSize(%q) unexpected error: %v", tt.input, err)
				return
			}
			if got != tt.expected {
				t.Errorf("parseSize(%q) = %d, want %d", tt.input, got, tt.expected)
			}
		})
	}
}

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg == nil {
		t.Fatal("DefaultConfig() returned nil")
	}
	if cfg.Collection.Interval != time.Second {
		t.Errorf("Collection.Interval = %v, want 1s", cfg.Collection.Interval)
	}
	if cfg.Web.Port != 27960 {
		t.Errorf("Web.Port = %d, want 27960", cfg.Web.Port)
	}
	if !cfg.Web.Enabled {
		t.Error("Web.Enabled should be true by default")
	}
	if !cfg.Web.UI {
		t.Error("Web.UI should be true by default")
	}
	if cfg.Web.PrometheusMetrics.Enabled {
		t.Error("Web.PrometheusMetrics.Enabled should be false by default")
	}
	if cfg.Web.DefaultAggregation != "avg" {
		t.Errorf("Web.DefaultAggregation = %q, want avg", cfg.Web.DefaultAggregation)
	}
	if cfg.Web.Auth.Enabled {
		t.Error("Web.Auth.Enabled should be false by default")
	}
	if len(cfg.Storage.Tiers) != 3 {
		t.Errorf("Storage.Tiers count = %d, want 3", len(cfg.Storage.Tiers))
	}
	if cfg.TUI.RefreshRate != time.Second {
		t.Errorf("TUI.RefreshRate = %v, want 1s", cfg.TUI.RefreshRate)
	}
	if !cfg.Web.Appearance.StickyTopbar {
		t.Error("Web.Appearance.StickyTopbar should be true by default")
	}
	if !cfg.Web.Appearance.Gauges {
		t.Error("Web.Appearance.Gauges should be true by default")
	}
	if cfg.Web.Accessibility != (AccessibilityConfig{TextSize: DefaultTextSize}) {
		t.Errorf("Web.Accessibility = %+v, want every option off and text size %d by default",
			cfg.Web.Accessibility, DefaultTextSize)
	}
	if cfg.Global.ShowSystemDetails {
		t.Error("Global.ShowSystemDetails should be false by default")
	}
}

// Host details stay opt-in, so a config file that predates the option keeps
// them off, and only an explicit true turns them on.
func TestLoadShowSystemDetails(t *testing.T) {
	ownStorage(t)
	for _, test := range []struct {
		name    string
		yaml    string
		details bool
	}{
		{"absent", "global:\n  show_system_info: true\n", false},
		{"explicit", "global:\n  show_system_info: true\n  show_system_details: true\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(test.yaml), 0644); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load() error: %v", err)
			}
			if !cfg.Global.ShowSystemInfo {
				t.Error("show_system_info was not read")
			}
			if cfg.Global.ShowSystemDetails != test.details {
				t.Errorf("ShowSystemDetails = %v, want %v", cfg.Global.ShowSystemDetails, test.details)
			}
		})
	}
}

// The appearance settings default to true, so an explicit `false` in the
// config file only survives because Load unmarshals over DefaultConfig().
func TestLoadAppearanceAndAccessibility(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	yaml := `
storage:
  directory: ` + dir + `
web:
  appearance:
    sticky_topbar: false
    gauges: false
  accessibility:
    high_contrast: true
    text_size: 120
`
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Web.Appearance.StickyTopbar {
		t.Error("Web.Appearance.StickyTopbar = true, want false")
	}
	if cfg.Web.Appearance.Gauges {
		t.Error("Web.Appearance.Gauges = true, want false")
	}
	if !cfg.Web.Accessibility.HighContrast {
		t.Error("Web.Accessibility.HighContrast = false, want true")
	}
	if cfg.Web.Accessibility.TextSize != 120 {
		t.Errorf("Web.Accessibility.TextSize = %d, want 120", cfg.Web.Accessibility.TextSize)
	}
	// Options absent from the file keep their (false) defaults.
	if cfg.Web.Accessibility.ReduceMotion || cfg.Web.Accessibility.UnderlineLinks || cfg.Web.Accessibility.FocusOutline {
		t.Errorf("unset accessibility options changed: %+v", cfg.Web.Accessibility)
	}
}

func TestLoadTextSizeOutOfRange(t *testing.T) {
	for _, size := range []int{0, MinTextSize - 1, MaxTextSize + 1} {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		yaml := fmt.Sprintf("storage:\n  directory: %s\nweb:\n  accessibility:\n    text_size: %d\n", dir, size)
		if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("Load() with text_size %d should return an error", size)
		}
	}
}

// Values that load but break at runtime are refused: Argon2id panics on zero
// time or threads (hash-password uses it with auth off), a zero session
// timeout expires every session at once, and a zero WebSocket limit refuses
// every live connection. The last two are left alone while auth, or the web
// server, is off: a config that never used them loads as before.
func TestLoadRejectsBrokenWebLimits(t *testing.T) {
	load := func(t *testing.T, web string) error {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		yaml := fmt.Sprintf("storage:\n  directory: %s\nweb:\n%s", dir, web)
		if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		return err
	}
	for _, tc := range []struct{ name, yaml, key string }{
		{"argon2 time", "  auth:\n    argon2:\n      time: 0\n", "argon2.time"},
		{"argon2 threads with auth off", "  enabled: false\n  auth:\n    argon2:\n      threads: 0\n", "argon2.threads"},
		{"session timeout", "  auth:\n    enabled: true\n    session_timeout: 0s\n", "session_timeout"},
		{"negative session timeout", "  auth:\n    enabled: true\n    session_timeout: -1h\n", "session_timeout"},
		{"websocket conns", "  max_websocket_conns: 0\n", "max_websocket_conns must"},
		{"websocket conns per ip", "  max_websocket_conns_per_ip: -1\n", "max_websocket_conns_per_ip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := load(t, tc.yaml); err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Errorf("Load() of\n%s returned %v, want a refusal naming %s", tc.yaml, err, tc.key)
			}
		})
	}
	for _, tc := range []struct{ name, yaml string }{
		{"session timeout with auth off", "  auth:\n    session_timeout: 0s\n"},
		{"the smallest limits", "  max_websocket_conns: 1\n  max_websocket_conns_per_ip: 1\n  auth:\n    argon2:\n      time: 1\n      threads: 1\n"},
		{"the smallest text", fmt.Sprintf("  accessibility:\n    text_size: %d\n", MinTextSize)},
		{"the largest text", fmt.Sprintf("  accessibility:\n    text_size: %d\n", MaxTextSize)},
		{"websocket limits with the web server off", "  enabled: false\n  max_websocket_conns: 0\n  max_websocket_conns_per_ip: 0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := load(t, tc.yaml); err != nil {
				t.Errorf("Load() refused a setting that works or is not in use:\n%s\n%v", tc.yaml, err)
			}
		})
	}
	if err := DefaultConfig().validateWebLimits(); err != nil {
		t.Errorf("defaults rejected: %v", err)
	}
}

// web.tls must serve HTTPS as written or stop Kula: a certificate without its
// key, a key without its certificate, a path the sandbox could not grant, or
// a Unix socket is refused, never served in the clear instead.
func TestLoadValidatesWebTLS(t *testing.T) {
	load := func(t *testing.T, web string) (*Config, error) {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		yaml := fmt.Sprintf("storage:\n  directory: %s\nweb:\n%s", dir, web)
		if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	const pair = "    cert: /etc/kula/tls/fullchain.pem\n    key: /etc/kula/tls/privkey.pem\n"
	for _, tc := range []struct{ name, yaml, want string }{
		{"a key without its certificate", "  tls:\n    enabled: true\n    key: /etc/kula/tls/privkey.pem\n", "web.tls.key needs web.tls.cert"},
		{"a certificate without its key", "  tls:\n    enabled: true\n    cert: /etc/kula/tls/fullchain.pem\n", "web.tls.cert needs web.tls.key"},
		{"a relative certificate", "  tls:\n    enabled: true\n    cert: fullchain.pem\n    key: /etc/kula/tls/privkey.pem\n", "web.tls.cert must be an absolute path"},
		{"a relative key", "  tls:\n    enabled: true\n    cert: /etc/kula/tls/fullchain.pem\n    key: tls/privkey.pem\n", "web.tls.key must be an absolute path"},
		{"a Unix socket", "  unix_socket: /run/kula/kula.sock\n  tls:\n    enabled: true\n" + pair, "needs no TLS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(t, tc.yaml); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load() of\n%s returned %v, want a refusal saying %q", tc.yaml, err, tc.want)
			}
		})
	}

	t.Run("the socket from the environment", func(t *testing.T) {
		t.Setenv("KULA_UNIX_SOCKET", "/run/kula/kula.sock")
		if _, err := load(t, "  tls:\n    enabled: true\n"+pair); err == nil || !strings.Contains(err.Error(), "needs no TLS") {
			t.Errorf("Load() with KULA_UNIX_SOCKET returned %v, want a refusal", err)
		}
	})

	cfg, err := load(t, "  tls:\n    enabled: true\n"+pair)
	if err != nil {
		t.Fatalf("Load() of a complete web.tls: %v", err)
	}
	// The redirect of plain HTTP is on unless turned off.
	if want := (TLSConfig{Enabled: true, Cert: "/etc/kula/tls/fullchain.pem", Key: "/etc/kula/tls/privkey.pem", RedirectHTTP: true}); cfg.Web.TLS != want {
		t.Errorf("web.tls = %+v, want %+v", cfg.Web.TLS, want)
	}
	// With neither a certificate nor a key, Kula makes a self-signed one.
	cfg, err = load(t, "  tls:\n    enabled: true\n    redirect_http: false\n")
	if err != nil {
		t.Fatalf("Load() of a web.tls without a certificate: %v", err)
	}
	if want := (TLSConfig{Enabled: true}); cfg.Web.TLS != want {
		t.Errorf("web.tls = %+v, want %+v", cfg.Web.TLS, want)
	}
	// Strict-Transport-Security is sent only when asked for.
	cfg, err = load(t, "  tls:\n    enabled: true\n    hsts: true\n")
	if err != nil {
		t.Fatalf("Load() of a web.tls with hsts: %v", err)
	}
	if want := (TLSConfig{Enabled: true, RedirectHTTP: true, HSTS: true}); cfg.Web.TLS != want {
		t.Errorf("web.tls = %+v, want %+v", cfg.Web.TLS, want)
	}

	for _, tc := range []struct{ name, yaml string }{
		{"paths kept while disabled", "  tls:\n    enabled: false\n    cert: fullchain.pem\n"},
		{"the web server off", "  enabled: false\n  tls:\n    enabled: true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(t, tc.yaml); err != nil {
				t.Errorf("Load() refused a web.tls that is not in use:\n%s\n%v", tc.yaml, err)
			}
		})
	}
	if got := DefaultConfig().Web.TLS; got != (TLSConfig{RedirectHTTP: true}) {
		t.Errorf("default web.tls = %+v, want it off, with the redirect of plain HTTP on and no HSTS", got)
	}
}

// TestLoadRefusesUnknownSettings: a key the schema lacks stops startup with
// its line, instead of being ignored. Ignored, a misspelled setting fails open:
// `web.auth.enable: true` started Kula with authentication off.
func TestLoadRefusesUnknownSettings(t *testing.T) {
	ownStorage(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	typo := fmt.Sprintf("storage:\n  directory: %s\nweb:\n  auth:\n    enable: true\n", dir)
	if err := os.WriteFile(path, []byte(typo), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), `line 5: unknown setting "enable"`) {
		t.Fatalf("Load() of a misspelled setting returned %v, want a refusal naming it and its line", err)
	}

	// An empty file is no config at all: every setting at its default.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("Load() of an empty file: %v", err)
	}
}

// TestExampleConfigShowsTheDefaults: the example Kula ships, and seeds a
// missing -config from, gives every setting the value it has without a file,
// but for four that show what one may look like.
func TestExampleConfigShowsTheDefaults(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	example, want := DefaultConfig(), DefaultConfig()
	if err := decodeStrict(data, example); err != nil {
		t.Fatalf("config.example.yaml: %v", err)
	}
	want.Web.Auth.Username = "admin"
	want.Applications.Mysql.Host = "127.0.0.1"
	want.Ollama.Model, want.Ollama.Timeout = "gemma4:e4b", "300s"
	lines := func(cfg *Config) []string {
		out, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(string(out), "\n")
	}
	got := lines(example)
	for i, line := range lines(want) {
		if i >= len(got) || got[i] != line {
			t.Fatalf("the default is %q, the example has %q", line, got[min(i, len(got)-1)])
		}
	}
}

// The example Kula ships, and seeds a missing -config from, must load as it
// is: every key in it is one the schema knows.
func TestExampleConfigLoadsStrictly(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := decodeStrict(data, DefaultConfig()); err != nil {
		t.Fatalf("config.example.yaml: %v", err)
	}
}

// The Ansible role deploys the example config: its template, with the role's
// default variables in place, is config.example.yaml, so a setting or a
// comment added to the example cannot be missing from the role.
func TestAnsibleTemplateFollowsExampleConfig(t *testing.T) {
	role := filepath.Join("..", "..", "addons", "ansible", "roles", "kula")
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	rendered := read(filepath.Join(role, "templates", "config.yaml.j2"))
	for _, line := range strings.Split(read(filepath.Join(role, "defaults", "main.yaml")), "\n") {
		name, value, found := strings.Cut(line, ": ")
		if !found {
			continue
		}
		if unquoted, err := strconv.Unquote(value); err == nil {
			value = unquoted
		}
		if !strings.Contains(rendered, "{{"+name+"}}") {
			t.Errorf("the template does not use the role's variable %s", name)
		}
		rendered = strings.ReplaceAll(rendered, "{{"+name+"}}", value)
	}

	example := strings.Split(read(filepath.Join("..", "..", "config.example.yaml")), "\n")
	got := strings.Split(rendered, "\n")
	for i := 0; i < len(example) || i < len(got); i++ {
		var want, have string
		if i < len(example) {
			want = example[i]
		}
		if i < len(got) {
			have = got[i]
		}
		if want != have {
			t.Fatalf("line %d of config.yaml.j2, with the role's defaults, is\n\t%q\nand of config.example.yaml\n\t%q", i+1, have, want)
		}
	}
}

// Disk temperatures and power supplies are read every 10 s when the config
// does not say, or every sample when the collection interval is longer; any
// other value must be a multiple of the collection interval.
func TestLoadReadingIntervals(t *testing.T) {
	load := func(t *testing.T, interval, settings string) (*Config, error) {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		yaml := fmt.Sprintf("storage:\n  directory: %s\n  tiers:\n    - resolution: %s\n      max_size: 10MB\n"+
			"collection:\n  interval: %s\n%s", dir, interval, interval, settings)
		if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	for _, tc := range []struct {
		name, interval, settings string
		disk, psu                time.Duration
	}{
		{"defaults", "1s", "", 10 * time.Second, 10 * time.Second},
		{"defaults at 15s", "15s", "", 15 * time.Second, 15 * time.Second},
		{"every sample", "1s", "  disk_temp_interval: 1s\n  power_supply_interval: 1s\n", time.Second, time.Second},
		{"longer", "5s", "  disk_temp_interval: 1m\n", time.Minute, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := load(t, tc.interval, tc.settings)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Collection.DiskTempInterval != tc.disk || cfg.Collection.PowerSupplyInterval != tc.psu {
				t.Fatalf("disk_temp_interval %v, power_supply_interval %v; want %v and %v",
					cfg.Collection.DiskTempInterval, cfg.Collection.PowerSupplyInterval, tc.disk, tc.psu)
			}
		})
	}
	for _, tc := range []struct{ name, interval, settings string }{
		{"below the interval", "1s", "  disk_temp_interval: 500ms\n"},
		{"not a multiple", "2s", "  power_supply_interval: 5s\n"},
		{"negative", "1s", "  disk_temp_interval: -10s\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(t, tc.interval, tc.settings); err == nil || !strings.Contains(err.Error(), "must be a multiple of collection.interval") {
				t.Fatalf("Load() = %v, want a refusal for:\n%s", err, tc.settings)
			}
		})
	}
}

func TestNormalizeOrigin(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"https://app.example.com", "https://app.example.com"},
		{" HTTPS://App.Example.COM/ ", "https://app.example.com"},
		{"https://app.example.com:443", "https://app.example.com"},
		{"http://app.example.com:80/", "http://app.example.com"},
		{"https://app.example.com:8443", "https://app.example.com:8443"},
		{"http://app.example.com:443", "http://app.example.com:443"},
		{"http://[::1]:8080", "http://[::1]:8080"},
		{"http://[::1]:80", "http://[::1]"},
		{"http://192.0.2.1", "http://192.0.2.1"},
		{"https://app.example.com:1", "https://app.example.com:1"},
		{"https://app.example.com:65535", "https://app.example.com:65535"},
		// Browsers send the port as a plain number.
		{"https://app.example.com:08443", "https://app.example.com:8443"},
		{"https://app.example.com:0443", "https://app.example.com"},
		// App webviews and extensions send their own schemes, as 0.21.0 accepted.
		{"tauri://localhost", "tauri://localhost"},
		{"Chrome-Extension://ABCDEFGHIJKLMNOPABCDEFGHIJKLMNOP/", "chrome-extension://abcdefghijklmnopabcdefghijklmnop"},
		{"moz-extension://0b5c3a8e-6f3d-4e8a-9a51-2f6c1d7e8b90", "moz-extension://0b5c3a8e-6f3d-4e8a-9a51-2f6c1d7e8b90"},
	} {
		got, err := normalizeOrigin(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("normalizeOrigin(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{
		"", "app.example.com", "*", "null", "https://*.example.com", "ftp://app.example.com",
		"https://app.example.com/path", "https://app.example.com/?x=1", "https://app.example.com/#x",
		"https://user@app.example.com", "https:app.example.com", "https://bücher.example",
		"ws://app.example.com", "wss://app.example.com", "file:///srv/kula", "app.example.com:8443", "app://",
		"tauri://localhost/index.html", "chrome-extension://*",
		"https://app.example.com:0", "https://app.example.com:65536", "https://app.example.com:99999",
		"http://[::1]:0", "tauri://localhost:70000",
	} {
		if got, err := normalizeOrigin(in); err == nil {
			t.Errorf("normalizeOrigin(%q) = %q, want an error", in, got)
		}
	}
}

func TestLoadNormalizesAllowedOrigins(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := fmt.Sprintf("storage:\n  directory: %s\nweb:\n  security:\n    allowed_origins:\n      - https://App.Example.com:443/\n", dir)
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Web.Security.AllowedOrigins; len(got) != 1 || got[0] != "https://app.example.com" {
		t.Errorf("AllowedOrigins = %q, want [https://app.example.com]", got)
	}

	yaml = fmt.Sprintf("storage:\n  directory: %s\nweb:\n  security:\n    allowed_origins:\n      - app.example.com\n", dir)
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Error("Load() accepted an allowed origin without a scheme")
	}
}

func TestNormalizeAllowedHost(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"kula.example.com", "kula.example.com"},
		{" Kula.Example.COM. ", "kula.example.com"},
		{"kula.example.com:8443", "kula.example.com"},
		{"[::1]:27960", "::1"},
		{"[fe80::1]", "fe80::1"},
		{"192.0.2.1", "192.0.2.1"},
		{"192.0.2.1:80", "192.0.2.1"},
		{"127.1", "127.1"},
		{"::1", "::1"},
		{"[::1]", "::1"},
		{"[fe80::1%eth0]:27960", "fe80::1%eth0"},
		{"::ffff:192.0.2.1", "::ffff:192.0.2.1"},
		{"myserver", "myserver"},
		{"myserver.", "myserver"},
		{"my_server.lan", "my_server.lan"},
		{"kula.example.com:1", "kula.example.com"},
		{"kula.example.com:65535", "kula.example.com"},
		{"*", "*"},
	} {
		got, err := normalizeAllowedHost(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("normalizeAllowedHost(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{
		"", " ", ".", "https://kula.example.com", "kula.example.com/", "kula.example.com/path",
		"user@kula.example.com", "*.example.com", "kula*", "bücher.example",
		// No Host header can match these.
		"kula example", "kula\texample.com", "kula\x00.example.com", ".example.com", "kula..example.com",
		"kula.example.com..", "kula.example.com:abc", "kula.example.com:0", "kula.example.com:65536",
		"kula.example.com:+80", "[::1]:99999", "kula:example:com",
	} {
		if got, err := normalizeAllowedHost(in); err == nil {
			t.Errorf("normalizeAllowedHost(%q) = %q, want an error", in, got)
		}
	}
}

func TestLoadNormalizesAllowedHosts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := fmt.Sprintf("storage:\n  directory: %s\nweb:\n  security:\n    allowed_hosts:\n      - Kula.Example.com:443\n", dir)
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Web.Security.AllowedHosts; len(got) != 1 || got[0] != "kula.example.com" {
		t.Errorf("AllowedHosts = %q, want [kula.example.com]", got)
	}

	yaml = fmt.Sprintf("storage:\n  directory: %s\nweb:\n  security:\n    allowed_hosts:\n      - https://kula.example.com\n", dir)
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Error("Load() accepted an allowed host with a scheme")
	}
}

func TestLoadMissingFile(t *testing.T) {
	ownStorage(t)
	cfg, err := Load("/nonexistent/path/config.yaml")
	if err != nil {
		t.Fatalf("Load() with missing file should return defaults, got error: %v", err)
	}
	if cfg == nil {
		t.Fatal("Load() returned nil config")
	}
	if cfg.Web.Port != 27960 {
		t.Errorf("Web.Port = %d, want 27960 (default)", cfg.Web.Port)
	}
}

func TestLoadRequiredMissingFile(t *testing.T) {
	if _, err := LoadRequired("/nonexistent/path/config.yaml"); err == nil {
		t.Fatal("LoadRequired() with missing file should return an error, got nil")
	}
}

func TestLoadRequiredUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses file permission checks")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("web:\n  port: 9090\n"), 0000); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRequired(path); err == nil {
		t.Fatal("LoadRequired() with unreadable file should return an error, got nil")
	}
}

func TestLoadRequiredPresentFile(t *testing.T) {
	ownStorage(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("web:\n  port: 9090\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRequired(path)
	if err != nil {
		t.Fatalf("LoadRequired() error: %v", err)
	}
	if cfg.Web.Port != 9090 {
		t.Errorf("Web.Port = %d, want 9090", cfg.Web.Port)
	}
}

func TestLoadValidYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	yaml := `
collection:
  interval: 5s
web:
  enabled: true
  listen: "127.0.0.1"
  port: 9090
storage:
  directory: /tmp/kula-test
  tiers:
    - resolution: 5s
      max_size: 50MB
tui:
  refresh_rate: 2s
`
	if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Collection.Interval != 5*time.Second {
		t.Errorf("Collection.Interval = %v, want 5s", cfg.Collection.Interval)
	}
	if cfg.Web.Port != 9090 {
		t.Errorf("Web.Port = %d, want 9090", cfg.Web.Port)
	}
	if cfg.Web.Listen != "127.0.0.1" {
		t.Errorf("Web.Listen = %q, want 127.0.0.1", cfg.Web.Listen)
	}
	if len(cfg.Storage.Tiers) != 1 {
		t.Fatalf("Storage.Tiers count = %d, want 1", len(cfg.Storage.Tiers))
	}
	if cfg.Storage.Tiers[0].MaxBytes != 50*1024*1024 {
		t.Errorf("Tier 0 MaxBytes = %d, want %d", cfg.Storage.Tiers[0].MaxBytes, 50*1024*1024)
	}
}

func TestLoadInvalidYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yaml")

	if err := os.WriteFile(path, []byte("{{invalid yaml"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := Load(path)
	if err == nil {
		t.Error("Load() with invalid YAML should return error")
	}
}

// TestLoadEnvOverrides: each documented KULA_ variable wins over the file and
// changes nothing else, and a port that is none leaves the file's.
func TestLoadEnvOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
storage: {directory: ~/history}
collection: {mounts_detection: host}
applications: {postgres: {password: file}, mysql: {password: file}}
web: {listen: 192.0.2.1, port: 8080, base_path: /file, logging: {enabled: true, level: perf}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(os.Getenv("HOME"), "history"); file.Storage.Directory != want {
		t.Errorf("storage.directory ~/history = %q, want %q", file.Storage.Directory, want)
	}
	for _, tt := range []struct {
		name, value string
		change      func(*Config)
	}{
		{"KULA_LISTEN", "10.0.0.1", func(c *Config) { c.Web.Listen = "10.0.0.1" }},
		{"KULA_PORT", "1", func(c *Config) { c.Web.Port = 1 }},
		{"KULA_PORT", "65535", func(c *Config) { c.Web.Port = 65535 }},
		{"KULA_PORT", "0", func(*Config) {}},
		{"KULA_PORT", "65536", func(*Config) {}},
		{"KULA_PORT", "http", func(*Config) {}},
		{"KULA_UNIX_SOCKET", "/run/kula.sock", func(c *Config) { c.Web.UnixSocket = "/run/kula.sock" }},
		{"KULA_BASE_PATH", "/kula/", func(c *Config) { c.Web.BasePath = "/kula" }},
		{"KULA_BASE_PATH", "", func(c *Config) { c.Web.BasePath = "" }},
		{"KULA_LOGLEVEL", "debug", func(c *Config) { c.Web.Logging.Level = "debug" }},
		{"KULA_LOGLEVEL", "", func(c *Config) { c.Web.Logging.Enabled = false }},
		{"KULA_MOUNTS_DETECTION", "self", func(c *Config) { c.Collection.MountsDetection = "self" }},
		{"KULA_DIRECTORY", "/srv/kula", func(c *Config) { c.Storage.Directory = "/srv/kula" }},
		{"KULA_POSTGRES_PASSWORD", "env", func(c *Config) { c.Applications.Postgres.Password = "env" }},
		{"KULA_MYSQL_PASSWORD", "env", func(c *Config) { c.Applications.Mysql.Password = "env" }},
	} {
		t.Run(tt.name+"="+tt.value, func(t *testing.T) {
			want, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			tt.change(want)
			t.Setenv(tt.name, tt.value)
			if got, err := Load(path); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("Load() = %+v, %v\nwant %+v", got, err, want)
			}
		})
	}

	// A level given in the environment also turns on a log the file has off.
	ownStorage(t)
	t.Setenv("KULA_LOGLEVEL", "access")
	off := filepath.Join(t.TempDir(), "off.yaml")
	if err := os.WriteFile(off, []byte("web: {logging: {enabled: false}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(off)
	if err != nil {
		t.Fatal(err)
	}
	if want := (LogConfig{Enabled: true, Level: "access"}); cfg.Web.Logging != want {
		t.Errorf("KULA_LOGLEVEL=access over a log turned off: %+v, want %+v", cfg.Web.Logging, want)
	}
}

func TestValidateTiers(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
		tiers    []TierConfig
		wantErr  bool
	}{
		{
			name:     "valid default config",
			interval: time.Second,
			tiers: []TierConfig{
				{Resolution: time.Second, MaxSize: "10MB"},
				{Resolution: time.Minute, MaxSize: "10MB"},
				{Resolution: 5 * time.Minute, MaxSize: "10MB"},
			},
		},
		{
			name:     "valid 5s interval",
			interval: 5 * time.Second,
			tiers: []TierConfig{
				{Resolution: 5 * time.Second, MaxSize: "10MB"},
				{Resolution: time.Minute, MaxSize: "10MB"},
			},
		},
		{
			name:     "valid single tier",
			interval: 10 * time.Second,
			tiers: []TierConfig{
				{Resolution: 10 * time.Second, MaxSize: "10MB"},
			},
		},
		{
			name:     "valid sub-second interval",
			interval: 500 * time.Millisecond,
			tiers: []TierConfig{
				{Resolution: 500 * time.Millisecond, MaxSize: "10MB"},
				{Resolution: time.Second, MaxSize: "10MB"},
				{Resolution: time.Minute, MaxSize: "10MB"},
			},
		},
		{
			name:     "valid 100ms interval",
			interval: 100 * time.Millisecond,
			tiers: []TierConfig{
				{Resolution: 100 * time.Millisecond, MaxSize: "10MB"},
				{Resolution: time.Second, MaxSize: "10MB"},
			},
		},
		{
			name:     "interval != tier0 resolution",
			interval: 5 * time.Second,
			tiers: []TierConfig{
				{Resolution: time.Second, MaxSize: "10MB"},
			},
			wantErr: true,
		},
		{
			name:     "tier0 resolution not in allowed set",
			interval: 3 * time.Second,
			tiers: []TierConfig{
				{Resolution: 3 * time.Second, MaxSize: "10MB"},
			},
			wantErr: true,
		},
		{
			name:     "tiers not ascending",
			interval: time.Second,
			tiers: []TierConfig{
				{Resolution: time.Second, MaxSize: "10MB"},
				{Resolution: time.Second, MaxSize: "10MB"},
			},
			wantErr: true,
		},
		{
			name:     "tiers inverted",
			interval: time.Second,
			tiers: []TierConfig{
				{Resolution: time.Second, MaxSize: "10MB"},
				{Resolution: 500 * time.Millisecond, MaxSize: "10MB"},
			},
			wantErr: true,
		},
		{
			name:     "tier not evenly divisible",
			interval: 5 * time.Second,
			tiers: []TierConfig{
				{Resolution: 5 * time.Second, MaxSize: "10MB"},
				{Resolution: 7 * time.Second, MaxSize: "10MB"},
			},
			wantErr: true,
		},
		{
			name:     "ratio at limit (300)",
			interval: time.Second,
			tiers: []TierConfig{
				{Resolution: time.Second, MaxSize: "10MB"},
				{Resolution: 5 * time.Minute, MaxSize: "10MB"},
			},
		},
		{
			name:     "ratio exceeds limit",
			interval: time.Second,
			tiers: []TierConfig{
				{Resolution: time.Second, MaxSize: "10MB"},
				{Resolution: 10 * time.Minute, MaxSize: "10MB"},
			},
			wantErr: true,
		},
		{
			name:     "no tiers",
			interval: time.Second,
			tiers:    nil,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				Collection: CollectionConfig{Interval: tt.interval},
				Storage:    StorageConfig{Tiers: tt.tiers},
			}
			err := cfg.validateTiers()
			if tt.wantErr && err == nil {
				t.Error("validateTiers() expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("validateTiers() unexpected error: %v", err)
			}
		})
	}
}

func TestNormalizeBasePath(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"/", "", false},
		{"  ", "", false},
		{"kula", "/kula", false},
		{"/kula", "/kula", false},
		{"/kula/", "/kula", false},
		{"/kula///", "/kula", false},
		{"/monitoring/kula", "/monitoring/kula", false},
		{"monitoring/kula/", "/monitoring/kula", false},
		{"/kula//foo", "/kula/foo", false},
		{"  /kula  ", "/kula", false},
		{"/kula?x=1", "", true},
		{"/kula#frag", "", true},
		{"/kula\\bad", "", true},
		{"/has space", "", true},
		{"/has\ttab", "", true},
		{"/has\nnewline", "", true},
		{"/./kula", "", true},
		{"/../kula", "", true},
		{"/kula/..", "", true},
		// Open-redirect (CWE-601): protocol-relative prefixes must be rejected.
		{"//evil.com", "", true},
		{"///kula", "", true},
		{"//evil.com/path", "", true},
		{"/\\evil.com", "", true},
		{"\\\\evil.com", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := normalizeBasePath(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("normalizeBasePath(%q) = %q, want error", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeBasePath(%q) unexpected error: %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("normalizeBasePath(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestLoadBasePathEnvInvalid(t *testing.T) {
	t.Setenv("KULA_BASE_PATH", "/bad#frag")
	if _, err := Load("/nonexistent/path/config.yaml"); err == nil {
		t.Fatal("Load() expected error for invalid base path, got nil")
	}
}

func TestParseRetention(t *testing.T) {
	tests := []struct {
		input   string
		want    time.Duration
		wantErr bool
	}{
		{"", 0, false},
		{"30s", 30 * time.Second, false},
		{"15m", 15 * time.Minute, false},
		{"12h", 12 * time.Hour, false},
		{"1d", 24 * time.Hour, false},
		{"2.5d", time.Duration(2.5 * 24 * float64(time.Hour)), false},
		{"1w", 0, true},
		{"abc", 0, true},
		{"-1d", 0, true},
		{"10", 0, true},
		{"NaNd", 0, true},
		{"Infd", 0, true},
		{"+Infh", 0, true},
		{"1e100d", 0, true},
		{"999999999999999999d", 0, true},
		// Exactly 2^63 nanoseconds, as in TestParseSize: these used to
		// convert to the minimum Duration with no error. The largest
		// retention that still parses is the float64 just below it.
		{"106751.99116730064d", 0, true},
		{"9223372036.854776s", 0, true},
		{"9223372036.854774s", time.Duration(9223372036854774784), false},
		// No two-field form here: a space anywhere is invalid.
		{"1 0d", 0, true},
		{"1e 3d", 0, true},
		{"10 d", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := parseRetention(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Errorf("parseRetention(%q) expected error", tt.input)
				}
				return
			}
			if err != nil {
				t.Errorf("parseRetention(%q) unexpected error: %v", tt.input, err)
				return
			}
			if got != tt.want {
				t.Errorf("parseRetention(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

// A value that is a number, only too large, is told so: "invalid", with an
// example of the format, sends the reader looking for a typo.
func TestOversizedSizeAndRetentionSaySo(t *testing.T) {
	for _, tt := range []struct {
		input string
		large bool
	}{
		{"1e100GB", true},
		{"8589934592GB", true},
		{"9223372036854775808 B", true},
		{"-5MB", false},
		{"NaNMB", false},
		{"10", false},
		{"5TB", false},
	} {
		_, err := parseSize(tt.input)
		if err == nil {
			t.Errorf("parseSize(%q) expected error", tt.input)
		} else if got := strings.Contains(err.Error(), "too large"); got != tt.large {
			t.Errorf("parseSize(%q) = %q, says too large: %v, want %v", tt.input, err, got, tt.large)
		}
	}
	for _, tt := range []struct {
		input string
		long  bool
	}{
		{"1e100d", true},
		{"9223372036.854776s", true},
		{"-1d", false},
		{"Infd", false},
		{"10", false},
	} {
		_, err := parseRetention(tt.input)
		if err == nil {
			t.Errorf("parseRetention(%q) expected error", tt.input)
		} else if got := strings.Contains(err.Error(), "too long"); got != tt.long {
			t.Errorf("parseRetention(%q) = %q, says too long: %v, want %v", tt.input, err, got, tt.long)
		}
	}
}

func TestValidateBackup(t *testing.T) {
	// Disabled backup: invalid fields are ignored.
	cfg := DefaultConfig()
	cfg.Backup.Enabled = false
	cfg.Backup.MaxTier = 0
	cfg.Backup.Retention = "garbage"
	if err := cfg.validateBackup(); err != nil {
		t.Errorf("disabled backup should not validate: %v", err)
	}

	// Enabled with good defaults, of one tier: retention parsed.
	cfg = DefaultConfig()
	cfg.Backup.Enabled = true
	cfg.Backup.MaxTier = 1
	if err := cfg.validateBackup(); err != nil {
		t.Fatalf("default backup should validate: %v", err)
	}
	if cfg.Backup.RetentionDur != 24*time.Hour {
		t.Errorf("RetentionDur = %v, want 24h", cfg.Backup.RetentionDur)
	}

	// Enabled with bad maxtier.
	cfg = DefaultConfig()
	cfg.Backup.Enabled = true
	cfg.Backup.MaxTier = 0
	if err := cfg.validateBackup(); err == nil {
		t.Error("maxtier 0 should fail validation")
	}

	// Enabled with bad retention.
	cfg = DefaultConfig()
	cfg.Backup.Enabled = true
	cfg.Backup.Retention = "5x"
	if err := cfg.validateBackup(); err == nil {
		t.Error("bad retention should fail validation")
	}
}

func TestGameScoreURL(t *testing.T) {
	ownStorage(t)
	dir := t.TempDir()
	tests := []struct {
		name   string
		value  string
		valid  bool
		origin string
	}{
		{name: "empty", valid: true},
		{name: "https endpoint", value: "https://example.com/score", valid: true, origin: "https://example.com"},
		{name: "http endpoint", value: "http://example.com/score", valid: true, origin: "http://example.com"},
		{name: "endpoint with port and query", value: "https://scores.example.com:8443/v1/submit?game=kula", valid: true, origin: "https://scores.example.com:8443"},
		{name: "ipv6 endpoint", value: "https://[2001:db8::1]:8443/score", valid: true, origin: "https://[2001:db8::1]:8443"},
		{name: "unsupported scheme", value: "ftp://example.com/score"},
		{name: "relative endpoint", value: "/score"},
		{name: "missing host", value: "https:///score"},
		{name: "credentials", value: "https://user:pass@example.com/score"},
		{name: "fragment", value: "https://example.com/score#fragment"},
		{name: "backslash", value: "https://example.com\\@other.example/score"},
		{name: "csp injection host", value: "https://example.com;script-src/score"},
		{name: "invalid port", value: "https://example.com:0/score"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tt.name, " ", "_")+".yaml")
			yamlData := "global:\n  game_score_url: " + strconv.Quote(tt.value) + "\n"
			if err := os.WriteFile(path, []byte(yamlData), 0644); err != nil {
				t.Fatal(err)
			}

			cfg, err := Load(path)
			if tt.valid {
				if err != nil {
					t.Fatalf("Load() unexpected error: %v", err)
				}
				if cfg.Global.GameScoreURL != tt.value {
					t.Errorf("game_score_url = %q, want %q", cfg.Global.GameScoreURL, tt.value)
				}
				origin, err := GameScoreURLOrigin(tt.value)
				if err != nil {
					t.Fatalf("GameScoreURLOrigin() unexpected error: %v", err)
				}
				if origin != tt.origin {
					t.Errorf("GameScoreURLOrigin() = %q, want %q", origin, tt.origin)
				}
				return
			}
			if err == nil {
				t.Fatal("Load() succeeded for invalid game_score_url")
			}
		})
	}
}

// A database host that is an IP address in brackets, as a URL writes one,
// loads as the bare address: the drivers bracket an IPv6 address themselves
// when they join it with the port. A MySQL socket path (port 0) and anything
// that is not an address keep their brackets.
func TestLoadUnbracketsDatabaseHosts(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		mysql, pg      string
	}{
		{"bracketed IPv6", "mysql:\n    host: \"[::1]\"\n  postgres:\n    host: \"[::1]\"\n", "::1", "::1"},
		{"bare IPv6", "mysql:\n    host: \"::1\"\n  postgres:\n    host: \"::1\"\n", "::1", "::1"},
		{"bracketed IPv6 with a zone", "mysql:\n    host: \"[fe80::1%eth0]\"\n", "fe80::1%eth0", "localhost"},
		{"bracketed IPv4", "mysql:\n    host: \"[192.0.2.1]\"\n", "192.0.2.1", "localhost"},
		{"IPv4", "mysql:\n    host: 192.0.2.1\n  postgres:\n    host: 192.0.2.1\n", "192.0.2.1", "192.0.2.1"},
		{"a name", "mysql:\n    host: db.example.com\n  postgres:\n    host: db.example.com\n", "db.example.com", "db.example.com"},
		{"a name in brackets", "mysql:\n    host: \"[db.example.com]\"\n", "[db.example.com]", "localhost"},
		{"a MySQL socket path", "mysql:\n    host: \"[::1]\"\n    port: 0\n", "[::1]", "localhost"},
		{"a PostgreSQL host list", "postgres:\n    host: \"[::1],db.example.com,[2001:db8::5],/run/postgresql\"\n", "localhost",
			"::1,db.example.com,2001:db8::5,/run/postgresql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			yaml := fmt.Sprintf("storage:\n  directory: %s\napplications:\n  %s", dir, tc.settings)
			if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Applications.Mysql.Host; got != tc.mysql {
				t.Errorf("applications.mysql.host = %q, want %q", got, tc.mysql)
			}
			if got := cfg.Applications.Postgres.Host; got != tc.pg {
				t.Errorf("applications.postgres.host = %q, want %q", got, tc.pg)
			}
		})
	}
}

// MySQL TLS settings that would protect the connection less than they read
// are refused: an unknown mode, a CA file no mode uses, TLS on a Unix socket,
// verify-ca without its CA, verify-full without a name to check. A disabled
// collector's settings are left alone, and the default is plaintext.
func TestLoadValidatesMysqlTLS(t *testing.T) {
	if mode := DefaultConfig().Applications.Mysql.SSLMode; mode != "disable" {
		t.Fatalf("default applications.mysql.sslmode = %q, want disable", mode)
	}
	for _, tc := range []struct {
		name, mysql string
		wantErr     string
	}{
		{"default", "enabled: true", ""},
		{"disable", "enabled: true\n    sslmode: disable", ""},
		{"require", "enabled: true\n    sslmode: require", ""},
		{"require with a CA", "enabled: true\n    sslmode: require\n    sslrootcert: /etc/kula/ca.pem", ""},
		{"verify-ca", "enabled: true\n    sslmode: verify-ca\n    sslrootcert: /etc/kula/ca.pem", ""},
		{"verify-full against the system CAs", "enabled: true\n    host: db.example.com\n    sslmode: verify-full", ""},
		{"verify-full with a CA", "enabled: true\n    host: db.example.com\n    sslmode: verify-full\n    sslrootcert: /etc/kula/ca.pem", ""},
		{"disabled collector", "enabled: false\n    sslmode: bogus", ""},
		{"unknown mode", "enabled: true\n    sslmode: VERIFY_IDENTITY", "is not one of"},
		{"prefer", "enabled: true\n    sslmode: prefer", "is not one of"},
		{"CA without TLS", "enabled: true\n    sslrootcert: /etc/kula/ca.pem", "does not use TLS"},
		{"Unix socket", "enabled: true\n    host: /run/mysqld/mysqld.sock\n    port: 0\n    sslmode: require", "Unix socket"},
		{"verify-ca against the system CAs", "enabled: true\n    sslmode: verify-ca", "needs sslrootcert"},
		{"verify-full without a host", "enabled: true\n    host: \"\"\n    sslmode: verify-full", "needs host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			yaml := fmt.Sprintf("storage:\n  directory: %s\napplications:\n  mysql:\n    %s\n", dir, tc.mysql)
			if err := os.WriteFile(path, []byte(yaml), 0644); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("Load() = %v, want no error", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("Load() = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestLoadKeepsTheAssistantOnThisMachine: Kula sends the host's metrics to
// ollama.url, so an assistant that is turned on may only be a loopback one.
func TestLoadKeepsTheAssistantOnThisMachine(t *testing.T) {
	ownStorage(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, tt := range []struct {
		enabled bool
		url     string
		loads   bool
	}{
		{true, "http://localhost:11434", true},
		{true, "http://127.0.0.1:11434", true},
		{true, "http://[::1]:11434", true},
		{true, "http://ollama.example.com:11434", false},
		{true, "http://localhost.example.com:11434", false},
		{true, "http://localhost@192.0.2.1:11434", false},
		{false, "http://ollama.example.com:11434", true}, // never contacted
	} {
		if err := os.WriteFile(path, fmt.Appendf(nil, "ollama: {enabled: %v, url: %q}", tt.enabled, tt.url), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); (err == nil) != tt.loads {
			t.Errorf("Load() with ollama enabled=%v at %s: %v, want it to load: %v", tt.enabled, tt.url, err, tt.loads)
		}
	}
}
