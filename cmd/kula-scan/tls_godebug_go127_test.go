//go:build go1.27

package main

import (
	"crypto/tls"
	"strings"
	"testing"
)

// TestPostQuantumProbeIgnoresGODEBUG: built with Go 1.27 or later, a named
// offer of key exchanges no longer follows GODEBUG, so GODEBUG=tlsmlkem=0 in
// the scanner's environment leaves the hybrids in TLS-006's offer, and the
// server's choice is judged. Its counterpart for older Go is in
// tls_godebug_go126_test.go.
func TestPostQuantumProbeIgnoresGODEBUG(t *testing.T) {
	t.Setenv("GODEBUG", "tlsmlkem=0")
	ts := tlsTarget(t, &tls.Config{CurvePreferences: serverKeyExchanges})
	f, _ := byID(tlsFindings(t, ts), "TLS-006")
	if f.Status != StatusPass || !strings.Contains(f.Detail, "agrees the hybrid post-quantum key exchange X25519MLKEM768") ||
		offered(f.Evidence) != offeredWithHybrids {
		t.Errorf("TLS-006 under GODEBUG=tlsmlkem=0 = %s %q | %q; want a PASS, the hybrids offered", f.Status, f.Detail, f.Evidence)
	}
}
