//go:build go1.27

package main

import (
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/x509"
	"strings"
	"testing"
	"time"
)

// TestTLSCertificateWithMLDSA: built with Go 1.27 or later, the scanner reads
// a post-quantum ML-DSA key and signature. Both are sound, and Kula's listener
// presents them with a warning: a low WARN that names the parameter set and
// the browser that does not accept it, never a FAIL.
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
		f := certificateFinding(tc.chain, now)
		if f.Status != tc.status || !strings.Contains(f.Detail, tc.says) {
			t.Errorf("%s: TLS-003 = %s %q, want %s saying %q", tc.name, f.Status, f.Detail, tc.status, tc.says)
		}
		if tc.status == StatusWarn && f.Severity != SevLow {
			t.Errorf("%s: severity %s, want low", tc.name, f.Severity)
		}
	}
	if f := certificateFinding([]*x509.Certificate{&pq}, now); !strings.Contains(f.Evidence, "ML-DSA-65 key") {
		t.Errorf("the evidence does not name the key: %q", f.Evidence)
	}
}
