package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// TLS posture checks (https targets only). A modern client's handshake gives
// the negotiated version and suite and the certificate; the checks then probe
// what must not work: handshakes capped at TLS 1.1 and at TLS 1.0, and a TLS
// 1.2 handshake offering only the suites Go lists as insecure, must all be
// refused. Kula's own listener (web.tls) goes further, and two more probes
// hold it to that: a handshake capped at TLS 1.2 is refused, and a client
// that offers a hybrid post-quantum key exchange agrees one. A proxy may
// still choose otherwise, which is an operator's choice, never a FAIL. A
// refusal is the target's: an alert, or a close or reset after the
// ClientHello was sent. That a server speaks no version of those offered,
// though, only the protocol_version alert says: one that speaks the version
// with cipher suites or key exchanges Go's client does not offer (DHE, for
// one) ends the handshake too, with another alert. A probe the scanner's own
// client cannot make, as in FIPS 140 mode, asks the target nothing, which
// leaves the check an ERROR. Plain HTTP is sent to the TLS port, which must
// serve nothing in the clear (TLS-007), and an HTTP/2 connection must bound
// the requests it carries at once (TLS-008). Every probe goes through dial,
// so -connect, -unix and the run context apply, and closes its connection
// once the handshake or the exchange is done. They are read-only and
// non-aggressive.

func tlsChecks() []check {
	return []check{
		{ids: slices.Clone(tlsIDs), run: runTLSChecks},
		{ids: []string{"TLS-007"}, run: runPlainHTTPCheck},
		{ids: []string{"TLS-008"}, run: runHTTP2StreamsCheck},
	}
}

// tlsIDs are the findings runTLSChecks reports, all of them on every path.
var tlsIDs = []string{"TLS-001", "TLS-002", "TLS-003", "TLS-004", "TLS-005", "TLS-006"}

// verifyRoots is the pool the certificate is verified against when -insecure
// skips verification in the handshake; nil means the system roots. Tests set
// their own.
var verifyRoots *x509.CertPool

func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "TLS 1.3"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS10:
		return "TLS 1.0"
	default:
		return fmt.Sprintf("0x%04x", v)
	}
}

// serveHTTPS is the remediation for a target reached over plain HTTP.
const serveHTTPS = "Scan the HTTPS URL, or serve Kula over HTTPS: from its own listener (web.tls), which speaks TLS 1.3 only with a hybrid post-quantum key exchange, or from a TLS-terminating reverse proxy."

func runTLSChecks(s *Scanner) []Finding {
	if !s.https {
		// A SKIP each, but where -expect declares a posture only TLS can
		// give: a SKIP would let that posture pass unjudged.
		const plain = "target is plain HTTP; no TLS layer to inspect."
		first := finding("TLS-001", SevInfo, StatusSkip, plain)
		if s.expects("tls") {
			first = finding("TLS-001", SevHigh, StatusFail,
				"target is plain HTTP, but -expect tls declares it is served over TLS.").
				withRemediation(serveHTTPS).
				expecting("tls")
		}
		tls13 := finding("TLS-005", SevInfo, StatusSkip, plain)
		if s.expects("tls13") {
			tls13 = finding("TLS-005", SevLow, StatusFail,
				"target is plain HTTP, but -expect tls13 declares it speaks TLS 1.3 only.").
				withRemediation(serveHTTPS).
				expecting("tls13")
		}
		pq := finding("TLS-006", SevInfo, StatusSkip, plain)
		if s.expects("pq") {
			pq = finding("TLS-006", SevLow, StatusFail,
				"target is plain HTTP, but -expect pq declares a modern client agrees a hybrid post-quantum key exchange with it.").
				withRemediation(serveHTTPS).
				expecting("pq")
		}
		return []Finding{first,
			finding("TLS-002", SevInfo, StatusSkip, plain),
			finding("TLS-003", SevInfo, StatusSkip, plain),
			finding("TLS-004", SevInfo, StatusSkip, plain),
			tls13,
			pq,
		}
	}

	// A modern client's handshake, verifying the certificate unless
	// -insecure: what any browser gets. It ends with the run.
	conn, err := s.dialTLS(s.ctx)
	if err != nil {
		detail := "could not complete a TLS handshake with the target: " + err.Error()
		out := make([]Finding, 0, len(tlsIDs))
		for _, id := range tlsIDs {
			out = append(out, finding(id, SevInfo, StatusError, detail))
		}
		return out
	}
	st := conn.ConnectionState()
	_ = conn.Close()

	return []Finding{
		legacyVersionFinding(s, st),
		weakSuiteFinding(s, st),
		certificateFinding(st.PeerCertificates, len(st.OCSPResponse) > 0, time.Now()),
		trustFinding(s, st),
		tls13OnlyFinding(s, st),
		keyExchangeFinding(s),
	}
}

// handshake is how one probing handshake ended.
type handshake struct {
	state tls.ConnectionState // when it completed
	err   error               // nil when it completed
	// refused: the client sent its ClientHello and the target ended the
	// handshake, with an alert or by closing or resetting the connection.
	refused bool
	// alert is the alert a refusal came with, as Go names it ("tls:
	// protocol version not supported"); "" for a close or a reset.
	alert string
	// local: the scanner's own TLS client failed before it sent anything,
	// so the target was never asked. In FIPS 140 mode, for one, Go's client
	// builds no handshake below TLS 1.2.
	local bool
	// A handshake that is none of these taught nothing: the dial failed,
	// the target did not answer in time, or it answered with something the
	// client could not take, which is no refusal.
}

// protocolVersionAlert is how Go names the protocol_version alert (70),
// which a server sends when it speaks none of the versions a client offers.
var protocolVersionAlert = tls.AlertError(70).Error()

// versionRefused reports whether the target refused the handshake with the
// protocol_version alert: it speaks none of the versions offered. Any other
// refusal, an alert such as handshake_failure or a close, may come from a
// server that speaks the version with cipher suites or key exchanges the
// client did not offer, so it says nothing of the version.
func (h handshake) versionRefused() bool {
	return h.refused && h.alert == protocolVersionAlert
}

// refusalName says how the target ended a refused handshake, for a detail:
// the alert it sent, or that it closed the connection without one.
func (h handshake) refusalName() string {
	if h.alert != "" {
		return "the alert \"" + strings.TrimPrefix(h.alert, "tls: ") + "\""
	}
	return "a close without an alert"
}

// sentConn notes whether the TLS client wrote to the connection, which it
// first does to send its ClientHello.
type sentConn struct {
	net.Conn
	sent atomic.Bool
}

func (c *sentConn) Write(p []byte) (int, error) {
	c.sent.Store(true)
	return c.Conn.Write(p)
}

// remoteAlert returns the TLS alert the target sent, as Go names it, and
// whether err is one: Go's client reports one as a *net.OpError whose Op is
// "remote error" and whose Err is the alert.
func remoteAlert(err error) (string, bool) {
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "remote error" {
		return "", false
	}
	if opErr.Err == nil {
		return "tls: alert", true
	}
	return opErr.Err.Error(), true
}

// probeClient makes the TLS client of tryHandshake and clientOffer. A
// variable so that tests can make the scanner's own client fail.
var probeClient = tls.Client

// tryHandshake connects through dial and attempts a TLS handshake under cfg,
// then closes the connection. -timeout bounds the dial and the handshake
// together, and an interrupt ends them.
func (s *Scanner) tryHandshake(cfg *tls.Config) handshake {
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	raw, err := s.dial(ctx)
	if err != nil {
		return handshake{err: err}
	}
	conn := &sentConn{Conn: raw}
	tlsConn := probeClient(conn, cfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		h := handshake{err: err}
		switch {
		case ctx.Err() != nil || isReadTimeout(err):
			// no answer in time, or the run ended
		case !conn.sent.Load():
			h.local = true
		default:
			alert, isAlert := remoteAlert(err)
			h.refused, h.alert = isAlert || isHangUp(err), alert
		}
		return h
	}
	state := tlsConn.ConnectionState()
	_ = tlsConn.Close()
	return handshake{state: state}
}

// errHelloRead ends the in-process handshake clientOffer reads a ClientHello
// with.
var errHelloRead = errors.New("ClientHello read")

// helloOffer is what a ClientHello offers.
type helloOffer struct {
	suites []uint16      // cipher suites
	curves []tls.CurveID // key exchanges (supported groups)
}

// clientOffer returns what a ClientHello built under cfg offers. Go's client
// leaves out, without an error, each configured suite or key exchange it
// will not offer, as in FIPS 140 mode it does every one that is not
// approved. The scanner's own TLS client builds the hello and sends it over
// a pipe to an in-process server that reads it and ends the handshake, so
// nothing reaches the target. err is the client's failure to build a hello.
func clientOffer(cfg *tls.Config) (helloOffer, error) {
	client, server := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	offered := make(chan helloOffer, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = server.Close() }()
		// The hook ends the handshake before a version is negotiated, and the
		// hello it reads may offer TLS 1.0: a MinVersion here is never read.
		// nosemgrep: missing-ssl-minversion
		_ = tls.Server(server, &tls.Config{
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				offered <- helloOffer{suites: slices.Clone(hello.CipherSuites), curves: slices.Clone(hello.SupportedCurves)}
				return nil, errHelloRead
			},
		}).Handshake()
	}()
	err := probeClient(client, cfg).Handshake()
	_ = client.Close() // a client that sent nothing leaves the server waiting
	<-done
	select {
	case offer := <-offered:
		return offer, nil
	default:
		return helloOffer{}, err
	}
}

// clientLimits explains, after a probe the scanner's TLS client could not
// make, why it may not have: FIPS 140 mode restricts it.
func clientLimits() string {
	if fips140.Enabled() {
		return " The scanner runs in FIPS 140 mode (GODEBUG=fips140), whose TLS client offers no version below TLS 1.2 and only approved cipher suites and key exchanges; run it without that mode to make these probes."
	}
	return ""
}

// insecureProbeConfig returns a clone of the scanner's TLS configuration,
// with its server name, that offers only versions minVersion to maxVersion
// and the given cipher suites (nil: Go's defaults; at TLS 1.3 Go's own,
// whatever the list). It does not verify the certificate: a probe
// asks whether the target agrees to these terms, which it has done once it
// presents a certificate under them; the modern handshake and TLS-004 judge
// the certificate. A probe sends nothing over the connection.
//
// The legacy versions, insecure suites and skipped verification are the
// point of the probe, and the name says so: CodeQL's
// go/disabled-certificate-check and go/insecure-tls pass over a function
// whose name documents the insecurity.
func (s *Scanner) insecureProbeConfig(minVersion, maxVersion uint16, suites []uint16) *tls.Config {
	cfg := s.tlsConfig().Clone()
	cfg.MinVersion, cfg.MaxVersion = minVersion, maxVersion
	cfg.CipherSuites = suites
	// The probe sends no data and judges no certificate (see above).
	cfg.InsecureSkipVerify = true //nolint:gosec // nosemgrep: bypass-tls-verification -- a version/suite probe sends no data; the modern handshake and TLS-004 verify the certificate
	return cfg
}

// suiteIDs returns the IDs of suites.
func suiteIDs(suites []*tls.CipherSuite) []uint16 {
	ids := make([]uint16, 0, len(suites))
	for _, suite := range suites {
		ids = append(ids, suite.ID)
	}
	return ids
}

// legacyVersions are the protocol versions an endpoint must refuse, newest
// first. Go's client speaks nothing older.
var legacyVersions = []uint16{tls.VersionTLS11, tls.VersionTLS10}

// legacyVersionFinding is TLS-001: handshakes capped at TLS 1.1 and at TLS
// 1.0, each offering every suite Go implements, must be refused with the
// protocol_version alert. Accepted is the finding; refused so, the pass. A
// refusal of another kind may come from a server that speaks the version
// with suites Go does not implement (DHE, for one), and a probe that could
// not be made, by the scanner's own client or for want of an answer, says
// nothing either: each leaves the check an ERROR. modern is the modern
// client's handshake, for the evidence.
func legacyVersionFinding(s *Scanner, modern tls.ConnectionState) Finding {
	everySuite := append(suiteIDs(tls.CipherSuites()), suiteIDs(tls.InsecureCipherSuites())...)
	evidence := []string{"a modern client negotiates " + tlsVersionName(modern.Version)}
	var accepted, unmade, unknown, ended []string
	for _, version := range legacyVersions {
		name := tlsVersionName(version)
		h := s.tryHandshake(s.insecureProbeConfig(version, version, everySuite))
		switch {
		case h.err == nil:
			accepted = append(accepted, name)
			evidence = append(evidence, fmt.Sprintf("%s accepted with %s", name, tls.CipherSuiteName(h.state.CipherSuite)))
		case h.versionRefused():
			evidence = append(evidence, fmt.Sprintf("%s refused (%v)", name, h.err))
		case h.refused:
			ended = append(ended, fmt.Sprintf("%s with %s", name, h.refusalName()))
			evidence = append(evidence, fmt.Sprintf("%s ended (%v)", name, h.err))
		case h.local:
			unmade = append(unmade, name)
			evidence = append(evidence, fmt.Sprintf("%s not sent (%v)", name, h.err))
		default:
			unknown = append(unknown, name)
			evidence = append(evidence, fmt.Sprintf("%s not learnt (%v)", name, h.err))
		}
	}
	switch {
	case len(accepted) > 0:
		return finding("TLS-001", SevHigh, StatusFail,
			"the server completes handshakes at deprecated protocol versions: "+strings.Join(accepted, " and ")+".").
			withEvidence("%s", strings.Join(evidence, "; ")).
			withRemediation("Serve HTTPS from Kula's own listener (web.tls), which speaks TLS 1.3 only; or configure the proxy in front for TLS 1.2 and later only (nginx: ssl_protocols TLSv1.2 TLSv1.3).")
	case len(unmade) > 0:
		return finding("TLS-001", SevInfo, StatusError,
			"the probe for "+strings.Join(unmade, " and ")+" could not be made: the scanner's own TLS client failed before it sent anything, so the server was not asked."+clientLimits()).
			withEvidence("%s", strings.Join(evidence, "; "))
	case len(unknown) > 0:
		return finding("TLS-001", SevInfo, StatusError,
			"could not learn whether the server accepts "+strings.Join(unknown, " or ")+": the probing handshake ended without the server refusing or completing it.").
			withEvidence("%s", strings.Join(evidence, "; "))
	case len(ended) > 0:
		handshakes, them := "handshake", "it"
		if len(ended) > 1 {
			handshakes, them = "handshakes", "them"
		}
		return finding("TLS-001", SevInfo, StatusError,
			fmt.Sprintf("the server ended the %s at %s, not with the protocol_version alert of a server that speaks no version offered: one that speaks %s only with cipher suites Go's client does not offer (DHE, for one) ends %s so too, so whether the server speaks %s is not known.",
				handshakes, strings.Join(ended, " and "), them, them, them)).
			withEvidence("%s", strings.Join(evidence, "; "))
	default:
		return finding("TLS-001", SevMedium, StatusPass,
			"the server refuses handshakes at TLS 1.1 and TLS 1.0 with the protocol_version alert: it speaks neither.").
			withEvidence("%s", strings.Join(evidence, "; "))
	}
}

// brokenSuite reports whether a suite's cipher is broken outright (RC4,
// 3DES), not merely weaker than the AEAD suites.
func brokenSuite(id uint16) bool {
	name := tls.CipherSuiteName(id)
	return strings.Contains(name, "_RC4_") || strings.Contains(name, "_3DES_")
}

// suiteNames returns the names of the suites ids.
func suiteNames(ids []uint16) []string {
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		names = append(names, tls.CipherSuiteName(id))
	}
	return names
}

// weakSuiteFinding is TLS-002: a TLS 1.2 handshake offering only the suites
// Go lists as insecure must be refused. Each one the server accepts is taken
// off the offer and the handshake tried again, so the finding names every
// such suite the server enables. A server that speaks only TLS 1.3 refuses
// the handshake, which is a pass. The scanner's client may leave some of the
// suites out of its offer (clientOffer); the server's answer then says
// nothing of those, and no pass is given without them.
func weakSuiteFinding(s *Scanner, modern tls.ConnectionState) Finding {
	insecure := suiteIDs(tls.InsecureCipherSuites())
	total := len(insecure)
	evidence := "a modern client negotiates " + tls.CipherSuiteName(modern.CipherSuite)
	hello, err := clientOffer(s.insecureProbeConfig(tls.VersionTLS12, tls.VersionTLS12, insecure))
	if err != nil {
		return finding("TLS-002", SevInfo, StatusError,
			"the probe for insecure cipher suites could not be made: the scanner's own TLS client could not build a TLS 1.2 handshake offering them, so the server was not asked."+clientLimits()).
			withEvidence("%s; %v", evidence, err)
	}
	offer := slices.DeleteFunc(slices.Clone(insecure), func(id uint16) bool { return !slices.Contains(hello.suites, id) })
	unoffered := slices.DeleteFunc(slices.Clone(insecure), func(id uint16) bool { return slices.Contains(hello.suites, id) })
	if len(unoffered) > 0 {
		evidence += "; not offered by the scanner's TLS client: " + strings.Join(suiteNames(unoffered), ", ")
	}
	if len(offer) == 0 {
		return finding("TLS-002", SevInfo, StatusError,
			fmt.Sprintf("the probe for insecure cipher suites could not be made: the scanner's own TLS client offers none of the %d suites Go lists as insecure, so the server was not asked.", total)+clientLimits()).
			withEvidence("%s", evidence)
	}

	var accepted []uint16
	var failed error // a probe that taught nothing
	for len(offer) > 0 {
		h := s.tryHandshake(s.insecureProbeConfig(tls.VersionTLS12, tls.VersionTLS12, offer))
		if h.err != nil {
			if !h.refused {
				failed = h.err
			}
			break
		}
		suite := h.state.CipherSuite
		if !slices.Contains(offer, suite) {
			break // the client refuses a suite it did not offer; never loop on one
		}
		accepted = append(accepted, suite)
		offer = slices.DeleteFunc(offer, func(id uint16) bool { return id == suite })
	}

	names := suiteNames(accepted)
	broken := slices.ContainsFunc(accepted, brokenSuite)
	const restrict = "Serve HTTPS from Kula's own listener (web.tls): TLS 1.3 only, whose cipher suites all have forward secrecy and an AEAD cipher. Or restrict the proxy in front to AEAD cipher suites with forward secrecy (ECDHE with AES-GCM or ChaCha20-Poly1305), or to TLS 1.3."
	switch {
	case broken:
		return finding("TLS-002", SevHigh, StatusFail,
			"the server accepts a broken cipher suite (RC4 or 3DES) at TLS 1.2: "+strings.Join(names, ", ")+".").
			withEvidence("%s; accepted at TLS 1.2: %s", evidence, strings.Join(names, ", ")).
			withRemediation(restrict)
	case len(accepted) > 0:
		return finding("TLS-002", SevMedium, StatusWarn,
			"the server still enables cipher suites Go lists as insecure at TLS 1.2: "+strings.Join(names, ", ")+".").
			withEvidence("%s; accepted at TLS 1.2: %s", evidence, strings.Join(names, ", ")).
			withRemediation(restrict)
	case failed != nil:
		return finding("TLS-002", SevInfo, StatusError,
			"could not learn whether the server accepts an insecure cipher suite: the probing handshake ended without the server refusing or completing it.").
			withEvidence("%s; %v", evidence, failed)
	case len(unoffered) > 0:
		return finding("TLS-002", SevInfo, StatusError,
			fmt.Sprintf("the server refuses the %d of the %d insecure cipher suites the scanner's TLS client offers, but the client does not offer the other %d, so whether the server accepts those is not known.",
				total-len(unoffered), total, len(unoffered))+clientLimits()).
			withEvidence("%s", evidence)
	default:
		return finding("TLS-002", SevInfo, StatusPass,
			fmt.Sprintf("the server refuses a TLS 1.2 handshake that offers only the %d cipher suites Go lists as insecure.", total)).
			withEvidence("%s", evidence)
	}
}

// certificateFinding is TLS-003, judged at now on the chain the server
// presented: the leaf must be within its validity window and not near its end
// (endsSoon), and no certificate in the chain may carry an RSA key under 2048
// bits, an ECDSA key on a curve TLS 1.3 does not sign with (P-256, P-384 and
// P-521 are those), or a SHA-1 (or MD5) signature: the chains Kula's own
// listener refuses to present (weakChain in internal/web/tls.go). A
// self-signed root sent along with the chain is not judged: its signature
// verifies nothing.
//
// A chain that is sound but that a browser does not accept (browserRefusals)
// is a WARN: Kula presents it too, with a warning in its log, since tools
// connect to it. So is one that clients refuse in the use it is for
// (useRefusals), where stapled says that the server sent an OCSP answer. That
// the chain leads to a root is TLS-004's to judge.
func certificateFinding(chain []*x509.Certificate, stapled bool, now time.Time) Finding {
	if len(chain) == 0 {
		return finding("TLS-003", SevInfo, StatusError, "the server presented no certificate.")
	}
	leaf := chain[0]
	const day = "2006-01-02"
	var invalid, weak, expiring []string
	switch {
	case now.After(leaf.NotAfter):
		invalid = append(invalid, "it expired on "+leaf.NotAfter.Format(day))
	case now.Before(leaf.NotBefore):
		invalid = append(invalid, "it is not valid until "+leaf.NotBefore.Format(day))
	case endsSoon(leaf, now):
		expiring = append(expiring, "it expires on "+leaf.NotAfter.Format(day)+", with under a fifth of its lifetime left")
	}
	for i, cert := range chain {
		if i > 0 && bytes.Equal(cert.RawIssuer, cert.RawSubject) {
			continue
		}
		which := "it"
		if i > 0 {
			which = fmt.Sprintf("the intermediate %q", cert.Subject.CommonName)
		}
		switch key := cert.PublicKey.(type) {
		case *rsa.PublicKey:
			if key.N.BitLen() < 2048 {
				weak = append(weak, fmt.Sprintf("%s has a %d-bit RSA key", which, key.N.BitLen()))
			}
		case *ecdsa.PublicKey:
			if c := key.Curve; c != elliptic.P256() && c != elliptic.P384() && c != elliptic.P521() {
				weak = append(weak, fmt.Sprintf("%s has an ECDSA key on %s, a curve TLS 1.3 does not sign with", which, c.Params().Name))
			}
		}
		if weakSignature(cert.SignatureAlgorithm) {
			weak = append(weak, fmt.Sprintf("%s is signed with %s", which, cert.SignatureAlgorithm))
		}
	}

	evidence := fmt.Sprintf("subject %q, issuer %q, valid %s to %s, %s key, %s signature",
		leaf.Subject.CommonName, leaf.Issuer.CommonName, leaf.NotBefore.Format(day), leaf.NotAfter.Format(day),
		keyDescription(leaf), leaf.SignatureAlgorithm)
	unfit, refused := useRefusals(leaf, stapled), browserRefusals(chain)
	problems := strings.Join(slices.Concat(invalid, weak, expiring, unfit, refused), "; ")
	switch {
	case len(invalid) > 0:
		return finding("TLS-003", SevHigh, StatusFail, "the server certificate is not valid now: "+problems+".").
			withEvidence("%s", evidence).
			withRemediation("Renew the TLS certificate, and check the clock of the host that issued it.")
	case len(weak) > 0:
		return finding("TLS-003", SevMedium, StatusFail, "the server certificate is weak: "+problems+".").
			withEvidence("%s", evidence).
			withRemediation("Reissue the certificate with an RSA key of 2048 bits or more, or an ECDSA key on P-256 or P-384, and a SHA-256 or stronger signature.")
	case len(expiring) > 0 || len(unfit) > 0 || len(refused) > 0:
		// Sound, and Kula presents such a chain itself.
		severity, fixes := SevLow, []string(nil)
		if len(expiring) > 0 {
			severity, fixes = SevMedium, append(fixes, "Renew the certificate before it expires.")
		}
		if len(unfit) > 0 {
			severity, fixes = SevMedium, append(fixes, "Reissue the certificate for a server: its host names in subjectAltName, serverAuth in extendedKeyUsage, digitalSignature in keyUsage, not a CA's (CA:FALSE) and without must-staple, as scripts/kula-cert.sh makes one.")
		}
		if len(refused) > 0 {
			fixes = append(fixes, "For a dashboard every browser opens, reissue the certificate with an ECDSA key on P-256 or P-384, or an RSA key of 2048 bits or more, in a chain signed with ECDSA or RSA. Nothing to do when the clients that connect accept it as it is.")
		}
		detail := "the server certificate " + strings.TrimPrefix(problems, "it ")
		if !strings.HasPrefix(problems, "it ") {
			detail = "in the server certificate's chain, " + problems
		}
		return finding("TLS-003", severity, StatusWarn, detail+".").
			withEvidence("%s", evidence).
			withRemediation(strings.Join(fixes, " "))
	default:
		return finding("TLS-003", SevInfo, StatusPass,
			"the server certificate is within its validity window, for a server, with a strong key and signature.").
			withEvidence("%s", evidence)
	}
}

// endsSoon reports whether cert should have been renewed by now: a fifth of
// its lifetime is left, and 14 days at most. In days alone, one made for six
// would be late from its first. Kula's log and `kula-cert.sh check` go by the
// same rule (endsSoon in internal/web/tls.go).
func endsSoon(cert *x509.Certificate, now time.Time) bool {
	left := cert.NotAfter.Sub(now)
	return left < 14*24*time.Hour && left < cert.NotAfter.Sub(cert.NotBefore)/5
}

// tlsFeature is the TLS Feature extension (RFC 7633), and mustStaple the one
// feature in use: a stapled OCSP answer.
var tlsFeature = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 1, 24}

const mustStaple = 5

// useRefusals names what clients refuse in the use the server's certificate
// is for, as Chromium 159 and Firefox 162 were seen to. stapled says that the
// server sent an OCSP answer with it. Kula's log (useRefusals in
// internal/web/tls.go) and `kula-cert.sh check` name the same, and an issuer
// missing from the chain, which TLS-004 judges here.
func useRefusals(leaf *x509.Certificate, stapled bool) []string {
	var refused []string
	if len(leaf.DNSNames) == 0 && len(leaf.IPAddresses) == 0 {
		refused = append(refused, "it names no host in subjectAltName, and browsers ignore the common name")
	}
	if len(leaf.ExtKeyUsage)+len(leaf.UnknownExtKeyUsage) > 0 && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		refused = append(refused, "it is not one for a server, and clients refuse it: extendedKeyUsage has no serverAuth")
	}
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		refused = append(refused, "it does not let its key sign, as TLS 1.3 has it do, and Chrome refuses it (ERR_SSL_KEY_USAGE_INCOMPATIBLE): keyUsage has no digitalSignature")
	}
	for _, ext := range leaf.Extensions {
		var features []int
		if stapled || !ext.Id.Equal(tlsFeature) {
			continue
		}
		if _, err := asn1.Unmarshal(ext.Value, &features); err == nil && slices.Contains(features, mustStaple) {
			refused = append(refused, "it demands a stapled OCSP answer (must-staple), which the server does not send, and Firefox refuses it (MOZILLA_PKIX_ERROR_REQUIRED_TLS_FEATURE_MISSING)")
		}
	}
	if leaf.IsCA {
		refused = append(refused, "it is a CA's: a device that is told to trust it believes every certificate its key signs, for any site, and Firefox refuses it (MOZILLA_PKIX_ERROR_CA_CERT_USED_AS_END_ENTITY)")
	}
	return refused
}

// browserRefusals names what in chain a browser does not accept, as Chromium
// 159 and Firefox 162 were seen to treat it. Chrome and the browsers built on
// it sign a handshake with an RSA, P-256 or P-384 key only, and end one with
// a P-521 or Ed25519 key as ERR_SSL_VERSION_OR_CIPHER_MISMATCH; Firefox takes
// a P-521 key and not an Ed25519 one; neither verifies a certificate signed
// with Ed25519. A P-521 key that signs from further up the chain is accepted
// by both. The post-quantum ML-DSA is the other way round: Chrome accepts the
// key and the signature, from a CA it was told to trust, and Firefox neither.
// A self-signed root sent along is not judged. Kula's listener warns of the
// same chains (browserRefusal in internal/web/tls.go).
func browserRefusals(chain []*x509.Certificate) []string {
	var refused []string
	for i, cert := range chain {
		if i > 0 && bytes.Equal(cert.RawIssuer, cert.RawSubject) {
			continue
		}
		which := "it"
		if i > 0 {
			which = fmt.Sprintf("the intermediate %q", cert.Subject.CommonName)
		}
		if i == 0 {
			// The key that signs the handshake.
			switch key := cert.PublicKey.(type) {
			case *ecdsa.PublicKey:
				if key.Curve == elliptic.P521() {
					refused = append(refused, which+" has an ECDSA P-521 key, which Chrome and the browsers built on it do not accept (ERR_SSL_VERSION_OR_CIPHER_MISMATCH)")
				}
			case ed25519.PublicKey:
				refused = append(refused, which+" has an Ed25519 key, which Chrome (ERR_SSL_VERSION_OR_CIPHER_MISMATCH) and Firefox do not accept")
			}
			if name := mldsaKey(cert); name != "" {
				refused = append(refused, which+" has an "+name+" key, a post-quantum one, which Firefox does not accept yet")
			}
		}
		if cert.SignatureAlgorithm == x509.PureEd25519 {
			refused = append(refused, which+" is signed with Ed25519, which Chrome (ERR_CERT_INVALID) and Firefox do not verify")
		}
		if name := mldsaSignature(cert); name != "" {
			refused = append(refused, which+" is signed with "+name+", a post-quantum signature, which Firefox does not verify yet")
		}
	}
	return refused
}

// weakSignature reports whether alg hashes with SHA-1 or MD5 (or MD2).
func weakSignature(alg x509.SignatureAlgorithm) bool {
	switch alg {
	case x509.MD2WithRSA, x509.MD5WithRSA, x509.SHA1WithRSA, x509.DSAWithSHA1, x509.ECDSAWithSHA1:
		return true
	}
	return false
}

// keyDescription names a certificate's key type and size, for evidence.
func keyDescription(cert *x509.Certificate) string {
	switch key := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		return fmt.Sprintf("%d-bit RSA", key.N.BitLen())
	case *ecdsa.PublicKey:
		return "ECDSA " + key.Curve.Params().Name
	}
	if name := mldsaKey(cert); name != "" {
		return name
	}
	return cert.PublicKeyAlgorithm.String()
}

// trustFinding is TLS-004: the certificate chains to a trusted root and names
// the target URL's host. Without -insecure the handshake checked that. With
// -insecure it did not, so the scanner verifies the chain itself; a chain
// that does not verify is a WARN, since -insecure says the operator knows,
// which -expect tls turns into a FAIL.
func trustFinding(s *Scanner, st tls.ConnectionState) Finding {
	host := s.base.Hostname()
	if !s.insecure {
		return finding("TLS-004", SevMedium, StatusPass,
			fmt.Sprintf("the handshake verified the certificate chain against the system roots, for the name %s.", host))
	}
	if len(st.PeerCertificates) == 0 {
		return finding("TLS-004", SevInfo, StatusError, "the server presented no certificate.")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range st.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	_, err := st.PeerCertificates[0].Verify(x509.VerifyOptions{
		DNSName:       host,
		Intermediates: intermediates,
		Roots:         verifyRoots,
	})
	var rootsErr x509.SystemRootsError
	switch {
	case err == nil:
		return finding("TLS-004", SevMedium, StatusPass,
			fmt.Sprintf("-insecure skipped verification in the handshake; the scanner verified the chain itself: it leads to a system root and names %s.", host))
	case errors.As(err, &rootsErr):
		return finding("TLS-004", SevInfo, StatusError,
			"-insecure skipped verification in the handshake, and the scanner could not load the system roots to verify the chain itself: "+err.Error())
	default:
		return finding("TLS-004", SevMedium, StatusWarn,
			fmt.Sprintf("the certificate does not verify for %s (%s); a browser refuses it. -insecure accepted it for this scan.", host, trustProblem(err))).
			withEvidence("%v", err).
			withRemediation("Serve a certificate from a CA your clients trust (e.g. Let's Encrypt) that names the host they use; for a private CA, install its root on the scanning host so the scanner can verify the chain.").
			expecting("tls")
	}
}

// trustProblem says in words why x509 verification failed.
func trustProblem(err error) string {
	var hostErr x509.HostnameError
	var authorityErr x509.UnknownAuthorityError
	var invalidErr x509.CertificateInvalidError
	switch {
	case errors.As(err, &hostErr):
		return "it names other hosts"
	case errors.As(err, &authorityErr):
		return "it does not lead to a trusted root: self-signed, from a private CA, or sent without the intermediate that issued it"
	case errors.As(err, &invalidErr) && invalidErr.Reason == x509.Expired:
		return "it is expired or not yet valid"
	default:
		return "the chain does not verify"
	}
}

// tls12Suites returns every cipher suite Go implements for TLS 1.2, secure
// and insecure.
func tls12Suites() []uint16 {
	var ids []uint16
	for _, suite := range append(tls.CipherSuites(), tls.InsecureCipherSuites()...) {
		if slices.Contains(suite.SupportedVersions, tls.VersionTLS12) {
			ids = append(ids, suite.ID)
		}
	}
	return ids
}

// tls13OnlyFinding is TLS-005: a handshake capped at TLS 1.2, offering every
// cipher suite Go implements for it, must be refused with the
// protocol_version alert, as Kula's own listener (web.tls) refuses every
// version before TLS 1.3. One the server completes is a WARN, not a FAIL:
// TLS 1.2 with sound suites (TLS-002) is no flaw, and a proxy may keep it for
// older clients; -expect tls13 declares it may not. A modern client that
// gets TLS 1.2 shows that without a probe. A refusal of another kind, such
// as handshake_failure, is what a server that speaks TLS 1.2 only with
// suites Go does not implement (DHE, for one) sends, so it says nothing of
// the version and leaves the check an ERROR. The scanner's client may leave
// some of the suites out of its offer (clientOffer); a refusal then says
// nothing of those, and no pass is given without them. modern is the modern
// client's handshake.
func tls13OnlyFinding(s *Scanner, modern tls.ConnectionState) Finding {
	const remediation = "Serve HTTPS from Kula's own listener (web.tls), which speaks TLS 1.3 only; or, once no client needs TLS 1.2, restrict the proxy in front to TLS 1.3 (nginx: ssl_protocols TLSv1.3)."
	evidence := "a modern client negotiates " + tlsVersionName(modern.Version)
	if modern.Version < tls.VersionTLS13 {
		return finding("TLS-005", SevLow, StatusWarn,
			fmt.Sprintf("the server does not speak TLS 1.3: a modern client negotiates %s, with %s.",
				tlsVersionName(modern.Version), tls.CipherSuiteName(modern.CipherSuite))).
			withEvidence("%s", evidence).
			withRemediation(remediation).
			expecting("tls13")
	}

	suites := tls12Suites()
	cfg := s.insecureProbeConfig(tls.VersionTLS12, tls.VersionTLS12, suites)
	hello, err := clientOffer(cfg)
	if err != nil {
		return finding("TLS-005", SevInfo, StatusError,
			"the probe for TLS 1.2 could not be made: the scanner's own TLS client could not build a TLS 1.2 handshake, so the server was not asked."+clientLimits()).
			withEvidence("%s; %v", evidence, err)
	}
	unoffered := slices.DeleteFunc(slices.Clone(suites), func(id uint16) bool { return slices.Contains(hello.suites, id) })
	if len(unoffered) > 0 {
		evidence += "; not offered by the scanner's TLS client: " + strings.Join(suiteNames(unoffered), ", ")
	}

	h := s.tryHandshake(cfg)
	switch {
	case h.err == nil:
		suite := tls.CipherSuiteName(h.state.CipherSuite)
		return finding("TLS-005", SevLow, StatusWarn,
			"the server completes a TLS 1.2 handshake, with "+suite+": it does not speak TLS 1.3 only.").
			withEvidence("%s; TLS 1.2 accepted with %s", evidence, suite).
			withRemediation(remediation).
			expecting("tls13")
	case h.local:
		return finding("TLS-005", SevInfo, StatusError,
			"the probe for TLS 1.2 could not be made: the scanner's own TLS client failed before it sent anything, so the server was not asked."+clientLimits()).
			withEvidence("%s; TLS 1.2 not sent (%v)", evidence, h.err)
	case !h.refused:
		return finding("TLS-005", SevInfo, StatusError,
			"could not learn whether the server accepts TLS 1.2: the probing handshake ended without the server refusing or completing it.").
			withEvidence("%s; TLS 1.2 not learnt (%v)", evidence, h.err)
	case !h.versionRefused():
		return finding("TLS-005", SevInfo, StatusError,
			"the server ended a TLS 1.2 handshake with "+h.refusalName()+", not with the protocol_version alert of a server that speaks no TLS 1.2: one that speaks it only with cipher suites or key exchanges Go's client does not offer (DHE, for one) ends it so too, so whether the server speaks TLS 1.3 only is not known.").
			withEvidence("%s; TLS 1.2 ended (%v)", evidence, h.err)
	case len(unoffered) > 0:
		return finding("TLS-005", SevInfo, StatusError,
			fmt.Sprintf("the server refuses a TLS 1.2 handshake offering the %d of the %d TLS 1.2 cipher suites Go implements that the scanner's TLS client offers, but the client does not offer the other %d, so whether the server accepts TLS 1.2 with one of those is not known.",
				len(suites)-len(unoffered), len(suites), len(unoffered))+clientLimits()).
			withEvidence("%s; TLS 1.2 refused (%v)", evidence, h.err)
	default:
		return finding("TLS-005", SevLow, StatusPass,
			fmt.Sprintf("the server refuses a TLS 1.2 handshake offering every one of the %d cipher suites Go implements for it with the protocol_version alert: it speaks TLS 1.3 only.", len(suites))).
			withEvidence("%s; TLS 1.2 refused (%v)", evidence, h.err)
	}
}

// hybridKeyExchanges are the hybrid post-quantum key exchanges, ML-KEM with
// a curve, that Kula's own listener agrees with every client that offers one;
// classicalKeyExchanges are the curves alone, which a modern client offers
// beside them.
var (
	hybridKeyExchanges    = []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}
	classicalKeyExchanges = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521}
)

// hybrid reports whether id is one of hybridKeyExchanges.
func hybrid(id tls.CurveID) bool {
	return slices.Contains(hybridKeyExchanges, id)
}

// keyExchangeName names a key exchange for a finding.
func keyExchangeName(id tls.CurveID) string {
	switch id {
	case 0:
		return "RSA key exchange" // TLS 1.2 without ECDHE
	case tls.CurveP256:
		return "P-256"
	case tls.CurveP384:
		return "P-384"
	case tls.CurveP521:
		return "P-521"
	}
	return id.String()
}

// keyExchangeNames names the key exchanges ids, comma-separated.
func keyExchangeNames(ids []tls.CurveID) string {
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		names = append(names, keyExchangeName(id))
	}
	return strings.Join(names, ", ")
}

// keyExchangeFinding is TLS-006: a client that offers the hybrid
// post-quantum key exchanges beside the classical ones, as current browsers
// do, must agree a hybrid, as Kula's own listener does. A classical one
// leaves the session keys of traffic recorded now to a future quantum
// computer; it is a WARN, not a FAIL, since a proxy whose TLS library has no
// hybrid yet is an operator's choice, and -expect pq declares it may not.
// The offer is named in the configuration, so GODEBUG in the scanner's
// environment does not change it (tlsmlkem=0 and tlssecpmlkem=0 take the
// hybrids out of Go's defaults only), and read back from the ClientHello
// (clientOffer), for the client may still leave some out: FIPS 140 mode
// does, and so may a Go that a distribution patched to a policy of its own.
// A client that offers no hybrid learns nothing from the server's choice,
// which leaves the check an ERROR. So does a handshake that fails.
func keyExchangeFinding(s *Scanner) Finding {
	cfg := s.insecureProbeConfig(tls.VersionTLS12, tls.VersionTLS13, nil)
	cfg.CurvePreferences = append(slices.Clone(hybridKeyExchanges), classicalKeyExchanges...)
	hello, err := clientOffer(cfg)
	if err != nil {
		return finding("TLS-006", SevInfo, StatusError,
			"the probe for a post-quantum key exchange could not be made: the scanner's own TLS client could not build its handshake, so the server was not asked."+clientLimits()).
			withEvidence("%v", err)
	}
	evidence := "offered " + keyExchangeNames(hello.curves)
	if !slices.ContainsFunc(hello.curves, hybrid) {
		return finding("TLS-006", SevInfo, StatusError,
			"the probe for a post-quantum key exchange could not be made: the scanner's own TLS client offers none of the hybrid key exchanges ("+
				keyExchangeNames(hybridKeyExchanges)+"), so the server's choice says nothing of them. "+
				"The Go it was built with leaves them out of an offer that names them; a scanner built with a Go release from go.dev offers them."+clientLimits()).
			withEvidence("%s", evidence)
	}

	h := s.tryHandshake(cfg)
	switch {
	case h.local:
		return finding("TLS-006", SevInfo, StatusError,
			"the probe for a post-quantum key exchange could not be made: the scanner's own TLS client failed before it sent anything, so the server was not asked."+clientLimits()).
			withEvidence("%s; %v", evidence, h.err)
	case h.err != nil:
		return finding("TLS-006", SevInfo, StatusError,
			"the handshake of a client offering hybrid post-quantum key exchanges did not complete, so which key exchange the server agrees is not known.").
			withEvidence("%s; %v", evidence, h.err)
	}
	agreed := keyExchangeName(h.state.CurveID)
	evidence = fmt.Sprintf("%s agreed at %s; %s", agreed, tlsVersionName(h.state.Version), evidence)
	const remediation = "Serve HTTPS from Kula's own listener (web.tls), which agrees a hybrid post-quantum key exchange by itself; or enable TLS 1.3 with X25519MLKEM768 on the proxy in front (nginx with OpenSSL 3.5 or later: ssl_ecdh_curve X25519MLKEM768:X25519:prime256v1)."
	switch {
	case hybrid(h.state.CurveID):
		return finding("TLS-006", SevLow, StatusPass,
			"a modern client agrees the hybrid post-quantum key exchange "+agreed+".").
			withEvidence("%s", evidence)
	case h.state.Version < tls.VersionTLS13:
		return finding("TLS-006", SevLow, StatusWarn,
			"the server negotiates TLS 1.2, which has no post-quantum key exchange: a modern client agrees the classical "+agreed+".").
			withEvidence("%s", evidence).
			withRemediation(remediation).
			expecting("pq")
	default:
		return finding("TLS-006", SevLow, StatusWarn,
			"a modern client that offers hybrid post-quantum key exchanges agrees the classical "+agreed+": traffic recorded now could be decrypted by a future quantum computer.").
			withEvidence("%s", evidence).
			withRemediation(remediation).
			expecting("pq")
	}
}

// plainAnswer is how the TLS port answered one plain HTTP request.
type plainAnswer struct {
	status   int    // the answer's status; 0 without an HTTP answer
	line     string // its status line, e.g. "HTTP/1.1 307 Temporary Redirect"
	location string // its Location header
	body     string // the start of a 2xx answer's body, for the evidence
	// ended is how the target ended the connection without an HTTP answer:
	// a close, a reset, or bytes that are not HTTP, such as a TLS alert or a
	// status line whose code is under 100.
	ended error
	// lost says why the request drew nothing: it was not delivered, or the
	// target neither answered nor ended the connection within -timeout, or
	// sent no final answer: informational (1xx) ones only, or a switch to a
	// protocol the request did not ask for (errNoAnswer). Silence is no
	// refusal.
	lost error
}

// plainExchange writes request, plain HTTP, on a connection of its own made
// through dial, without TLS, and reads the answer. -timeout bounds the dial
// and the exchange together, and an interrupt ends them.
func (s *Scanner) plainExchange(request string) plainAnswer {
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	conn, err := s.dial(ctx)
	if err != nil {
		return plainAnswer{lost: err}
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	if _, err := io.WriteString(conn, request); err != nil {
		return plainAnswer{lost: err}
	}
	resp, err := readResponse(conn)
	switch {
	case err != nil && (ctx.Err() != nil || isReadTimeout(err)):
		return plainAnswer{lost: fmt.Errorf("%w within -timeout (%s): the target neither responded nor closed the connection", errNoAnswer, s.timeout)}
	case errors.Is(err, errNoAnswer):
		return plainAnswer{lost: err}
	case err != nil:
		return plainAnswer{ended: err}
	}
	defer func() { _ = resp.Body.Close() }()
	line := truncate(resp.Proto+" "+resp.Status, 80)
	if resp.StatusCode == http.StatusSwitchingProtocols {
		// The connection now speaks something else, and answers nothing
		// in HTTP.
		return plainAnswer{lost: fmt.Errorf("%w: the target answered %q, a switch to a protocol the request did not ask for, and no final answer", errNoAnswer, line)}
	}
	a := plainAnswer{status: resp.StatusCode, line: resp.Proto + " " + resp.Status, location: resp.Header.Get("Location")}
	if a.status >= 200 && a.status < 300 {
		head, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
		a.body = string(head)
	}
	return a
}

// plainRedirectProblem says where a browser that follows loc, the Location
// of an answer to plain HTTP, goes when that is not https:// on the host the
// request named, with or without a port; "" when it is.
func (s *Scanner) plainRedirectProblem(loc string) string {
	host, offTarget := locationHost(loc, "http")
	scheme := locationScheme(loc)
	quoted := fmt.Sprintf("%q", truncate(loc, 200))
	switch {
	case !offTarget:
		return "plain HTTP on the same port: " + quoted + " is relative to the plain request"
	case scheme != "" && scheme != "http" && scheme != "https":
		return "a " + scheme + ": URL, " + quoted
	case !s.sameHostname(host) && scheme == "https":
		return "another host, " + host + ": " + quoted
	case !s.sameHostname(host):
		return "plain HTTP on another host, " + host + ": " + quoted
	case scheme != "https":
		return "plain HTTP: " + quoted
	}
	return ""
}

// plainProbe is one plain HTTP request plainHTTPFinding sends.
type plainProbe struct {
	method       string // GET, or POST with a small JSON body
	path         string // under the base path
	credentialed bool   // with a made-up Authorization header
}

// program reports whether p is a request a program sends, not a browser
// following a link: one with credentials, or with a body.
func (p plainProbe) program() bool {
	return p.credentialed || p.method != http.MethodGet
}

// runPlainHTTPCheck is TLS-007, which over plain HTTP has no TLS port to send
// plain HTTP to.
func runPlainHTTPCheck(s *Scanner) []Finding {
	if !s.https {
		return []Finding{finding("TLS-007", SevInfo, StatusSkip, "target is plain HTTP; no TLS port to send plain HTTP to.")}
	}
	return []Finding{plainHTTPFinding(s)}
}

// plainHTTPFinding is TLS-007: plain HTTP sent to the TLS port serves
// nothing in the clear. Kula's own listener (web.tls) redirects a GET or HEAD
// without credentials to https:// on the same host and port, and refuses
// anything else with a 400; with web.tls.redirect_http off, net/http refuses
// a request that starts like HTTP with its own 400 and closes the connection
// on anything else, as a proxy that terminates TLS does. Two requests a
// browser could send, for /health, which Kula answers without auth, and for
// the page, must get no 2xx and no redirect to plain HTTP or to another host:
// each of those is a FAIL. Two more are a program's: a GET carrying a
// made-up bearer token, and a POST with a body. Redirected, either is a WARN,
// since the program keeps working and sends its secret or its data in the
// clear again at each request, where a refusal makes it fail and be fixed.
// It has no -expect key: Kula refuses them whatever its configuration, and
// they crossed the wire before any answer could protect them; a proxy that
// redirects every plain request is the operator's choice.
//
// A close, a reset or an answer that is not HTTP, such as a TLS alert, is
// the target's refusal; a request left unanswered within -timeout proves
// nothing and leaves the check an ERROR. The requests cross the wire in the
// clear, so they carry no -H header, no session and nothing secret.
func plainHTTPFinding(s *Scanner) Finding {
	probes := []plainProbe{
		{method: http.MethodGet, path: "/health"},
		{method: http.MethodGet, path: "/"},
		{method: http.MethodGet, path: "/health", credentialed: true},
		{method: http.MethodPost, path: "/health"},
	}
	var evidence, served, misdirected, unanswered, programs []string
	redirected := 0 // browser requests sent on to https:// on the same host
	for _, p := range probes {
		target := s.base.Path + p.path
		name := p.method + " " + target
		header := "Host: " + s.base.Host + "\r\n"
		body := ""
		if p.credentialed {
			name += " with a made-up Authorization header"
			header += "Authorization: Bearer " + randToken(32) + "\r\n"
		}
		if p.method == http.MethodPost {
			name += " with a body"
			body = "{}"
			header += "Content-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n"
		}
		a := s.plainExchange(p.method + " " + target + " HTTP/1.1\r\n" + header + "Connection: close\r\n\r\n" + body)
		switch {
		case a.lost != nil:
			unanswered = append(unanswered, name)
			evidence = append(evidence, fmt.Sprintf("%s: no answer (%v)", name, a.lost))
			continue
		case a.ended != nil || a.status < 100:
			// An answer that is not HTTP is quoted in the error, as long
			// as the target made its first line.
			how := "no reason given"
			if a.ended != nil {
				how = truncate(a.ended.Error(), 120)
			}
			evidence = append(evidence, fmt.Sprintf("%s: the connection ended without an HTTP answer (%s)", name, how))
			continue
		}
		line := truncate(a.line, 80)
		answer := name + ": " + line
		if a.location != "" {
			answer += fmt.Sprintf(", Location: %q", truncate(a.location, 200))
		}
		if a.status >= 200 && a.status < 300 {
			answer += fmt.Sprintf(", body %q", truncate(a.body, 40))
		}
		evidence = append(evidence, answer)

		redirect := a.status >= 300 && a.status < 400 && a.location != ""
		problem := ""
		if redirect {
			problem = s.plainRedirectProblem(a.location)
		}
		switch {
		case a.status >= 200 && a.status < 300:
			served = append(served, name+" was answered "+line)
		case !redirect:
			// Refused: any other answer serves nothing and sends the
			// browser nowhere.
		case problem != "":
			misdirected = append(misdirected, name+" was redirected to "+problem)
		case p.program():
			programs = append(programs, name)
		default:
			redirected++
		}
	}

	note := unreachedNote(unanswered)
	switch {
	case len(served) > 0:
		return finding("TLS-007", SevHigh, StatusFail,
			"the TLS port serves plain HTTP: "+strings.Join(append(served, misdirected...), "; ")+note+".").
			withEvidence("%s", strings.Join(evidence, "; ")).
			withRemediation("Serve nothing in the clear on the HTTPS port. Kula's own listener (web.tls) never does: it redirects plain HTTP to https:// on the same host, or refuses it with a 400 (web.tls.redirect_http: false); a proxy that terminates TLS on the port refuses it with a 400 by default (nginx, Caddy). Check what else answers on that port.")
	case len(misdirected) > 0:
		return finding("TLS-007", SevHigh, StatusFail,
			"plain HTTP sent to the TLS port is redirected where it should not be: "+strings.Join(misdirected, "; ")+note+".").
			withEvidence("%s", strings.Join(evidence, "; ")).
			withRemediation("Refuse plain HTTP on the HTTPS port with a 400, as nginx and Caddy do by default and Kula does with web.tls.redirect_http: false; or redirect only a GET or HEAD without credentials, and only to https:// on the host the request named, as Kula's own listener does (web.tls.redirect_http).")
	case len(programs) > 0:
		return finding("TLS-007", SevLow, StatusWarn,
			"a plain HTTP request that carries credentials or a body is redirected to HTTPS, not refused ("+strings.Join(programs, "; ")+
				"): a program that sends a secret or data in the clear keeps working, and sends it in the clear again at each request"+note+".").
			withEvidence("%s", strings.Join(evidence, "; ")).
			withRemediation("Refuse a plain HTTP request that carries credentials or a body with a 400, as Kula's own listener does: web.tls.redirect_http redirects only a GET or HEAD without an Authorization header, so that a program sending a secret in the clear fails and is fixed. Behind a proxy that redirects every plain request, refuse those that carry an Authorization header, or use a method other than GET and HEAD, first.")
	case len(unanswered) == len(probes):
		return finding("TLS-007", SevInfo, StatusError,
			unansweredDetail(unanswered, len(probes), "plain HTTP requests to the TLS port")+
				"; whether the port serves anything in the clear is not known.").
			withEvidence("%s", strings.Join(evidence, "; "))
	case len(unanswered) > 0:
		return finding("TLS-007", SevInfo, StatusError,
			unansweredDetail(unanswered, len(probes), "plain HTTP requests to the TLS port")+
				"; the others serve nothing in the clear, which says nothing of them.").
			withEvidence("%s", strings.Join(evidence, "; "))
	case redirected > 0:
		return finding("TLS-007", SevMedium, StatusPass,
			"the TLS port serves nothing in the clear: it redirects plain HTTP to https:// on the same host, and refuses a request that carries credentials or a body.").
			withEvidence("%s", strings.Join(evidence, "; "))
	default:
		return finding("TLS-007", SevMedium, StatusPass,
			"the TLS port serves nothing in the clear: it refuses plain HTTP.").
			withEvidence("%s", strings.Join(evidence, "; "))
	}
}

// HTTP/2 as TLS-008 and DOS-UNREAD speak it (RFC 9113): the client
// connection preface, followed by an empty SETTINGS frame, and what they read
// of the server's.
const (
	h2Magic   = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	h2Preface = h2Magic + "\x00\x00\x00\x04\x00\x00\x00\x00\x00"

	h2FrameHeaders   = 0x1
	h2FrameRSTStream = 0x3
	h2FrameSettings  = 0x4
	h2FrameGoAway    = 0x7
	h2FlagAck        = 0x1
	h2FlagEndStream  = 0x1
	h2FlagEndHeaders = 0x4
	// h2MaxConcurrentStreams is SETTINGS_MAX_CONCURRENT_STREAMS.
	h2MaxConcurrentStreams = 0x3
	// h2MaxFrame is the largest frame a client takes until it says
	// otherwise, which the preface does not.
	h2MaxFrame = 16384
)

// maxH2Streams is the most concurrent streams on one HTTP/2 connection
// TLS-008 passes. Kula allows 16 (http2MaxStreams in internal/web/tls.go),
// nginx 128 and Go's net/http 250 by default.
const maxH2Streams = 1000

// runHTTP2StreamsCheck is TLS-008: a server that speaks HTTP/2 bounds the
// requests one connection carries at once, with SETTINGS_MAX_CONCURRENT_STREAMS
// in the SETTINGS frame it begins the connection with. Without it a
// connection may carry any number at once, each holding the server's memory
// and a worker until it is done. Kula's own listener always says 16, so no
// bound, like one above maxH2Streams, is what a proxy in front does: a WARN,
// the heavier of the two, and no FAIL of a Kula that is correct behind it. A
// server that does not offer HTTP/2 has no streams to bound, a SKIP. The probe sends the preface
// and an empty SETTINGS frame, no request, so the Host name it would carry
// does not matter.
func runHTTP2StreamsCheck(s *Scanner) []Finding {
	if !s.https {
		return []Finding{finding("TLS-008", SevInfo, StatusSkip,
			"target is plain HTTP; HTTP/2 is offered behind TLS only.")}
	}
	settings, proto, err := s.http2Settings()
	if err != nil {
		return []Finding{finding("TLS-008", SevInfo, StatusError,
			"could not read the server's HTTP/2 settings: "+err.Error())}
	}
	if proto != "h2" {
		chose := "none"
		if proto != "" {
			chose = strconv.Quote(proto)
		}
		return []Finding{finding("TLS-008", SevInfo, StatusSkip,
			"the server does not offer HTTP/2, so it has no streams to bound.").
			withEvidence("ALPN offered h2 and http/1.1; the server chose %s", chose)}
	}
	streams, ok := settings[h2MaxConcurrentStreams]
	evidence := fmt.Sprintf("ALPN h2; SETTINGS_MAX_CONCURRENT_STREAMS %d", streams)
	const remediation = "Serve HTTPS from Kula's own listener (web.tls), which allows 16 requests at once on one HTTP/2 connection; or bound them on the proxy in front (nginx: http2_max_concurrent_streams, 128 by default)."
	switch {
	case !ok:
		return []Finding{finding("TLS-008", SevMedium, StatusWarn,
			"the server's HTTP/2 SETTINGS carry no SETTINGS_MAX_CONCURRENT_STREAMS: it announces no bound on the requests one connection carries at once, each holding memory and a worker until it is done.").
			withEvidence("ALPN h2; SETTINGS %s", h2SettingsText(settings)).
			withRemediation(remediation)}
	case streams > maxH2Streams:
		return []Finding{finding("TLS-008", SevLow, StatusWarn,
			fmt.Sprintf("the server allows %d requests at once on one HTTP/2 connection, far more than the 100 to 250 servers commonly allow.", streams)).
			withEvidence("%s", evidence).
			withRemediation(remediation)}
	default:
		return []Finding{finding("TLS-008", SevMedium, StatusPass,
			fmt.Sprintf("the server allows at most %d requests at once on one HTTP/2 connection.", streams)).
			withEvidence("%s", evidence)}
	}
}

// h2SettingsText lists HTTP/2 settings as "id=value", by identifier, or says
// there are none.
func h2SettingsText(settings map[uint16]uint32) string {
	if len(settings) == 0 {
		return "empty"
	}
	ids := make([]uint16, 0, len(settings))
	for id := range settings {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("0x%x=%d", id, settings[id]))
	}
	return strings.Join(parts, ", ")
}

// http2Settings opens an HTTP/2 connection as h2Open does, with an empty
// SETTINGS frame of its own, and closes it. It returns the server's settings
// by identifier, the protocol the server chose ("" for none), and err when
// the handshake or the exchange failed. -timeout bounds it, and an interrupt
// ends it.
func (s *Scanner) http2Settings() (map[uint16]uint32, string, error) {
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	conn, settings, proto, err := s.h2Open(ctx, h2Preface)
	if conn != nil {
		_ = conn.Close()
	}
	return settings, proto, err
}

// h2Open opens a TLS connection through dial that offers HTTP/2 by ALPN,
// verifying the certificate unless -insecure, as the modern handshake does.
// When the server chooses h2 it sends preface, the client preface and a
// SETTINGS frame, and reads the server's first frame, which HTTP/2 requires
// to be its SETTINGS. It returns the connection, for the caller to close,
// those settings by identifier and the protocol the server chose ("" for
// none); the connection is nil when the server chose another protocol or err
// says that the handshake or the exchange failed. ctx bounds all of it, and
// is the deadline of the connection returned.
func (s *Scanner) h2Open(ctx context.Context, preface string) (*tls.Conn, map[uint16]uint32, string, error) {
	raw, err := s.dial(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	cfg := s.tlsConfig().Clone()
	cfg.NextProtos = []string{"h2", "http/1.1"}
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, nil, "", fmt.Errorf("the TLS handshake failed: %w", err)
	}
	proto := conn.ConnectionState().NegotiatedProtocol
	if proto != "h2" {
		_ = conn.Close()
		return nil, nil, proto, nil
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)

	fail := func(err error) (*tls.Conn, map[uint16]uint32, string, error) {
		_ = conn.Close()
		return nil, nil, proto, err
	}
	if _, err := io.WriteString(conn, preface); err != nil {
		return fail(fmt.Errorf("sending the HTTP/2 preface failed: %w", err))
	}
	length, kind, flags, stream, err := readH2FrameHead(conn)
	switch {
	case err != nil:
		return fail(fmt.Errorf("the server sent no HTTP/2 frame within -timeout (%s): %w", s.timeout, err))
	case kind != h2FrameSettings || flags&h2FlagAck != 0 || stream != 0:
		return fail(fmt.Errorf("the server's first HTTP/2 frame is not its SETTINGS (type %d, flags 0x%02x, stream %d), which HTTP/2 requires", kind, flags, stream))
	case length%6 != 0 || length > h2MaxFrame:
		return fail(fmt.Errorf("the server's SETTINGS frame is %d bytes long, which is no list of settings", length))
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return fail(fmt.Errorf("reading the server's SETTINGS frame failed: %w", err))
	}
	settings := make(map[uint16]uint32, length/6)
	for i := 0; i < length; i += 6 {
		// A setting named twice takes its last value (RFC 9113, 6.5).
		settings[binary.BigEndian.Uint16(payload[i:])] = binary.BigEndian.Uint32(payload[i+2:])
	}
	return conn, settings, proto, nil
}

// readH2FrameHead reads the nine bytes an HTTP/2 frame begins with from r:
// the length of its payload, which follows, its type, its flags and its
// stream.
func readH2FrameHead(r io.Reader) (length int, kind, flags byte, stream uint32, err error) {
	var head [9]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, 0, 0, 0, err
	}
	return int(head[0])<<16 | int(head[1])<<8 | int(head[2]), head[3], head[4], binary.BigEndian.Uint32(head[5:]) & 0x7fffffff, nil
}

// appendHPACKString appends s to b as an HPACK string literal that is not
// Huffman-coded (RFC 7541, 5.2): its length, an integer with a prefix of 7
// bits, then its bytes.
func appendHPACKString(b []byte, s string) []byte {
	if n := len(s); n < 127 {
		b = append(b, byte(n))
	} else {
		b = append(b, 127)
		for n -= 127; n >= 128; n >>= 7 {
			b = append(b, byte(n&0x7f|0x80))
		}
		b = append(b, byte(n))
	}
	return append(b, s...)
}

// h2Get returns the header block of a GET for path of the target, with the
// -H headers, as HPACK that names entries of the static table and spells out
// the rest, so that it reads the same on every connection.
func (s *Scanner) h2Get(path string) []byte {
	block := []byte{0x82, 0x87, 0x04} // :method GET, :scheme https, :path
	block = appendHPACKString(block, s.base.Path+path)
	block = appendHPACKString(append(block, 0x01), s.base.Host) // :authority
	extra := http.Header{}
	s.addExtraHeaders(extra)
	for _, name := range slices.Sorted(maps.Keys(extra)) {
		lower := strings.ToLower(name)
		// HTTP/2 has no headers about the connection (RFC 9113, 8.2.2), and
		// -H takes no other of them (reservedHeader).
		if lower == "keep-alive" || lower == "proxy-connection" {
			continue
		}
		for _, value := range extra[name] {
			block = appendHPACKString(appendHPACKString(append(block, 0x00), lower), value)
		}
	}
	return block
}
