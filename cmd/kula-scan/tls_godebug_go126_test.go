//go:build !go1.27

package main

import (
	"strings"
	"testing"
	"time"
)

// TestPostQuantumProbeNamesGODEBUG: built with Go before 1.27, a named offer
// of key exchanges still follows GODEBUG, and GODEBUG=tlsmlkem=0 in the
// scanner's environment takes every hybrid out of TLS-006's offer: the
// check is an ERROR that names the setting, and asks the target nothing. Its
// counterpart for Go 1.27 and later is in tls_godebug_go127_test.go.
func TestPostQuantumProbeNamesGODEBUG(t *testing.T) {
	t.Setenv("GODEBUG", "tlsmlkem=0")
	address, dialed := unacceptedListener(t)
	s := tlsScanner(t, "https://"+address, Options{Insecure: true, Timeout: time.Second})
	f := keyExchangeFinding(s)
	if f.Status != StatusError || !strings.Contains(f.Detail, "offers none of the hybrid key exchanges") ||
		!strings.Contains(f.Detail, "GODEBUG=tlsmlkem=0") ||
		!strings.HasPrefix(f.Evidence, "offered ") || offered(f.Evidence) != offeredClassical || dialed() {
		t.Errorf("TLS-006 under GODEBUG=tlsmlkem=0 = %s %q | %q; want an ERROR that names the setting and asks the target nothing",
			f.Status, f.Detail, f.Evidence)
	}
}
