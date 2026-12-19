//go:build go1.27

package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"strings"
	"testing"
	"time"

	"kula/internal/config"
)

// Built with Go 1.27 or later only: Go 1.26 applies GODEBUG=tlsmlkem=0 to a
// set of key exchanges that is named, too, and its own client then cannot
// offer a hybrid either, so there the test below has nothing to hold.

// TestTLSKeyExchangesDoNotFollowGODEBUG: GODEBUG=tlsmlkem=0 in the service's
// environment takes the hybrids out of Go's defaults. The listener names its
// key exchanges itself, so it still agrees one.
func TestTLSKeyExchangesDoNotFollowGODEBUG(t *testing.T) {
	t.Setenv("GODEBUG", "tlsmlkem=0")
	ts := startTLSServer(t, nil)
	if st, err := ts.handshake(ts.clientConfig()); err != nil {
		t.Fatalf("handshake: %v", err)
	} else if st.CurveID == tls.X25519MLKEM768 {
		t.Skip("GODEBUG=tlsmlkem=0 does not change this Go's defaults: nothing to tell apart")
	}
	hybrid := ts.clientConfig()
	hybrid.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	if st, err := ts.handshake(hybrid); err != nil || st.CurveID != tls.X25519MLKEM768 {
		t.Errorf("with GODEBUG=tlsmlkem=0, a client offering only X25519MLKEM768 agreed %s, %v", st.CurveID, err)
	}
}

// TestMLDSACertificateIsServedWithAWarning: built with Go 1.27 or later, Kula
// loads a certificate with a post-quantum ML-DSA key and signs the handshake
// with it, which Go's own client completes. The log names the parameter set
// and says which browser does not accept it.
func TestMLDSACertificateIsServedWithAWarning(t *testing.T) {
	logs := captureLog(t)
	ca := newTestCA(t)
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM := ca.issue(t, "mldsa.test", key, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	certPath, keyPath := writePair(t, certPEM, keyPEM)
	ts := startTLSServer(t, func(cfg *config.WebConfig) { cfg.TLS.Cert, cfg.TLS.Key = certPath, keyPath })

	st, err := ts.handshake(&tls.Config{RootCAs: ca.pool, ServerName: "localhost"})
	if err != nil {
		t.Fatalf("handshake with an ML-DSA certificate: %v", err)
	}
	if got := st.PeerCertificates[0].Subject.CommonName; got != "mldsa.test" {
		t.Errorf("presented %q, want mldsa.test", got)
	}
	if st.Version != tls.VersionTLS13 || st.CurveID != tls.X25519MLKEM768 {
		t.Errorf("agreed %s with %s, want TLS 1.3 with X25519MLKEM768", tls.VersionName(st.Version), st.CurveID)
	}
	for _, want := range []string{
		"with the certificate for localhost, 127.0.0.1, ::1, ML-DSA-65 key, issued by",
		"Warning: not every browser opens the dashboard with the TLS certificate: the certificate has an ML-DSA-65 key, a post-quantum one, which Firefox does not accept yet; Chrome does",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, logs.String())
		}
	}
}

// TestBrowserRefusalOfMLDSA: an ML-DSA key on the server's certificate, and
// an ML-DSA signature below the root, are what Firefox 162 was seen to refuse
// and Chromium 159 to accept.
func TestBrowserRefusalOfMLDSA(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	p256 := &ecdsa.PublicKey{Curve: elliptic.P256()}
	cert := func(cn, issuer string, key any, alg x509.SignatureAlgorithm) *x509.Certificate {
		return &x509.Certificate{
			Subject: pkix.Name{CommonName: cn}, RawSubject: []byte(cn), RawIssuer: []byte(issuer),
			PublicKey: key, SignatureAlgorithm: alg,
		}
	}
	for _, tc := range []struct {
		name  string
		chain []*x509.Certificate
		want  string
	}{
		{"an ML-DSA key", []*x509.Certificate{cert("leaf", "ca", key.PublicKey(), x509.ECDSAWithSHA256)},
			"the certificate has an ML-DSA-44 key, a post-quantum one, which Firefox does not accept yet"},
		{"signed with ML-DSA", []*x509.Certificate{cert("leaf", "ca", p256, x509.MLDSA65)},
			"the certificate is signed with ML-DSA-65, a post-quantum signature, which Firefox does not verify yet"},
		{"an intermediate signed with ML-DSA", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA256), cert("mid", "root", p256, x509.MLDSA87),
		}, `the intermediate "mid" is signed with ML-DSA-87`},
		{"an ML-DSA key further up", []*x509.Certificate{
			cert("leaf", "mid", p256, x509.ECDSAWithSHA256), cert("mid", "root", key.PublicKey(), x509.ECDSAWithSHA256),
		}, ""},
		{"an ML-DSA root sent along", []*x509.Certificate{
			cert("leaf", "root", p256, x509.ECDSAWithSHA256), cert("root", "root", key.PublicKey(), x509.MLDSA44),
		}, ""},
	} {
		got := browserRefusal(tc.chain)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: browserRefusal = %q, want %q", tc.name, got, tc.want)
		}
	}
}
