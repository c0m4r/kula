package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A copy of this test binary that a test starts exits at once: under -race it
// would wait a second first.
func init() { _ = os.Setenv("GORACE", "atexit_sleep_ms=0 "+os.Getenv("GORACE")) }

// These tests cover the TLS checks against Go TLS servers whose versions,
// suites and certificates each test chooses.

// tlsTarget serves a plain page over TLS with cfg (nil: Go's defaults and
// httptest's certificate).
func tlsTarget(t *testing.T, cfg *tls.Config) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("kula is healthy"))
	}))
	ts.TLS = cfg
	// Each refused probe logs a handshake error; keep the test output quiet.
	ts.Config.ErrorLog = discardLog()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts
}

// tlsScanner returns a scanner for ts, as -insecure unless verify.
func tlsScanner(t *testing.T, target string, opt Options) *Scanner {
	t.Helper()
	opt.Target = target
	if opt.Timeout == 0 {
		opt.Timeout = 5 * time.Second
	}
	s, err := NewScanner(opt)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// tlsFindings runs the TLS checks against ts with -insecure.
func tlsFindings(t *testing.T, ts *httptest.Server) []Finding {
	t.Helper()
	return runTLSChecks(tlsScanner(t, ts.URL, Options{Insecure: true}))
}

func TestTLSLegacyVersionsMustBeRefused(t *testing.T) {
	legacy := tlsTarget(t, &tls.Config{MinVersion: tls.VersionTLS10})
	findings := tlsFindings(t, legacy)
	wantStatus(t, findings, "TLS-001", StatusFail)
	if f, _ := byID(findings, "TLS-001"); !strings.Contains(f.Detail, "TLS 1.1 and TLS 1.0") ||
		!strings.Contains(f.Evidence, "a modern client negotiates TLS 1.3") {
		t.Errorf("TLS-001 does not name the versions accepted and the modern one: %q | %q", f.Detail, f.Evidence)
	}

	onlyTLS11 := tlsTarget(t, &tls.Config{MinVersion: tls.VersionTLS11})
	findings = tlsFindings(t, onlyTLS11)
	wantStatus(t, findings, "TLS-001", StatusFail)
	if f, _ := byID(findings, "TLS-001"); !strings.HasSuffix(f.Detail, ": TLS 1.1.") || !strings.Contains(f.Evidence, "TLS 1.0 refused") {
		t.Errorf("TLS-001 against a TLS 1.1 server: %q | %q", f.Detail, f.Evidence)
	}

	// httptest's own certificate is a CA's, which TLS-003 warns of.
	modern := tlsTarget(t, &tls.Config{Certificates: []tls.Certificate{ecdsaServerCertificate(t)}})
	findings = tlsFindings(t, modern)
	for _, id := range []string{"TLS-001", "TLS-002", "TLS-003"} {
		wantStatus(t, findings, id, StatusPass)
	}
	if f, _ := byID(findings, "TLS-001"); !strings.Contains(f.Evidence, "TLS 1.1 refused") || !strings.Contains(f.Evidence, "TLS 1.0 refused") {
		t.Errorf("TLS-001 evidence: %q", f.Evidence)
	}

	tls13 := tlsTarget(t, &tls.Config{MinVersion: tls.VersionTLS13})
	findings = tlsFindings(t, tls13)
	wantStatus(t, findings, "TLS-001", StatusPass)
	wantStatus(t, findings, "TLS-002", StatusPass) // it refuses TLS 1.2 altogether
}

func TestTLSWeakSuitesAreNamed(t *testing.T) {
	weak := tlsTarget(t, &tls.Config{
		MaxVersion: tls.VersionTLS12,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
		},
	})
	findings := tlsFindings(t, weak)
	wantStatus(t, findings, "TLS-002", StatusWarn)
	f, _ := byID(findings, "TLS-002")
	if !strings.Contains(f.Detail, "TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256") || strings.Contains(f.Detail, "GCM") {
		t.Errorf("TLS-002 does not name the insecure suite alone: %q", f.Detail)
	}
	if !strings.Contains(f.Evidence, "a modern client negotiates TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256") {
		t.Errorf("TLS-002 evidence lacks the modern suite: %q", f.Evidence)
	}
	wantStatus(t, findings, "TLS-001", StatusPass)

	broken := tlsTarget(t, &tls.Config{
		MaxVersion: tls.VersionTLS12,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_3DES_EDE_CBC_SHA,
			tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
		},
	})
	findings = tlsFindings(t, broken)
	wantStatus(t, findings, "TLS-002", StatusFail)
	f, _ = byID(findings, "TLS-002")
	for _, suite := range []string{"TLS_ECDHE_RSA_WITH_3DES_EDE_CBC_SHA", "TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256"} {
		if !strings.Contains(f.Detail, suite) {
			t.Errorf("TLS-002 does not name %s: %q", suite, f.Detail)
		}
	}
}

// selfSigned returns a certificate for 127.0.0.1 and kula.test, valid from
// notBefore to notAfter, with an RSA key of bits signed with alg (0: SHA-256).
func selfSigned(t *testing.T, notBefore, notAfter time.Time, bits int, alg x509.SignatureAlgorithm) tls.Certificate {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "kula.test"},
		DNSNames:              []string{"kula.test"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		SignatureAlgorithm:    alg,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

func TestTLSCertificateValidityAndStrength(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	cases := []struct {
		name   string
		cert   tls.Certificate
		status Status
		says   string
	}{
		{"valid", selfSigned(t, now.Add(-day), now.Add(90*day), 2048, 0), StatusPass, "within its validity window"},
		{"expired", selfSigned(t, now.Add(-90*day), now.Add(-day), 2048, 0), StatusFail, "it expired on"},
		{"not yet valid", selfSigned(t, now.Add(day), now.Add(90*day), 2048, 0), StatusFail, "it is not valid until"},
		{"expiring", selfSigned(t, now.Add(-83*day), now.Add(7*day), 2048, 0), StatusWarn, "expires on"},
		{"made for six days", selfSigned(t, now.Add(-time.Hour), now.Add(6*day), 2048, 0), StatusPass, "within its validity window"},
		{"made for six days, expiring", selfSigned(t, now.Add(-5*day), now.Add(day), 2048, 0), StatusWarn, "under a fifth of its lifetime left"},
		{"made for two years, 15 days left", selfSigned(t, now.Add(-715*day), now.Add(15*day), 2048, 0), StatusPass, "within its validity window"},
		{"small key", selfSigned(t, now.Add(-day), now.Add(90*day), 1024, 0), StatusFail, "1024-bit RSA key"},
		{"sha-1", selfSigned(t, now.Add(-day), now.Add(90*day), 2048, x509.SHA1WithRSA), StatusFail, "signed with SHA1-RSA"},
	}
	for _, c := range cases {
		ts := tlsTarget(t, &tls.Config{Certificates: []tls.Certificate{c.cert}})
		f, ok := byID(tlsFindings(t, ts), "TLS-003")
		if !ok || f.Status != c.status || !strings.Contains(f.Detail, c.says) {
			t.Errorf("%s: TLS-003 = %s %q, want %s saying %q", c.name, f.Status, f.Detail, c.status, c.says)
		}
	}

	// Several problems are all named, the worst one decides.
	chain := []*x509.Certificate{
		selfSigned(t, now.Add(-90*day), now.Add(-day), 1024, x509.SHA1WithRSA).Leaf,
	}
	f := certificateFinding(chain, false, now)
	if f.Status != StatusFail || f.Severity != SevHigh ||
		!strings.Contains(f.Detail, "expired") || !strings.Contains(f.Detail, "1024-bit") || !strings.Contains(f.Detail, "SHA1-RSA") {
		t.Errorf("an expired, small, SHA-1 certificate: %s %s %q", f.Status, f.Severity, f.Detail)
	}
	// A self-signed root sent along is not judged; an intermediate is.
	root := selfSigned(t, now.Add(-day), now.Add(90*day), 2048, x509.SHA1WithRSA).Leaf
	leaf := selfSigned(t, now.Add(-day), now.Add(90*day), 2048, 0).Leaf
	if f := certificateFinding([]*x509.Certificate{leaf, root}, false, now); f.Status != StatusPass {
		t.Errorf("a SHA-1 root sent along with the chain: %s %q", f.Status, f.Detail)
	}
	intermediate := *root
	intermediate.RawIssuer = []byte("another issuer")
	if f := certificateFinding([]*x509.Certificate{leaf, &intermediate}, false, now); f.Status != StatusFail || !strings.Contains(f.Detail, "the intermediate") {
		t.Errorf("a SHA-1 intermediate: %s %q", f.Status, f.Detail)
	}

	// An ECDSA key on a curve TLS 1.3 does not sign with is weak, as Kula's
	// own listener refuses it (weakChain); P-256, P-384 and P-521 are not.
	// P-521 is sound but Chrome does not accept it: a WARN, as Kula's
	// listener presents it with a warning (browserRefusal).
	for _, c := range []struct {
		curve elliptic.Curve
		want  Status
	}{{elliptic.P224(), StatusFail}, {elliptic.P256(), StatusPass}, {elliptic.P384(), StatusPass}, {elliptic.P521(), StatusWarn}} {
		name := c.curve.Params().Name
		f := certificateFinding([]*x509.Certificate{ecdsaCertificate(t, c.curve)}, false, now)
		switch {
		case f.Status != c.want:
			t.Errorf("a leaf on %s: TLS-003 = %s %q; want %s", name, f.Status, f.Detail, c.want)
		case c.want == StatusFail && (!strings.Contains(f.Detail, "it has an ECDSA key on "+name+", a curve TLS 1.3 does not sign with") ||
			!strings.Contains(f.Remediation, "P-256 or P-384")):
			t.Errorf("a leaf on %s: TLS-003 = %q | fix %q; want a FAIL naming the curve", name, f.Detail, f.Remediation)
		case c.want == StatusWarn && (f.Severity != SevLow ||
			!strings.HasPrefix(f.Detail, "the server certificate has an ECDSA P-521 key, which Chrome") ||
			!strings.Contains(f.Remediation, "P-256 or P-384")):
			t.Errorf("a leaf on %s: TLS-003 = %s %q | fix %q; want a low WARN naming the key", name, f.Severity, f.Detail, f.Remediation)
		}
	}
}

// TestTLSCertificateBrowsersRefuse: a chain that is sound, and that Kula's
// listener presents, but that a browser does not accept is a WARN and never a
// FAIL: an Ed25519 key, an Ed25519 signature below the root, and a certificate
// not fit for the server of a dashboard.
func TestTLSCertificateBrowsersRefuse(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	leaf := ecdsaCertificate(t, elliptic.P256())
	withSignature := func(cert *x509.Certificate, alg x509.SignatureAlgorithm) *x509.Certificate {
		c := *cert
		c.SignatureAlgorithm = alg
		return &c
	}
	edLeaf := withSignature(leaf, x509.PureEd25519)
	edLeaf.PublicKey = ed25519.PublicKey(make([]byte, ed25519.PublicKeySize))
	edLeaf.RawIssuer = edLeaf.RawSubject // self-signed
	intermediate := withSignature(selfSigned(t, now.Add(-day), now.Add(90*day), 2048, 0).Leaf, x509.PureEd25519)
	intermediate.RawIssuer = []byte("another issuer")
	root := withSignature(selfSigned(t, now.Add(-day), now.Add(90*day), 2048, 0).Leaf, x509.PureEd25519)
	expiring := withSignature(leaf, x509.PureEd25519)
	expiring.NotBefore, expiring.NotAfter = now.Add(-83*day), now.Add(7*day)

	for _, tc := range []struct {
		name     string
		chain    []*x509.Certificate
		status   Status
		severity Severity
		says     string
	}{
		{"an Ed25519 key", []*x509.Certificate{edLeaf}, StatusWarn, SevLow,
			"the server certificate has an Ed25519 key, which Chrome (ERR_SSL_VERSION_OR_CIPHER_MISMATCH) and Firefox do not accept; it is signed with Ed25519"},
		{"signed with Ed25519", []*x509.Certificate{withSignature(leaf, x509.PureEd25519)}, StatusWarn, SevLow,
			"the server certificate is signed with Ed25519, which Chrome (ERR_CERT_INVALID) and Firefox do not verify."},
		{"an intermediate signed with Ed25519", []*x509.Certificate{leaf, intermediate}, StatusWarn, SevLow,
			`in the server certificate's chain, the intermediate "kula.test" is signed with Ed25519`},
		{"an Ed25519 root sent along", []*x509.Certificate{leaf, root}, StatusPass, SevInfo, "within its validity window"},
		{"expiring too", []*x509.Certificate{expiring}, StatusWarn, SevMedium, "under a fifth of its lifetime left; it is signed with Ed25519"},
	} {
		f := certificateFinding(tc.chain, false, now)
		if f.Status != tc.status || f.Severity != tc.severity || !strings.Contains(f.Detail, tc.says) {
			t.Errorf("%s: TLS-003 = %s %s %q, want %s %s saying %q", tc.name, f.Status, f.Severity, f.Detail, tc.status, tc.severity, tc.says)
		}
		if tc.status == StatusWarn && !strings.Contains(f.Remediation, "For a dashboard every browser opens") {
			t.Errorf("%s: the fix does not say what browsers accept: %q", tc.name, f.Remediation)
		}
	}
	for says, change := range map[string]func(*x509.Certificate){
		"names no host in subjectAltName": func(c *x509.Certificate) { c.DNSNames = nil },
		"is not one for a server":         func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} },
		"does not let its key sign":       func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment },
		"is a CA's":                       func(c *x509.Certificate) { c.IsCA = true },
		"demands a stapled OCSP answer": func(c *x509.Certificate) {
			c.Extensions = []pkix.Extension{{Id: tlsFeature, Value: []byte{0x30, 3, 2, 1, mustStaple}}}
		},
	} {
		unfit := *leaf
		change(&unfit)
		f := certificateFinding([]*x509.Certificate{&unfit}, false, now)
		if f.Status != StatusWarn || f.Severity != SevMedium || !strings.HasPrefix(f.Detail, "the server certificate "+says) ||
			strings.Contains(f.Detail, "; ") || !strings.HasPrefix(f.Remediation, "Reissue the certificate for a server") {
			t.Errorf("TLS-003 = %s %s %q | fix %q, want a medium WARN that it %s alone", f.Status, f.Severity, f.Detail, f.Remediation, says)
		}
		if f := certificateFinding([]*x509.Certificate{&unfit}, true, now); (f.Status == StatusPass) != strings.Contains(says, "OCSP") {
			t.Errorf("one that %s, with an OCSP answer: TLS-003 = %s %q", says, f.Status, f.Detail)
		}
	}
	if f := certificateFinding([]*x509.Certificate{expiring}, false, now); !strings.HasPrefix(f.Remediation, "Renew the certificate before it expires. For a dashboard") {
		t.Errorf("an expiring certificate signed with Ed25519: fix %q, want both", f.Remediation)
	}
}

// ecdsaCertificate returns a certificate for kula.test with an ECDSA key on
// curve, valid for a day either side of now and signed by an issuer of its
// own, with a P-256 key: x509 signs with no other curve that P-224 is.
func ecdsaCertificate(t *testing.T, curve elliptic.Curve) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuer := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kula.test issuer"},
		NotBefore:             time.Now().Add(-24 * time.Hour),
		NotAfter:              time.Now().Add(90 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "kula.test"},
		DNSNames:     []string{"kula.test"},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// ecdsaServerCertificate returns a self-signed P-256 certificate for
// 127.0.0.1, which a server can present only with ECDSA cipher suites.
func ecdsaServerCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "kula.test"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TestTLSCertificateWithMLDSA: the scanner reads a post-quantum ML-DSA key
// and signature. Both are sound, and Kula's listener presents them with a
// warning: a low WARN that names the parameter set and the browser that does
// not accept it, never a FAIL.
func TestTLSCertificateWithMLDSA(t *testing.T) {
	now := time.Now()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	leaf := ecdsaCertificate(t, elliptic.P256())
	pq := *leaf
	pq.PublicKey, pq.PublicKeyAlgorithm = key.PublicKey(), x509.MLDSA
	signed := *leaf
	signed.SignatureAlgorithm = x509.MLDSA87
	root := *leaf
	root.SignatureAlgorithm, root.RawIssuer = x509.MLDSA44, root.RawSubject

	for _, tc := range []struct {
		name   string
		chain  []*x509.Certificate
		status Status
		says   string
	}{
		{"an ML-DSA key", []*x509.Certificate{&pq}, StatusWarn,
			"the server certificate has an ML-DSA-65 key, a post-quantum one, which Firefox does not accept yet."},
		{"signed with ML-DSA", []*x509.Certificate{&signed}, StatusWarn,
			"the server certificate is signed with ML-DSA-87, a post-quantum signature, which Firefox does not verify yet."},
		{"an ML-DSA root sent along", []*x509.Certificate{leaf, &root}, StatusPass, "within its validity window"},
	} {
		f := certificateFinding(tc.chain, false, now)
		if f.Status != tc.status || !strings.Contains(f.Detail, tc.says) {
			t.Errorf("%s: TLS-003 = %s %q, want %s saying %q", tc.name, f.Status, f.Detail, tc.status, tc.says)
		}
		if tc.status == StatusWarn && f.Severity != SevLow {
			t.Errorf("%s: severity %s, want low", tc.name, f.Severity)
		}
	}
	if f := certificateFinding([]*x509.Certificate{&pq}, false, now); !strings.Contains(f.Evidence, "ML-DSA-65 key") {
		t.Errorf("the evidence does not name the key: %q", f.Evidence)
	}
}

// TestTLSTrustIsVerifiedWithInsecure: -insecure skips verification in the
// handshake, so the scanner verifies the chain and the name itself: a
// certificate a browser refuses is a WARN that -expect tls turns into a FAIL.
func TestTLSTrustIsVerifiedWithInsecure(t *testing.T) {
	ts := tlsTarget(t, nil) // httptest's self-signed certificate

	f, _ := byID(tlsFindings(t, ts), "TLS-004")
	if f.Status != StatusWarn || f.Expectation != "tls" || !strings.Contains(f.Detail, "self-signed") {
		t.Errorf("TLS-004 for a self-signed certificate = %s, expectation %q, %q; want a WARN tagged tls", f.Status, f.Expectation, f.Detail)
	}

	s := tlsScanner(t, ts.URL, Options{Insecure: true, Expect: []string{"tls"}})
	findings := runTLSChecks(s)
	s.applyExpectations(findings)
	if f, _ := byID(findings, "TLS-004"); f.Status != StatusFail || f.Expectation != "tls" {
		t.Errorf("TLS-004 under -expect tls = %s, expectation %q; want a FAIL against tls", f.Status, f.Expectation)
	}

	// Trusted, it passes; under another name, it does not.
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	verifyRoots = pool
	t.Cleanup(func() { verifyRoots = nil })
	wantStatus(t, tlsFindings(t, ts), "TLS-004", StatusPass)

	s = tlsScanner(t, "https://kula-scan.invalid/", Options{Insecure: true, Connect: ts.Listener.Addr().String()})
	f, _ = byID(runTLSChecks(s), "TLS-004")
	if f.Status != StatusWarn || !strings.Contains(f.Detail, "kula-scan.invalid") || !strings.Contains(f.Detail, "names other hosts") {
		t.Errorf("TLS-004 under a name the certificate lacks = %s %q", f.Status, f.Detail)
	}

	// Without -insecure the handshake verified the chain already.
	verifyRoots = nil
	s = tlsScanner(t, ts.URL, Options{})
	s.insecure = false
	if f := trustFinding(s, tls.ConnectionState{}); f.Status != StatusPass {
		t.Errorf("TLS-004 without -insecure = %s %q", f.Status, f.Detail)
	}
}

// TestTLSChecksOnPlainHTTP: over plain HTTP every TLS finding is a SKIP, but
// the one that judges a posture -expect declares, which FAILs.
func TestTLSChecksOnPlainHTTP(t *testing.T) {
	s := tlsScanner(t, "http://kula-scan.invalid", Options{})
	findings := runTLSChecks(s)
	if len(findings) != len(tlsIDs) {
		t.Errorf("%d findings over plain HTTP, want the %d of %v", len(findings), len(tlsIDs), tlsIDs)
	}
	for _, id := range tlsIDs {
		wantStatus(t, findings, id, StatusSkip)
	}
	// TLS-007 and TLS-008, checks of their own, skip too, and ask nothing.
	wantStatus(t, runPlainHTTPCheck(s), "TLS-007", StatusSkip)
	wantStatus(t, runHTTP2StreamsCheck(s), "TLS-008", StatusSkip)

	for _, c := range []struct {
		expect []string
		fail   map[string]string // the failing IDs, each with its -expect key
	}{
		{[]string{"tls"}, map[string]string{"TLS-001": "tls"}},
		{[]string{"tls13", "pq"}, map[string]string{"TLS-005": "tls13", "TLS-006": "pq"}},
	} {
		s = tlsScanner(t, "http://kula-scan.invalid", Options{Expect: c.expect})
		findings = runTLSChecks(s)
		s.applyExpectations(findings)
		for _, id := range tlsIDs {
			f, _ := byID(findings, id)
			key, fails := c.fail[id]
			switch {
			case fails && (f.Status != StatusFail || f.Expectation != key || !strings.Contains(f.Remediation, "web.tls")):
				t.Errorf("-expect %v: %s = %s against %q, remediation %q; want a FAIL against %s naming web.tls",
					c.expect, id, f.Status, f.Expectation, f.Remediation, key)
			case !fails && f.Status != StatusSkip:
				t.Errorf("-expect %v: %s = %s, want SKIP", c.expect, id, f.Status)
			}
		}
	}
}

// TestTLSChecksWithoutAHandshakeAreErrors: a target the scanner cannot
// connect to, or that hangs up before any handshake, gives no PASS.
func TestTLSChecksWithoutAHandshakeAreErrors(t *testing.T) {
	for name, address := range map[string]string{
		"closed port": closedAddress(t),
		"hang-up":     hangUpListener(t, 0),
	} {
		findings := runTLSChecks(tlsScanner(t, "https://"+address, Options{Insecure: true}))
		if len(findings) != len(tlsIDs) {
			t.Errorf("%s: %d findings, want the %d of %v", name, len(findings), len(tlsIDs), tlsIDs)
		}
		for _, id := range tlsIDs {
			if f, _ := byID(findings, id); f.Status != StatusError {
				t.Errorf("%s: %s = %s %q, want ERROR", name, id, f.Status, f.Detail)
			}
		}
	}
}

// TestTLS13OnlyIsJudged: TLS-005 passes a server that refuses a TLS 1.2
// handshake, as Kula's own listener does, and warns of one that completes it,
// which -expect tls13 turns into a FAIL.
func TestTLS13OnlyIsJudged(t *testing.T) {
	only13 := tlsTarget(t, &tls.Config{MinVersion: tls.VersionTLS13})
	f, _ := byID(tlsFindings(t, only13), "TLS-005")
	if f.Status != StatusPass || !strings.Contains(f.Detail, "it speaks TLS 1.3 only") ||
		!strings.Contains(f.Evidence, "a modern client negotiates TLS 1.3; TLS 1.2 refused") {
		t.Errorf("TLS-005 against a TLS 1.3-only server = %s %q | %q; want a PASS", f.Status, f.Detail, f.Evidence)
	}

	both := tlsTarget(t, nil) // Go's defaults: TLS 1.2 and TLS 1.3
	f, _ = byID(tlsFindings(t, both), "TLS-005")
	if f.Status != StatusWarn || f.Severity != SevLow || f.Expectation != "tls13" ||
		!strings.Contains(f.Detail, "completes a TLS 1.2 handshake, with TLS_ECDHE_") ||
		!strings.Contains(f.Remediation, "web.tls") || !strings.Contains(f.Remediation, "ssl_protocols TLSv1.3") {
		t.Errorf("TLS-005 against a TLS 1.2 and 1.3 server = %s %s, expectation %q, %q | fix %q; want a LOW WARN tagged tls13 naming the suite",
			f.Status, f.Severity, f.Expectation, f.Detail, f.Remediation)
	}
	s := tlsScanner(t, both.URL, Options{Insecure: true, Expect: []string{"tls13"}})
	findings := runTLSChecks(s)
	s.applyExpectations(findings)
	if f, _ := byID(findings, "TLS-005"); f.Status != StatusFail || f.Expectation != "tls13" {
		t.Errorf("TLS-005 under -expect tls13 = %s, expectation %q; want a FAIL against tls13", f.Status, f.Expectation)
	}

	// A modern client that gets TLS 1.2 shows it without a probe.
	only12 := tlsTarget(t, &tls.Config{MaxVersion: tls.VersionTLS12})
	f, _ = byID(tlsFindings(t, only12), "TLS-005")
	if f.Status != StatusWarn || f.Expectation != "tls13" || !strings.Contains(f.Detail, "does not speak TLS 1.3: a modern client negotiates TLS 1.2") {
		t.Errorf("TLS-005 against a TLS 1.2-only server = %s, expectation %q, %q; want a WARN", f.Status, f.Expectation, f.Detail)
	}
}

// TestTLSRefusalsOtherThanProtocolVersionAreErrors: only the protocol_version
// alert says a server speaks no version offered. A server that speaks TLS 1.2
// (and TLS 1.0 and 1.1) only with suites Go's client does not offer, as one
// that offers nothing but DHE does, ends those handshakes with
// handshake_failure: TLS-001 and TLS-005 are ERRORs that say so, not
// passes, while TLS-002, whose insecure suites it refuses, passes.
func TestTLSRefusalsOtherThanProtocolVersionAreErrors(t *testing.T) {
	// An ECDSA certificate with RSA suites only: no TLS 1.2 suite both
	// sides can use. TLS 1.3 suites are not configurable.
	ts := tlsTarget(t, &tls.Config{
		MinVersion:   tls.VersionTLS10,
		Certificates: []tls.Certificate{ecdsaServerCertificate(t)},
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA},
	})
	findings := tlsFindings(t, ts)
	if f, _ := byID(findings, "TLS-001"); f.Status != StatusError ||
		!strings.Contains(f.Detail, `the server ended the handshakes at TLS 1.1 with the alert "handshake failure" and TLS 1.0 with the alert "handshake failure", not with the protocol_version alert`) ||
		!strings.Contains(f.Detail, "DHE") || !strings.Contains(f.Evidence, "TLS 1.1 ended (remote error: tls: handshake failure)") {
		t.Errorf("TLS-001 against TLS 1.0 and 1.1 with no suite in common = %s %q | %q; want an ERROR naming the alert", f.Status, f.Detail, f.Evidence)
	}
	if f, _ := byID(findings, "TLS-005"); f.Status != StatusError ||
		!strings.Contains(f.Detail, `the server ended a TLS 1.2 handshake with the alert "handshake failure", not with the protocol_version alert`) ||
		!strings.Contains(f.Evidence, "TLS 1.2 ended (remote error: tls: handshake failure)") {
		t.Errorf("TLS-005 against TLS 1.2 with no suite in common = %s %q | %q; want an ERROR naming the alert", f.Status, f.Detail, f.Evidence)
	}
	wantStatus(t, findings, "TLS-002", StatusPass)

	// A close after the ClientHello is no protocol_version alert either.
	s := tlsScanner(t, "https://"+hangUpListener(t, 0), Options{Insecure: true})
	modern := tls.ConnectionState{Version: tls.VersionTLS13}
	if f := tls13OnlyFinding(s, modern); f.Status != StatusError || !strings.Contains(f.Detail, "with a close without an alert, not with the protocol_version alert") {
		t.Errorf("TLS-005 against a close after the ClientHello = %s %q; want an ERROR", f.Status, f.Detail)
	}
	if f := legacyVersionFinding(s, modern); f.Status != StatusError || !strings.Contains(f.Detail, "TLS 1.1 with a close without an alert and TLS 1.0 with a close without an alert") {
		t.Errorf("TLS-001 against a close after the ClientHello = %s %q; want an ERROR", f.Status, f.Detail)
	}

	// The protocol_version alert passes both, as Kula's listener sends it.
	findings = tlsFindings(t, tlsTarget(t, &tls.Config{MinVersion: tls.VersionTLS13}))
	for _, id := range []string{"TLS-001", "TLS-005"} {
		if f, _ := byID(findings, id); f.Status != StatusPass || !strings.Contains(f.Detail, "protocol_version alert") {
			t.Errorf("%s against a TLS 1.3-only server = %s %q; want a PASS naming the alert", id, f.Status, f.Detail)
		}
	}
}

// serverKeyExchanges are those of a server that agrees a hybrid post-quantum
// key exchange, named so that the test's environment cannot change them.
var serverKeyExchanges = []tls.CurveID{
	tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024,
	tls.X25519, tls.CurveP256, tls.CurveP384,
}

// The key exchanges TLS-006 offers, as offered names them: with the hybrids,
// and what is left of them without.
const (
	offeredWithHybrids = "P-256, P-384, P-521, SecP256r1MLKEM768, SecP384r1MLKEM1024, X25519, X25519MLKEM768"
	offeredClassical   = "P-256, P-384, P-521, X25519"
)

// offered returns the key exchanges a TLS-006 finding's evidence names as
// offered, sorted. Their order on the wire is Go's own, whatever order the
// configuration names them in, and is not the same in every release: Go
// 1.26.12 offers P-384 and P-521 before X25519 and P-256.
func offered(evidence string) string {
	_, list, _ := strings.Cut(evidence, "offered ")
	names := strings.Split(list, ", ")
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// TestPostQuantumKeyExchangeIsJudged: TLS-006 passes a server that agrees a
// hybrid post-quantum key exchange with a client that offers one, and warns
// of one that agrees a classical key exchange, which -expect pq turns into a
// FAIL.
func TestPostQuantumKeyExchangeIsJudged(t *testing.T) {
	for _, c := range []struct {
		name   string
		cfg    *tls.Config
		status Status
		says   string
	}{
		{"hybrids", &tls.Config{CurvePreferences: serverKeyExchanges}, StatusPass,
			"agrees the hybrid post-quantum key exchange X25519MLKEM768."},
		// The client sends no share for it: the server asks again.
		{"one hybrid the client sends no share for",
			&tls.Config{CurvePreferences: []tls.CurveID{tls.SecP384r1MLKEM1024, tls.CurveP384}}, StatusPass,
			"agrees the hybrid post-quantum key exchange SecP384r1MLKEM1024."},
		{"classical only", &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}}, StatusWarn,
			"agrees the classical X25519:"},
		{"classical P-256 only", &tls.Config{CurvePreferences: []tls.CurveID{tls.CurveP256}}, StatusWarn,
			"agrees the classical P-256:"},
		{"classical P-521 only", &tls.Config{CurvePreferences: []tls.CurveID{tls.CurveP521}}, StatusWarn,
			"agrees the classical P-521:"},
		// One curve beside the hybrids: which of several a server picks at
		// TLS 1.2 is its Go's order, not the same in every release.
		{"TLS 1.2 only", &tls.Config{MaxVersion: tls.VersionTLS12, CurvePreferences: append(slices.Clone(hybridKeyExchanges), tls.X25519)}, StatusWarn,
			"negotiates TLS 1.2, which has no post-quantum key exchange: a modern client agrees the classical X25519."},
	} {
		ts := tlsTarget(t, c.cfg)
		f, _ := byID(tlsFindings(t, ts), "TLS-006")
		if f.Status != c.status || !strings.Contains(f.Detail, c.says) || offered(f.Evidence) != offeredWithHybrids {
			t.Errorf("%s: TLS-006 = %s %q | %q; want %s saying %q", c.name, f.Status, f.Detail, f.Evidence, c.status, c.says)
		}
		if c.status != StatusWarn {
			continue
		}
		if f.Severity != SevLow || f.Expectation != "pq" || !strings.Contains(f.Remediation, "web.tls") ||
			!strings.Contains(f.Remediation, "ssl_ecdh_curve X25519MLKEM768:X25519:prime256v1") {
			t.Errorf("%s: TLS-006 = %s, expectation %q, fix %q; want a LOW WARN tagged pq naming web.tls and nginx's setting",
				c.name, f.Severity, f.Expectation, f.Remediation)
		}
		s := tlsScanner(t, ts.URL, Options{Insecure: true, Expect: []string{"pq"}})
		findings := runTLSChecks(s)
		s.applyExpectations(findings)
		if f, _ := byID(findings, "TLS-006"); f.Status != StatusFail || f.Expectation != "pq" {
			t.Errorf("%s: TLS-006 under -expect pq = %s, expectation %q; want a FAIL against pq", c.name, f.Status, f.Expectation)
		}
	}
}

// TestPostQuantumProbeIgnoresGODEBUG: a named offer of key exchanges does
// not follow GODEBUG, so GODEBUG=tlsmlkem=0 in the scanner's environment
// leaves the hybrids in TLS-006's offer, and the server's choice is judged.
func TestPostQuantumProbeIgnoresGODEBUG(t *testing.T) {
	t.Setenv("GODEBUG", "tlsmlkem=0")
	ts := tlsTarget(t, &tls.Config{CurvePreferences: serverKeyExchanges})
	f, _ := byID(tlsFindings(t, ts), "TLS-006")
	if f.Status != StatusPass || !strings.Contains(f.Detail, "agrees the hybrid post-quantum key exchange X25519MLKEM768") ||
		offered(f.Evidence) != offeredWithHybrids {
		t.Errorf("TLS-006 under GODEBUG=tlsmlkem=0 = %s %q | %q; want a PASS, the hybrids offered", f.Status, f.Detail, f.Evidence)
	}
}

// TestTLS13AndKeyExchangeProbesThatLearnNothingAreErrors: TLS-005 and
// TLS-006 judge an answer, not the lack of one, and a TLS-006 whose own
// client offers no hybrid asks the server nothing about them.
func TestTLS13AndKeyExchangeProbesThatLearnNothingAreErrors(t *testing.T) {
	modern := tls.ConnectionState{Version: tls.VersionTLS13}
	plain, _ := countingListener(t, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
	s := tlsScanner(t, "https://"+plain, Options{Timeout: 500 * time.Millisecond})
	if f := tls13OnlyFinding(s, modern); f.Status != StatusError || !strings.Contains(f.Detail, "could not learn") {
		t.Errorf("TLS-005 against a ClientHello answered in plain HTTP = %s %q; want an ERROR", f.Status, f.Detail)
	}
	if f := keyExchangeFinding(s); f.Status != StatusError || !strings.Contains(f.Detail, "did not complete") {
		t.Errorf("TLS-006 against a ClientHello answered in plain HTTP = %s %q; want an ERROR", f.Status, f.Detail)
	}

	// Key exchanges Go does not implement are left out of the offer
	// without an error, as a Go patched to a local policy may leave out the
	// hybrids.
	savedHybrids, savedClassical := hybridKeyExchanges, classicalKeyExchanges
	t.Cleanup(func() { hybridKeyExchanges, classicalKeyExchanges = savedHybrids, savedClassical })
	hybridKeyExchanges = []tls.CurveID{0x7a7a, 0x7b7b}
	address, dialed := unacceptedListener(t)
	s = tlsScanner(t, "https://"+address, Options{Timeout: 500 * time.Millisecond})
	f := keyExchangeFinding(s)
	if f.Status != StatusError || !strings.Contains(f.Detail, "offers none of the hybrid key exchanges") ||
		!strings.Contains(f.Detail, "The Go it was built with leaves them out") ||
		!strings.HasPrefix(f.Evidence, "offered ") || offered(f.Evidence) != offeredClassical || dialed() {
		t.Errorf("TLS-006 with a client that offers no hybrid = %s %q | %q; want an ERROR that names the cause and asks the target nothing",
			f.Status, f.Detail, f.Evidence)
	}

	// With none it implements, the client builds no hello at all.
	classicalKeyExchanges = []tls.CurveID{0x7c7c}
	if f := keyExchangeFinding(s); f.Status != StatusError || !strings.Contains(f.Detail, "could not build its handshake") || dialed() {
		t.Errorf("TLS-006 with a client that can build no hello = %s %q; want an ERROR that asks the target nothing", f.Status, f.Detail)
	}
}

// TestTLS13AndKeyExchangeProbesTheClientCannotMakeAreErrors: a TLS-005 or
// TLS-006 probe whose hello the scanner's own client cannot build, or that
// its client fails to send, asked the target nothing, and says so in an
// ERROR.
func TestTLS13AndKeyExchangeProbesTheClientCannotMakeAreErrors(t *testing.T) {
	modern := tls.ConnectionState{Version: tls.VersionTLS13}
	// No version is both at least TLS 1.3 and at most TLS 1.2.
	impossible := func(conn net.Conn, cfg *tls.Config) *tls.Conn {
		cfg = cfg.Clone()
		cfg.MinVersion, cfg.MaxVersion = tls.VersionTLS13, tls.VersionTLS12
		return tls.Client(conn, cfg)
	}
	t.Cleanup(func() { probeClient = tls.Client })

	// The hello cannot be built: clientOffer fails, and no probe is sent.
	probeClient = impossible
	address, dialed := unacceptedListener(t)
	s := tlsScanner(t, "https://"+address, Options{Timeout: 500 * time.Millisecond})
	if f := tls13OnlyFinding(s, modern); f.Status != StatusError || !strings.Contains(f.Detail, "could not build a TLS 1.2 handshake") || dialed() {
		t.Errorf("TLS-005 whose hello cannot be built = %s %q; want an ERROR that asks the target nothing", f.Status, f.Detail)
	}
	if f := keyExchangeFinding(s); f.Status != StatusError || !strings.Contains(f.Detail, "could not build its handshake") || dialed() {
		t.Errorf("TLS-006 whose hello cannot be built = %s %q; want an ERROR that asks the target nothing", f.Status, f.Detail)
	}

	// The hello is built, but the probe's client fails before it sends it.
	probeClient = func(conn net.Conn, cfg *tls.Config) *tls.Conn {
		if _, probe := conn.(*sentConn); probe {
			return impossible(conn, cfg)
		}
		return tls.Client(conn, cfg)
	}
	listener := unacceptedTCPListener(t)
	s = tlsScanner(t, "https://"+listener.Addr().String(), Options{Timeout: 500 * time.Millisecond})
	f := tls13OnlyFinding(s, modern)
	if f.Status != StatusError || !strings.Contains(f.Detail, "failed before it sent anything") || !strings.Contains(f.Evidence, "TLS 1.2 not sent") {
		t.Errorf("TLS-005 whose client fails before it sends = %s %q | %q; want an ERROR", f.Status, f.Detail, f.Evidence)
	}
	if sent := bytesSent(t, listener); sent != 0 {
		t.Errorf("TLS-005's probe sent %d bytes, want none", sent)
	}
	f = keyExchangeFinding(s)
	if f.Status != StatusError || !strings.Contains(f.Detail, "failed before it sent anything") {
		t.Errorf("TLS-006 whose client fails before it sends = %s %q | %q; want an ERROR", f.Status, f.Detail, f.Evidence)
	}
	if sent := bytesSent(t, listener); sent != 0 {
		t.Errorf("TLS-006's probe sent %d bytes, want none", sent)
	}
}

// unacceptedTCPListener listens on a loopback port and accepts nothing by
// itself: a connection made to it waits in its queue, closed or not, until
// a test accepts it.
func unacceptedTCPListener(t *testing.T) *net.TCPListener {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// unacceptedListener is an unacceptedTCPListener's address, and a function
// that reports whether a connection was made to it since it last asked. A
// dial returns once the kernel has queued the connection, so a probe that
// connected before the call is always found.
func unacceptedListener(t *testing.T) (string, func() bool) {
	t.Helper()
	listener := unacceptedTCPListener(t)
	return listener.Addr().String(), func() bool {
		_ = listener.SetDeadline(time.Now().Add(50 * time.Millisecond))
		conn, err := listener.Accept()
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}
}

// bytesSent accepts the next connection made to listener, which its client
// has already closed, and returns how many bytes the client sent on it
// before the close. It fails the test when no connection was made.
func bytesSent(t *testing.T, listener *net.TCPListener) int {
	t.Helper()
	_ = listener.SetDeadline(time.Now().Add(time.Second))
	conn, err := listener.Accept()
	if err != nil {
		t.Fatalf("no connection was made: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	sent, _ := io.Copy(io.Discard, conn)
	return int(sent)
}

// TestTLSProbesThatGetNoAnswerAreErrors: a probing handshake that times out
// learns nothing, so it is not counted as refused.
func TestTLSProbesThatGetNoAnswerAreErrors(t *testing.T) {
	s := tlsScanner(t, "https://"+silentListener(t).Addr().String(), Options{Timeout: 200 * time.Millisecond})
	if h := s.tryHandshake(s.insecureProbeConfig(tls.VersionTLS10, tls.VersionTLS10, nil)); h.err == nil || h.refused {
		t.Errorf("a handshake the target never answered: err %v, refused %v; want an error, not a refusal", h.err, h.refused)
	}
	s = tlsScanner(t, "https://"+closedAddress(t), Options{})
	if h := s.tryHandshake(s.tlsConfig()); h.err == nil || h.refused {
		t.Errorf("a connection that could not be made: err %v, refused %v; want an error, not a refusal", h.err, h.refused)
	}
	s = tlsScanner(t, "https://"+hangUpListener(t, 0), Options{})
	if h := s.tryHandshake(s.tlsConfig()); h.err == nil || !h.refused {
		t.Errorf("a handshake the target hung up on: err %v, refused %v; want a refusal", h.err, h.refused)
	}
}

// countingListener accepts connections, reads what each sends for up to a
// second, then answers it with answer (nothing when empty) and holds it open
// a little longer: it never refuses a handshake. received counts the bytes
// read.
func countingListener(t *testing.T, answer string) (string, *atomic.Int64) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	received := &atomic.Int64{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				n, _ := conn.Read(make([]byte, 4096))
				received.Add(int64(n))
				if answer != "" {
					_, _ = conn.Write([]byte(answer))
				}
				time.Sleep(time.Second)
			}()
		}
	}()
	return listener.Addr().String(), received
}

// TestTLSProbesTheClientCannotMakeAreNotRefusals: only an alert from the
// target, or a close or reset after the ClientHello, is a refusal. A probe
// the scanner's own client gives up on before sending anything was never
// put to the target; an answer that is not TLS refuses nothing either.
func TestTLSProbesTheClientCannotMakeAreNotRefusals(t *testing.T) {
	listener := unacceptedTCPListener(t)
	s := tlsScanner(t, "https://"+listener.Addr().String(), Options{Timeout: 500 * time.Millisecond})
	// No version is both at least TLS 1.2 and at most TLS 1.1: the client
	// fails before it sends anything, as in FIPS 140 mode for TLS 1.0.
	h := s.tryHandshake(s.insecureProbeConfig(tls.VersionTLS12, tls.VersionTLS11, nil))
	if sent := bytesSent(t, listener); h.err == nil || h.refused || !h.local || sent != 0 {
		t.Errorf("a handshake the client could not build: err %v, refused %v, local %v, %d bytes sent; want a local failure, no refusal, nothing sent",
			h.err, h.refused, h.local, sent)
	}

	plain, _ := countingListener(t, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
	s = tlsScanner(t, "https://"+plain, Options{Timeout: 500 * time.Millisecond})
	if h := s.tryHandshake(s.insecureProbeConfig(tls.VersionTLS10, tls.VersionTLS10, nil)); h.err == nil || h.refused || h.local {
		t.Errorf("a ClientHello answered in plain HTTP: err %v, refused %v, local %v; want neither a refusal nor a local failure", h.err, h.refused, h.local)
	}

	// TLS-001 with a version the client cannot offer is an ERROR that says
	// the probe could not be made, not a pass.
	modern := tlsTarget(t, nil)
	saved := legacyVersions
	legacyVersions = []uint16{0x0300} // SSL 3.0, which Go's client never offers
	t.Cleanup(func() { legacyVersions = saved })
	f, _ := byID(tlsFindings(t, modern), "TLS-001")
	if f.Status != StatusError || !strings.Contains(f.Detail, "could not be made") || !strings.Contains(f.Evidence, "not sent") {
		t.Errorf("TLS-001 with a probe the client cannot make = %s %q | %q; want an ERROR", f.Status, f.Detail, f.Evidence)
	}
}

// TestClientOfferReadsTheClientHello: clientOffer reports the suites and key
// exchanges the scanner's client puts in its ClientHello, and the client's
// own failure.
func TestClientOfferReadsTheClientHello(t *testing.T) {
	s := tlsScanner(t, "https://kula-scan.invalid", Options{})
	insecure := suiteIDs(tls.InsecureCipherSuites())
	offered, err := clientOffer(s.insecureProbeConfig(tls.VersionTLS12, tls.VersionTLS12, insecure))
	if err != nil || !fips140.Enabled() && len(offered.suites) != len(insecure) {
		t.Errorf("the insecure suites offered: %v (%v); want all %d", suiteNames(offered.suites), err, len(insecure))
	}
	// The key exchanges a configuration names are offered, in Go's order of
	// preference; a TLS 1.2 hello carries no hybrid.
	cfg := s.insecureProbeConfig(tls.VersionTLS12, tls.VersionTLS13, nil)
	cfg.CurvePreferences = []tls.CurveID{tls.SecP256r1MLKEM768, tls.CurveP256}
	offered, err = clientOffer(cfg)
	if err != nil || !slices.Equal(offered.curves, cfg.CurvePreferences) {
		t.Errorf("the key exchanges offered: %s (%v); want SecP256r1MLKEM768, P-256", keyExchangeNames(offered.curves), err)
	}
	cfg.MaxVersion = tls.VersionTLS12
	if offered, err = clientOffer(cfg); err != nil || !slices.Equal(offered.curves, []tls.CurveID{tls.CurveP256}) {
		t.Errorf("the key exchanges a TLS 1.2 hello offers: %s (%v); want P-256", keyExchangeNames(offered.curves), err)
	}
	if _, err := clientOffer(s.insecureProbeConfig(tls.VersionTLS12, tls.VersionTLS11, nil)); err == nil {
		t.Errorf("a ClientHello the client cannot build was read")
	}
}

// fipsChildEnv marks the run of the test binary that
// TestTLSProbesInFIPSModeAreErrors starts in FIPS 140 mode.
const fipsChildEnv = "KULA_SCAN_TEST_FIPS_CHILD"

// TestTLSProbesInFIPSModeAreErrors runs the TLS checks in FIPS 140 mode, in
// a run of the test binary of its own: Go's client then builds no handshake
// below TLS 1.2 and offers only the approved insecure suites, so TLS-001 and
// TLS-002 cannot be judged, which is an ERROR, not a pass. At TLS 1.2 it
// offers only the approved suites, so a refusal says nothing of the others
// (TLS-005); a completion stands. It still offers the hybrid key exchanges,
// which are approved (TLS-006).
func TestTLSProbesInFIPSModeAreErrors(t *testing.T) {
	if os.Getenv(fipsChildEnv) == "1" {
		if !fips140.Enabled() {
			t.Skip("FIPS 140 mode is not available")
		}
		findings := tlsFindings(t, tlsTarget(t, &tls.Config{
			CurvePreferences: serverKeyExchanges, Certificates: []tls.Certificate{ecdsaServerCertificate(t)},
		}))
		for _, id := range []string{"TLS-001", "TLS-002"} {
			if f, _ := byID(findings, id); f.Status != StatusError || !strings.Contains(f.Detail, "FIPS 140 mode") {
				t.Errorf("%s in FIPS 140 mode = %s %q | %q; want an ERROR that names the mode", id, f.Status, f.Detail, f.Evidence)
			}
		}
		wantStatus(t, findings, "TLS-003", StatusPass)
		wantStatus(t, findings, "TLS-005", StatusWarn) // it completes TLS 1.2
		wantStatus(t, findings, "TLS-006", StatusPass)

		findings = tlsFindings(t, tlsTarget(t, &tls.Config{MinVersion: tls.VersionTLS13}))
		if f, _ := byID(findings, "TLS-005"); f.Status != StatusError || !strings.Contains(f.Detail, "FIPS 140 mode") ||
			!strings.Contains(f.Evidence, "not offered by the scanner's TLS client") {
			t.Errorf("TLS-005 refused in FIPS 140 mode = %s %q | %q; want an ERROR that names the mode", f.Status, f.Detail, f.Evidence)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTLSProbesInFIPSModeAreErrors$", "-test.v")
	cmd.Env = append(os.Environ(), fipsChildEnv+"=1", "GODEBUG=fips140=on")
	out, err := cmd.CombinedOutput()
	switch {
	case err != nil:
		t.Errorf("the TLS checks in FIPS 140 mode: %v\n%s", err, out)
	case bytes.Contains(out, []byte("--- SKIP")):
		t.Skipf("FIPS 140 mode is not available:\n%s", out)
	}
}

// discardLog is an error log for test servers whose errors are expected.
func discardLog() *log.Logger {
	return log.New(io.Discard, "", 0)
}
