//go:build go1.27

package web

import (
	"crypto/tls"
	"testing"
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
