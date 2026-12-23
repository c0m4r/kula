package web

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Kula's own HTTPS listener (web.tls).
//
// Its protocol is fixed, not configured. TLS 1.3 is the only version: each of
// its cipher suites is an AEAD and every key exchange is ephemeral, so there
// is no CBC, RC4, 3DES, static RSA, renegotiation or compression to turn off,
// and no setting brings an older version back. A client that supports a
// post-quantum key exchange gets one. HTTP/2 is offered beside
// HTTP/1.1, which a WebSocket upgrade needs. The certificate is the
// operator's, or one Kula makes for itself (selfsigned.go), and a plain HTTP
// request to the port is redirected or refused (redirect.go).

// tlsKeyExchanges are the key exchanges the listener agrees to: the hybrids
// of ML-KEM with a curve, ML-KEM-1024 alone, which CNSA 2.0 names and Go's
// defaults leave out, and the curves alone for a client that has neither.
// Go picks among them in its own order: a post-quantum one whenever the
// client supports one, at the cost of a second round trip when it sent no
// share for it, and of those the one it sent a share for, a hybrid before
// ML-KEM-1024 alone. Named here, the set is not Go's default one and does not
// follow GODEBUG either: tlsmlkem=0 and tlssecpmlkem=0 take the hybrids out
// of Go's defaults only.
var tlsKeyExchanges = []tls.CurveID{
	tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024,
	tls.MLKEM1024,
	tls.X25519, tls.CurveP256, tls.CurveP384,
}

// http2MaxStreams bounds the requests one HTTP/2 connection has in progress.
// limitRequests counts them all, but one connection should not take every
// place its address has, and what net/http keeps of a stream until its last
// frame is sent is bounded by nothing else. The dashboard asks for a few dozen
// files when it opens and for little after that, and over HTTP/1.1 a browser
// has six requests in progress.
const http2MaxStreams = 16

// newTLSConfig returns the configuration of the HTTPS listener, which
// presents the certificate certs holds.
func newTLSConfig(certs *certStore) *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: slices.Clone(tlsKeyExchanges),
		NextProtos:       []string{"h2", "http/1.1"},
		GetCertificate:   certs.get,
	}
}

// maxPEMFile is the most a certificate or key file may hold. A chain is a
// few kilobytes; a path that names something endless must not be read whole.
const maxPEMFile = 1 << 20

// readPEMFile reads the file at path, which key names in an error. Only a
// regular file is opened: a FIFO would hold the open, and with it the look
// at the certificate, until somebody wrote to it.
func readPEMFile(key, path string) ([]byte, error) {
	// Looked at before it is opened: the sandbox grants a file to be read,
	// and refuses to open a directory in its place as "permission denied",
	// which sends its reader after the wrong thing. The look after the open
	// is the one that counts.
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %s is not a regular file", key, path)
	}
	// Without blocking, which only a FIFO's open would.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %s is not a regular file", key, path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPEMFile+1))
	if err != nil {
		return nil, fmt.Errorf("%s: reading %s: %w", key, path, err)
	}
	if len(data) > maxPEMFile {
		return nil, fmt.Errorf("%s: %s is larger than %d bytes, not a certificate file", key, path, maxPEMFile)
	}
	return data, nil
}

// loadCertificate reads the certificate chain and its key, and refuses a
// pair Kula must not present: one that does not parse or match, or a chain
// with a weak certificate in it. Validity dates are not judged here: a
// certificate out of them is still presented, with a warning, as a clock that
// is wrong at boot must not keep Kula from starting.
func loadCertificate(certPath, keyPath string) (*tls.Certificate, error) {
	certPEM, err := readPEMFile("web.tls.cert", certPath)
	if err != nil {
		return nil, err
	}
	keyPEM, err := readPEMFile("web.tls.key", keyPath)
	if err != nil {
		return nil, err
	}
	if passphraseProtected(keyPEM) {
		return nil, fmt.Errorf("web.tls.key %s is protected by a passphrase, which Kula has no way to ask for: store the key without one (openssl pkey -in <key> -out <new key>)", keyPath)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("web.tls.cert %s with web.tls.key %s: %w", certPath, keyPath, err)
	}
	chain, err := chainOf(&cert)
	if err != nil {
		return nil, fmt.Errorf("web.tls.cert %s: a certificate after the first: %w", certPath, err)
	}
	if weak := weakChain(chain); weak != "" {
		return nil, fmt.Errorf("web.tls.cert %s: %s", certPath, weak)
	}
	return &cert, nil
}

// passphraseProtected reports whether keyPEM holds an encrypted private key:
// in PKCS #8's form, or in the older one, which says so in the headers of
// its PEM block. crypto/tls reads neither, and says of both only that the
// key does not parse, with the ASN.1 it stopped at.
func passphraseProtected(keyPEM []byte) bool {
	for {
		var block *pem.Block
		if block, keyPEM = pem.Decode(keyPEM); block == nil {
			return false
		}
		if block.Type == "ENCRYPTED PRIVATE KEY" || strings.Contains(block.Headers["Proc-Type"], "ENCRYPTED") {
			return true
		}
	}
}

// chainOf parses the certificates of a pair, the server's first.
func chainOf(cert *tls.Certificate) ([]*x509.Certificate, error) {
	chain := []*x509.Certificate{cert.Leaf}
	for _, der := range cert.Certificate[1:] {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		chain = append(chain, c)
	}
	return chain, nil
}

// weakChain says why chain is too weak to present, or returns "". The first
// certificate is the server's. A self-signed root sent along is not judged:
// clients trust their own copy of it, not this one.
func weakChain(chain []*x509.Certificate) string {
	for i, cert := range chain {
		if i > 0 && bytes.Equal(cert.RawIssuer, cert.RawSubject) {
			continue
		}
		which := "the certificate"
		if i > 0 {
			which = fmt.Sprintf("the intermediate %q", cert.Subject.CommonName)
		}
		switch key := cert.PublicKey.(type) {
		case *rsa.PublicKey:
			if key.N.BitLen() < 2048 {
				return fmt.Sprintf("%s has a %d-bit RSA key; 2048 bits is the least Kula presents", which, key.N.BitLen())
			}
		case *ecdsa.PublicKey:
			// The curves TLS 1.3 signs with.
			if c := key.Curve; c != elliptic.P256() && c != elliptic.P384() && c != elliptic.P521() {
				return fmt.Sprintf("%s has an ECDSA key on %s, a curve TLS 1.3 does not sign with (use P-256 or P-384)", which, c.Params().Name)
			}
		}
		switch cert.SignatureAlgorithm {
		case x509.MD2WithRSA, x509.MD5WithRSA, x509.SHA1WithRSA, x509.DSAWithSHA1, x509.ECDSAWithSHA1:
			return fmt.Sprintf("%s is signed with %s; SHA-256 is the least Kula presents", which, cert.SignatureAlgorithm)
		}
	}
	return ""
}

// browserRefusal names what in chain a browser does not accept, or returns "".
// None of it is weak, and tools connect, so Kula presents the chain. It says
// so in the log, because the browser does not: Chrome and the browsers built
// on it sign a handshake with an RSA, P-256 or P-384 key only, and end one
// with a P-521 or Ed25519 key as ERR_SSL_VERSION_OR_CIPHER_MISMATCH, as if
// the protocol were at fault. Firefox takes a P-521 key and not an Ed25519
// one, and neither verifies a certificate that is signed with Ed25519. A
// P-521 key that signs from further up the chain is accepted by both.
//
// The post-quantum ML-DSA is the other way round: Chrome accepts the key and
// the signature, from a CA it was told to trust, and Firefox neither. So was
// it with Chromium 159 and Firefox 162; a later release that accepts more
// makes a line here wrong, not dangerous.
//
// As in weakChain, a self-signed root sent along is not judged. kula-scan's
// TLS-003 warns of the same chains (browserRefusals in checks_tls.go); change
// them together.
func browserRefusal(chain []*x509.Certificate) string {
	for i, cert := range chain {
		if i > 0 && bytes.Equal(cert.RawIssuer, cert.RawSubject) {
			continue
		}
		which := "the certificate"
		if i > 0 {
			which = fmt.Sprintf("the intermediate %q", cert.Subject.CommonName)
		}
		if i == 0 {
			// The key that signs the handshake.
			switch key := cert.PublicKey.(type) {
			case *ecdsa.PublicKey:
				if key.Curve == elliptic.P521() {
					return which + " has an ECDSA P-521 key, which Chrome and the browsers built on it do not accept (ERR_SSL_VERSION_OR_CIPHER_MISMATCH); " + toolsConnect
				}
			case ed25519.PublicKey:
				return which + " has an Ed25519 key, which Chrome (ERR_SSL_VERSION_OR_CIPHER_MISMATCH) and Firefox do not accept; " + toolsConnect
			}
			if name := mldsaKey(cert); name != "" {
				return which + " has an " + name + " key, a post-quantum one, which Firefox does not accept yet; " + mldsaClients
			}
		}
		if cert.SignatureAlgorithm == x509.PureEd25519 {
			return which + " is signed with Ed25519, which Chrome (ERR_CERT_INVALID) and Firefox do not verify; " + toolsConnect
		}
		if name := mldsaSignature(cert); name != "" {
			return which + " is signed with " + name + ", a post-quantum signature, which Firefox does not verify yet; " + mldsaClients
		}
	}
	return ""
}

// Who does connect, for the chains browserRefusal names.
const (
	toolsConnect = "tools such as curl and Prometheus connect all the same"
	mldsaClients = "Chrome does, and so does a tool whose TLS library knows ML-DSA"
)

// browserAdvice ends the warning about a chain browserRefusal names.
const browserAdvice = "Every browser accepts an RSA, P-256 or P-384 key in a chain signed with RSA or ECDSA."

// tlsFeature is the TLS Feature extension (RFC 7633), and mustStaple the one
// feature in use: a stapled OCSP answer, without which Firefox refuses the
// certificate.
var tlsFeature = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 1, 24}

const mustStaple = 5

// useRefusals names what clients refuse in the use the server's certificate
// is for, or in who issued it, each to follow "the TLS certificate". Kula
// presents the chain all the same: a client may be told to accept it. The codes
// are those of Chromium 159 and Firefox 162. `kula-cert.sh check` (judge_use,
// judge_issuer) and kula-scan's TLS-003 (useRefusals in checks_tls.go) warn of
// the same; change them together.
func useRefusals(chain []*x509.Certificate) []string {
	leaf := chain[0]
	var refused []string
	if len(leaf.DNSNames) == 0 && len(leaf.IPAddresses) == 0 {
		refused = append(refused, "names no host in subjectAltName, and browsers ignore the common name")
	}
	if len(leaf.ExtKeyUsage)+len(leaf.UnknownExtKeyUsage) > 0 && !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		refused = append(refused, "is not one for a server, and clients refuse it: extendedKeyUsage has no serverAuth")
	}
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		refused = append(refused, "does not let its key sign, as TLS 1.3 has it do, and Chrome refuses it (ERR_SSL_KEY_USAGE_INCOMPATIBLE): keyUsage has no digitalSignature")
	}
	for _, ext := range leaf.Extensions {
		var features []int
		if !ext.Id.Equal(tlsFeature) {
			continue
		}
		if _, err := asn1.Unmarshal(ext.Value, &features); err == nil && slices.Contains(features, mustStaple) {
			refused = append(refused, "demands a stapled OCSP answer (must-staple), which Kula does not send, and Firefox refuses it (MOZILLA_PKIX_ERROR_REQUIRED_TLS_FEATURE_MISSING)")
		}
	}
	if leaf.IsCA {
		refused = append(refused, "is a CA's: a device that is told to trust it believes every certificate its key signs, for any site, and Firefox refuses it (MOZILLA_PKIX_ERROR_CA_CERT_USED_AS_END_ENTITY). Make one that is not (CA:FALSE), as scripts/kula-cert.sh does")
	}
	if why := issuerMissing(chain); why != "" {
		refused = append(refused, why)
	}
	return refused
}

// issuerMissing says that chain does not hold the certificate that issued the
// server's, or returns "". One sent alone may well come from a root, which is
// not to be sent: only one that says where its issuer is found, as those of
// public CAs do, is told of.
func issuerMissing(chain []*x509.Certificate) string {
	leaf := chain[0]
	if bytes.Equal(leaf.RawIssuer, leaf.RawSubject) {
		return ""
	}
	for _, cert := range chain[1:] {
		if bytes.Equal(leaf.RawIssuer, cert.RawSubject) && leaf.CheckSignatureFrom(cert) == nil {
			return ""
		}
	}
	switch {
	case len(chain) > 1:
		return fmt.Sprintf("is followed by others, none of which issued it: a client that does not have %q refuses it. Put that one after it in web.tls.cert", leaf.Issuer)
	case len(leaf.IssuingCertificateURL) > 0:
		return fmt.Sprintf("is sent alone: a client that does not have %q, which issued it, refuses it. Unless that is a root your devices trust, put it after the certificate in web.tls.cert, as in a CA's fullchain.pem (it is at %q)", leaf.Issuer, leaf.IssuingCertificateURL[0])
	}
	return ""
}

// describeCertificate names a certificate for the log: what it is for, its
// key, who issued it and when it expires.
func describeCertificate(leaf *x509.Certificate) string {
	names := slices.Clone(leaf.DNSNames)
	for _, ip := range leaf.IPAddresses {
		names = append(names, ip.String())
	}
	if len(names) == 0 {
		names = []string{fmt.Sprintf("%q", leaf.Subject.CommonName)}
	}
	var key string
	switch k := leaf.PublicKey.(type) {
	case *rsa.PublicKey:
		key = fmt.Sprintf("%d-bit RSA", k.N.BitLen())
	case *ecdsa.PublicKey:
		key = "ECDSA " + k.Curve.Params().Name
	default:
		if key = mldsaKey(leaf); key == "" {
			key = leaf.PublicKeyAlgorithm.String()
		}
	}
	issuer := fmt.Sprintf("issued by %q", leaf.Issuer.CommonName)
	if bytes.Equal(leaf.RawIssuer, leaf.RawSubject) {
		issuer = "self-signed"
	}
	return fmt.Sprintf("for %s, %s key, %s, valid until %s",
		strings.Join(names, ", "), key, issuer, leaf.NotAfter.Format("2006-01-02"))
}

// validityWarning says what is wrong with a certificate's dates at now, or
// returns "".
func validityWarning(leaf *x509.Certificate, now time.Time) string {
	const day = "2006-01-02"
	switch {
	case now.After(leaf.NotAfter):
		return "it expired on " + leaf.NotAfter.Format(day)
	case now.Before(leaf.NotBefore):
		return "it is not valid until " + leaf.NotBefore.Format(day)
	}
	return ""
}

// endsSoon reports whether leaf should have been renewed by now: a fifth of
// its lifetime is left, and 14 days at most. In days alone, a certificate
// made for six would be late from its first. `kula-cert.sh check` and
// kula-scan's TLS-003 go by the same rule.
func endsSoon(leaf *x509.Certificate, now time.Time) bool {
	left := leaf.NotAfter.Sub(now)
	return left < 14*24*time.Hour && left < leaf.NotAfter.Sub(leaf.NotBefore)/5
}

// dateWarning says what a log line about leaf adds for its dates at now: that
// it is outside them, or about to be. It returns "" when neither is so.
func dateWarning(leaf *x509.Certificate, now time.Time) string {
	if invalid := validityWarning(leaf, now); invalid != "" {
		return "is not valid now: " + invalid + ". Clients will refuse it."
	}
	if endsSoon(leaf, now) {
		return "ends on " + leaf.NotAfter.Format("2006-01-02") + ". Unless it is renewed, clients will refuse it from then on."
	}
	return ""
}

// fileStamp is what tells a replaced or rewritten file from the one seen
// before, without reading it.
type fileStamp struct {
	info os.FileInfo
	// ctime changes with the file's mode and owner too, so a key made
	// readable after a failed load is noticed.
	ctime syscall.Timespec
	err   string
}

func stampOf(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{err: err.Error()}
	}
	st := fileStamp{info: info}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		st.ctime = sys.Ctim
	}
	return st
}

func (a fileStamp) same(b fileStamp) bool {
	if a.info == nil || b.info == nil {
		return a.info == nil && b.info == nil && a.err == b.err
	}
	return os.SameFile(a.info, b.info) && a.info.Size() == b.info.Size() &&
		a.info.ModTime().Equal(b.info.ModTime()) && a.ctime == b.ctime
}

// certCheckInterval is the least time between two looks at the certificate
// files: how long a renewed certificate may wait to be presented. A variable
// so that tests need not wait for it.
var certCheckInterval = 10 * time.Second

// certStore holds the certificate the listener presents and replaces it when
// its files change, so a renewal needs no restart.
//
// A handshake looks at the files, at most once in every interval, and so does
// the server's housekeeping (check), for when nobody connects. A pair that
// cannot be loaded (a certificate and a key replaced one after the other do
// not match in between) leaves the certificate in use where it is, is logged
// once, and is tried again at each look until it loads.
type certStore struct {
	certPath, keyPath string
	every             time.Duration

	cert atomic.Pointer[tls.Certificate]

	// own makes the certificate when it is Kula's self-signed one, and nil
	// when the files are the operator's.
	own *selfSigned

	mu         sync.Mutex // one look at a time; guards the fields below
	looked     time.Time
	latest     time.Time // the latest the host's clock has read at a look
	certFile   fileStamp // the files as they were before the last load
	keyFile    fileStamp
	failure    string // why the last load failed, "" when it did not
	ownFailure string // why the self-signed certificate was not replaced
	dates      string // the last dateWarning, "" when there was nothing to say
}

// newCertStore loads the pair, or returns why Kula cannot serve HTTPS.
func newCertStore(certPath, keyPath string) (*certStore, error) {
	c := &certStore{certPath: certPath, keyPath: keyPath, every: certCheckInterval}
	// Stamped before the files are read: one replaced during the load then
	// differs from its stamp, and is loaded again at the next look.
	c.certFile, c.keyFile = stampOf(certPath), stampOf(keyPath)
	cert, err := loadCertificate(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	c.cert.Store(cert)
	c.looked = time.Now()
	c.latest = c.looked.Round(0)
	return c, nil
}

// get is the listener's tls.Config.GetCertificate.
func (c *certStore) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.refresh(time.Now())
	return c.cert.Load(), nil
}

// leaf returns the server certificate now presented.
func (c *certStore) leaf() *x509.Certificate {
	return c.cert.Load().Leaf
}

// chain returns the certificates now presented, the server's first.
func (c *certStore) chain() []*x509.Certificate {
	// They parsed when the pair was loaded.
	chain, _ := chainOf(c.cert.Load())
	return chain
}

// check looks at the files as a handshake does, and then at the dates of the
// certificate in use: it can end while Kula runs, and clients that refuse it
// tell their user, not Kula.
func (c *certStore) check(now time.Time) {
	c.refresh(now)
	c.mu.Lock()
	defer c.mu.Unlock()
	if warning := c.newDateWarning(now); warning != "" {
		log.Printf("Security Warning: the TLS certificate %s", warning)
	}
}

// warnings returns a log line for each thing that clients do not accept in the
// certificate in use, which the lines call by name, and one for a key that
// every user of the host can read.
func (c *certStore) warnings(name string) []string {
	var lines []string
	chain := c.chain()
	for _, refusal := range useRefusals(chain) {
		lines = append(lines, fmt.Sprintf("Warning: %s %s.", name, refusal))
	}
	if refusal := browserRefusal(chain); refusal != "" {
		lines = append(lines, fmt.Sprintf("Warning: not every browser opens the dashboard with %s: %s. %s", name, refusal, browserAdvice))
	}
	if info, err := os.Stat(c.keyPath); err == nil && info.Mode().Perm()&0o004 != 0 {
		lines = append(lines, fmt.Sprintf("Security Warning: the mode of web.tls.key %s lets every user of this host read the key: chmod o= %s", c.keyPath, c.keyPath))
	}
	return lines
}

// newDateWarning returns the dateWarning of the certificate in use, or "" when
// it is the one returned last: each is logged once. The caller holds mu, or is
// Listen, before anything is served.
func (c *certStore) newDateWarning(now time.Time) string {
	warning := dateWarning(c.leaf(), now)
	if warning == c.dates {
		return ""
	}
	c.dates = warning
	return warning
}

// refresh loads the pair again when its files changed since the last load,
// or when that load failed. A handshake that arrives during another's look
// does not wait for it: it presents the certificate in use.
func (c *certStore) refresh(now time.Time) {
	if !c.mu.TryLock() {
		return
	}
	defer c.mu.Unlock()
	if since := now.Sub(c.looked); since >= 0 && since < c.every {
		return
	}
	c.looked = now

	// Kula's own certificate is replaced by a new one in the same files,
	// which the look that follows loads.
	if why := c.ownOutdated(now); why != "" {
		err := c.own.make(now)
		switch {
		case err == nil:
			c.ownFailure = ""
			log.Printf("Made a self-signed TLS certificate: %s", why)
		case err.Error() != c.ownFailure:
			c.ownFailure = err.Error()
			log.Printf("Warning: the self-signed TLS certificate could not be replaced (%s): %v", why, err)
		}
	}
	// The wall clock, without the monotonic reading two times of this
	// process are compared by otherwise.
	if wall := now.Round(0); wall.After(c.latest) {
		c.latest = wall
	}

	certFile, keyFile := stampOf(c.certPath), stampOf(c.keyPath)
	if c.failure == "" && certFile.same(c.certFile) && keyFile.same(c.keyFile) {
		return
	}
	c.certFile, c.keyFile = certFile, keyFile

	cert, err := loadCertificate(c.certPath, c.keyPath)
	if err != nil {
		if msg := err.Error(); msg != c.failure {
			c.failure = msg
			log.Printf("Warning: TLS certificate not reloaded, the one loaded before stays in use: %v", err)
		}
		return
	}
	recovered := c.failure != ""
	c.failure = ""
	unchanged := slices.EqualFunc(c.cert.Load().Certificate, cert.Certificate, bytes.Equal)
	c.cert.Store(cert)
	if unchanged && !recovered {
		// The same chain again, its files touched: nothing new to say.
		return
	}
	log.Printf("TLS certificate reloaded: %s", describeCertificate(cert.Leaf))
	if c.own != nil {
		log.Printf("Security Note: Kula made a new self-signed certificate, which browsers warn about again: its SHA-256 fingerprint is %s", fingerprint(cert.Leaf))
	}
	c.dates = "" // of the certificate before
	if warning := c.newDateWarning(now); warning != "" {
		log.Printf("Warning: the reloaded TLS certificate %s", warning)
	}
	for _, line := range c.warnings("the reloaded TLS certificate") {
		log.Print(line)
	}
}

// ownOutdated says why the certificate Kula made for itself is replaced at
// now, while Kula runs, or returns "". It is replaced before it ends. It is
// also replaced when the host's clock was set back to before it begins: a
// clock that was ahead when the certificate was made, at a first start or
// at a renewal, and was synchronised since. Every client would refuse it
// until its start came round.
//
// Only a clock this process saw at or past that start counts. A
// certificate that is not valid yet when Kula finds it is kept (see
// selfSigned.ensure).
func (c *certStore) ownOutdated(now time.Time) string {
	if c.own == nil {
		return ""
	}
	const day = "2006-01-02"
	leaf := c.leaf()
	switch {
	case now.After(leaf.NotAfter.Add(-selfSignedRenewBefore)):
		return "the one kept ends on " + leaf.NotAfter.Format(day)
	case now.Before(leaf.NotBefore) && !c.latest.Before(leaf.NotBefore):
		return "this host's clock was set back, and the one kept is not valid until " + leaf.NotBefore.Format(day)
	}
	return ""
}

// tlsListeners wraps each TCP listener so that it speaks TLS only. With
// split, a connection that does not begin a TLS handshake is not refused by
// the handshake but set aside, on the listener returned in plain, for the
// server that redirects it.
func tlsListeners(listeners []net.Listener, cfg *tls.Config, split bool) (wrapped, plain []net.Listener) {
	for _, ln := range listeners {
		if split {
			sides := newSplitListener(ln)
			plain = append(plain, plainListener{sides})
			ln = sides
		}
		wrapped = append(wrapped, tls.NewListener(ln, cfg))
	}
	return wrapped, plain
}

// handshakeErrorPrefix starts each line net/http logs for a TLS handshake
// that did not complete.
const handshakeErrorPrefix = "http: TLS handshake error"

// prefaceErrorPrefix starts each line net/http logs for a connection that
// agreed on HTTP/2 in its handshake and then sent something else, which the
// line quotes.
const prefaceErrorPrefix = "http2: server: error reading preface"

// serverErrorLog is the http.Server's error log behind the HTTPS listener.
// Anyone who reaches the port can fail a handshake, and every scanner that
// offers TLS 1.2 or plain HTTP does; anyone can open a connection for HTTP/2
// and not speak it. Those lines, of a client that has sent no request yet,
// are logged at the debug level only, and everything else as before.
type serverErrorLog struct {
	clients bool // log what a client alone did wrong, too
}

func (l serverErrorLog) Write(line []byte) (int, error) {
	client := bytes.HasPrefix(line, []byte(handshakeErrorPrefix)) || bytes.HasPrefix(line, []byte(prefaceErrorPrefix))
	if l.clients || !client {
		log.Print(string(bytes.TrimRight(line, "\n")))
	}
	return len(line), nil
}
