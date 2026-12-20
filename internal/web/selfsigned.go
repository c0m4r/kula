package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The certificate Kula makes for itself when web.tls names none.
//
// It encrypts, and proves nothing by itself: no browser trusts it, and each
// warns until its user accepts it. What a user can check is its fingerprint,
// which Kula logs at every start, so the certificate is kept, in the storage
// directory, for as long as it can be: a new one would bring the warning
// back. It is not a CA certificate, so a device that is told to trust it
// trusts this one server and nothing its key could sign.
//
// It says nothing about the host. Anyone who reaches the port reads the
// certificate, before any login, so it carries no host name and no address:
// the same two names on every machine. A program that verifies it asks for
// one of them (curl --resolve, a tls_config server_name), or reaches Kula as
// localhost.

const (
	// selfSignedValidity is how long a certificate Kula makes is valid: long
	// enough that the warning seldom returns, and within the 825 days Apple's
	// platforms allow a certificate their user chose to trust.
	selfSignedValidity = 2 * 365 * 24 * time.Hour
	// selfSignedRenewBefore is how long before it expires Kula replaces it.
	selfSignedRenewBefore = 30 * 24 * time.Hour
)

// selfSignedNames are the names a certificate Kula makes carries, and all it
// carries: the first is its subject. Neither tells one host from another.
var selfSignedNames = []string{"kula.local", "localhost"}

// selfSignedCurve is the curve of the key Kula makes: P-384, which every TLS
// 1.3 client signs with, and the one CNSA asks for where ML-DSA is not yet an
// option, as in a certificate browsers must read.
func selfSignedCurve() elliptic.Curve { return elliptic.P384() }

// selfSigned makes, keeps and replaces the self-signed certificate.
type selfSigned struct {
	certPath, keyPath string
}

// newSelfSigned returns the maker of the certificate kept under storageDir.
func newSelfSigned(storageDir string) *selfSigned {
	dir := filepath.Join(storageDir, "tls")
	return &selfSigned{
		certPath: filepath.Join(dir, "cert.pem"),
		keyPath:  filepath.Join(dir, "key.pem"),
	}
}

// ensure leaves at certPath and keyPath a certificate to present at now, and
// says why it made one, or returns "" when it kept the one there. It makes
// one when there is none, when the one there cannot be used or is within
// selfSignedRenewBefore of its end, and when it names anything but
// selfSignedNames, as one made by a build that named the host did. Nothing
// about the host or its configuration is a reason for a new one.
//
// Nor is a certificate that is not valid yet. Either the clock was ahead
// when it was made, or the clock is behind now, as that of a host without a
// battery is at boot until it is synchronised, and a start cannot tell which:
// a new certificate at each such boot would change the fingerprint each
// time. Start warns, and says how to have a new one made. While Kula runs it
// does see the clock set back (certStore.ownOutdated).
func (s *selfSigned) ensure(now time.Time) (made string, err error) {
	cert, err := loadCertificate(s.certPath, s.keyPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		made = "there was none"
	case err != nil:
		made = fmt.Sprintf("the one kept cannot be used (%v)", err)
	case now.After(cert.Leaf.NotAfter.Add(-selfSignedRenewBefore)):
		made = "the one kept ends on " + cert.Leaf.NotAfter.Format("2006-01-02")
	case !namesNoHost(cert.Leaf):
		made = "the one kept names more than " + strings.Join(selfSignedNames, " and ")
	}
	if made == "" {
		return "", nil
	}
	return made, s.make(now)
}

// namesNoHost reports whether leaf names selfSignedNames and nothing else.
func namesNoHost(leaf *x509.Certificate) bool {
	return leaf.Subject.CommonName == selfSignedNames[0] && slices.Equal(leaf.DNSNames, selfSignedNames) &&
		len(leaf.IPAddresses) == 0 && len(leaf.EmailAddresses) == 0 && len(leaf.URIs) == 0
}

// make writes a new key and its certificate, valid from now. The files are
// renamed into place, the key last: a reader between the two finds a pair
// that does not match, which the certificate store waits out.
func (s *selfSigned) make(now time.Time) error {
	key, err := ecdsa.GenerateKey(selfSignedCurve(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: selfSignedNames[0], Organization: []string{"Kula self-signed"}},
		// An hour back, for clients whose clock is behind this one.
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(selfSignedValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, // and not a CA: its key signs for this server alone
		DNSNames:              slices.Clone(selfSignedNames),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.certPath), 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(s.certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return err
	}
	return writeFileAtomic(s.keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
}

// writeFileAtomic writes data to a new file with mode and renames it to
// path, so that path never holds half of it. The file is on disk before it
// is renamed, and the rename after: a power cut must not leave an empty
// certificate, which the next start would replace with one of another
// fingerprint.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".new"
	// Removed first: opening a file left from a write that failed would keep
	// its mode.
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// The rename is in the directory: not every file system can sync one,
	// and the file itself is safe either way.
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

// fingerprint returns the SHA-256 fingerprint of a certificate as browsers
// and openssl show it: pairs of hex digits with colons between.
func fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	hexed := strings.ToUpper(hex.EncodeToString(sum[:]))
	var b strings.Builder
	for i := 0; i < len(hexed); i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(hexed[i : i+2])
	}
	return b.String()
}
