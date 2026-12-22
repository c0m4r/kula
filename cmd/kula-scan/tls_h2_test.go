package main

import (
	"crypto/tls"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// These tests cover TLS-008, the bound on the requests one HTTP/2
// connection carries at once.

// h2Target serves a plain page over TLS with HTTP/2 on, allowing streams
// concurrent streams on a connection (0: net/http's default, 250).
func h2Target(t *testing.T, streams int) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("kula is healthy"))
	}))
	ts.EnableHTTP2 = true
	if streams > 0 {
		ts.Config.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: streams}
	}
	ts.Config.ErrorLog = discardLog()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts
}

// h2Frames is a TLS server that offers h2 and, once it has read the client
// preface, writes frames, as they are, and holds the connection a little.
func h2Frames(t *testing.T, frames string) string {
	t.Helper()
	cert := h2Target(t, 0).TLS.Certificates
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: cert, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := io.ReadFull(conn, make([]byte, len(h2Preface))); err != nil {
					return
				}
				_, _ = io.WriteString(conn, frames)
				_, _ = conn.Read(make([]byte, 1))
			}()
		}
	}()
	return "https://" + listener.Addr().String()
}

// settingsFrame returns a SETTINGS frame that carries settings, pairs of
// identifier and value.
func settingsFrame(settings ...uint32) string {
	payload := make([]byte, 0, len(settings)*3)
	for i := 0; i+1 < len(settings); i += 2 {
		payload = binary.BigEndian.AppendUint16(payload, uint16(settings[i]))
		payload = binary.BigEndian.AppendUint32(payload, settings[i+1])
	}
	head := []byte{byte(len(payload) >> 16), byte(len(payload) >> 8), byte(len(payload)), h2FrameSettings, 0, 0, 0, 0, 0}
	return string(head) + string(payload)
}

func TestHTTP2ConcurrentStreamsAreBounded(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		target   string
		status   Status
		severity Severity
		says     string
	}{
		{"Kula's bound", h2Target(t, 100).URL, StatusPass, SevMedium, "allows at most 100 requests at once"},
		{"net/http's default", h2Target(t, 0).URL, StatusPass, SevMedium, "allows at most 250 requests at once"},
		{"a bound far above", h2Target(t, 5000).URL, StatusWarn, SevLow, "allows 5000 requests at once"},
		{"no bound", h2Frames(t, settingsFrame(0x4, 65535, 0x5, 16384)), StatusWarn, SevMedium,
			"carry no SETTINGS_MAX_CONCURRENT_STREAMS"},
		{"an empty SETTINGS frame", h2Frames(t, settingsFrame()), StatusWarn, SevMedium,
			"carry no SETTINGS_MAX_CONCURRENT_STREAMS"},
		{"the bound named twice", h2Frames(t, settingsFrame(0x3, 5000, 0x3, 64)), StatusPass, SevMedium,
			"allows at most 64 requests at once"},
		{"no HTTP/2", tlsTarget(t, nil).URL, StatusSkip, SevInfo, "does not offer HTTP/2"},
		{"another frame first", h2Frames(t, "\x00\x00\x08\x06\x00\x00\x00\x00\x00"+strings.Repeat("\x00", 8)), StatusError, SevInfo,
			"first HTTP/2 frame is not its SETTINGS (type 6"},
		{"a SETTINGS acknowledgement first", h2Frames(t, "\x00\x00\x00\x04\x01\x00\x00\x00\x00"), StatusError, SevInfo,
			"is not its SETTINGS"},
		{"a SETTINGS frame of odd length", h2Frames(t, "\x00\x00\x05\x04\x00\x00\x00\x00\x00"+strings.Repeat("\x00", 5)), StatusError, SevInfo,
			"is 5 bytes long"},
		{"nothing", h2Frames(t, ""), StatusError, SevInfo, "sent no HTTP/2 frame"},
	}
	for _, c := range cases {
		s := tlsScanner(t, c.target, Options{Insecure: true, Timeout: time.Second})
		findings := runHTTP2StreamsCheck(s)
		f, _ := byID(findings, "TLS-008")
		if len(findings) != 1 || f.Status != c.status || f.Severity != c.severity || !strings.Contains(f.Detail, c.says) {
			t.Errorf("%s: TLS-008 = %s %s %q | %q; want %s %s saying %q", c.name, f.Status, f.Severity, f.Detail, f.Evidence, c.status, c.severity, c.says)
		}
		if f.Status == StatusFail && !strings.Contains(f.Remediation, "web.tls") {
			t.Errorf("%s: the remediation does not name web.tls: %q", c.name, f.Remediation)
		}
	}

	// Without -insecure the certificate is verified, as for any request.
	s := tlsScanner(t, h2Target(t, 100).URL, Options{Timeout: time.Second})
	if f, _ := byID(runHTTP2StreamsCheck(s), "TLS-008"); f.Status != StatusError || !strings.Contains(f.Detail, "certificate") {
		t.Errorf("TLS-008 against an untrusted certificate = %s %q; want an ERROR", f.Status, f.Detail)
	}

	// It goes where -connect sends every connection.
	ts := h2Target(t, 100)
	s = tlsScanner(t, "https://kula.example.com/", Options{Insecure: true, Connect: ts.Listener.Addr().String()})
	wantStatus(t, runHTTP2StreamsCheck(s), "TLS-008", StatusPass)

	// A closed port is an ERROR.
	s = tlsScanner(t, "https://"+closedAddress(t), Options{Insecure: true, Timeout: time.Second})
	wantStatus(t, runHTTP2StreamsCheck(s), "TLS-008", StatusError)
}
