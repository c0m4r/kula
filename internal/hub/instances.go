package hub

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"

	"kula/internal/web"
)

// Instance is a Kula the hub shows, as instances.json keeps it. The hub signs
// in with the password, so it is kept as it is, in a file only the hub's user
// may read, and never leaves it for a browser.
type Instance struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"` // empty: the host name it reports
	Group string `json:"group,omitempty"`
	URL   string `json:"url"`

	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`

	// Fingerprint is the SHA-256 of the one certificate accepted from an
	// https URL, whoever issued it: a user compared it with the one Kula logs.
	// Empty: the certificate must be valid and issued by a trusted CA.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Bounds of what a user can store. Each instance is a connection the hub
// holds, and all of them go to every open overview together.
const (
	maxInstances = 500
	maxLabel     = 80   // characters of a name or group
	maxURL       = 2048 // bytes
	maxSecret    = 1024 // bytes of a username or password; Kula reads 4 KB of a login
)

// inputError is a mistake in what a user entered. Its code names the message
// the page shows for it.
type inputError struct{ code, msg string }

func (e *inputError) Error() string { return e.msg }

// normalize checks what a user entered and brings it into the form it is kept
// in.
func (in *Instance) normalize() error {
	normalized, err := normalizeURL(in.URL)
	if err != nil {
		return &inputError{"bad_url", err.Error()}
	}
	in.URL = normalized
	for _, label := range []*string{&in.Name, &in.Group} {
		*label = strings.TrimSpace(*label)
		if utf8.RuneCountInString(*label) > maxLabel || !utf8.ValidString(*label) || strings.ContainsFunc(*label, unicode.IsControl) {
			return &inputError{"bad_label", fmt.Sprintf("a name or group is at most %d printable characters", maxLabel)}
		}
	}
	if len(in.Username) > maxSecret || len(in.Password) > maxSecret {
		return &inputError{"bad_credentials", "the username or password is too long"}
	}
	if in.Username == "" && in.Password != "" {
		return &inputError{"bad_credentials", "a password needs a username"}
	}
	if in.Fingerprint = strings.ToUpper(strings.TrimSpace(in.Fingerprint)); in.Fingerprint != "" {
		if !strings.HasPrefix(in.URL, "https://") {
			in.Fingerprint = "" // http has no certificate
		} else if !fingerprintForm.MatchString(in.Fingerprint) {
			return &inputError{"bad_fingerprint", "a SHA-256 fingerprint is 32 pairs of hex digits with colons between"}
		}
	}
	return nil
}

var fingerprintForm = regexp.MustCompile(`^[0-9A-F]{2}(:[0-9A-F]{2}){31}$`)

// normalizeURL returns the address of a Kula as the hub keeps it: scheme, host
// and web.base_path, without a slash at the end. A URL without a scheme is
// http, as Kula's is until web.tls is on; one that is not then redirects,
// which the hub reports with the https URL.
func normalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("enter the URL of a Kula, such as http://192.0.2.10:27960")
	}
	if len(raw) > maxURL {
		return "", errors.New("the URL is too long")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("this is not a URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", errors.New("the URL must begin with http:// or https://")
	case u.Hostname() == "":
		return "", errors.New("the URL has no host")
	case u.User != nil:
		return "", errors.New("enter the username and password in their own fields, not in the URL")
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	clean := url.URL{Scheme: u.Scheme, Host: host}
	if p := path.Clean("/" + u.Path); p != "/" {
		// What a browser's address bar shows of the dashboard.
		clean.Path = strings.TrimSuffix(p, "/index.html")
	}
	return clean.String(), nil
}

// origin returns the scheme, host and port of a URL normalizeURL returned.
func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func newID() (string, error) {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return strings.ToLower(base32.StdEncoding.EncodeToString(b)), nil
}

// store keeps the instances in a file and in memory.
type store struct {
	path string

	mu   sync.Mutex
	list []Instance
}

type storedInstances struct {
	Instances []Instance `json:"instances"`
}

// maxStoreFile bounds what openStore reads: maxInstances of the longest.
const maxStoreFile = 8 << 20

// openStore reads the instances kept in dir. A file that cannot be read is an
// error, not an empty list: the next change would write that list over it.
func openStore(dir string) (*store, error) {
	s := &store{path: filepath.Join(dir, "instances.json")}
	f, err := os.OpenFile(s.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", s.path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStoreFile))
	if err != nil {
		return nil, err
	}
	var kept storedInstances
	if err := json.Unmarshal(data, &kept); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	seen := map[string]bool{}
	for i := range kept.Instances {
		in := &kept.Instances[i]
		if !validID(in.ID) || seen[in.ID] {
			return nil, fmt.Errorf("%s: instance %d has the id %q, which is not one of its own", s.path, i+1, in.ID)
		}
		seen[in.ID] = true
		if err := in.normalize(); err != nil {
			return nil, fmt.Errorf("%s: instance %q: %w", s.path, in.ID, err)
		}
	}
	s.list = kept.Instances
	return s, nil
}

// validID reports whether id can be a segment of a URL as it is.
func validID(id string) bool {
	return id != "" && len(id) <= 64 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789-_") == ""
}

func (s *store) all() []Instance {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.list)
}

func (s *store) get(id string) (Instance, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.index(id); i >= 0 {
		return s.list[i], true
	}
	return Instance{}, false
}

func (s *store) index(id string) int {
	return slices.IndexFunc(s.list, func(in Instance) bool { return in.ID == id })
}

var errTooMany = &inputError{"too_many", fmt.Sprintf("a hub has at most %d instances", maxInstances)}

// add keeps a new instance, which it gives an id.
func (s *store) add(in Instance) (Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.list) >= maxInstances {
		return in, errTooMany
	}
	for in.ID = ""; in.ID == "" || s.index(in.ID) >= 0; {
		id, err := newID()
		if err != nil {
			return in, err
		}
		in.ID = id
	}
	return in, s.save(append(slices.Clone(s.list), in))
}

// replace keeps in instead of the instance of its id, and reports whether
// there was one.
func (s *store) replace(in Instance) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(in.ID)
	if i < 0 {
		return false, nil
	}
	list := slices.Clone(s.list)
	list[i] = in
	return true, s.save(list)
}

// remove forgets an instance, and reports whether there was one.
func (s *store) remove(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 {
		return false, nil
	}
	return true, s.save(slices.Delete(slices.Clone(s.list), i, i+1))
}

// save writes list and, once it is written, takes it. The caller holds s.mu.
func (s *store) save(list []Instance) error {
	data, err := json.MarshalIndent(storedInstances{Instances: list}, "", "  ")
	if err != nil {
		return err
	}
	if err := web.WriteFileAtomic(s.path, append(data, '\n'), 0o600); err != nil {
		return err
	}
	s.list = list
	return nil
}
