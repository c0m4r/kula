package main

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// Denial-of-service / resource-exhaustion probes. Every check here is
// disruptive (holds many sockets open, sends multi-megabyte requests, floods
// connections) so they are all aggressive and only run with -aggressive. They
// assert that Kula's protocol-level safeguards actually fire:
//
//   - slow-request reaping        → http.Server.ReadTimeout (30s)
//   - oversized request headers   → http.Server MaxHeaderBytes (64 KiB; Go default 1 MiB)
//   - idle-connection resilience  → ReadTimeout/IdleTimeout reaping
//   - connections from one client → connLimiter (internal/web/connlimit.go)
//   - unread answers of one client → limitRequests (internal/web/connlimit.go)
//   - oversized WebSocket message → conn.SetReadLimit(4096)
//
// The slow / idle probes wait up to Scanner.dosWait for the server to drop a
// stalled connection; raise -dos-wait if the target runs longer read timeouts.

func dosChecks() []check {
	return []check{
		{ids: []string{"DOS-SLOWLORIS"}, run: runSlowlorisCheck, hint: dosWaitHint},
		{ids: []string{"DOS-HEADERBOMB"}, run: runHeaderBombCheck},
		{ids: []string{"DOS-CONNFLOOD"}, run: runConnFloodCheck, hint: dosWaitHint},
		{ids: []string{"DOS-CONNLIMIT"}, run: runConnLimitCheck},
		{ids: []string{"DOS-UNREAD"}, run: runUnreadCheck},
		{ids: []string{"DOS-SILENT"}, run: runSilentConnCheck, hint: dosWaitHint},
		{ids: []string{"DOS-PLAINSLOW"}, run: runPlainSlowCheck, hint: dosWaitHint},
		{ids: []string{"DOS-PLAINBOMB"}, run: runPlainBombCheck},
		{ids: []string{"WS-MSGBOMB"}, run: runWSMsgBombCheck},
	}
}

// dosWaitHint tells the progress line that a probe waits out -dos-wait.
func dosWaitHint(s *Scanner) string {
	return "waits up to -dos-wait " + s.dosWait.String()
}

// isReadTimeout reports whether err is a deadline the scanner set expiring:
// the connection is still open.
func isReadTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// isHangUp reports whether err, from a read or write on a connection, means
// the target ended the connection: an end of file, a reset or an abort.
func isHangUp(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE)
}

// awaitReaping waits, against one deadline wait from now, for the target to
// drop each of conns, and returns how many it dropped. A read that returns
// data (a 408 before the close) or that ends in anything but the deadline
// means the target stopped waiting on that connection. An interrupt closes
// the connections (dialRaw), which ends the wait at once.
func awaitReaping(conns []net.Conn, wait time.Duration) int {
	deadline := time.Now().Add(wait)
	var reaped atomic.Int64
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			_ = c.SetReadDeadline(deadline)
			if _, err := c.Read(make([]byte, 64)); !isReadTimeout(err) {
				reaped.Add(1)
			}
		}(c)
	}
	wg.Wait()
	return int(reaped.Load())
}

// freshHealth asks for /health over a connection of its own, as a client
// arriving during a flood would, and closes it. The HTTP client's pool may
// hold a connection opened before the flood, and a server that keeps
// serving that one has not shown that it still accepts a new one. The
// request carries the -H headers, -timeout bounds it, and an interrupt ends
// it (dialRaw).
func (s *Scanner) freshHealth() httpResult {
	result := httpResult{method: http.MethodGet, path: "/health"}
	conn, err := s.dialRaw()
	if err != nil {
		result.err, result.unsent = err, true
		return s.logFreshHealth(result)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(s.timeout))
	request := fmt.Sprintf("GET %s/health HTTP/1.1\r\nHost: %s\r\n%sConnection: close\r\n\r\n",
		s.base.Path, s.base.Host, s.rawHeaderLines(nil))
	if _, err := io.WriteString(conn, request); err != nil {
		result.err = err
		return s.logFreshHealth(result)
	}
	resp, err := readResponse(conn)
	if err != nil {
		result.err = err
		return s.logFreshHealth(result)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	result.status, result.header, result.body = resp.StatusCode, resp.Header, string(body)
	return s.logFreshHealth(result)
}

// servedHealth returns why r, freshHealth's result, is no answer of a target
// that serves its clients, or nil: a 200, or the 404 of one without the
// route. A target at a limit answers too, with a 503.
func servedHealth(r httpResult) error {
	if r.err == nil && r.status != http.StatusOK && r.status != http.StatusNotFound {
		return fmt.Errorf("status %d", r.status)
	}
	return r.err
}

// logFreshHealth logs r, freshHealth's request, with -v as do logs its
// requests, and returns it.
func (s *Scanner) logFreshHealth(r httpResult) httpResult {
	if !s.verbose {
		return r
	}
	if r.err != nil {
		_, _ = fmt.Fprintf(s.log, "    GET /health (new connection) -> %s\n", printable(r.err.Error()))
	} else {
		_, _ = fmt.Fprintf(s.log, "    GET /health (new connection) -> %d (%d bytes)\n", r.status, len(r.body))
	}
	return r
}

// proxyBanner returns the Server and Via headers of the target's response h,
// as "Name: value". Kula sends neither, so a response that carries one comes
// from a reverse proxy in front of it, most likely.
func proxyBanner(h http.Header) []string {
	var named []string
	for _, name := range []string{"Server", "Via"} {
		if v := h.Get(name); v != "" {
			named = append(named, name+": "+truncate(v, 60))
		}
	}
	return named
}

// proxyHint is added to the detail of a slow-connection probe whose
// connections outlived -dos-wait when the target's response h names a server
// or a proxy (proxyBanner): its own header and idle timeouts, not Kula's,
// then decide when a stalled connection is dropped.
func (s *Scanner) proxyHint(h http.Header) string {
	named := proxyBanner(h)
	if len(named) == 0 {
		return ""
	}
	hint := fmt.Sprintf(" The responses carry %s, so a reverse proxy may sit in front of Kula: its own header and idle timeouts then apply (nginx and Caddy wait 60s by default), and a longer -dos-wait shows whether it drops the connections",
		strings.Join(named, " and "))
	if s.dosWait < proxyDoSWait {
		hint += fmt.Sprintf(" (e.g. -dos-wait %.0fs)", proxyDoSWait.Seconds())
	}
	return hint + "."
}

// minDoSWait is what -dos-wait must exceed: Kula's ReadTimeout, which is how
// long it holds a connection that sends nothing, a request whose headers
// never end, or a TLS handshake that never completes (internal/web/server.go).
// Within a shorter wait a correct Kula has dropped none of them yet, which
// the slow-connection probes would report as a FAIL.
const minDoSWait = 30 * time.Second

// proxyDoSWait is the -dos-wait proxyHint suggests: past the 60s nginx
// (client_header_timeout) and Caddy (read_header) wait by default for a
// request's headers.
const proxyDoSWait = 75 * time.Second

// runSlowlorisCheck opens several connections that send a partial request and
// never finish it (a Slowloris). It asserts two things: the server keeps
// answering legitimate requests, on a new connection (freshHealth), while the
// slow connections are held, and it reaps the stalled connections within
// dosWait (i.e. ReadTimeout is enforced).
func runSlowlorisCheck(s *Scanner) []Finding {
	const conns = 12
	reqHead := fmt.Sprintf("GET %s/ HTTP/1.1\r\nHost: %s\r\n%s", s.base.Path, s.base.Host, s.rawHeaderLines(nil))

	var opened []net.Conn
	defer func() {
		for _, c := range opened {
			_ = c.Close()
		}
	}()

	var firstErr error
	for i := 0; i < conns; i++ {
		c, err := s.dialRaw()
		if err == nil {
			// Send the request line + Host, then the start of a header WITHOUT
			// the terminating CRLFCRLF, so the server keeps waiting for the rest.
			_ = c.SetWriteDeadline(time.Now().Add(s.timeout))
			if _, err = c.Write([]byte(reqHead + "X-Slowloris: keep-")); err != nil {
				_ = c.Close()
			}
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		opened = append(opened, c)
	}
	if len(opened) == 0 {
		return []Finding{finding("DOS-SLOWLORIS", SevInfo, StatusError,
			fmt.Sprintf("could not open any connections to the target: %v", firstErr))}
	}

	// Availability: a fresh, well-formed request, from a new client, must
	// still succeed while the slow connections are held open.
	health := s.freshHealth()

	// Wait for the server to drop the stalled connections, all against one
	// deadline: a read that returns before it means the server closed the
	// connection (ReadTimeout); one that reaches it, that it still hangs open.
	start := time.Now()
	reapedN := awaitReaping(opened, s.dosWait)
	elapsed := time.Since(start).Round(time.Second)
	return []Finding{slowlorisFinding(s, health, len(opened), reapedN, elapsed)}
}

// slowlorisFinding judges DOS-SLOWLORIS: held half-open requests, reaped of
// them dropped within -dos-wait, the last after elapsed, and health the
// request made while they were held. A target that drops none within a
// -dos-wait shorter than proxyDoSWait, behind what its responses name as a
// proxy (proxyBanner), is a WARN, not a FAIL: the proxy holds a half-open
// request until its own header timeout, 60s for nginx and Caddy, which
// that -dos-wait does not reach.
func slowlorisFinding(s *Scanner, health httpResult, held, reaped int, elapsed time.Duration) Finding {
	healthOK := servedHealth(health) == nil
	switch {
	case !healthOK:
		return finding("DOS-SLOWLORIS", SevHigh, StatusFail,
			fmt.Sprintf("while %d slow connections were held open, a normal request to /health on a new connection failed — the server was starved.", held)).
			withEvidence("health status=%d err=%v", health.status, health.err).
			withRemediation("Set http.Server.ReadTimeout so half-open requests are dropped, and front Kula with a reverse proxy.")
	case reaped == held:
		return finding("DOS-SLOWLORIS", SevMedium, StatusPass,
			"the server reaped all stalled half-open requests and stayed responsive (ReadTimeout enforced).").
			withEvidence("%d/%d slow connections dropped within %s", reaped, held, elapsed)
	case reaped == 0 && len(proxyBanner(health.header)) > 0 && s.dosWait < proxyDoSWait:
		return finding("DOS-SLOWLORIS", SevMedium, StatusWarn,
			fmt.Sprintf("none of %d half-open requests were dropped within %s, which is shorter than the 60s a reverse proxy commonly waits for a request's headers.", held, s.dosWait)+s.proxyHint(health.header)).
			withEvidence("0/%d reaped within %s; %s", held, s.dosWait, strings.Join(proxyBanner(health.header), ", ")).
			withRemediation(fmt.Sprintf("Run again with -dos-wait %.0fs or longer, past the proxy's own header timeout, or scan Kula directly (-connect to its own address).", proxyDoSWait.Seconds()))
	case reaped == 0:
		return finding("DOS-SLOWLORIS", SevHigh, StatusFail,
			fmt.Sprintf("none of %d half-open requests were dropped within %s; the server holds slow connections indefinitely (Slowloris DoS).", held, s.dosWait)+s.proxyHint(health.header)).
			withEvidence("0/%d reaped within %s", held, s.dosWait).
			withRemediation("Set http.Server.ReadTimeout (Kula's default is 30s); ensure it is not disabled.")
	default:
		return finding("DOS-SLOWLORIS", SevMedium, StatusWarn,
			fmt.Sprintf("only %d of %d stalled connections were reaped within %s.", reaped, held, s.dosWait)+s.proxyHint(health.header)).
			withEvidence("%d/%d reaped", reaped, held).
			withRemediation("Verify http.Server.ReadTimeout covers the whole request read.")
	}
}

// runHeaderBombCheck sends a request with a multi-megabyte header value and
// expects the server to reject it rather than buffering it into memory. A
// refusal ends the connection or answers it with a status that refuses
// oversized headers (headerBombStatusFinding); a server that takes the whole
// block and says nothing within -timeout, or stops reading it without
// closing, has refused nothing. One that refuses it is then sent a smaller
// block (smallHeaderBombFinding).
func runHeaderBombCheck(s *Scanner) []Finding {
	conn, err := s.dialRaw()
	if err != nil {
		return []Finding{finding("DOS-HEADERBOMB", SevInfo, StatusError,
			"could not connect to the target: "+err.Error())}
	}
	defer func() { _ = conn.Close() }()
	var f Finding
	code, written, err := sendHeaderBomb(s, conn, 32) // 2 MiB, past Go's default cap of 1 MiB
	if err != nil {
		f = headerBombReadFinding(s, err, written)
	} else {
		f = headerBombStatusFinding(code)
	}
	if f.Status == StatusPass {
		f = smallHeaderBombFinding(s, f)
	}
	return []Finding{f}
}

// smallHeaderBombFinding sends a header block of 128 KiB to a server that
// refused one of 2 MiB, which passed is the finding of. Kula refuses that too:
// it reads 64 KiB (maxHeaderBytes in internal/web/connlimit.go), and proxies
// commonly 8 to 64. A server that reads more, as Go's default of 1 MiB does,
// is a WARN: the connections it holds open at once, each with headers that
// never end, together take that much memory.
func smallHeaderBombFinding(s *Scanner, passed Finding) Finding {
	conn, err := s.dialRaw()
	if err != nil {
		return finding("DOS-HEADERBOMB", SevInfo, StatusError,
			"a 2 MiB header block is refused, but the connection for one of 128 KiB failed: "+err.Error())
	}
	defer func() { _ = conn.Close() }()
	code, _, err := sendHeaderBomb(s, conn, 2)
	switch {
	case isHangUp(err):
		return passed
	case err != nil:
		return finding("DOS-HEADERBOMB", SevInfo, StatusError,
			"a 2 MiB header block is refused, but reading the answer to one of 128 KiB failed: "+err.Error())
	}
	switch headerBombStatusFinding(code).Status {
	case StatusPass:
		return passed
	case StatusError:
		return finding("DOS-HEADERBOMB", SevInfo, StatusError,
			fmt.Sprintf("a 2 MiB header block is refused, but the request with one of 128 KiB was answered %d, a refusal for another reason than its size.", code)).
			withEvidence("status=%d", code)
	default:
		return finding("DOS-HEADERBOMB", SevMedium, StatusWarn,
			fmt.Sprintf("a 2 MiB header block is refused, but one of 128 KiB was read and the request answered %d; many connections with headers that never end can exhaust the server's memory.", code)).
			withEvidence("status=%d", code).
			withRemediation("Update Kula: since 0.23.0 it reads at most 64 KiB of headers. Or have a proxy in front refuse more (nginx: large_client_header_buffers, 32 KiB by default).")
	}
}

// sendHeaderBomb sends a request with a header value of chunks times 64 KiB
// on conn and returns the status of the answer. The server may answer, and
// close the connection, before the block is all written, which fails the
// write: written reports, once the writer is done, whether the whole block
// went out.
func sendHeaderBomb(s *Scanner, conn net.Conn, chunks int) (code int, written <-chan bool, err error) {
	_ = conn.SetDeadline(time.Now().Add(s.timeout))
	sent := make(chan bool, 1)
	go func() {
		_, _ = fmt.Fprintf(conn, "GET %s/ HTTP/1.1\r\nHost: %s\r\n%sX-Bomb: ", s.base.Path, s.base.Host, s.rawHeaderLines(nil))
		chunk := []byte(strings.Repeat("A", 64<<10))
		for range chunks {
			if _, err := conn.Write(chunk); err != nil {
				sent <- false
				return
			}
		}
		_, err := conn.Write([]byte("\r\n\r\n"))
		sent <- err == nil
	}()

	resp, err := readResponse(conn)
	if err != nil {
		return 0, sent, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, sent, nil
}

// headerBombStatusFinding judges the status a header bomb was answered with.
// 431 is how Go's net/http refuses a header block past MaxHeaderBytes, and
// 400 and 413 how nginx, Apache and other servers and proxies refuse
// oversized headers: those pass. 408, 429 and 503 refuse the request for
// another reason (too slow, too many, unavailable), which leaves the header
// cap unknown. Any other answer, a 404 or a redirect as much as a 200, was
// given to the request after its whole header block was read: the server
// takes 2 MiB of headers.
func headerBombStatusFinding(code int) Finding {
	switch {
	case code == http.StatusRequestHeaderFieldsTooLarge:
		return finding("DOS-HEADERBOMB", SevMedium, StatusPass,
			"a 2 MiB header block is refused with 431 (MaxHeaderBytes enforced).").withEvidence("status=%d", code)
	case code == http.StatusBadRequest || code == http.StatusRequestEntityTooLarge:
		return finding("DOS-HEADERBOMB", SevMedium, StatusPass,
			fmt.Sprintf("a 2 MiB header block is refused with %d, as servers and proxies such as nginx refuse oversized headers.", code)).
			withEvidence("status=%d", code)
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
		return finding("DOS-HEADERBOMB", SevInfo, StatusError,
			fmt.Sprintf("the request with a 2 MiB header block was answered %d, a refusal for another reason than its size, so whether the server caps headers is not known.", code)).
			withEvidence("status=%d", code)
	case code >= 200 && code < 300:
		return finding("DOS-HEADERBOMB", SevHigh, StatusFail,
			"the server accepted a 2 MiB header block and served the request; large headers can be used for memory exhaustion.").
			withEvidence("status=%d", code).
			withRemediation("Set http.Server.MaxHeaderBytes (Go defaults to 1 MiB; do not raise it without reason).")
	default:
		return finding("DOS-HEADERBOMB", SevHigh, StatusFail,
			fmt.Sprintf("the server read a whole 2 MiB header block and answered the request with %d instead of refusing it with 431; large headers can be used for memory exhaustion.", code)).
			withEvidence("status=%d", code).
			withRemediation("Set http.Server.MaxHeaderBytes (Go defaults to 1 MiB; do not raise it without reason), and keep a proxy in front from accepting larger header blocks.")
	}
}

// headerBombReadFinding judges a header bomb that drew no response: err is
// how reading it ended, and written reports, once the writer is done, whether
// the whole block went out.
func headerBombReadFinding(s *Scanner, err error, written <-chan bool) Finding {
	var sent bool
	select {
	case sent = <-written:
	default: // still writing: the server stopped reading the block
	}
	switch {
	case errors.Is(err, errResponseTooLarge):
		// readResponse caps what the scanner reads; Kula's 431 is far smaller.
		return finding("DOS-HEADERBOMB", SevInfo, StatusError,
			"the server answered with response headers over 2 MiB, which the scanner does not read; this is not Kula's answer.")
	case isHangUp(err):
		// Closed or reset without a full response: it refused the oversized
		// headers. That is the safe outcome.
		how := "while it was being sent"
		if sent {
			how = "after it was sent, without an answer"
		}
		return finding("DOS-HEADERBOMB", SevMedium, StatusPass,
			"the server refused a 2 MiB header block: it closed the connection "+how+".").
			withEvidence("%v", err)
	case isReadTimeout(err) && sent:
		return finding("DOS-HEADERBOMB", SevMedium, StatusWarn,
			fmt.Sprintf("the server took a whole 2 MiB header block and neither answered nor closed the connection within %s; it may be buffering oversized headers.", s.timeout)).
			withEvidence("%v", err).
			withRemediation("Set http.Server.MaxHeaderBytes (Go defaults to 1 MiB) so an oversized header block is answered with 431.")
	case isReadTimeout(err):
		return finding("DOS-HEADERBOMB", SevMedium, StatusWarn,
			fmt.Sprintf("the server stopped reading a 2 MiB header block but neither refused it nor closed the connection within %s; the connection is held open.", s.timeout)).
			withEvidence("%v", err).
			withRemediation("Set http.Server.MaxHeaderBytes and ReadTimeout so an oversized header block is refused and its connection closed.")
	default:
		return finding("DOS-HEADERBOMB", SevInfo, StatusError,
			"reading the answer to a 2 MiB header block failed: "+err.Error())
	}
}

// runConnFloodCheck opens many concurrent idle connections (no request sent)
// and verifies the server stays responsive to legitimate traffic, a request on
// a new connection (freshHealth), then that the idle sockets are reaped within
// dosWait. Go serves each connection on its own goroutine, so the real
// protection against pile-up is the read/idle timeout.
func runConnFloodCheck(s *Scanner) []Finding {
	const conns = 64
	var opened []net.Conn
	defer func() {
		for _, c := range opened {
			_ = c.Close()
		}
	}()

	var dialErr error
	for i := 0; i < conns; i++ {
		c, err := s.dialRaw()
		if err != nil {
			dialErr = err
			break
		}
		opened = append(opened, c)
	}
	if len(opened) == 0 {
		return []Finding{finding("DOS-CONNFLOOD", SevInfo, StatusError,
			fmt.Sprintf("could not open any connections to the target: %v", dialErr))}
	}

	health := s.freshHealth()
	healthOK := servedHealth(health) == nil

	if !healthOK {
		return []Finding{finding("DOS-CONNFLOOD", SevHigh, StatusFail,
			fmt.Sprintf("a normal request to /health on a new connection failed while %d idle connections were held open.", len(opened))).
			withEvidence("opened=%d health status=%d err=%v", len(opened), health.status, health.err).
			withRemediation("Front Kula with a reverse proxy that bounds concurrent connections, and keep read/idle timeouts enabled.")}
	}

	// Confirm the idle connections (no request sent) are reaped within
	// dosWait, all waited for at once: the check takes about dosWait however
	// many the target keeps.
	reaped := awaitReaping(opened, s.dosWait)

	if reaped == len(opened) {
		return []Finding{finding("DOS-CONNFLOOD", SevLow, StatusPass,
			"the server stayed responsive under an idle-connection flood and reaped the idle sockets (timeouts enforced).").
			withEvidence("%d idle connections opened, all reaped, /health answered on a new connection", len(opened))}
	}
	return []Finding{finding("DOS-CONNFLOOD", SevMedium, StatusWarn,
		fmt.Sprintf("the server stayed responsive, but %d/%d idle connections were still open after %s.", len(opened)-reaped, len(opened), s.dosWait)+s.proxyHint(health.header)).
		withEvidence("%d/%d idle sockets reaped", reaped, len(opened)).
		withRemediation("Ensure http.Server.IdleTimeout/ReadTimeout are set so idle sockets cannot accumulate.")}
}

// limitConns is how many connections DOS-CONNLIMIT opens: past the 133 one
// address may have open to a Kula with the default WebSocket limits.
const limitConns = 200

// limitWait is how long DOS-CONNLIMIT waits for the target to close the
// connections past its limit, which Kula does as it accepts them. It is well
// under the 10s after which Kula drops a silent connection to its TLS port,
// limit or none.
const limitWait = 2 * time.Second

// runConnLimitCheck is DOS-CONNLIMIT: one address cannot hold any number of
// connections open. Each costs the server memory before it has sent a byte,
// so without a limit a client that only connects can exhaust it. The
// connections are made without TLS whatever the scheme: Kula counts one from
// the moment it is accepted.
//
// A target that closes none is a WARN, not a FAIL: a Kula with
// web.trust_proxy cannot tell its clients' connections apart, and one with a
// high web.max_websocket_conns_per_ip allows more than the check opens.
func runConnLimitCheck(s *Scanner) []Finding {
	if s.network == "unix" {
		return []Finding{finding("DOS-CONNLIMIT", SevInfo, StatusSkip,
			"the target is a Unix socket, whose clients have no address to limit.")}
	}
	var held []net.Conn
	refused := 0
	var failed error // why a connection could not be opened, but by a refusal
	for range limitConns {
		c, err := s.dialPlain()
		switch {
		case err == nil:
			held = append(held, c)
		case isHangUp(err):
			refused++
		default:
			failed = err
		}
		if failed != nil {
			break
		}
	}
	closed := awaitReaping(held, limitWait)
	for _, c := range held {
		_ = c.Close()
	}
	refused += closed
	open := len(held) - closed
	served := s.servedAgain()

	switch {
	case failed != nil && refused == 0:
		return []Finding{finding("DOS-CONNLIMIT", SevInfo, StatusError,
			fmt.Sprintf("only %d of %d connections could be opened, so whether one address is limited is not known: %v", len(held), limitConns, failed))}
	case refused > 0 && open == 0:
		return []Finding{finding("DOS-CONNLIMIT", SevInfo, StatusError,
			"the target closed every connection at once, so no limit could be observed: other connections from this address may fill it.")}
	case refused > 0 && served != nil:
		return []Finding{finding("DOS-CONNLIMIT", SevMedium, StatusFail,
			fmt.Sprintf("the target closed connections past %d from one address, but does not serve that address again after they ended.", open)).
			withEvidence("/health on a new connection: %v", served).
			withRemediation("Give a connection's place back when it is closed, however it ends.")}
	case refused > 0:
		return []Finding{finding("DOS-CONNLIMIT", SevMedium, StatusPass,
			"the server limits how many connections one address holds open, closing more at once, and serves it again when they end.").
			withEvidence("%d idle connections held, %d closed at once", open, refused)}
	default:
		return []Finding{finding("DOS-CONNLIMIT", SevMedium, StatusWarn,
			fmt.Sprintf("the server held all %d connections opened from one address; no limit per address was observed. Kula applies none with web.trust_proxy on, and a reverse proxy in front has its own.", open)).
			withEvidence("%d idle connections held, none closed within %s", open, limitWait).
			withRemediation("Limit connections per address in the reverse proxy (nginx: limit_conn). Without one, update Kula: versions before 0.23.0 have no limit.")}
	}
}

// unreadRequests is how many requests DOS-UNREAD has waiting at once: past
// the 133 one address may have in progress with a Kula that has the default
// WebSocket limits.
const unreadRequests = 200

// unreadConns is the most connections DOS-UNREAD makes them on: fewer than
// Kula lets one address hold, which is what DOS-CONNLIMIT judges.
const unreadConns = 100

// unreadWait is how long DOS-UNREAD goes on reading a connection once each of
// its requests has begun to be answered, for an answer that ends after its
// headers after all.
const unreadWait = time.Second

// unreadWindow is how much of each answer DOS-UNREAD takes: more than the
// page a proxy refuses a request with, whose answer then ends as one without a
// body does, and far less than Kula's page.
const unreadWindow = 4 << 10

// h2SmallWindowPreface is the client preface with a SETTINGS frame that sets
// SETTINGS_INITIAL_WINDOW_SIZE to unreadWindow: the server may send no more
// than that of an answer's body. h2SettingsAck acknowledges the server's
// SETTINGS, and h2WindowUpdate, with the increment after it, lets the
// connection carry more in all than the 64 KB it begins with.
const (
	h2SmallWindowPreface = h2Magic + "\x00\x00\x06\x04\x00\x00\x00\x00\x00" + "\x00\x04\x00\x00\x10\x00"
	h2SettingsAck        = "\x00\x00\x00\x04\x01\x00\x00\x00\x00"
	h2WindowUpdate       = "\x00\x00\x04\x08\x00\x00\x00\x00\x00"
)

// runUnreadCheck is DOS-UNREAD: one address cannot have any number of
// requests wait for it. An HTTP/2 connection carries many at once, and an
// answer whose body the client does not take waits in the server's memory,
// with what was made for it. The probe asks for the page unreadRequests
// times, on streams with a window of unreadWindow, and tells the answers that
// end at once, without a body or with a short one, from those that wait to
// send the rest of theirs. Kula resets the stream of a request past its limit;
// a proxy answers one with a short page.
//
// A target that has them all wait is a WARN, not a FAIL, as for
// DOS-CONNLIMIT: a Kula with web.trust_proxy cannot tell its clients apart,
// and one with a high web.max_websocket_conns_per_ip allows more than the
// check asks for.
func runUnreadCheck(s *Scanner) []Finding {
	switch {
	case s.network == "unix":
		return []Finding{finding("DOS-UNREAD", SevInfo, StatusSkip,
			"the target is a Unix socket, whose clients have no address to limit.")}
	case !s.https:
		return []Finding{finding("DOS-UNREAD", SevInfo, StatusSkip,
			"target is plain HTTP, where a connection carries one request at a time; DOS-CONNLIMIT judges the connections.")}
	}
	get := s.h2Get("/")
	if len(get) > h2MaxFrame {
		return []Finding{finding("DOS-UNREAD", SevInfo, StatusError,
			fmt.Sprintf("the request with its -H headers is %d bytes of HTTP/2 headers, more than one frame holds.", len(get)))}
	}

	var conns []*tls.Conn
	closeAll := func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}
	defer closeAll()
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	type answers struct {
		held, ended, silent int
		err                 error
	}
	results := make(chan answers, unreadConns)
	asked := 0
	var failed error // why not every request could be made
	for asked < unreadRequests && len(conns) < unreadConns && failed == nil {
		conn, settings, proto, err := s.h2Open(ctx, h2SmallWindowPreface)
		switch {
		case err != nil:
			failed = err
			continue
		case conn == nil && len(conns) == 0:
			return []Finding{finding("DOS-UNREAD", SevInfo, StatusSkip,
				"the server does not offer HTTP/2, so each of its connections carries one request at a time; DOS-CONNLIMIT judges the connections.").
				withEvidence("ALPN offered h2 and http/1.1; the server chose %q", proto)}
		case conn == nil:
			failed = fmt.Errorf("the server offered HTTP/2 on %d connections and %q on the next", len(conns), proto)
			continue
		}
		conns = append(conns, conn)
		requests := unreadRequests - asked
		if streams, ok := settings[h2MaxConcurrentStreams]; ok && uint64(streams) < uint64(requests) {
			requests = int(streams)
		}
		if requests == 0 {
			failed = errors.New("the server's HTTP/2 SETTINGS allow no request on a connection")
			continue
		}
		frames := binary.BigEndian.AppendUint32([]byte(h2SettingsAck+h2WindowUpdate), unreadRequests*unreadWindow)
		for i := range requests {
			frames = append(frames, byte(len(get)>>16), byte(len(get)>>8), byte(len(get)), h2FrameHeaders, h2FlagEndStream|h2FlagEndHeaders)
			frames = append(binary.BigEndian.AppendUint32(frames, uint32(2*i+1)), get...)
		}
		_ = conn.SetDeadline(time.Now().Add(s.timeout))
		if _, err := conn.Write(frames); err != nil {
			failed = fmt.Errorf("sending %d requests on an HTTP/2 connection failed: %w", requests, err)
			continue
		}
		asked += requests
		go func() {
			var a answers
			a.held, a.ended, a.silent, a.err = h2Answers(conn, requests, unreadWait)
			results <- a
		}()
	}
	// An interrupt ends the reading.
	stop := context.AfterFunc(s.ctx, closeAll)
	defer stop()
	var held, ended, silent int
	var readErr error
	for sent := 0; sent < asked; {
		a := <-results
		sent += a.held + a.ended + a.silent
		held, ended, silent = held+a.held, ended+a.ended, silent+a.silent
		if a.err != nil && a.silent > 0 {
			readErr = a.err
		}
	}
	closeAll()
	served := s.servedAgain()
	evidence := fmt.Sprintf("%d requests for %s/ on %d HTTP/2 connections, with %d KB of each answer taken: %d wait to send the rest, %d ended at once", asked, s.base.Path, len(conns), unreadWindow>>10, held, ended)

	switch {
	case asked == 0:
		return []Finding{finding("DOS-UNREAD", SevInfo, StatusError,
			fmt.Sprintf("no request could be made over HTTP/2, so whether one address is limited is not known: %v", failed))}
	case silent > 0:
		return []Finding{finding("DOS-UNREAD", SevInfo, StatusError,
			fmt.Sprintf("%d of %d requests were not answered within -timeout (%s), so whether one address is limited is not known: %v", silent, asked, s.timeout, readErr)).
			withEvidence("%s", evidence)}
	case held == 0:
		return []Finding{finding("DOS-UNREAD", SevInfo, StatusError,
			fmt.Sprintf("the target ended every one of %d requests at once, so no limit could be observed: its answer to %s/ may be short, or other requests from this address may fill the limit.", asked, s.base.Path)).
			withEvidence("%s", evidence)}
	case ended == 0 && failed != nil:
		return []Finding{finding("DOS-UNREAD", SevInfo, StatusError,
			fmt.Sprintf("only %d of %d requests could be made, so whether one address is limited is not known: %v", asked, unreadRequests, failed)).
			withEvidence("%s", evidence)}
	case ended > 0 && served != nil:
		return []Finding{finding("DOS-UNREAD", SevMedium, StatusFail,
			fmt.Sprintf("the target ended requests past %d from one address whose answers were not read, but does not serve that address again after they ended.", held)).
			withEvidence("%s; /health on a new connection: %v", evidence, served).
			withRemediation("Give a request's place back when it ends, however it ends.")}
	case ended > 0:
		return []Finding{finding("DOS-UNREAD", SevMedium, StatusPass,
			"the server limits how many requests of one address wait with answers that are not read, ending more at once, and serves it again when they end.").
			withEvidence("%s", evidence)}
	default:
		return []Finding{finding("DOS-UNREAD", SevMedium, StatusWarn,
			fmt.Sprintf("the server had all %d requests from one address wait whose answers were not read; no limit per address was observed. Kula applies none with web.trust_proxy on, and a reverse proxy in front has its own.", held)).
			withEvidence("%s", evidence).
			withRemediation("Limit the requests one address has in progress in the reverse proxy (nginx: limit_conn, which counts each HTTP/2 request), or serve HTTPS from Kula's own listener (web.tls) without web.trust_proxy.")}
	}
}

// h2Answers reads the frames a server sends on an HTTP/2 connection on which
// requests were made, on the odd streams from 1 on, until each has begun to
// be answered and settle more has passed, or the reading fails. It returns
// how many answers are held, begun with headers and not ended, how many
// ended, with their headers, a later frame or a reset, and how many requests
// are silent, without an answer; err is why the reading ended before all were
// answered. Frames are told by their type, flags and stream alone, and no
// header is decoded.
func h2Answers(conn interface {
	io.Reader
	SetReadDeadline(time.Time) error
}, requests int, settle time.Duration) (held, ended, silent int, err error) {
	const begun, done = 1, 2
	state := make([]byte, requests)
	silent = requests
	for {
		length, kind, flags, stream, readErr := readH2FrameHead(conn)
		if readErr == nil && length > h2MaxFrame {
			readErr = fmt.Errorf("the server sent a frame of %d bytes, more than HTTP/2 allows it", length)
		}
		if readErr == nil {
			_, readErr = io.CopyN(io.Discard, conn, int64(length))
		}
		if readErr == nil && kind == h2FrameGoAway {
			readErr = errors.New("the server ended the connection with GOAWAY")
		}
		if readErr != nil {
			if silent > 0 {
				err = readErr
			}
			break
		}
		i := int(stream / 2)
		if stream%2 == 0 || i >= requests || state[i] == done {
			continue
		}
		first := state[i] == 0
		switch {
		case kind == h2FrameRSTStream, kind <= h2FrameHeaders && flags&h2FlagEndStream != 0:
			state[i] = done // DATA is type 0
		case kind == h2FrameHeaders:
			state[i] = begun
		default:
			continue
		}
		if first {
			if silent--; silent == 0 {
				_ = conn.SetReadDeadline(time.Now().Add(settle))
			}
		}
	}
	for _, st := range state {
		switch st {
		case begun:
			held++
		case done:
			ended++
		}
	}
	return held, ended, silent, err
}

// servedAgain waits, up to -timeout, for the target to serve a request on a
// new connection, which a target at its limit does only once it has seen the
// others end. It returns why the last was not served if none is.
func (s *Scanner) servedAgain() error {
	deadline := time.Now().Add(s.timeout)
	for {
		err := servedHealth(s.freshHealth())
		if err == nil || s.ctx.Err() != nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The probes of the TLS port below speak to it without TLS: every one of
// dialRaw's connections completes a handshake first, so the listener's own
// handling of a connection before its handshake, Kula's first-byte wait and
// its plain HTTP side (web.tls.redirect_http), is not exercised by the probes
// above. Over plain HTTP they would repeat DOS-CONNFLOOD, DOS-SLOWLORIS and
// DOS-HEADERBOMB, and skip.

// heldConns is how many connections DOS-SILENT and DOS-PLAINSLOW hold.
const heldConns = 8

// plainBombSize is the header block DOS-PLAINBOMB sends: eight times the
// 8 KiB Kula's plain HTTP side reads (newRedirectServer in
// internal/web/redirect.go).
const plainBombSize = 64 << 10

// dialPlain opens a connection to the target through dial, without TLS
// whatever its scheme, tied to the run as dialRaw's are.
func (s *Scanner) dialPlain() (net.Conn, error) {
	conn, err := s.dial(s.ctx)
	if err != nil {
		return nil, err
	}
	return s.closeOnCancel(conn), nil
}

// holdPlain opens n connections without TLS (dialPlain), writes prefix on
// each ("" writes nothing), and returns those it holds, with the first error
// that kept one from opening.
func (s *Scanner) holdPlain(n int, prefix string) ([]net.Conn, error) {
	var held []net.Conn
	var firstErr error
	for range n {
		c, err := s.dialPlain()
		if err == nil && prefix != "" {
			_ = c.SetWriteDeadline(time.Now().Add(s.timeout))
			if _, err = io.WriteString(c, prefix); err != nil {
				_ = c.Close()
			}
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		held = append(held, c)
	}
	return held, firstErr
}

// heldProbe is one of the probes that hold connections open on the TLS port
// and judge whether the server drops them, for heldFinding.
type heldProbe struct {
	id   string
	what string // what each connection did, after "connections that"
	// remediation, for a server that keeps them, or is starved by them
	remediation string
}

// runHeldProbe opens heldConns connections without TLS, each writing prefix,
// asks /health on a new connection meanwhile, waits -dos-wait for the server
// to drop them, and judges it (heldFinding).
func (s *Scanner) runHeldProbe(p heldProbe, prefix string) []Finding {
	held, err := s.holdPlain(heldConns, prefix)
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()
	if len(held) == 0 {
		return []Finding{finding(p.id, SevInfo, StatusError,
			fmt.Sprintf("could not open any connections to the target: %v", err))}
	}
	health := s.freshHealth()
	start := time.Now()
	reaped := awaitReaping(held, s.dosWait)
	return []Finding{s.heldFinding(p, health, len(held), reaped, time.Since(start).Round(time.Second))}
}

// heldFinding judges a heldProbe as slowlorisFinding judges DOS-SLOWLORIS:
// held connections, reaped of them dropped within -dos-wait, the last after
// elapsed, and health the request made on a new connection while they were
// held. None dropped behind what the responses name as a proxy, within a
// -dos-wait shorter than proxyDoSWait, is a WARN: the proxy's own timeouts
// decide.
func (s *Scanner) heldFinding(p heldProbe, health httpResult, held, reaped int, elapsed time.Duration) Finding {
	healthOK := servedHealth(health) == nil
	switch {
	case !healthOK:
		return finding(p.id, SevHigh, StatusFail,
			fmt.Sprintf("while %d connections that %s were held open, a normal request to /health on a new connection failed: they hold up other clients.", held, p.what)).
			withEvidence("health status=%d err=%v", health.status, health.err).
			withRemediation(p.remediation)
	case reaped == held:
		return finding(p.id, SevMedium, StatusPass,
			fmt.Sprintf("the server dropped all %d connections that %s, and kept answering meanwhile.", held, p.what)).
			withEvidence("%d/%d dropped within %s; /health answered on a new connection", reaped, held, elapsed)
	case reaped == 0 && len(proxyBanner(health.header)) > 0 && s.dosWait < proxyDoSWait:
		return finding(p.id, SevMedium, StatusWarn,
			fmt.Sprintf("none of %d connections that %s were dropped within %s, which is shorter than the 60s a reverse proxy commonly waits.", held, p.what, s.dosWait)+s.proxyHint(health.header)).
			withEvidence("0/%d dropped within %s; %s", held, s.dosWait, strings.Join(proxyBanner(health.header), ", ")).
			withRemediation(fmt.Sprintf("Run again with -dos-wait %.0fs or longer, past the proxy's own timeout, or scan Kula directly (-connect to its own address).", proxyDoSWait.Seconds()))
	case reaped == 0:
		return finding(p.id, SevHigh, StatusFail,
			fmt.Sprintf("none of %d connections that %s were dropped within %s: the server holds them, and as many more as a client opens.", held, p.what, s.dosWait)+s.proxyHint(health.header)).
			withEvidence("0/%d dropped within %s", held, s.dosWait).
			withRemediation(p.remediation)
	default:
		return finding(p.id, SevMedium, StatusWarn,
			fmt.Sprintf("only %d of %d connections that %s were dropped within %s.", reaped, held, p.what, s.dosWait)+s.proxyHint(health.header)).
			withEvidence("%d/%d dropped", reaped, held).
			withRemediation(p.remediation)
	}
}

// runSilentConnCheck is DOS-SILENT: connections to the TLS port that never
// send a byte, not even a ClientHello, are dropped while the server keeps
// answering. Kula's own listener drops one after 10s without a first byte
// with web.tls.redirect_http on, which reads that byte on a goroutine of the
// connection's own, and after 30s without a handshake (its ReadTimeout)
// with it off.
func runSilentConnCheck(s *Scanner) []Finding {
	if !s.https {
		return []Finding{finding("DOS-SILENT", SevInfo, StatusSkip,
			"target is plain HTTP; DOS-CONNFLOOD's idle connections send no byte there either.")}
	}
	return s.runHeldProbe(heldProbe{
		id:          "DOS-SILENT",
		what:        "never sent a byte, not even a ClientHello,",
		remediation: "Bound how long a connection may take to begin and finish its TLS handshake, and read its first byte apart from accepting others. Kula's own listener (web.tls) drops a connection without a first byte after 10s, or without a handshake after 30s; a proxy in front needs a handshake timeout of its own.",
	}, "")
}

// runPlainSlowCheck is DOS-PLAINSLOW: plain HTTP requests sent to the TLS
// port whose headers never end are dropped while the server keeps
// answering. Kula's plain HTTP side (web.tls.redirect_http) waits 5s for a
// request's headers; with it off, net/http's TLS listener refuses a request
// that starts like HTTP at once. The requests cross the wire in the clear:
// they carry no -H header.
func runPlainSlowCheck(s *Scanner) []Finding {
	if !s.https {
		return []Finding{finding("DOS-PLAINSLOW", SevInfo, StatusSkip,
			"target is plain HTTP; DOS-SLOWLORIS holds slow requests there.")}
	}
	prefix := fmt.Sprintf("GET %s/ HTTP/1.1\r\nHost: %s\r\nX-Slowloris: keep-", s.base.Path, s.base.Host)
	return s.runHeldProbe(heldProbe{
		id:          "DOS-PLAINSLOW",
		what:        "sent plain HTTP to the TLS port and never ended its headers",
		remediation: "Bound how long plain HTTP on the HTTPS port may take to send its headers, or refuse it at once. Kula's own listener drops it after 5s (web.tls.redirect_http), or refuses it with a 400 at once (web.tls.redirect_http: false).",
	}, prefix)
}

// runPlainBombCheck is DOS-PLAINBOMB: a plain HTTP request with a 64 KiB
// header block, sent to the TLS port, is refused, as Kula's plain HTTP side
// refuses one past 8 KiB with 431 and net/http's TLS listener refuses any
// plain request with a 400. A refusal is one of the statuses
// headerBombStatusFinding passes, a close, or an answer that is not HTTP,
// such as a TLS alert. Any other answer was given after the whole block was
// read: a WARN, since 64 KiB is no exhaustion, but the plain side reads far
// more than it has any use for. The request crosses the wire in the clear:
// it carries no -H header.
func runPlainBombCheck(s *Scanner) []Finding {
	if !s.https {
		return []Finding{finding("DOS-PLAINBOMB", SevInfo, StatusSkip,
			"target is plain HTTP; DOS-HEADERBOMB sends oversized headers there.")}
	}
	conn, err := s.dialPlain()
	if err != nil {
		return []Finding{finding("DOS-PLAINBOMB", SevInfo, StatusError,
			"could not connect to the target: "+err.Error())}
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(s.timeout))

	// The server may refuse the block and close the connection before it is
	// all written, which fails the write: written reports, once the writer is
	// done, whether the whole block went out.
	written := make(chan bool, 1)
	go func() {
		_, err := fmt.Fprintf(conn, "GET %s/ HTTP/1.1\r\nHost: %s\r\nX-Bomb: %s\r\n\r\n",
			s.base.Path, s.base.Host, strings.Repeat("A", plainBombSize))
		written <- err == nil
	}()

	resp, err := readResponse(conn)
	if err != nil {
		return []Finding{plainBombReadFinding(s, err, written)}
	}
	_ = resp.Body.Close()
	line := truncate(resp.Proto+" "+resp.Status, 80)
	code := resp.StatusCode
	switch code {
	case http.StatusRequestHeaderFieldsTooLarge, http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return []Finding{finding("DOS-PLAINBOMB", SevMedium, StatusPass,
			fmt.Sprintf("a 64 KiB header block sent in plain HTTP to the TLS port is refused with %d.", code)).
			withEvidence("%s", line)}
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return []Finding{finding("DOS-PLAINBOMB", SevInfo, StatusError,
			fmt.Sprintf("plain HTTP with a 64 KiB header block was answered %d, a refusal for another reason than its size, so whether the TLS port caps it is not known.", code)).
			withEvidence("%s", line)}
	default:
		return []Finding{finding("DOS-PLAINBOMB", SevMedium, StatusWarn,
			fmt.Sprintf("the TLS port read a whole 64 KiB header block sent in plain HTTP and answered it with %d, instead of refusing it: whatever answers plain HTTP there reads far more than a redirect needs.", code)).
			withEvidence("%s", line).
			withRemediation("Refuse plain HTTP on the HTTPS port with a 400, or cap the headers it may send. Kula's own listener reads no more than 8 KiB of them (web.tls.redirect_http), and refuses plain HTTP at once with web.tls.redirect_http: false.")}
	}
}

// plainBombReadFinding judges DOS-PLAINBOMB when it drew no HTTP response:
// err is how reading one ended, and written reports, once the writer is
// done, whether the whole block went out.
func plainBombReadFinding(s *Scanner, err error, written <-chan bool) Finding {
	var sent bool
	select {
	case sent = <-written:
	default: // still writing: the server stopped reading the block
	}
	switch {
	case errors.Is(err, errResponseTooLarge):
		return finding("DOS-PLAINBOMB", SevInfo, StatusError,
			"the TLS port answered plain HTTP with response headers over 2 MiB, which the scanner does not read; this is not Kula's answer.")
	case errors.Is(err, errNoAnswer):
		return finding("DOS-PLAINBOMB", SevInfo, StatusError,
			"the TLS port answered plain HTTP with a 64 KiB header block with informational responses only, which say nothing of its header cap: "+err.Error())
	case isReadTimeout(err) && sent:
		return finding("DOS-PLAINBOMB", SevMedium, StatusWarn,
			fmt.Sprintf("the TLS port took a whole 64 KiB header block sent in plain HTTP and neither answered nor closed the connection within %s.", s.timeout)).
			withEvidence("%v", err).
			withRemediation("Refuse plain HTTP on the HTTPS port, or cap its headers and the time it may take: Kula's own listener reads no more than 8 KiB of them, for 5s at most (web.tls.redirect_http).")
	case isReadTimeout(err):
		return finding("DOS-PLAINBOMB", SevMedium, StatusWarn,
			fmt.Sprintf("the TLS port stopped reading a 64 KiB header block sent in plain HTTP but neither refused it nor closed the connection within %s; the connection is held open.", s.timeout)).
			withEvidence("%v", err).
			withRemediation("Refuse plain HTTP on the HTTPS port, or cap its headers and the time it may take: Kula's own listener reads no more than 8 KiB of them, for 5s at most (web.tls.redirect_http).")
	default:
		// A close, a reset, or bytes that are not HTTP (a TLS alert): the
		// block was not answered as a request.
		how := "after it was sent, without an HTTP answer"
		if !sent {
			how = "while it was being sent"
		}
		return finding("DOS-PLAINBOMB", SevMedium, StatusPass,
			"the TLS port refused a 64 KiB header block sent in plain HTTP: it ended the connection "+how+".").
			withEvidence("%s", truncate(err.Error(), 160))
	}
}

// WS-MSGBOMB's message and the ping that follows it.
const (
	wsBombSize = 64 << 10 // sixteen times Kula's 4 KiB read limit
	wsBombPing = "kula-scan WS-MSGBOMB"
	// wsBombGrace is how long a connection that answered the ping is
	// watched for a close, in case a proxy in front answered the ping
	// itself; -timeout bounds it too, when shorter.
	wsBombGrace = time.Second
)

// wsBomb returns the message WS-MSGBOMB sends: the resume command Kula's
// read pump understands, which changes nothing on a stream that is not
// paused, padded with insignificant JSON whitespace to wsBombSize bytes.
// Kula hangs up on a message it cannot parse, read limit or not; this one
// parses, so only the read limit can make Kula close the connection.
func wsBomb() []byte {
	const head, tail = `{"action":"resume"`, `}`
	return []byte(head + strings.Repeat(" ", wsBombSize-len(head)-len(tail)) + tail)
}

// runWSMsgBombCheck opens an authenticated, same-origin WebSocket and sends a
// well-formed JSON command larger than the server's read limit (4096 bytes),
// then a ping. The server must drop the connection rather than read an
// unbounded client message. A pong proves the opposite: the server read past
// the whole message, and kept the connection open.
func runWSMsgBombCheck(s *Scanner) []Finding {
	var hdr http.Header
	if s.authEnabled {
		if !s.ensureSession() {
			return []Finding{finding("WS-MSGBOMB", SevInfo, StatusSkip,
				"auth is enabled and no session is available to test the WebSocket read limit: "+s.noSessionReason()+".")}
		}
		hdr = http.Header{}
		hdr.Set("Cookie", "kula_session="+s.session)
	} else {
		hdr = http.Header{}
	}
	hdr.Set("Origin", s.base.Scheme+"://"+s.base.Host)

	conn, resp, err := s.wsDialRetry("/ws", hdr)
	if err != nil || conn == nil {
		if resp != nil {
			return []Finding{finding("WS-MSGBOMB", SevInfo, StatusError,
				"the WebSocket upgrade was refused, so no oversized message could be sent.").
				withEvidence("status=%s", statusOf(resp))}
		}
		return []Finding{finding("WS-MSGBOMB", SevInfo, StatusError,
			fmt.Sprintf("could not open a WebSocket connection to test the read limit: %v", err))}
	}
	defer s.closeWS(conn)

	// The pong comes back through the read loop below. Once it has, the
	// connection is watched for wsBombGrace more, for a close.
	ponged := false
	conn.SetPongHandler(func(data string) error {
		if data == wsBombPing && !ponged {
			ponged = true
			_ = conn.SetReadDeadline(time.Now().Add(min(wsBombGrace, s.timeout)))
		}
		return nil
	})

	_ = conn.SetWriteDeadline(time.Now().Add(s.timeout))
	err = conn.WriteMessage(websocket.TextMessage, wsBomb())
	if err == nil {
		err = conn.WriteControl(websocket.PingMessage, []byte(wsBombPing), time.Now().Add(s.timeout))
	}
	if err != nil {
		return []Finding{wsBombWriteFinding(s, err)}
	}

	// The server normally streams metric frames; read past those until it
	// closes the connection (read limit exceeded) or the deadline passes with
	// the connection still open.
	_ = conn.SetReadDeadline(time.Now().Add(s.timeout))
	for {
		_, _, err := conn.ReadMessage()
		if err == nil {
			continue
		}
		var closeErr *websocket.CloseError
		switch {
		case errors.Is(err, websocket.ErrReadLimit):
			// wsDial caps what the scanner reads; Kula's frames are far smaller.
			return []Finding{finding("WS-MSGBOMB", SevInfo, StatusError,
				"the server sent a WebSocket message over 1 MiB, which the scanner does not read; this is not Kula's live stream.")}
		case errors.As(err, &closeErr), isHangUp(err):
			return []Finding{finding("WS-MSGBOMB", SevLow, StatusPass,
				"the server closed the connection on a well-formed 64 KiB JSON command, sixteen times Kula's 4 KiB read limit (SetReadLimit enforced).").
				withEvidence("close: %v", err)}
		case isReadTimeout(err) && ponged:
			return []Finding{finding("WS-MSGBOMB", SevHigh, StatusFail,
				"the server read a well-formed 64 KiB JSON command, sixteen times Kula's 4 KiB read limit, and answered a ping sent after it without closing the connection: no read limit bounds a client message, which can be used for memory exhaustion.").
				withEvidence("pong received; the connection was still open %s later", min(wsBombGrace, s.timeout)).
				withRemediation("Call conn.SetReadLimit on the WebSocket to bound inbound message size (Kula sets 4096 bytes).")}
		case isReadTimeout(err):
			return []Finding{finding("WS-MSGBOMB", SevMedium, StatusWarn,
				fmt.Sprintf("the connection was still open %s after a 64 KiB JSON command, and a ping sent after it went unanswered: the server neither closed it nor showed that it read the message; the read limit may not be enforced.", s.timeout)).
				withEvidence("%v", err).
				withRemediation("Call conn.SetReadLimit on the WebSocket to bound inbound message size.")}
		default:
			return []Finding{finding("WS-MSGBOMB", SevInfo, StatusError,
				"reading from the WebSocket after the oversized message failed, which says nothing of the read limit: "+err.Error())}
		}
	}
}

// wsBombWriteFinding judges WS-MSGBOMB when sending the oversized message,
// or the ping after it, failed with err.
func wsBombWriteFinding(s *Scanner, err error) Finding {
	switch {
	case isHangUp(err):
		// The server tore the connection down while the message was
		// still arriving: the limit is enforced.
		return finding("WS-MSGBOMB", SevLow, StatusPass,
			"the server dropped the connection while a well-formed 64 KiB JSON command was being sent (read limit enforced).").
			withEvidence("write: %v", err)
	case isReadTimeout(err):
		return finding("WS-MSGBOMB", SevMedium, StatusWarn,
			fmt.Sprintf("the server stopped reading a 64 KiB client message but kept the connection open for %s; the read limit may not be enforced.", s.timeout)).
			withEvidence("write: %v", err).
			withRemediation("Call conn.SetReadLimit on the WebSocket to bound inbound message size.")
	default:
		return finding("WS-MSGBOMB", SevInfo, StatusError,
			"sending the oversized message failed, which says nothing of the read limit: "+err.Error())
	}
}
