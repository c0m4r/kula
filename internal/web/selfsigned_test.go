package web

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"kula/internal/collector"
	"kula/internal/config"
)

// selfSignedServer starts a Server with web.tls on and no certificate, its
// storage in dir, and returns it with its address. It is stopped when the
// test ends.
func selfSignedServer(t *testing.T, dir string, edit func(*config.WebConfig)) (*Server, string) {
	t.Helper()
	port := freePort(t)
	cfg := config.WebConfig{
		Enabled: true, UI: true, Listen: "127.0.0.1", Port: port,
		MaxWebsocketConns: 10, MaxWebsocketConnsPerIP: 5,
		Security: config.SecurityConfig{Headers: true, FrameProtection: true, OriginValidation: true},
		Auth:     config.AuthConfig{SessionTimeout: time.Hour, SessionMaxLifetime: time.Hour},
		TLS:      config.TLSConfig{Enabled: true, RedirectHTTP: true},
	}
	if edit != nil {
		edit(&cfg)
	}
	srv := NewServer(cfg, config.GlobalConfig{Hostname: "kula-test.example.com"}, &collector.Collector{}, nil, dir, config.OllamaConfig{})
	done := make(chan error, 1)
	go func() { done <- srv.Start() }()
	t.Cleanup(func() { stopServer(t, srv, done) })
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = conn.Close()
			return srv, addr
		}
		select {
		case err := <-done:
			done <- err
			t.Fatalf("Start returned before the listener answered: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the listener did not answer: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// keptCertificate reads the self-signed certificate kept under dir.
func keptCertificate(t *testing.T, dir string) *x509.Certificate {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "tls", "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatalf("no PEM block in the kept certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// TestSelfSignedCertificateIsMadeKeptAndPresented: web.tls without a
// certificate makes one, self-signed, in the storage directory, presents it
// and logs its fingerprint; the next start presents the same one, so the
// fingerprint a user checked stays the one their browser shows.
func TestSelfSignedCertificateIsMadeKeptAndPresented(t *testing.T) {
	logs := captureLog(t)
	dir := t.TempDir()
	srv, addr := selfSignedServer(t, dir, nil)

	leaf := keptCertificate(t, dir)
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	// A client that trusts the kept certificate verifies it by either name.
	for _, name := range selfSignedNames {
		st, err := handshakeWith(addr, &tls.Config{RootCAs: roots, ServerName: name, MinVersion: tls.VersionTLS13})
		if err != nil {
			t.Fatalf("handshake as %s, trusting the kept certificate: %v", name, err)
		}
		if !st.PeerCertificates[0].Equal(leaf) {
			t.Errorf("the listener presents another certificate than the one kept")
		}
	}
	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P384() {
		t.Errorf("the key is %T, want ECDSA P-384", leaf.PublicKey)
	}
	if leaf.IsCA || !leaf.BasicConstraintsValid || leaf.KeyUsage != x509.KeyUsageDigitalSignature ||
		!slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
		t.Errorf("the certificate is a CA (%v) or signs for more than a server: key usage %v, extended %v", leaf.IsCA, leaf.KeyUsage, leaf.ExtKeyUsage)
	}
	if left := time.Until(leaf.NotAfter); left < selfSignedValidity-time.Hour || left > selfSignedValidity {
		t.Errorf("the certificate ends in %v, want %v", left, selfSignedValidity)
	}
	if weak := weakChain([]*x509.Certificate{leaf}); weak != "" {
		t.Errorf("Kula's own certificate is one it refuses: %s", weak)
	}
	if info, err := os.Stat(filepath.Join(dir, "tls", "key.pem")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the key file: %v, mode %v; want 0600", err, info.Mode().Perm())
	}
	if info, err := os.Stat(filepath.Join(dir, "tls")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the key's directory: %v, mode %v; want 0700", err, info.Mode().Perm())
	}
	for _, want := range []string{
		"Made a self-signed TLS certificate: there was none",
		"for kula.local, localhost, ECDSA P-384 key, self-signed, valid until " + leaf.NotAfter.Format("2006-01-02"),
		"which names kula.local and localhost and not this host",
		"accept it only when they show the SHA-256 fingerprint " + fingerprint(leaf),
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, logs.String())
		}
	}
	if !regexp.MustCompile(`^([0-9A-F]{2}:){31}[0-9A-F]{2}$`).MatchString(fingerprint(leaf)) {
		t.Errorf("fingerprint %q is not 32 colon-separated bytes", fingerprint(leaf))
	}

	// The next start, on another port and with other names in its
	// configuration, presents the same one.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	before := strings.Count(logs.String(), "Made a self-signed TLS certificate")
	_, addr = selfSignedServer(t, dir, func(cfg *config.WebConfig) {
		cfg.Listen = "0.0.0.0"
		cfg.Security.AllowedHosts = []string{"kula.example.net"}
	})
	st, err := handshakeWith(addr, &tls.Config{RootCAs: roots, ServerName: "kula.local", MinVersion: tls.VersionTLS13})
	if err != nil || !st.PeerCertificates[0].Equal(leaf) {
		t.Errorf("the next start presents another certificate: %v", err)
	}
	if strings.Count(logs.String(), "Made a self-signed TLS certificate") != before {
		t.Errorf("the next start made a certificate again:\n%s", logs.String())
	}
}

// TestSelfSignedCertificateSaysNothingOfTheHost: anyone who reaches the port
// reads the certificate before any login, so it carries neither the machine's
// name, nor a name from the configuration, nor an address, the loopback ones
// included: the same subject and the same two names on every host.
func TestSelfSignedCertificateSaysNothingOfTheHost(t *testing.T) {
	dir := t.TempDir()
	_, addr := selfSignedServer(t, dir, func(cfg *config.WebConfig) {
		cfg.Listen = "0.0.0.0" // every address the host has
		cfg.Security.AllowedHosts = []string{"kula.example.net", "192.0.2.7"}
	})
	st, err := handshakeWith(addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	leaf := st.PeerCertificates[0]
	if !slices.Equal(leaf.DNSNames, []string{"kula.local", "localhost"}) {
		t.Errorf("the certificate names %v, want kula.local and localhost alone", leaf.DNSNames)
	}
	if len(leaf.IPAddresses) != 0 || len(leaf.EmailAddresses) != 0 || len(leaf.URIs) != 0 {
		t.Errorf("the certificate names addresses: %v, %v, %v", leaf.IPAddresses, leaf.EmailAddresses, leaf.URIs)
	}
	if got := leaf.Subject.String(); got != "CN=kula.local,O=Kula self-signed" || leaf.Issuer.String() != got {
		t.Errorf("subject %q, issuer %q; want CN=kula.local,O=Kula self-signed for both", got, leaf.Issuer.String())
	}
	machine, _ := os.Hostname()
	for _, name := range []string{machine, "kula-test.example.com", "kula.example.net", "192.0.2.7", "127.0.0.1", "::1"} {
		if name != "" && name != "localhost" && leaf.VerifyHostname(name) == nil {
			t.Errorf("the certificate names %s", name)
		}
	}
	for _, own := range []string{machine, "kula-test", "example"} {
		if own != "" && own != "localhost" && bytes.Contains(leaf.Raw, []byte(own)) {
			t.Errorf("the certificate holds %q", own)
		}
	}
}

// TestSelfSignedCertificateIsRemadeOnlyWhenItMust pins when a start makes a
// new certificate, and with it a new fingerprint and the browsers' warning
// again: when there is none, when the one kept cannot be used or is about to
// end, and when it names more than Kula's two names. Nothing about the host
// is a reason for one.
func TestSelfSignedCertificateIsRemadeOnlyWhenItMust(t *testing.T) {
	dir := t.TempDir()
	own := newSelfSigned(dir)
	now := time.Now()
	ensure := func(at time.Time, want string) *x509.Certificate {
		t.Helper()
		made, err := own.ensure(at)
		if err != nil {
			t.Fatalf("ensure: %v", err)
		}
		if (want == "") != (made == "") || !strings.Contains(made, want) {
			t.Fatalf("ensure made a certificate because %q, want %q", made, want)
		}
		return keptCertificate(t, dir)
	}

	first := ensure(now, "there was none")
	if first.Subject.CommonName != "kula.local" || !slices.Equal(first.DNSNames, selfSignedNames) || len(first.IPAddresses) != 0 {
		t.Errorf("made for %q, %v, %v; want kula.local, %v and no address", first.Subject.CommonName, first.DNSNames, first.IPAddresses, selfSignedNames)
	}
	if kept := ensure(now, ""); !kept.Equal(first) {
		t.Error("a second look replaced the certificate")
	}

	// Thirty days before it ends, and not a day earlier.
	ensure(first.NotAfter.Add(-selfSignedRenewBefore-time.Hour), "")
	renewed := ensure(first.NotAfter.Add(-selfSignedRenewBefore+time.Hour), "ends on "+first.NotAfter.Format("2006-01-02"))
	if !renewed.NotAfter.After(first.NotAfter) {
		t.Errorf("the renewed certificate ends on %s, no later than the one before", renewed.NotAfter)
	}

	// One that names a host, as an earlier build made them.
	certPEM, keyPEM := newTestCA(t).issue(t, "host.example.com", nil, now.Add(-time.Hour), now.Add(selfSignedValidity))
	if err := os.WriteFile(own.certPath, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own.keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if remade := ensure(now, "names more than kula.local and localhost"); !slices.Equal(remade.DNSNames, selfSignedNames) {
		t.Errorf("the certificate remade names %v", remade.DNSNames)
	}

	// A file that is no certificate, and a key that is another's.
	if err := os.WriteFile(own.certPath, []byte("torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	ensure(now, "cannot be used")
	if err := os.WriteFile(own.keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	ensure(now, "cannot be used")
	if info, err := os.Stat(own.keyPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the remade key file: %v, mode %v; want 0600", err, info.Mode().Perm())
	}
	// Nothing is left of the files it wrote through.
	if left, _ := filepath.Glob(filepath.Join(dir, "tls", "*.new")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}

	// A storage directory it cannot write to is an error, not a certificate.
	if os.Geteuid() != 0 {
		blocked := newSelfSigned(own.certPath) // below a file
		if made, err := blocked.ensure(now); err == nil {
			t.Errorf("ensure below a file made a certificate (%q)", made)
		}
	}
}

// TestSelfSignedCertificateIsRenewedWhileRunning: a Kula that is not
// restarted replaces its own certificate thirty days before it ends, and
// presents the new one, with its fingerprint in the log.
func TestSelfSignedCertificateIsRenewedWhileRunning(t *testing.T) {
	old := certCheckInterval
	certCheckInterval = 0
	t.Cleanup(func() { certCheckInterval = old })
	logs := captureLog(t)
	dir := t.TempDir()
	_, addr := selfSignedServer(t, dir, nil)
	presented := func() *x509.Certificate {
		t.Helper()
		st, err := handshakeWith(addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		return st.PeerCertificates[0]
	}
	first := presented()

	// The certificate as it will be found ten days before its end.
	own := newSelfSigned(dir)
	if err := own.make(time.Now().Add(-selfSignedValidity + 10*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ending := keptCertificate(t, dir)
	if time.Until(ending.NotAfter) > 11*24*time.Hour {
		t.Fatalf("the test's certificate ends in %v", time.Until(ending.NotAfter))
	}
	// The first look loads it; the next finds it ending and replaces it.
	presented()
	renewed := presented()
	if renewed.Equal(first) || renewed.Equal(ending) || time.Until(renewed.NotAfter) < selfSignedValidity-time.Hour {
		t.Errorf("presented a certificate ending on %s, want a new one for %v", renewed.NotAfter.Format("2006-01-02"), selfSignedValidity)
	}
	if !renewed.Equal(keptCertificate(t, dir)) {
		t.Error("the certificate presented is not the one kept")
	}
	if want := "Kula made a new self-signed certificate, which browsers warn about again: its SHA-256 fingerprint is " + fingerprint(renewed); !strings.Contains(logs.String(), want) {
		t.Errorf("the log lacks %q:\n%s", want, logs.String())
	}
	if again := presented(); !again.Equal(renewed) {
		t.Error("the certificate was replaced a second time")
	}
}

// TestSelfSignedCertificateFollowsAClockSetBack: a certificate Kula made while
// the host's clock was ahead is not valid once the clock is synchronised, and
// every client refuses it until its start comes round. A Kula that sees the
// clock go back past that start replaces it. One that finds such a
// certificate when it starts keeps it, because the clock may be what is
// wrong, as at a boot before it is synchronised: a new certificate at each
// would change the fingerprint each time. Start says so, and how to have a
// new one made.
func TestSelfSignedCertificateFollowsAClockSetBack(t *testing.T) {
	logs := captureLog(t)
	now := time.Now()
	ahead := now.Add(400 * 24 * time.Hour)
	store := func(dir string) *certStore {
		t.Helper()
		own := newSelfSigned(dir)
		certs, err := newCertStore(own.certPath, own.keyPath)
		if err != nil {
			t.Fatal(err)
		}
		certs.own, certs.every = own, 0
		return certs
	}

	// Made by this Kula, whose clock read a year ahead then.
	dir := t.TempDir()
	if err := newSelfSigned(dir).make(ahead); err != nil {
		t.Fatal(err)
	}
	certs := store(dir)
	certs.refresh(ahead)
	made := certs.leaf()
	if !made.Equal(keptCertificate(t, dir)) || !now.Before(made.NotBefore) {
		t.Fatalf("the test's certificate is valid from %s, want one not valid yet", made.NotBefore)
	}
	certs.refresh(now.Add(time.Minute))
	remade := certs.leaf()
	if remade.Equal(made) || now.Before(remade.NotBefore) || !remade.Equal(keptCertificate(t, dir)) {
		t.Errorf("after the clock was set back, Kula presents a certificate valid from %s; want a new one, valid now and kept",
			remade.NotBefore.Format(time.RFC3339))
	}
	if want := "Made a self-signed TLS certificate: this host's clock was set back, and the one kept is not valid until " + made.NotBefore.Format("2006-01-02"); !strings.Contains(logs.String(), want) {
		t.Errorf("the log lacks %q:\n%s", want, logs.String())
	}
	certs.refresh(now.Add(2 * time.Minute))
	if again := certs.leaf(); !again.Equal(remade) {
		t.Error("the certificate was replaced a second time")
	}

	// Found by a Kula whose clock never read that far.
	dir = t.TempDir()
	if err := newSelfSigned(dir).make(ahead); err != nil {
		t.Fatal(err)
	}
	found := keptCertificate(t, dir)
	if made, err := newSelfSigned(dir).ensure(now); err != nil || made != "" {
		t.Errorf("a start made a new certificate (%q, %v) in place of one that is not valid yet", made, err)
	}
	certs = store(dir)
	certs.refresh(now.Add(time.Minute))
	if kept := certs.leaf(); !kept.Equal(found) || !keptCertificate(t, dir).Equal(found) {
		t.Error("a certificate that was not valid yet when Kula started was replaced")
	}

	// A start with it warns, and names the directory to delete.
	_, addr := selfSignedServer(t, dir, nil)
	st, err := handshakeWith(addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if !st.PeerCertificates[0].Equal(found) {
		t.Error("the server does not present the certificate it found")
	}
	if want := "it is not valid until " + found.NotBefore.Format("2006-01-02") + ". Clients will refuse it. Kula made it when this host's clock was ahead, or the clock is behind now. If the clock is right, delete " + filepath.Join(dir, "tls") + " and restart Kula"; !strings.Contains(logs.String(), want) {
		t.Errorf("the log lacks %q:\n%s", want, logs.String())
	}
}

// TestSelfSignedStartFailsClosed: a certificate Kula cannot make stops Start,
// with the port closed.
func TestSelfSignedStartFailsClosed(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	srv := NewServer(config.WebConfig{
		Enabled: true, Listen: "127.0.0.1", Port: port, MaxWebsocketConns: 1, MaxWebsocketConnsPerIP: 1,
		TLS: config.TLSConfig{Enabled: true, RedirectHTTP: true},
	}, config.GlobalConfig{}, &collector.Collector{}, nil, file, config.OllamaConfig{})
	done := make(chan error, 1)
	go func() { done <- srv.Start() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "making a self-signed certificate") {
			t.Errorf("Start returned %v, want an error about the self-signed certificate", err)
		}
	case <-time.After(10 * time.Second):
		_ = srv.Shutdown(context.Background())
		t.Fatal("Start kept serving")
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second); err == nil {
		_ = conn.Close()
		t.Error("the port answers after Start failed")
	}

	// A certificate without its key, which config loading refuses, is not
	// taken for "no certificate" by a Server built without it.
	srv = NewServer(config.WebConfig{
		Enabled: true, Listen: "127.0.0.1", Port: port, MaxWebsocketConns: 1, MaxWebsocketConnsPerIP: 1,
		TLS: config.TLSConfig{Enabled: true, Cert: "/etc/kula/tls/fullchain.pem"},
	}, config.GlobalConfig{}, &collector.Collector{}, nil, t.TempDir(), config.OllamaConfig{})
	if err := srv.Start(); err == nil || !strings.Contains(err.Error(), "or neither") {
		_ = srv.Shutdown(context.Background())
		t.Errorf("Start with a certificate and no key returned %v", err)
	}
}
