package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Fuzz coverage for what the scanner reads from a target, which may be
// hostile: the answer on a raw connection, the UI page the integrity checks
// take apart, and the HTTP/2 frames DOS-UNREAD counts. None may panic, hang
// or hold more than its bound, and none may hand a check something it is
// documented never to return.

// answerConn is a connection whose peer sent answer and closed.
type answerConn struct {
	net.Conn // nil: the readers only read
	io.Reader
}

func (c answerConn) Read(p []byte) (int, error)     { return c.Reader.Read(p) }
func (answerConn) Close() error                     { return nil }
func (answerConn) SetDeadline(time.Time) error      { return nil }
func (answerConn) SetReadDeadline(time.Time) error  { return nil }
func (answerConn) SetWriteDeadline(time.Time) error { return nil }

// FuzzReadRawResponse feeds readResponse and readRawResponse whatever a
// target writes in answer to a raw request. A status a check may judge is a
// final one: 101, or 200 and above, never a code under 100, which net/http
// parses without an error, nor an informational one. An answer that is no
// HTTP response is status 0, and only a target that never answered is an
// error.
func FuzzReadRawResponse(f *testing.F) {
	for _, seed := range []string{
		"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok",
		"HTTP/1.1 403 Forbidden\r\nContent-Type: application/json\r\n\r\n{\"error\":\"host not allowed\"}",
		"HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n",
		"HTTP/1.1 100 Continue\r\n\r\n",
		strings.Repeat("HTTP/1.1 103 Early Hints\r\n\r\n", maxInformational+2),
		"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n",
		"HTTP/1.1 000 \r\n\r\n",
		"HTTP/1.1 +00 x\r\n\r\n",
		"HTTP/1.1 -00 x\r\n\r\n",
		"HTTP/1.1 099 x\r\n\r\n",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nffffffffffffffff\r\n",
		"HTTP/1.1 200 OK\r\nContent-Length: 99999999999\r\n\r\nshort",
		"HTTP/1.1 200 OK\r\nContent-Length: -1\r\n\r\n",
		"HTTP/1.1 431 Request Header Fields Too Large\r\n\r\n",
		"\x15\x03\x01\x00\x02\x02\x46", // a TLS alert
		"SSH-2.0-OpenSSH_9.9\r\n",
		"HTTP/1.1 200 OK\r\nX: " + strings.Repeat("a", 4096),
		"",
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, answer []byte) {
		resp, err := readResponse(answerConn{Reader: strings.NewReader(string(answer))})
		if err == nil {
			if code := resp.StatusCode; code < 200 && code != http.StatusSwitchingProtocols {
				t.Fatalf("readResponse returned status %d for %q: not a final answer", code, answer)
			}
			_ = resp.Body.Close()
		}

		status, body, err := readRawResponse(answerConn{Reader: strings.NewReader(string(answer))})
		switch {
		case err != nil && !errors.Is(err, errNoAnswer):
			// The peer closed, so no read met a deadline.
			t.Fatalf("readRawResponse(%q) failed with %v, which is neither an answer nor silence", answer, err)
		case err != nil && (status != 0 || body != ""):
			t.Fatalf("readRawResponse(%q) returned status %d and a body with the error %v", answer, status, err)
		case status != 0 && status < 200 && status != http.StatusSwitchingProtocols:
			t.Fatalf("readRawResponse returned status %d for %q: not a final answer", status, answer)
		case status == 0 && body != "":
			t.Fatalf("readRawResponse(%q) returned a body without a status", answer)
		case len(body) > maxResponseBodyBytes:
			t.Fatalf("readRawResponse kept %d bytes of body, past its bound", len(body))
		}
	})
}

// FuzzScanPageTags feeds the integrity checks' page reader a hostile UI page:
// scanPageTags, then pageScripts and strongestHashes on what it found. The
// reader keeps only the tags and attributes it names, no more of them than
// its limit and no more of a script's text than maxScriptText, and what it
// returns names a part of the page.
func FuzzScanPageTags(f *testing.F) {
	for _, seed := range []string{
		`<!doctype html><html><head><base href="/kula/"><link rel="modulepreload" href="js/app/main.js" integrity="sha384-AAAA">` +
			`<script src="js/chartjs/chartjs-bundle.min.js" integrity="sha384-AAAA sha512-BBBB?x" defer></script>` +
			`<script nonce="abc" type="module">import "./js/app/main.js"</script></head><body></body></html>`,
		`<script>var s = "<!-- <script>"; // </script> still inside</script><script src=x></script>`,
		`<!-- <script src=//evil.example/x.js></script> --><script src='a.js' integrity=sha256-QUJD></script>`,
		`<style><script src=a.js></script></style><title><script src=b.js></title><textarea><script src=c.js>`,
		`<plaintext><script src=a.js></script>`,
		`<script type="application/json" src=data.json>{}</script><script type=importmap>{}</script>`,
		`<SCRIPT SRC="A.JS" INTEGRITY="SHA256-QUJD" Integrity="second"></SCRIPT>`,
		`<script src="&#x61;.js" integrity="sha256-&#65;"></script><link rel="stylesheet modulepreload" href=" m.js ">`,
		`<script src=a.js`,
		`<script src="a.js" integrity="`,
		"<base href=\"http://[::1\"><script src=\"//evil.example\x00/a.js\"></script>",
		`</script><//><!><?php ?><!--->-->`,
		"<script\x0csrc=a.js\x09integrity=sha512-////></script>",
		strings.Repeat("<script src=a.js></script>", 40),
		strings.Repeat("<", 300),
		"",
	} {
		f.Add(seed, 16)
	}

	page, err := url.Parse("https://kula.example:27960/kula/")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, html string, limit int) {
		limit = max(0, limit%64)
		tags, more, err := scanPageTags(context.Background(), html, limit)
		if err != nil {
			t.Fatalf("scanPageTags failed under a context that is not done: %v", err)
		}
		if len(tags) > limit {
			t.Fatalf("scanPageTags kept %d tags, past its limit of %d", len(tags), limit)
		}
		if more && len(tags) != limit {
			t.Fatalf("scanPageTags says the page has more tags after keeping %d of %d", len(tags), limit)
		}
		for _, tag := range tags {
			if !keptTag(tag.name) {
				t.Fatalf("scanPageTags kept a %q tag", tag.name)
			}
			for name := range tag.attrs {
				if !keptAttribute(name) {
					t.Fatalf("scanPageTags kept the attribute %q of a %s tag", name, tag.name)
				}
			}
			if len(tag.text) > maxScriptText {
				t.Fatalf("scanPageTags kept %d bytes of a script's text, past its bound", len(tag.text))
			}
			if tag.name != "script" && tag.text != "" {
				t.Fatalf("scanPageTags kept text for a %s tag", tag.name)
			}
			if !strings.Contains(html, tag.text) {
				t.Fatalf("scanPageTags returned script text %q that the page does not hold", tag.text)
			}
		}

		refs, inline, base := pageScripts(tags, page)
		if base == nil {
			t.Fatal("pageScripts returned no base URL")
		}
		if len(refs)+len(inline) > len(tags) {
			t.Fatalf("pageScripts found %d scripts in %d tags", len(refs)+len(inline), len(tags))
		}
		for _, ref := range refs {
			if ref.kind != "script" && ref.kind != "modulepreload" {
				t.Fatalf("pageScripts returned a reference of kind %q", ref.kind)
			}
			if ref.url != nil && ref.url.Fragment != "" {
				t.Fatalf("pageScripts kept the fragment of %q", ref.url)
			}
			if !ref.hasHash && ref.integrity != "" {
				t.Fatalf("pageScripts returned the integrity %q of a tag without one", ref.integrity)
			}
			alg, digests := strongestHashes(ref.integrity)
			if (alg == "") != (len(digests) == 0) {
				t.Fatalf("strongestHashes(%q) = %q with %d digests", ref.integrity, alg, len(digests))
			}
			if alg != "" && digestOf(alg, nil) == nil {
				t.Fatalf("strongestHashes(%q) names %q, which is no supported algorithm", ref.integrity, alg)
			}
		}
	})
}

// FuzzH2Answers feeds h2Answers, DOS-UNREAD's reader, whatever a target
// writes on an HTTP/2 connection. Every request is held, ended or silent,
// once each, and only a connection that left requests silent is an error.
func FuzzH2Answers(f *testing.F) {
	for _, seed := range []string{
		"\x00\x00\x00\x04\x00\x00\x00\x00\x00" + "\x00\x00\x01\x01\x04\x00\x00\x00\x01\x88" + "\x00\x00\x01\x01\x05\x00\x00\x00\x03\x88",
		"\x00\x00\x01\x01\x04\x00\x00\x00\x01\x88" + "\x00\x00\x00\x00\x01\x00\x00\x00\x01",
		"\x00\x00\x04\x03\x00\x00\x00\x00\x05\x00\x00\x00\x02",
		"\x00\x00\x08\x07\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00",
		"\xff\xff\xff\x01\x05\x00\x00\x00\x01",
		"\x00\x00\x01\x01\x05\xff\xff\xff\xff\x88",
		"\x00\x00\x09\x01\x05\x00\x00\x00\x01short",
		"",
	} {
		f.Add([]byte(seed), 4)
	}
	f.Fuzz(func(t *testing.T, frames []byte, requests int) {
		requests = max(0, requests%64)
		held, ended, silent, err := h2Answers(answerConn{Reader: strings.NewReader(string(frames))}, requests, time.Second)
		switch {
		case held < 0 || ended < 0 || silent < 0 || held+ended+silent != requests:
			t.Fatalf("of %d requests h2Answers(%q) found %d held, %d ended and %d silent", requests, frames, held, ended, silent)
		case (err != nil) != (silent > 0):
			// The peer closed, so the reading ended with every answer or an error.
			t.Fatalf("h2Answers(%q) left %d of %d requests silent with the error %v", frames, silent, requests, err)
		}
	})
}
