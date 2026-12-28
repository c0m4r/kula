package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Global       GlobalConfig       `yaml:"global"`
	Collection   CollectionConfig   `yaml:"collection"`
	Storage      StorageConfig      `yaml:"storage"`
	Backup       BackupConfig       `yaml:"backup"`
	Web          WebConfig          `yaml:"web"`
	Applications ApplicationsConfig `yaml:"applications"`
	TUI          TUIConfig          `yaml:"tui"`
	Ollama       OllamaConfig       `yaml:"ollama"`
}

type GlobalConfig struct {
	Hostname       string `yaml:"hostname"`
	ShowSystemInfo bool   `yaml:"show_system_info"`
	// ShowSystemDetails controls the storage, network, connected-device and
	// sensor inventory in the system info page and its API. Disabled by
	// default: those sections describe the host in more detail than OS,
	// kernel and architecture alone.
	ShowSystemDetails bool   `yaml:"show_system_details"`
	ShowVersion       bool   `yaml:"show_version"`
	DefaultTheme      string `yaml:"default_theme"`
	EasterEgg         bool   `yaml:"easter_egg"`
	GameScoreURL      string `yaml:"game_score_url"`
}

type CollectionConfig struct {
	Interval time.Duration `yaml:"interval"`
	// DiskTempInterval and PowerSupplyInterval are how often disk
	// temperatures and power supplies are read: each NVMe temperature read
	// sends the drive a SMART command, each battery read is a round trip to
	// the embedded controller. A multiple of Interval; the samples in between
	// repeat the last reading. Zero (omitted) means DefaultReadingInterval,
	// or Interval when that is longer; Load fills it in.
	DiskTempInterval    time.Duration `yaml:"disk_temp_interval"`
	PowerSupplyInterval time.Duration `yaml:"power_supply_interval"`
	// ProcessInterval is how often processes are counted: that opens a file
	// per process, most of what a sample costs. Like the two above, with
	// DefaultProcessInterval.
	ProcessInterval time.Duration `yaml:"process_interval"`
	Devices         []string      `yaml:"devices"`
	MountPoints     []string      `yaml:"mountpoints"`
	Interfaces      []string      `yaml:"interfaces"`
	// MountsDetection controls how mount points are detected.
	// Options: "auto" (default), "host", "self"
	MountsDetection string `yaml:"mounts_detection"`
	// DebugLog enables verbose debug logging for device/interface/filesystem
	// discovery. Activated when web.logging.level = "debug". Not exposed in YAML.
	DebugLog bool `yaml:"-"`
}

// DefaultReadingInterval is how often disk temperatures and power supplies
// are read when the config does not say.
const DefaultReadingInterval = 10 * time.Second

// DefaultProcessInterval is how often processes are counted when the config
// does not say.
const DefaultProcessInterval = 5 * time.Second

// ReadingInterval resolves a configured reading interval: zero means def,
// rounded down to a multiple of the collection interval, and no reading is
// taken more often than every collection interval.
func ReadingInterval(configured, def, interval time.Duration) time.Duration {
	if configured <= 0 {
		configured = def
		if interval > 0 {
			configured -= def % interval
		}
	}
	return max(configured, interval)
}

type StorageConfig struct {
	Directory string       `yaml:"directory"`
	Tiers     []TierConfig `yaml:"tiers"`
}

type TierConfig struct {
	Resolution time.Duration `yaml:"resolution"`
	MaxSize    string        `yaml:"max_size"`
	MaxBytes   int64         `yaml:"-"`
}

// BackupConfig controls periodic snapshots of the storage tier files into
// <storage.directory>/backup. Each run writes a timestamped sub-directory
// (e.g. 20060102-150405) containing a consistent copy of tier_0.dat ..
// tier_<maxtier-1>.dat. Disabled by default.
type BackupConfig struct {
	// Enabled toggles the backup scheduler. Default false.
	Enabled bool `yaml:"enabled"`
	// Cron is a standard 5-field crontab expression (minute hour dom month dow)
	// controlling when backups run. Default "0 0 * * *" (every midnight).
	Cron string `yaml:"cron"`
	// MaxTier is the number of tiers to back up, counting from the raw tier.
	// 1 backs up only tier_0.dat, 2 adds tier_1.dat, 3 adds tier_2.dat, etc.
	// Default 3.
	MaxTier int `yaml:"maxtier"`
	// Retention is how long backups are kept before being pruned. Supports the
	// suffixes s, m, h, d (e.g. "1d", "12h"). Default "1d". Empty disables
	// pruning.
	Retention string `yaml:"retention"`
	// Compress gzips each backed-up tier file (tier_N.dat.gz). Default true.
	Compress bool `yaml:"compress"`
	// RetentionDur is the parsed form of Retention, populated at load time.
	RetentionDur time.Duration `yaml:"-"`
}

type WebConfig struct {
	Enabled                bool                `yaml:"enabled"`
	UI                     bool                `yaml:"ui"`
	Listen                 string              `yaml:"listen"`
	Port                   int                 `yaml:"port"`
	UnixSocket             string              `yaml:"unix_socket"`      // if set, listen on this Unix socket and do not bind TCP
	UnixSocketMode         string              `yaml:"unix_socket_mode"` // octal permissions for the socket file (default "0660")
	TLS                    TLSConfig           `yaml:"tls"`
	Auth                   AuthConfig          `yaml:"auth"`
	PrometheusMetrics      MetricsConfig       `yaml:"prometheus_metrics"`
	JoinMetrics            bool                `yaml:"join_metrics"`
	DefaultAggregation     string              `yaml:"default_aggregation"`
	Logging                LogConfig           `yaml:"logging"`
	TrustProxy             bool                `yaml:"trust_proxy"`
	EnableCompression      bool                `yaml:"enable_compression"`
	MinifyAssets           bool                `yaml:"minify_assets"` // serve embedded CSS/JS minified at startup
	Graphs                 GraphConfig         `yaml:"graphs"`
	Appearance             AppearanceConfig    `yaml:"appearance"`
	Accessibility          AccessibilityConfig `yaml:"accessibility"`
	Lang                   LangConfig          `yaml:"lang"`
	Version                string              `yaml:"-"` // injected at runtime, not from config file
	OS                     string              `yaml:"-"`
	Kernel                 string              `yaml:"-"`
	Arch                   string              `yaml:"-"`
	MaxWebsocketConns      int                 `yaml:"max_websocket_conns"`
	MaxWebsocketConnsPerIP int                 `yaml:"max_websocket_conns_per_ip"`
	Security               SecurityConfig      `yaml:"security"`
	// BasePath mounts every HTTP route (UI, API, WebSocket, /metrics, /health)
	// under this URL sub-path, e.g. "/kula". Empty (default) serves at the
	// root unchanged. Normalized at load time: leading slash enforced, trailing
	// slash stripped, "/" collapses to "".
	BasePath string `yaml:"base_path"`
}

// TLSConfig makes the TCP listener an HTTPS one, served by Kula itself. The
// protocol is not configurable: TLS 1.3 only, so no legacy version or cipher
// suite can be enabled by a setting.
type TLSConfig struct {
	// Enabled serves HTTPS on web.listen and web.port. Default false. Kula
	// does not start without a certificate it can present.
	Enabled bool `yaml:"enabled"`
	// Cert is the absolute path of the PEM certificate chain, the server's
	// certificate first. Kula presents a renewed one without a restart.
	// With neither Cert nor Key, Kula makes a self-signed certificate, keeps
	// it in the storage directory and renews it itself.
	Cert string `yaml:"cert"`
	// Key is the absolute path of the certificate's PEM private key.
	Key string `yaml:"key"`
	// RedirectHTTP answers a plain HTTP request sent to the HTTPS port with
	// a redirect to the same URL over https, for someone who follows an old
	// link. Default true. A request that is not a GET or HEAD, or carries
	// credentials, is refused instead. When false, no plain request is
	// answered with anything but net/http's own 400, or a closed connection.
	RedirectHTTP bool `yaml:"redirect_http"`
	// HSTS sends Strict-Transport-Security on the HTTPS listener. Default
	// false: a browser that trusts the certificate then insists on HTTPS for
	// the host name, on every port and for its subdomains, for a year, which
	// is the operator's to ask for. It does not change what Kula sends behind
	// a trusted proxy (web.trust_proxy), where the header follows
	// X-Forwarded-Proto as it did before web.tls.
	HSTS bool `yaml:"hsts"`
}

// SecurityConfig groups HTTP security features that can be relaxed for
// deployments behind a trusted reverse proxy, embedded in an iframe, or
// accessed from another origin via a browser. Defaults keep the original
// hardened behavior unchanged.
type SecurityConfig struct {
	// Headers controls whether response security headers
	// (Content-Security-Policy, X-Content-Type-Options, Referrer-Policy,
	// Permissions-Policy, Strict-Transport-Security) are emitted. Default true.
	Headers bool `yaml:"headers"`
	// FrameProtection controls whether Kula is protected from being rendered
	// inside an <iframe>. When true (default), X-Frame-Options: DENY is sent
	// and CSP includes "frame-ancestors 'none'". Set to false to allow
	// embedding Kula in an iframe.
	FrameProtection bool `yaml:"frame_protection"`
	// OriginValidation controls the same-origin Origin/Referer check on
	// state-changing HTTP requests and the WebSocket upgrade origin check.
	// Default true.
	OriginValidation bool `yaml:"origin_validation"`
	// AllowedOrigins is a list of exact origin URLs (scheme + host[:port])
	// allowed to access the API cross-origin. When non-empty Kula emits CORS
	// response headers for matching origins, accepts them in
	// OriginValidation, and switches session cookies to SameSite=None;Secure.
	AllowedOrigins []string `yaml:"allowed_origins"`
	// AllowedHosts lists further Host names Kula answers while auth is
	// disabled, and on a /metrics without a bearer token, besides IP
	// addresses, localhost, single-label names, local-only domains and the
	// machine's names (DNS rebinding protection). "*" answers any Host.
	// Normalized at load: lowercase, no trailing dot or port.
	AllowedHosts []string `yaml:"allowed_hosts"`
}

type MetricsConfig struct {
	Enabled bool   `yaml:"enabled"`
	Token   string `yaml:"token"`
}

// AppearanceConfig holds the server-side defaults for the web dashboard's
// layout chrome. Every value is only a default: visitors can override it for
// their own browser from the customization menu in the header, and their
// choice is kept in localStorage. Clearing an override falls back to these
// values, so changing them here moves everyone who never opted out.
type AppearanceConfig struct {
	// StickyTopbar keeps the header and the time/aggregation controls pinned
	// to the top of the viewport while scrolling, unless they would take more
	// than a third of its height. Default true.
	StickyTopbar bool `yaml:"sticky_topbar"`
	// Gauges shows the CPU/RAM/SWAP/load/network gauge row above the charts.
	// Default true.
	Gauges bool `yaml:"gauges"`
}

// Bounds for AccessibilityConfig.TextSize, in percent of the default root
// font size. The dashboard's customization menu steps between them by
// TextSizeStep and clamps to the same range.
const (
	MinTextSize     = 50
	MaxTextSize     = 300
	DefaultTextSize = 100
	TextSizeStep    = 10
)

// AccessibilityConfig holds the server-side defaults for the web dashboard's
// accessibility options. Like AppearanceConfig these are defaults only and are
// overridable per browser from the customization menu. All default to false:
// each one trades some visual density for legibility, so they are opt-in --
// except two that are also on, whatever is set here, when the browser asks for
// them: high contrast (prefers-contrast: more), until the visitor turns it off,
// and reduced motion (prefers-reduced-motion).
type AccessibilityConfig struct {
	// HighContrast raises text, border and chart-grid contrast in both the
	// dark and the light theme, and darkens the chart lines in the light one.
	// Default false.
	HighContrast bool `yaml:"high_contrast"`
	// ReduceMotion disables transitions, animations and smooth scrolling.
	// Default false.
	ReduceMotion bool `yaml:"reduce_motion"`
	// TextSize scales the root font size, and with it the whole rem-based
	// layout, as a percentage of the default. 100 leaves it unchanged.
	// Values outside MinTextSize..MaxTextSize are rejected at load time.
	TextSize int `yaml:"text_size"`
	// FocusOutline draws a thick, high-visibility outline around the focused
	// element for keyboard navigation. Default false.
	FocusOutline bool `yaml:"focus_outline"`
	// RemovedUnderlineLinks takes the underline_links setting of Kula before
	// 0.24.0, whose example config had it, and does nothing: without it, a
	// config made from that example would be refused.
	RemovedUnderlineLinks bool `yaml:"underline_links,omitempty"`
}

type GraphConfig struct {
	CPUTemp  GraphMaxConfig   `yaml:"cpu_temp"`
	DiskTemp GraphMaxConfig   `yaml:"disk_temp"`
	GPUTemp  GraphMaxConfig   `yaml:"gpu_temp"`
	Network  GraphMaxConfig   `yaml:"network"`
	Split    GraphSplitConfig `yaml:"split"`
}

type GraphMaxConfig struct {
	MaxMode  string  `yaml:"max_mode"` // "off", "on", "auto"
	MaxValue float64 `yaml:"max_value"`
}

type GraphSplitConfig struct {
	Network   bool `yaml:"network"`
	DiskIo    bool `yaml:"disk_io"`
	DiskSpace bool `yaml:"disk_space"`
	DiskTemp  bool `yaml:"disk_temp"`
	Gpu       bool `yaml:"gpu"`
}

type LangConfig struct {
	Default string `yaml:"default"`
	Force   bool   `yaml:"force"`
}

// normalize takes "zh", which zh-Hans was called before 0.24.0.
func (c *LangConfig) normalize() {
	if c.Default == "zh" {
		c.Default = "zh-Hans"
	}
}

type LogConfig struct {
	Enabled bool   `yaml:"enabled"`
	Level   string `yaml:"level"` // "access", "perf", or "debug"
}

type AuthConfig struct {
	Enabled        bool          `yaml:"enabled"`
	Username       string        `yaml:"username"`
	PasswordHash   string        `yaml:"password_hash"`
	PasswordSalt   string        `yaml:"password_salt"`
	SessionTimeout time.Duration `yaml:"session_timeout"`
	// SessionMaxLifetime is the absolute ceiling on a session's life, measured
	// from login. SessionTimeout only bounds *idle* time and slides forward on
	// every validated request, so without this ceiling a token that is used once
	// per timeout window — which an open dashboard tab does by itself over the
	// WebSocket — never expires. Zero or negative opts out and restores the old
	// indefinitely renewable behaviour.
	SessionMaxLifetime time.Duration `yaml:"session_max_lifetime"`
	Argon2             Argon2Config  `yaml:"argon2"`
	Users              []UserConfig  `yaml:"users"`
}

type UserConfig struct {
	Username     string `yaml:"username"`
	PasswordHash string `yaml:"password_hash"`
	PasswordSalt string `yaml:"password_salt"`
}

type Argon2Config struct {
	Time    uint32 `yaml:"time"`
	Memory  uint32 `yaml:"memory"` // memory in KB
	Threads uint8  `yaml:"threads"`
}

type TUIConfig struct {
	RefreshRate time.Duration `yaml:"refresh_rate"`
}

// OllamaConfig controls the optional Ollama LLM integration for AI-powered
// metric analysis. When enabled, the backend proxies requests to the local
// Ollama instance and streams responses to both the web UI and TUI.
type OllamaConfig struct {
	Enabled bool   `yaml:"enabled"`
	URL     string `yaml:"url"`     // e.g. http://localhost:11434
	Model   string `yaml:"model"`   // e.g. llama3
	Timeout string `yaml:"timeout"` // e.g. 120s
}

// ApplicationsConfig groups monitoring modules for external applications.
type ApplicationsConfig struct {
	Nginx      NginxConfig                     `yaml:"nginx"`
	Apache2    Apache2Config                   `yaml:"apache2"`
	Containers ContainersConfig                `yaml:"containers"`
	Postgres   PostgresConfig                  `yaml:"postgres"`
	Mysql      MysqlConfig                     `yaml:"mysql"`
	Custom     map[string][]CustomMetricConfig `yaml:"custom"`
	// CustomStaleAfter is how long a custom chart group keeps reporting its last
	// values after its producer stops pushing; once exceeded the feed is dropped
	// so the chart shows a gap rather than a frozen line. Zero = derive from
	// collection.interval. Example: custom_stale_after: 10s
	CustomStaleAfter time.Duration `yaml:"custom_stale_after"`
}

// CustomMetricConfig defines a single metric line within a custom chart group.
// Multiple metrics with different names form separate lines in the same chart.
type CustomMetricConfig struct {
	Name string  `yaml:"name"`
	Unit string  `yaml:"unit"`
	Max  float64 `yaml:"max"`
}

// NginxConfig controls monitoring via the nginx stub_status module.
// The status_url should point to the stub_status endpoint, e.g.
// http://localhost/status
type NginxConfig struct {
	Enabled   bool   `yaml:"enabled"`
	StatusURL string `yaml:"status_url"`
}

// Apache2Config controls monitoring via the Apache2 mod_status module.
// The status_url should point to the auto-format endpoint, e.g.
// http://localhost/server-status?auto
// Requires: a2enmod status + httpd.conf: SetHandler server-status
type Apache2Config struct {
	Enabled   bool   `yaml:"enabled"`
	StatusURL string `yaml:"status_url"`
}

// ContainersConfig controls Docker/Podman container monitoring.
// Discovery uses the container runtime API socket. If the socket is
// unavailable, it falls back to cgroups-based discovery (without container
// name mapping). The active mode is logged at startup.
type ContainersConfig struct {
	Enabled    bool     `yaml:"enabled"`
	SocketPath string   `yaml:"socket_path"` // default: auto-detect docker/podman
	Containers []string `yaml:"containers"`  // filter by name/id; empty = all
}

// PostgresConfig controls PostgreSQL database monitoring.
// Connects via database/sql + lib/pq. Supports both TCP and Unix socket.
// For Unix socket connections, set host to the socket directory
// (e.g. /var/run/postgresql) and leave port as 0. An IPv6 address may be
// written with or without brackets; Load removes them.
type PostgresConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	DBName   string `yaml:"dbname"`
	SSLMode  string `yaml:"sslmode"`
}

// MysqlConfig controls MySQL database monitoring.
// Connects via database/sql + go-sql-driver/mysql. Supports both TCP and Unix socket.
// For Unix socket connections, set host to the socket path (e.g. /var/run/mysqld/mysqld.sock)
// and leave port as 0. Over TCP, an IPv6 address may be written with or without
// brackets; Load removes them.
type MysqlConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	DBName   string `yaml:"dbname"`
	// SSLMode is TLS over TCP, named as for PostgreSQL: disable (default),
	// require (encrypted, certificate not checked), verify-ca (certificate
	// chains to SSLRootCert or the system CAs) or verify-full (and names Host).
	SSLMode string `yaml:"sslmode"`
	// SSLRootCert is a PEM file of the CA certificates to check the server
	// against instead of the system ones; require then checks it as verify-ca.
	SSLRootCert string `yaml:"sslrootcert"`
}

func isWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".kula-write-test-*")
	if err != nil {
		return false
	}
	_ = f.Close()
	_ = os.Remove(f.Name())
	return true
}

func DefaultConfig() *Config {
	return &Config{
		Global: GlobalConfig{
			ShowSystemInfo: true,
			// ShowSystemDetails defaults to false (zero value) so a fresh
			// install exposes the host inventory only when asked for.
			ShowVersion:  true,
			DefaultTheme: "auto",
			EasterEgg:    true,
		},
		Collection: CollectionConfig{
			Interval:        time.Second,
			MountsDetection: "auto",
		},
		Storage: StorageConfig{
			Directory: "/var/lib/kula",
			Tiers: []TierConfig{
				{Resolution: time.Second, MaxSize: "250MB"},
				{Resolution: time.Minute, MaxSize: "150MB"},
				{Resolution: 5 * time.Minute, MaxSize: "50MB"},
			},
		},
		Backup: BackupConfig{
			Enabled:   false,
			Cron:      "0 0 * * *",
			MaxTier:   3,
			Retention: "1d",
			Compress:  true,
		},
		Web: WebConfig{
			Enabled:        true,
			UI:             true,
			Listen:         "",
			Port:           27960,
			UnixSocket:     "",
			UnixSocketMode: "0660",
			TLS:            TLSConfig{RedirectHTTP: true},
			PrometheusMetrics: MetricsConfig{
				Enabled: false,
			},
			JoinMetrics:        false,
			DefaultAggregation: "avg",
			Auth: AuthConfig{
				SessionTimeout:     24 * time.Hour,
				SessionMaxLifetime: 7 * 24 * time.Hour,
				Argon2: Argon2Config{
					Time:    3,
					Memory:  32 * 1024,
					Threads: 4,
				},
			},
			Logging: LogConfig{
				Enabled: true,
				Level:   "perf",
			},
			EnableCompression: true,
			MinifyAssets:      true,
			Graphs: GraphConfig{
				CPUTemp:  GraphMaxConfig{MaxMode: "off", MaxValue: 100}, // 100 Celsius
				DiskTemp: GraphMaxConfig{MaxMode: "off", MaxValue: 100},
				GPUTemp:  GraphMaxConfig{MaxMode: "off", MaxValue: 100},
				Network:  GraphMaxConfig{MaxMode: "off", MaxValue: 1000}, // 1000 Mbps
			},
			Appearance: AppearanceConfig{
				StickyTopbar: true,
				Gauges:       true,
			},
			Accessibility: AccessibilityConfig{
				HighContrast: false,
				ReduceMotion: false,
				TextSize:     DefaultTextSize,
				FocusOutline: false,
			},
			Lang: LangConfig{
				Default: "en",
				Force:   false,
			},
			MaxWebsocketConns:      100,
			MaxWebsocketConnsPerIP: 5,
			Security: SecurityConfig{
				Headers:          true,
				FrameProtection:  true,
				OriginValidation: true,
			},
		},
		Applications: ApplicationsConfig{
			Nginx: NginxConfig{
				Enabled:   false,
				StatusURL: "http://localhost/status",
			},
			Apache2: Apache2Config{
				Enabled:   false,
				StatusURL: "http://localhost/server-status?auto",
			},
			Containers: ContainersConfig{
				Enabled: true,
				// SocketPath empty = auto-detect: try docker, then podman
			},
			Postgres: PostgresConfig{
				Enabled: false,
				Host:    "localhost",
				Port:    5432,
				User:    "kula_monitor",
				DBName:  "postgres",
				SSLMode: "disable",
			},
			Mysql: MysqlConfig{
				Enabled: false,
				Host:    "localhost",
				Port:    3306,
				User:    "kula_monitor",
				DBName:  "",
				SSLMode: "disable",
			},
		},
		TUI: TUIConfig{
			RefreshRate: time.Second,
		},
		Ollama: OllamaConfig{
			Enabled: false,
			URL:     "http://localhost:11434",
			Model:   "llama3",
			Timeout: "120s",
		},
	}
}

// Load reads the configuration from path, falling back to defaults when the
// file does not exist. Use LoadRequired when the path was explicitly requested
// by the user and a missing file should be treated as a fatal error.
func Load(path string) (*Config, error) {
	return load(path, false)
}

// unknownSetting matches yaml.v3's message for a key the schema lacks.
var unknownSetting = regexp.MustCompile(`field (\S+) not found in type \S+`)

// decodeStrict decodes a config file into cfg, refusing any key the schema
// does not have. An ignored key fails open: a misspelled `web.auth.enable:
// true` would start Kula with authentication off. Every config.example.yaml
// Kula has shipped decodes this way.
func decodeStrict(data []byte, cfg any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(cfg)
	if errors.Is(err, io.EOF) {
		return nil // an empty file: every setting at its default
	}
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) {
		for i, msg := range typeErr.Errors {
			typeErr.Errors[i] = unknownSetting.ReplaceAllString(msg, `unknown setting "$1"`)
		}
	}
	return err
}

// LoadRequired behaves like Load but fails if the config file is missing or
// unreadable, so an explicitly specified -config path can't be silently
// ignored.
func LoadRequired(path string) (*Config, error) {
	return load(path, true)
}

func load(path string, mustExist bool) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err == nil {
		if err := decodeStrict(data, cfg); err != nil {
			return nil, fmt.Errorf("parsing config %q: %w", path, err)
		}
	} else if mustExist {
		return nil, fmt.Errorf("reading config %q: %w", path, err)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading config: %w", err)
	}

	// Override with environment variables
	if listen := os.Getenv("KULA_LISTEN"); listen != "" {
		cfg.Web.Listen = listen
	}
	if sock := os.Getenv("KULA_UNIX_SOCKET"); sock != "" {
		cfg.Web.UnixSocket = sock
	}
	if portStr := os.Getenv("KULA_PORT"); portStr != "" {
		if port64, err := strconv.ParseInt(portStr, 10, 32); err == nil {
			port := int(port64)
			if port > 0 && port <= 65535 {
				cfg.Web.Port = port
			} else {
				log.Printf("Warning: KULA_PORT %d out of range (1-65535), ignoring", port)
			}
		} else {
			log.Printf("Warning: invalid KULA_PORT %q: %v", portStr, err)
		}
	}
	if level, set := os.LookupEnv("KULA_LOGLEVEL"); set {
		if level != "" {
			cfg.Web.Logging.Enabled = true
			cfg.Web.Logging.Level = level
		} else {
			cfg.Web.Logging.Enabled = false
		}
	}
	if md := os.Getenv("KULA_MOUNTS_DETECTION"); md != "" {
		cfg.Collection.MountsDetection = md
	}
	if dir := os.Getenv("KULA_DIRECTORY"); dir != "" {
		cfg.Storage.Directory = dir
	}
	if pass := os.Getenv("KULA_POSTGRES_PASSWORD"); pass != "" {
		cfg.Applications.Postgres.Password = pass
	}
	if pass := os.Getenv("KULA_MYSQL_PASSWORD"); pass != "" {
		cfg.Applications.Mysql.Password = pass
	}
	if bp, set := os.LookupEnv("KULA_BASE_PATH"); set {
		cfg.Web.BasePath = bp
	}

	normalized, err := normalizeBasePath(cfg.Web.BasePath)
	if err != nil {
		return nil, err
	}
	cfg.Web.BasePath = normalized
	cfg.Web.Lang.normalize()

	if cfg.Storage.Directory, err = storageDirectory(cfg.Storage.Directory, "kula"); err != nil {
		return nil, err
	}

	if err := cfg.parseMaxBytes(); err != nil {
		return nil, err
	}

	if err := cfg.validateTiers(); err != nil {
		return nil, err
	}

	if err := cfg.validateReadingIntervals(); err != nil {
		return nil, err
	}

	if err := cfg.validateBackup(); err != nil {
		return nil, err
	}

	if err := cfg.validateTextSize(); err != nil {
		return nil, err
	}

	if err := cfg.validateWebLimits(); err != nil {
		return nil, err
	}

	if err := cfg.validateWebTLS(); err != nil {
		return nil, err
	}

	if err := cfg.normalizeAllowedOrigins(); err != nil {
		return nil, err
	}

	if err := cfg.normalizeAllowedHosts(); err != nil {
		return nil, err
	}

	cfg.normalizeDatabaseHosts()

	if err := cfg.validateMysqlTLS(); err != nil {
		return nil, err
	}

	if cfg.Ollama.Enabled {
		if err := validateOllamaURL(cfg.Ollama.URL); err != nil {
			return nil, err
		}
	}

	if _, err := GameScoreURLOrigin(cfg.Global.GameScoreURL); err != nil {
		return nil, fmt.Errorf("invalid global.game_score_url: %w", err)
	}

	return cfg, nil
}

// normalizeDatabaseHosts drops the square brackets around an IP address in
// the database hosts. "[::1]" is how a URL writes ::1, and the drivers add
// brackets of their own when they join host and port, so a bracketed host
// would reach them as "[[::1]]". Done here, the connection, its log label, the
// certificate name check and the sandbox grant all see the bare address. A
// MySQL host with port 0 is a socket path and is left as it is; a PostgreSQL
// host may be a comma-separated list.
func (c *Config) normalizeDatabaseHosts() {
	if my := &c.Applications.Mysql; my.Port != 0 {
		my.Host = unbracketIP(my.Host)
	}
	pg := &c.Applications.Postgres
	hosts := strings.Split(pg.Host, ",")
	for i, host := range hosts {
		hosts[i] = unbracketIP(host)
	}
	pg.Host = strings.Join(hosts, ",")
}

// unbracketIP returns the address inside host when host is an IP address in
// square brackets, and host unchanged otherwise.
func unbracketIP(host string) string {
	if inner, ok := strings.CutPrefix(host, "["); ok {
		if inner, ok := strings.CutSuffix(inner, "]"); ok {
			if _, err := netip.ParseAddr(inner); err == nil {
				return inner
			}
		}
	}
	return host
}

// validateMysqlTLS refuses MySQL TLS settings that would protect the
// connection less than they read: an unknown sslmode, an sslrootcert that no
// mode uses, TLS on a Unix socket (which needs none), verify-ca without the
// CA to check against (against the system CAs, any publicly issued
// certificate would pass), or verify-full without a host name to check. A
// disabled collector is left alone.
func (c *Config) validateMysqlTLS() error {
	m := c.Applications.Mysql
	if !m.Enabled {
		return nil
	}
	switch m.SSLMode {
	case "", "disable":
		if m.SSLRootCert != "" {
			return fmt.Errorf("applications.mysql.sslrootcert is set, but sslmode %q does not use TLS (use verify-full or verify-ca)", m.SSLMode)
		}
		return nil
	case "require", "verify-ca", "verify-full":
	default:
		return fmt.Errorf("applications.mysql.sslmode %q is not one of disable, require, verify-ca, verify-full", m.SSLMode)
	}
	switch {
	case m.Port == 0:
		return fmt.Errorf("applications.mysql.sslmode %q applies to TCP; a Unix socket (port 0) is local and needs no TLS (use disable)", m.SSLMode)
	case m.SSLMode == "verify-ca" && m.SSLRootCert == "":
		return fmt.Errorf("applications.mysql.sslmode %q needs sslrootcert, the CA that issued the server's certificate (to check against the system CAs, use verify-full)", m.SSLMode)
	case m.SSLMode == "verify-full" && m.Host == "":
		return fmt.Errorf("applications.mysql.sslmode %q needs host, the name the server's certificate is checked against", m.SSLMode)
	}
	return nil
}

// GameScoreURLOrigin validates a game score endpoint and returns its origin
// for use in a Content-Security-Policy source list. Score submission happens
// in the browser, so the endpoint must use HTTP(S) and cannot carry credentials.
func GameScoreURLOrigin(rawURL string) (string, error) {
	if rawURL == "" {
		return "", nil
	}
	// ParseRequestURI intentionally leaves fragments in the request target.
	// Browsers do not: they strip them before fetch. Reject raw fragments and
	// backslashes to avoid server/browser URL parser differences.
	if strings.Contains(rawURL, "#") {
		return "", fmt.Errorf("must not include a fragment")
	}
	if strings.Contains(rawURL, "\\") {
		return "", fmt.Errorf("must not include a backslash")
	}

	u, err := url.ParseRequestURI(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("must use http or https")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("must include a host")
	}
	if u.User != nil {
		return "", fmt.Errorf("must not include user credentials")
	}
	if u.Fragment != "" {
		return "", fmt.Errorf("must not include a fragment")
	}
	if !validGameScoreHost(u.Hostname()) {
		return "", fmt.Errorf("host %q is invalid", u.Hostname())
	}
	if port := u.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("port %q is invalid", port)
		}
	}

	return strings.ToLower(u.Scheme) + "://" + u.Host, nil
}

func validGameScoreHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}

	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

// validateOllamaURL ensures the Ollama URL only targets loopback addresses
// to prevent SSRF via a maliciously crafted config file.
func validateOllamaURL(rawURL string) error {
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("ollama.url: invalid URL: %w", err)
	}
	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return fmt.Errorf("ollama.url: host %q is not a loopback address; only localhost, 127.0.0.1, or ::1 are allowed", host)
	}
	return nil
}

// normalizeBasePath validates and canonicalizes web.base_path.
//
// Returns "" for empty input or "/". Otherwise returns a path with a single
// leading "/" and no trailing "/". Rejects paths containing whitespace,
// control characters, "?", "#", "\\", or "." / ".." segments.
func normalizeBasePath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "", nil
	}
	for _, r := range p {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", fmt.Errorf("web.base_path: contains whitespace or control character")
		}
		switch r {
		case '?', '#', '\\':
			return "", fmt.Errorf("web.base_path: contains illegal character %q", r)
		}
	}
	// Ensure a single leading slash.
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	// Reject "//" and "/\" prefixes BEFORE any slash collapsing. The base path
	// is emitted into a redirect (Location header) and an HTML <base href>,
	// where a leading "//" or "/\" is interpreted by browsers as a
	// protocol-relative URL to another host (open redirect, CWE-601). A single
	// leading slash alone is not sufficient — the second character matters.
	if len(p) > 1 && (p[1] == '/' || p[1] == '\\') {
		return "", fmt.Errorf("web.base_path: must not start with %q", p[:2])
	}
	// Collapse interior repeated slashes and trim trailing slashes.
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	p = strings.TrimRight(p, "/")
	if p == "" || p == "/" {
		return "", nil
	}
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("web.base_path: invalid segment %q", seg)
		}
	}
	return p, nil
}

// validateTiers checks that collection.interval and storage.tiers form a
// consistent, ascending hierarchy with clean divisibility.
func (c *Config) validateTiers() error {
	tiers := c.Storage.Tiers
	if len(tiers) == 0 {
		return fmt.Errorf("at least one storage tier is required")
	}

	// Tier 0 resolution must equal the collection interval.
	if tiers[0].Resolution != c.Collection.Interval {
		return fmt.Errorf("storage.tiers[0].resolution (%s) must equal collection.interval (%s)",
			tiers[0].Resolution, c.Collection.Interval)
	}

	// Tier 0 allowed values: 50ms, 100ms, 250ms, 500ms, 1s, 2s, 5s, 10s, 15s, 30s.
	allowed := []time.Duration{
		// sub-second values for testing purposes
		// we do not support them officially
		50 * time.Millisecond,
		100 * time.Millisecond,
		250 * time.Millisecond,
		500 * time.Millisecond,
		// officially supported values
		time.Second,
		2 * time.Second,
		5 * time.Second,
		10 * time.Second,
		15 * time.Second,
		30 * time.Second,
	}
	valid := false
	for _, a := range allowed {
		if tiers[0].Resolution == a {
			valid = true
			break
		}
	}
	if !valid {
		return fmt.Errorf("storage.tiers[0].resolution (%s) must be one of: 1s, 2s, 5s, 10s, 15s, 30s",
			tiers[0].Resolution)
	}

	// Maximum aggregation ratio between consecutive tiers.
	// A ratio of 300 means at most 300 samples buffered in memory before
	// flushing to the next tier (e.g. 1s→5m = 300, 5s→1m = 12).
	const maxRatio = 300

	for i := 1; i < len(tiers); i++ {
		prev := tiers[i-1].Resolution
		curr := tiers[i].Resolution

		// Each tier must have a strictly higher resolution than the previous.
		if curr <= prev {
			return fmt.Errorf("storage.tiers[%d].resolution (%s) must be greater than tiers[%d].resolution (%s)",
				i, curr, i-1, prev)
		}

		// Higher tier must be evenly divisible by the previous tier.
		if curr%prev != 0 {
			return fmt.Errorf("storage.tiers[%d].resolution (%s) must be a multiple of tiers[%d].resolution (%s)",
				i, curr, i-1, prev)
		}

		// Ratio must not exceed maxRatio to limit memory usage and data
		// loss on shutdown (up to ratio-1 samples can be lost).
		ratio := int(curr / prev)
		if ratio > maxRatio {
			return fmt.Errorf("storage.tiers[%d].resolution (%s) / tiers[%d].resolution (%s) = %d exceeds maximum ratio of %d",
				i, curr, i-1, prev, ratio, maxRatio)
		}
	}

	return nil
}

// validateReadingIntervals fills in the disk temperature, power supply and
// process intervals left out and refuses one that is not a multiple of
// collection.interval, which validateTiers has already checked: a reading
// lands on a sample, so any other value would space readings unevenly.
func (c *Config) validateReadingIntervals() error {
	interval := c.Collection.Interval
	for _, r := range []struct {
		key   string
		value *time.Duration
		def   time.Duration
	}{
		{"collection.disk_temp_interval", &c.Collection.DiskTempInterval, DefaultReadingInterval},
		{"collection.power_supply_interval", &c.Collection.PowerSupplyInterval, DefaultReadingInterval},
		{"collection.process_interval", &c.Collection.ProcessInterval, DefaultProcessInterval},
	} {
		if *r.value == 0 {
			*r.value = ReadingInterval(0, r.def, interval)
			continue
		}
		if *r.value < interval || *r.value%interval != 0 {
			return fmt.Errorf("%s (%s) must be a multiple of collection.interval (%s)",
				r.key, *r.value, interval)
		}
	}
	return nil
}

// validateBackup checks and normalizes the backup settings. It parses the
// retention string into RetentionDur. Full validation of the cron expression
// is deferred to the backup scheduler. Skipped entirely when backup is
// disabled so an unused/blank section never blocks startup.
func (c *Config) validateBackup() error {
	if !c.Backup.Enabled {
		return nil
	}
	if c.Backup.MaxTier < 1 {
		return fmt.Errorf("backup.maxtier must be >= 1, got %d", c.Backup.MaxTier)
	}
	if c.Backup.Cron == "" {
		return fmt.Errorf("backup.cron must not be empty when backup is enabled")
	}
	dur, err := parseRetention(c.Backup.Retention)
	if err != nil {
		return fmt.Errorf("backup.retention: %w", err)
	}
	c.Backup.RetentionDur = dur
	return nil
}

// validateTextSize checks web.accessibility.text_size. An omitted key keeps
// the DefaultConfig value, so only an explicit out-of-range number fails here.
func (c *Config) validateTextSize() error {
	size := c.Web.Accessibility.TextSize
	if size < MinTextSize || size > MaxTextSize {
		return fmt.Errorf("web.accessibility.text_size must be between %d and %d, got %d",
			MinTextSize, MaxTextSize, size)
	}
	return nil
}

// validateWebLimits rejects values that load cleanly but break at runtime:
// Argon2id panics on zero time or threads (at login and in hash-password,
// whether or not auth is enabled), a non-positive session timeout expires
// every session as it is created, and a WebSocket limit below one refuses
// every live connection. The last two only matter with auth, and with the
// web server, enabled.
func (c *Config) validateWebLimits() error {
	a := c.Web.Auth
	if a.Argon2.Time < 1 {
		return fmt.Errorf("web.auth.argon2.time must be at least 1, got %d", a.Argon2.Time)
	}
	if a.Argon2.Threads < 1 {
		return fmt.Errorf("web.auth.argon2.threads must be at least 1, got %d", a.Argon2.Threads)
	}
	if a.Enabled && a.SessionTimeout <= 0 {
		return fmt.Errorf("web.auth.session_timeout must be positive, got %v", a.SessionTimeout)
	}
	if !c.Web.Enabled {
		return nil
	}
	if c.Web.MaxWebsocketConns < 1 {
		return fmt.Errorf("web.max_websocket_conns must be at least 1, got %d", c.Web.MaxWebsocketConns)
	}
	if c.Web.MaxWebsocketConnsPerIP < 1 {
		return fmt.Errorf("web.max_websocket_conns_per_ip must be at least 1, got %d", c.Web.MaxWebsocketConnsPerIP)
	}
	return nil
}

// validateWebTLS refuses a web.tls that could not serve HTTPS as written: a
// certificate without its key or a key without its certificate (with
// neither, Kula makes a self-signed one), a relative path (the sandbox grants
// the files by path, and a service's working directory is not the config's),
// or a Unix socket, which is local and whose proxy speaks to it in the clear.
// Kula must not fall back to plain HTTP for any of them. Whether the files
// hold a usable certificate is checked when the listener starts.
func (c *Config) validateWebTLS() error {
	t := c.Web.TLS
	if !t.Enabled || !c.Web.Enabled {
		return nil
	}
	switch {
	case t.Cert != "" && t.Key == "":
		return fmt.Errorf("web.tls.cert needs web.tls.key, the certificate's PEM private key (leave both out for a self-signed certificate Kula makes itself)")
	case t.Cert == "" && t.Key != "":
		return fmt.Errorf("web.tls.key needs web.tls.cert, the PEM certificate chain (leave both out for a self-signed certificate Kula makes itself)")
	}
	for _, f := range []struct{ key, path string }{{"web.tls.cert", t.Cert}, {"web.tls.key", t.Key}} {
		if f.path != "" && !filepath.IsAbs(f.path) {
			return fmt.Errorf("%s must be an absolute path, got %q", f.key, f.path)
		}
	}
	if c.Web.UnixSocket != "" {
		return fmt.Errorf("web.tls.enabled applies to the TCP listener; a Unix socket (web.unix_socket) is local and needs no TLS (disable one of them)")
	}
	return nil
}

// normalizeAllowedOrigins rewrites each web.security.allowed_origins entry
// into the form a browser sends in its Origin header — lowercase scheme and
// host, no trailing slash, no default port — since entries are compared to
// that header as strings, and rejects entries no Origin header can match.
func (c *Config) normalizeAllowedOrigins() error {
	origins := c.Web.Security.AllowedOrigins
	for i, raw := range origins {
		origin, err := normalizeOrigin(raw)
		if err != nil {
			return fmt.Errorf("web.security.allowed_origins: %q: %w", raw, err)
		}
		origins[i] = origin
	}
	return nil
}

func normalizeOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	// Web pages send http(s) origins; app webviews and browser extensions
	// send their own schemes (tauri://localhost, chrome-extension://<id>).
	// No page is served from the rest of the URL standard's special schemes,
	// and an entry without "//" is a host[:port] missing its scheme.
	if scheme != "http" && scheme != "https" {
		switch scheme {
		case "ftp", "file", "ws", "wss":
			return "", fmt.Errorf("no page has a %s:// origin; use http:// or https://", scheme)
		}
		if u.Host == "" {
			return "", fmt.Errorf("must be an http:// or https:// origin, or an app or extension origin such as tauri://localhost")
		}
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("must be scheme://host[:port] only, without a path, query or credentials")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("has no host")
	}
	if strings.Contains(host, "*") {
		return "", fmt.Errorf("wildcards are not supported; list each origin")
	}
	for _, r := range host {
		if r > unicode.MaxASCII {
			return "", fmt.Errorf("browsers send an internationalized host in its punycode (xn--) form; use that")
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		p, err := parsePort(port)
		if err != nil {
			return "", err
		}
		if defaultPort := map[string]uint64{"http": 80, "https": 443}[scheme]; p != defaultPort {
			host += ":" + strconv.FormatUint(p, 10)
		}
	}
	return scheme + "://" + host, nil
}

// parsePort reads a port number of an origin or a Host, 1 to 65535.
func parsePort(port string) (uint64, error) {
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 {
		return 0, fmt.Errorf("port %q is not a number from 1 to 65535", port)
	}
	return p, nil
}

// normalizeAllowedHosts rewrites each web.security.allowed_hosts entry into
// the form it is compared in — a lowercase name without a trailing dot, port
// or IPv6 brackets — and rejects entries no Host header can match. "*" is
// kept as it is.
func (c *Config) normalizeAllowedHosts() error {
	hosts := c.Web.Security.AllowedHosts
	for i, raw := range hosts {
		host, err := normalizeAllowedHost(raw)
		if err != nil {
			return fmt.Errorf("web.security.allowed_hosts: %q: %w", raw, err)
		}
		hosts[i] = host
	}
	return nil
}

func normalizeAllowedHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(raw))
	if host == "*" {
		return host, nil
	}
	if strings.Contains(host, "://") || strings.ContainsAny(host, "/?#@") {
		return "", fmt.Errorf("must be a host name or IP address, without a scheme or path")
	}
	if strings.Contains(host, "*") {
		return "", fmt.Errorf(`wildcards are not supported; list each name, or use "*" alone to answer any Host`)
	}
	if strings.IndexFunc(host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", fmt.Errorf("contains whitespace or a control character")
	}
	if name, port, err := net.SplitHostPort(host); err == nil {
		if port != "" {
			if _, err := parsePort(port); err != nil {
				return "", err
			}
		}
		host = name
	}
	host = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), ".")
	if host == "" {
		return "", fmt.Errorf("is empty")
	}
	for _, r := range host {
		if r > unicode.MaxASCII {
			return "", fmt.Errorf("browsers send an internationalized host in its punycode (xn--) form; use that")
		}
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return host, nil
	}
	if strings.Contains(host, ":") {
		return "", fmt.Errorf("is neither a host name nor an IP address")
	}
	if slices.Contains(strings.Split(host, "."), "") {
		return "", fmt.Errorf("has an empty label (a leading dot, or two dots in a row)")
	}
	return host, nil
}

// parseRetention parses a duration string with the suffixes s, m, h, or d.
// An empty string returns a zero duration (pruning disabled).
func parseRetention(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	unit := s[len(s)-1]
	n, err := strconv.ParseFloat(s[:len(s)-1], 64)
	// ParseFloat accepts "NaN" and "+Inf", and neither is < 0: converting
	// either (or a value too large for a Duration) to time.Duration yields
	// the minimum int64, which the backup pruner reads as "disabled".
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, fmt.Errorf("invalid retention %q (expected e.g. 1d, 12h, 30m)", s)
	}
	var scale float64
	switch unit {
	case 's':
		scale = float64(time.Second)
	case 'm':
		scale = float64(time.Minute)
	case 'h':
		scale = float64(time.Hour)
	case 'd':
		scale = 24 * float64(time.Hour)
	default:
		return 0, fmt.Errorf("invalid retention unit %q in %q (use s, m, h, or d)", string(unit), s)
	}
	// >=, not >: float64(math.MaxInt64) itself rounds up to 2^63, so a
	// value landing exactly on the quotient converts to the minimum
	// Duration instead of overflowing visibly.
	if n >= float64(math.MaxInt64)/scale {
		return 0, fmt.Errorf("retention %q is too long", s)
	}
	return time.Duration(n * scale), nil
}

// storageDirectory resolves the configured storage directory of the program
// name: ~/ is the user's home directory, and the default, /var/lib/<name>,
// falls back to ~/.<name> for a user who may not write there.
func storageDirectory(dir, name string) (string, error) {
	if len(dir) > 1 && dir[:2] == "~/" {
		if homeDir, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(homeDir, dir[2:])
		}
	}
	system := "/var/lib/" + name
	if dir != system {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0750); err == nil && isWritable(dir) {
		return dir, nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("insufficient permissions to create data storage in %s: %w", system, err)
	}
	fallbackDir := filepath.Join(homeDir, "."+name)
	log.Printf("Notice: Insufficient permissions for %s, falling back to %s", system, fallbackDir)
	if err := os.MkdirAll(fallbackDir, 0750); err != nil || !isWritable(fallbackDir) {
		return "", fmt.Errorf("insufficient permissions to create data storage in %s or %s", system, fallbackDir)
	}
	return fallbackDir, nil
}

func (c *Config) parseMaxBytes() error {
	for i := range c.Storage.Tiers {
		b, err := parseSize(c.Storage.Tiers[i].MaxSize)
		if err != nil {
			return fmt.Errorf("tier %d max_size: %w", i, err)
		}
		c.Storage.Tiers[i].MaxBytes = b
	}
	return nil
}

// parseSize parses a tier size: a number and a unit (B, KB, MB or GB), with
// or without spaces between the two ("250MB", "250 MB").
func parseSize(s string) (int64, error) {
	invalid := fmt.Errorf("invalid size %q", s)
	// White space after the unit is no part of the size (a YAML block scalar
	// ends in a newline). Before the unit a newline separates nothing.
	text := strings.TrimRightFunc(s, unicode.IsSpace)
	if strings.Contains(text, "\n") {
		return 0, invalid
	}
	var num, unit string
	switch fields := strings.Fields(text); len(fields) {
	case 1:
		// The unit is the letters the field ends in: a number ends in a
		// digit or a point.
		num = strings.TrimRightFunc(fields[0], unicode.IsLetter)
		unit = fields[0][len(num):]
	case 2:
		num, unit = fields[0], fields[1]
	default:
		// Nothing at all, or more than a number and a unit.
		return 0, invalid
	}
	// One parser for both forms, so that they read the same numbers.
	// ParseFloat accepts "NaN" and "Inf" too, and neither is < 0. Converted
	// to an int64 either is the minimum int64, as is a value too large for
	// one, which is refused below, once the unit is known.
	val, err := strconv.ParseFloat(num, 64)
	if err != nil || val < 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, invalid
	}
	var scale float64
	switch unit {
	case "B":
		scale = 1
	case "KB":
		scale = 1024
	case "MB":
		scale = 1024 * 1024
	case "GB":
		scale = 1024 * 1024 * 1024
	case "":
		return 0, invalid
	default:
		return 0, fmt.Errorf("unknown unit %q in size %q", unit, s)
	}
	// >=, not >: float64(math.MaxInt64) itself rounds up to 2^63, so a
	// value landing exactly on the quotient (8589934592GB, say) converts
	// to the minimum int64 instead of overflowing visibly.
	if val >= float64(math.MaxInt64)/scale {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return int64(val * scale), nil
}
