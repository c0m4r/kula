package config

import (
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// HubConfig is the configuration of kula-hub. Its web section has the
// settings of Kula's own that apply to a hub, under the same names.
type HubConfig struct {
	Global    HubGlobalConfig    `yaml:"global"`
	Storage   HubStorageConfig   `yaml:"storage"`
	Instances HubInstancesConfig `yaml:"instances"`
	Web       HubWebConfig       `yaml:"web"`
}

type HubGlobalConfig struct {
	ShowVersion  bool   `yaml:"show_version"`
	DefaultTheme string `yaml:"default_theme"`
}

type HubStorageConfig struct {
	// Directory keeps the list of instances with their passwords, the
	// sessions and the self-signed certificate of web.tls. No metrics: those
	// stay with the instances.
	Directory string `yaml:"directory"`
}

type HubInstancesConfig struct {
	// CAFile is a PEM file of further CAs that may issue the certificate of
	// an instance, besides the system's: a private one, as kula-cert.sh makes.
	CAFile string `yaml:"ca_file"`
}

type HubWebConfig struct {
	Listen         string    `yaml:"listen"`
	Port           int       `yaml:"port"`
	BasePath       string    `yaml:"base_path"`
	UnixSocket     string    `yaml:"unix_socket"`
	UnixSocketMode string    `yaml:"unix_socket_mode"`
	TLS            TLSConfig `yaml:"tls"`
	TrustProxy     bool      `yaml:"trust_proxy"`
	// OpenAccess lets the hub answer other hosts without web.auth. The hub
	// signs in to the instances with the passwords it keeps, so whoever
	// reaches it then reads and manages every one of them.
	OpenAccess             bool              `yaml:"open_access"`
	Security               HubSecurityConfig `yaml:"security"`
	MaxWebsocketConns      int               `yaml:"max_websocket_conns"`
	MaxWebsocketConnsPerIP int               `yaml:"max_websocket_conns_per_ip"`
	Lang                   LangConfig        `yaml:"lang"`
	Logging                LogConfig         `yaml:"logging"`
	Auth                   AuthConfig        `yaml:"auth"`
}

type HubSecurityConfig struct {
	AllowedHosts []string `yaml:"allowed_hosts"`
}

// DefaultHubConfig returns the configuration of a hub without a config file:
// for the machine it runs on only, as it has no password.
func DefaultHubConfig() *HubConfig {
	kula := DefaultConfig().Web
	kula.Auth.Username = "admin"
	return &HubConfig{
		Global:  HubGlobalConfig{ShowVersion: true, DefaultTheme: "auto"},
		Storage: HubStorageConfig{Directory: "/var/lib/kula-hub"},
		Web: HubWebConfig{
			Listen:         "127.0.0.1",
			Port:           27961,
			UnixSocketMode: kula.UnixSocketMode,
			TLS:            kula.TLS,
			// The hub's page takes one, and so does every dashboard in it.
			MaxWebsocketConns:      200,
			MaxWebsocketConnsPerIP: 40,
			Lang:                   kula.Lang,
			Logging:                LogConfig{Enabled: true, Level: "access"},
			Auth:                   kula.Auth,
		},
	}
}

// LoadHub reads the configuration of kula-hub from path. Without mustExist a
// file that does not exist leaves the defaults.
func LoadHub(path string, mustExist bool) (*HubConfig, error) {
	cfg, err := readHub(path, mustExist)
	if err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	cfg.Storage.Directory, err = storageDirectory(cfg.Storage.Directory, "kula-hub")
	return cfg, err
}

// LoadHubArgon2 returns the parameters `kula-hub hash-password` hashes with.
// The rest of the config is not checked: until the hash it prints is in there,
// a hub with web.auth on would refuse it.
func LoadHubArgon2(path string, mustExist bool) (Argon2Config, error) {
	cfg, err := readHub(path, mustExist)
	if err != nil {
		return Argon2Config{}, err
	}
	shared := &Config{Web: cfg.Server()}
	return cfg.Web.Auth.Argon2, shared.validateWebLimits()
}

func readHub(path string, mustExist bool) (*HubConfig, error) {
	cfg := DefaultHubConfig()
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := decodeStrict(data, cfg); err != nil {
			return nil, fmt.Errorf("parsing config %q: %w", path, err)
		}
	case mustExist || !os.IsNotExist(err):
		return nil, fmt.Errorf("reading config %q: %w", path, err)
	}
	return cfg, cfg.applyEnvironment()
}

// applyEnvironment takes the settings the environment overrides.
func (c *HubConfig) applyEnvironment() error {
	if dir := os.Getenv("KULA_HUB_DIRECTORY"); dir != "" {
		c.Storage.Directory = dir
	}
	if listen := os.Getenv("KULA_HUB_LISTEN"); listen != "" {
		c.Web.Listen = listen
	}
	if port := os.Getenv("KULA_HUB_PORT"); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil {
			return fmt.Errorf("KULA_HUB_PORT: %q is not a port", port)
		}
		c.Web.Port = n
	}
	return nil
}

func (c *HubConfig) validate() error {
	if c.Storage.Directory == "" {
		return errors.New("storage.directory is empty")
	}
	if c.Web.Port < 1 || c.Web.Port > 65535 {
		return fmt.Errorf("web.port must be from 1 to 65535, got %d", c.Web.Port)
	}
	if ca := c.Instances.CAFile; ca != "" && !filepath.IsAbs(ca) {
		return fmt.Errorf("instances.ca_file must be an absolute path, got %q", ca)
	}

	// The settings Kula has too are checked, and normalized, by its rules.
	basePath, err := normalizeBasePath(c.Web.BasePath)
	if err != nil {
		return err
	}
	c.Web.BasePath = basePath
	c.Web.Lang.normalize()
	shared := &Config{Web: c.Server()}
	for _, check := range []func() error{
		shared.validateWebLimits, shared.validateWebTLS, shared.normalizeAllowedHosts,
	} {
		if err := check(); err != nil {
			return err
		}
	}
	c.Web.Security.AllowedHosts = shared.Web.Security.AllowedHosts

	auth := c.Web.Auth
	hasUser := auth.PasswordHash != "" && auth.PasswordSalt != ""
	for _, user := range auth.Users {
		hasUser = hasUser || user.PasswordHash != "" && user.PasswordSalt != ""
	}
	if auth.Enabled && !hasUser {
		return errors.New("web.auth is enabled without web.auth.password_hash and password_salt: make them with `kula-hub hash-password`")
	}
	if !auth.Enabled && c.Web.UnixSocket == "" && !loopback(c.Web.Listen) {
		if !c.Web.OpenAccess {
			return fmt.Errorf("web.listen %q is open to other hosts and web.auth is off: whoever reaches the hub reads and manages every instance, with the passwords it keeps. Turn web.auth on (`kula-hub hash-password` makes the hash), listen on 127.0.0.1, or set web.open_access where something in front of the hub asks for a password", c.Web.Listen)
		}
		log.Printf("Security Warning: web.open_access is on: whoever reaches the hub reads and manages every instance, with the passwords it keeps.")
	}
	return nil
}

// loopback reports whether listen, a web.listen, is this machine's alone.
func loopback(listen string) bool {
	if strings.EqualFold(listen, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(unbracketIP(listen))
	return err == nil && addr.IsLoopback()
}

// Server returns the settings as the web server takes them. What a hub does
// not have a setting for is as strict as Kula's default.
func (c *HubConfig) Server() WebConfig {
	web := DefaultConfig().Web
	h := c.Web
	web.Listen, web.Port, web.BasePath = h.Listen, h.Port, h.BasePath
	web.UnixSocket, web.UnixSocketMode = h.UnixSocket, h.UnixSocketMode
	web.TLS, web.TrustProxy, web.Auth = h.TLS, h.TrustProxy, h.Auth
	web.MaxWebsocketConns, web.MaxWebsocketConnsPerIP = h.MaxWebsocketConns, h.MaxWebsocketConnsPerIP
	web.Lang, web.Logging = h.Lang, h.Logging
	web.Security.AllowedHosts = h.Security.AllowedHosts
	return web
}
