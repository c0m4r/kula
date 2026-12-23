package web

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"maps"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// certScript runs scripts/kula-cert.sh, the helper that makes keys,
// certificates, requests and a CA for web.tls with openssl. It returns what
// the script printed, the two streams apart, and its exit status. The test
// is skipped where the script cannot run: without bash or openssl, or in a
// tree that does not ship it.
//
// The script finds no command but those it says it needs (certScriptTools):
// one it runs without looking for it first fails every test here.
func certScript(t *testing.T, env []string, args ...string) (stdout, stderr string, status int) {
	t.Helper()
	return certScriptWith(t, certScriptTools(t), env, args...)
}

// certScriptTools returns the commands the script looks for before it starts,
// as it names them where none but cat is installed.
func certScriptTools(t *testing.T) []string {
	t.Helper()
	_, stderr, status := certScriptWith(t, []string{"cat"}, nil, "check")
	_, missing, found := strings.Cut(strings.TrimSpace(stderr), "not in PATH: ")
	if status != 1 || !found {
		t.Fatalf("without its commands the script exits with %d: %s", status, stderr)
	}
	return append(strings.Split(missing, ", "), "cat")
}

// certScriptWith runs the script as certScript does, with tools the only
// commands there are.
func certScriptWith(t *testing.T, tools, env []string, args ...string) (stdout, stderr string, status int) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "kula-cert.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skipf("no helper script: %v", err)
	}
	bin := t.TempDir()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	for _, tool := range tools {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s is not installed", tool)
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append(os.Environ(), env...), "PATH="+bin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		status = exit.ExitCode()
	case err != nil:
		t.Fatalf("kula-cert.sh %s: %v", strings.Join(args, " "), err)
	}
	return out.String(), errOut.String(), status
}

// certScriptCannot is the script's exit status when the installed openssl
// cannot make what was asked for: an ML-DSA key before OpenSSL 3.5.
const certScriptCannot = 3

// scriptPair loads the pair the script wrote in dir as Kula does at startup.
func scriptPair(t *testing.T, dir string) []*x509.Certificate {
	t.Helper()
	cert, err := loadCertificate(filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem"))
	if err != nil {
		t.Fatalf("Kula refuses what the script made: %v", err)
	}
	chain, err := chainOf(cert)
	if err != nil {
		t.Fatal(err)
	}
	return chain
}

// serverCertificateOnly fails unless leaf is what the guide asks of a
// server's certificate: the names in subjectAltName, not a CA, for a TLS
// server only, for 825 days at most.
func serverCertificateOnly(t *testing.T, leaf *x509.Certificate, name string, ips ...string) {
	t.Helper()
	if !slices.Equal(leaf.DNSNames, []string{name}) {
		t.Errorf("DNS names %q, want [%s]", leaf.DNSNames, name)
	}
	var got []string
	for _, ip := range leaf.IPAddresses {
		got = append(got, ip.String())
	}
	if !slices.Equal(got, ips) {
		t.Errorf("IP addresses %q, want %q", got, ips)
	}
	if leaf.IsCA || !leaf.BasicConstraintsValid {
		t.Errorf("basicConstraints: CA %t, valid %t, want a certificate that is not a CA", leaf.IsCA, leaf.BasicConstraintsValid)
	}
	if leaf.KeyUsage != x509.KeyUsageDigitalSignature {
		t.Errorf("key usage %b, want digitalSignature alone", leaf.KeyUsage)
	}
	if !slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
		t.Errorf("extended key usage %v, want serverAuth alone", leaf.ExtKeyUsage)
	}
	if valid := leaf.NotAfter.Sub(leaf.NotBefore); valid > 825*24*time.Hour {
		t.Errorf("valid for %s, over 825 days", valid)
	}
}

// warnsLikeKula fails unless the script warned of the chain exactly when
// Kula's log does (browserRefusal): the script, the guide and Kula name the
// same key types.
func warnsLikeKula(t *testing.T, chain []*x509.Certificate, what, output string) {
	t.Helper()
	refusal := browserRefusal(chain)
	if warned := strings.Contains(output, "Warning: "); warned != (refusal != "") {
		t.Errorf("%s warned: %t, and Kula's own warning is %q:\n%s", what, warned, refusal, output)
	}
}

// TestCertScriptMakesWhatKulaPresents: for every key type the helper script
// offers, its self-signed certificate is one Kula loads, with the names
// asked for and the limits of a server's certificate, its key readable by
// its owner alone, and the script warns of the same types as Kula.
func TestCertScriptMakesWhatKulaPresents(t *testing.T) {
	types := []string{"p256", "p384", "p521", "rsa2048", "rsa3072", "rsa4096", "ed25519", "mldsa44", "mldsa65", "mldsa87"}

	// Every type its own listing names is one of those tried here.
	listing, _, status := certScript(t, nil, "types")
	if status != 0 {
		t.Fatalf("types: exit %d", status)
	}
	table, _, _ := strings.Cut(listing, "\n\n")
	rows := strings.Split(table, "\n")[1:]
	if len(rows) < 6 {
		t.Fatalf("types lists %d key types:\n%s", len(rows), listing)
	}
	for _, row := range rows {
		if name, _, _ := strings.Cut(row, " "); name != "" && !slices.Contains(types, name) {
			t.Errorf("the script lists the key type %q, which this test does not try", name)
		}
	}

	for _, keyType := range types {
		t.Run(keyType, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "pair")
			stdout, stderr, status := certScript(t, nil, "selfsigned", "-t", keyType,
				"-n", "kula.lan", "-n", "192.0.2.10", "-n", "[fd00::10]", "-o", dir)
			if status == certScriptCannot {
				t.Skipf("this openssl makes no such key: %s", strings.TrimSpace(stderr))
			}
			if status != 0 {
				t.Fatalf("exit %d:\n%s%s", status, stdout, stderr)
			}
			chain := scriptPair(t, dir)
			serverCertificateOnly(t, chain[0], "kula.lan", "192.0.2.10", "fd00::10")
			warnsLikeKula(t, chain, "selfsigned", stderr)
			if info, err := os.Stat(filepath.Join(dir, "privkey.pem")); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("the key's mode is %v (%v), want 0600", info.Mode().Perm(), err)
			}

			stdout, stderr, status = certScript(t, nil, "check", dir)
			if status != 0 || !strings.Contains(stdout, "Kula serves this pair") {
				t.Errorf("check: exit %d:\n%s%s", status, stdout, stderr)
			}
			warnsLikeKula(t, chain, "check", stdout)

			// A second run replaces nothing unless told to.
			if _, stderr, status := certScript(t, nil, "selfsigned", "-n", "other.lan", "-o", dir); status != 1 || !strings.Contains(stderr, "exists") {
				t.Errorf("a second run over the pair: exit %d: %s", status, stderr)
			}
			if again := scriptPair(t, dir); !again[0].Equal(chain[0]) {
				t.Error("a refused run replaced the certificate")
			}
		})
	}
}

// TestCertScriptCASignsWhatClientsAccept: a CA made by the helper script is
// limited as the guide says, its key protected by the passphrase, and the
// certificates it signs, in one step or from a request made elsewhere, are
// ones Kula loads and a client that trusts the CA accepts. A request decides
// nothing but its key and subject: one that asks to be a CA gets a server's
// certificate, and a name the CA is not believed for is not signed.
func TestCertScriptCASignsWhatClientsAccept(t *testing.T) {
	for _, caType := range []string{"p384", "p521", "rsa3072", "ed25519", "mldsa65"} {
		t.Run(caType, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			caDir := filepath.Join(root, "ca")
			env := []string{"KULA_CA_PASSPHRASE=a passphrase of the test's"}

			stdout, stderr, status := certScript(t, env, "ca", "-t", caType, "-o", caDir,
				"--permit", "lan", "--permit", "192.0.2.0/24", "--permit", "fd00::/8")
			if status == certScriptCannot {
				t.Skipf("this openssl makes no such key: %s", strings.TrimSpace(stderr))
			}
			if status != 0 {
				t.Fatalf("ca: exit %d:\n%s%s", status, stdout, stderr)
			}
			caPEM, err := os.ReadFile(filepath.Join(caDir, "kula-ca.pem"))
			if err != nil {
				t.Fatal(err)
			}
			block, _ := pem.Decode(caPEM)
			ca, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			if !ca.IsCA || !ca.MaxPathLenZero || ca.KeyUsage != x509.KeyUsageCertSign|x509.KeyUsageCRLSign {
				t.Errorf("the CA: CA %t, pathlen 0 %t, key usage %b; want a CA that signs no further CA", ca.IsCA, ca.MaxPathLenZero, ca.KeyUsage)
			}
			var nets []string
			for _, n := range ca.PermittedIPRanges {
				nets = append(nets, n.String())
			}
			if !ca.PermittedDNSDomainsCritical || !slices.Equal(ca.PermittedDNSDomains, []string{"lan"}) ||
				!slices.Equal(nets, []string{"192.0.2.0/24", "fd00::/8"}) {
				t.Errorf("the CA is believed for %q and %q (critical: %t), want lan, 192.0.2.0/24 and fd00::/8",
					ca.PermittedDNSDomains, nets, ca.PermittedDNSDomainsCritical)
			}
			caKey, err := os.ReadFile(filepath.Join(caDir, "kula-ca.key"))
			if err != nil {
				t.Fatal(err)
			}
			if !passphraseProtected(caKey) {
				t.Error("the CA's key is not protected by the passphrase")
			}
			pool := x509.NewCertPool()
			pool.AddCert(ca)
			accepted := func(leaf *x509.Certificate, name string) error {
				_, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: name})
				return err
			}

			// In one step, on the CA's machine.
			one := filepath.Join(root, "kula1")
			stdout, stderr, status = certScript(t, env, "issue", "-c", caDir, "-n", "kula1.lan", "-n", "192.0.2.11", "-o", one)
			if status != 0 {
				t.Fatalf("issue: exit %d:\n%s%s", status, stdout, stderr)
			}
			chain := scriptPair(t, one)
			serverCertificateOnly(t, chain[0], "kula1.lan", "192.0.2.11")
			warnsLikeKula(t, chain, "issue", stderr)
			for _, name := range []string{"kula1.lan", "192.0.2.11"} {
				if err := accepted(chain[0], name); err != nil {
					t.Errorf("a client that trusts the CA refuses the certificate for %s: %v", name, err)
				}
			}

			// A request made on the Kula host, signed with the names it asks for.
			two := filepath.Join(root, "kula2")
			if stdout, stderr, status := certScript(t, nil, "csr", "-t", "p256", "-n", "kula2.lan", "-n", "fd00::12", "-o", two); status != 0 {
				t.Fatalf("csr: exit %d:\n%s%s", status, stdout, stderr)
			}
			if _, err := os.Stat(filepath.Join(two, "fullchain.pem")); err == nil {
				t.Error("csr wrote a certificate")
			}
			if stdout, stderr, status := certScript(t, env, "sign", filepath.Join(two, "kula.csr"), "-c", caDir); status != 0 {
				t.Fatalf("sign: exit %d:\n%s%s", status, stdout, stderr)
			}
			chain = scriptPair(t, two)
			serverCertificateOnly(t, chain[0], "kula2.lan", "fd00::12")
			if err := accepted(chain[0], "kula2.lan"); err != nil {
				t.Errorf("a client that trusts the CA refuses the signed request: %v", err)
			}
			stdout, stderr, status = certScript(t, nil, "check", two, "-c", caDir)
			if status != 0 || !strings.Contains(stdout, "leads to") {
				t.Errorf("check: exit %d:\n%s%s", status, stdout, stderr)
			}
			warnsLikeKula(t, chain, "check", stdout)

			// A name the CA is not believed for is not signed.
			outside := filepath.Join(root, "outside")
			if _, stderr, status := certScript(t, env, "issue", "-c", caDir, "-n", "kula.example.com", "-o", outside); status != 1 {
				t.Errorf("a certificate for a name outside the CA's limits: exit %d: %s", status, stderr)
			}
			if _, err := os.Stat(outside); err == nil {
				t.Error("the refused certificate left files behind")
			}

			// A request that asks to be a CA, for a name of another kind
			// beside: the names are refused, and given by hand they are all
			// the certificate gets.
			hostile := filepath.Join(root, "hostile")
			if _, stderr, status := certScript(t, nil, "key", "-t", "p256", "-o", hostile); status != 0 {
				t.Fatalf("key: exit %d: %s", status, stderr)
			}
			request := filepath.Join(hostile, "kula.csr")
			out, err := exec.Command("openssl", "req", "-new", "-key", filepath.Join(hostile, "privkey.pem"),
				"-subj", "/CN=kula3.lan", "-addext", "basicConstraints=critical,CA:TRUE",
				"-addext", "keyUsage=critical,keyCertSign", "-addext", "subjectAltName=DNS:kula3.lan,email:root@kula3.lan",
				"-out", request).CombinedOutput()
			if err != nil {
				t.Skipf("openssl makes no request with -addext: %v: %s", err, out)
			}
			if _, stderr, status := certScript(t, env, "sign", request, "-c", caDir); status != 1 || !strings.Contains(stderr, "email:root@kula3.lan") {
				t.Errorf("a request for an e-mail name: exit %d: %s", status, stderr)
			}
			if stdout, stderr, status := certScript(t, env, "sign", request, "-c", caDir, "-n", "kula3.lan"); status != 0 {
				t.Fatalf("sign -n: exit %d:\n%s%s", status, stdout, stderr)
			}
			chain = scriptPair(t, hostile)
			serverCertificateOnly(t, chain[0], "kula3.lan")
			if len(chain[0].EmailAddresses) != 0 {
				t.Errorf("the certificate names %q, which nobody asked the CA for", chain[0].EmailAddresses)
			}

			// A request that its own key did not sign, and a file that is no
			// request, are not signed.
			good, err := os.ReadFile(filepath.Join(two, "kula.csr"))
			if err != nil {
				t.Fatal(err)
			}
			forged, _ := pem.Decode(good)
			forged.Bytes[len(forged.Bytes)-1] ^= 1
			for name, content := range map[string][]byte{"forged.csr": pem.EncodeToMemory(forged), "none.csr": []byte("not a request\n")} {
				dir := filepath.Join(root, name)
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "kula.csr"), content, 0o600); err != nil {
					t.Fatal(err)
				}
				_, stderr, status := certScript(t, env, "sign", filepath.Join(dir, "kula.csr"), "-c", caDir, "-n", "kula4.lan")
				if status != 1 || !strings.Contains(stderr, "not a signing request, or was not signed with its own key") {
					t.Errorf("%s: exit %d: %s", name, status, stderr)
				}
				if _, err := os.Stat(filepath.Join(dir, "fullchain.pem")); err == nil {
					t.Errorf("%s was signed", name)
				}
			}
		})
	}
}

// TestCertScriptCheckRefusesWhatKulaRefuses: the script's check says of a
// pair what Kula says at startup: a key that is not the certificate's, one
// under a passphrase and an RSA key under 2048 bits are refused by both.
func TestCertScriptCheckRefusesWhatKulaRefuses(t *testing.T) {
	root := t.TempDir()
	good, other := filepath.Join(root, "good"), filepath.Join(root, "other")
	for _, dir := range []string{good, other} {
		if stdout, stderr, status := certScript(t, nil, "selfsigned", "-n", "kula.lan", "-o", dir); status != 0 {
			t.Fatalf("selfsigned: exit %d:\n%s%s", status, stdout, stderr)
		}
	}
	openssl := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("openssl", args...).CombinedOutput(); err != nil {
			t.Skipf("openssl %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	cert := filepath.Join(good, "fullchain.pem")

	locked := filepath.Join(root, "locked.pem")
	openssl("pkey", "-in", filepath.Join(good, "privkey.pem"), "-aes256", "-passout", "pass:secret", "-out", locked)

	weak := filepath.Join(root, "weak")
	if err := os.Mkdir(weak, 0o700); err != nil {
		t.Fatal(err)
	}
	openssl("req", "-new", "-x509", "-newkey", "rsa:1024", "-nodes", "-sha256", "-days", "30", "-subj", "/CN=kula.lan",
		"-keyout", filepath.Join(weak, "privkey.pem"), "-out", filepath.Join(weak, "fullchain.pem"))

	for _, tc := range []struct {
		name, cert, key, says string
	}{
		{"another key", cert, filepath.Join(other, "privkey.pem"), "not the one the certificate is for"},
		{"a key under a passphrase", cert, locked, "protected by a passphrase"},
		{"a 1024-bit RSA key", filepath.Join(weak, "fullchain.pem"), filepath.Join(weak, "privkey.pem"), "1024-bit RSA key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadCertificate(tc.cert, tc.key); err == nil {
				t.Fatal("Kula loads the pair: the test is about one it refuses")
			}
			stdout, stderr, status := certScript(t, nil, "check", tc.cert, tc.key)
			if status != 1 || !strings.Contains(stdout, tc.says) || !strings.Contains(stdout, "Kula does not start with this pair") {
				t.Errorf("check: exit %d, want 1 and %q:\n%s%s", status, tc.says, stdout, stderr)
			}
		})
	}

	// Names that are neither a DNS name nor an address never reach openssl's
	// configuration file.
	for _, name := range []string{"kula.lan, DNS:evil.example", "kula.lan\nbasicConstraints = CA:TRUE", "$ENV::HOME", "a b", ""} {
		dir := filepath.Join(root, "injected")
		if _, stderr, status := certScript(t, nil, "selfsigned", "-n", name, "-o", dir); status != 2 {
			t.Errorf("the name %q: exit %d, want a usage error: %s", name, status, stderr)
		}
		if _, err := os.Stat(dir); err == nil {
			t.Errorf("the name %q left files behind", name)
		}
	}
}

// TestCertScriptNamesTheCommandsItLacks: a command that is not installed is
// named before anything is made, every one of them at once, and what needs
// none of them still answers.
func TestCertScriptNamesTheCommandsItLacks(t *testing.T) {
	tools := slices.DeleteFunc(certScriptTools(t), func(tool string) bool { return tool == "awk" || tool == "openssl" })
	dir := filepath.Join(t.TempDir(), "pair")
	if _, stderr, status := certScriptWith(t, tools, nil, "selfsigned", "-n", "kula.lan", "-o", dir); status != 1 || !strings.Contains(stderr, "not in PATH: awk, openssl\n") {
		t.Errorf("without awk and openssl: exit %d: %s", status, stderr)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the run that lacked a command left files behind")
	}
	if stdout, stderr, status := certScriptWith(t, tools, nil, "types"); status != 0 || !strings.Contains(stdout, "p384") {
		t.Errorf("types: exit %d: %s", status, stderr)
	}
}

// scriptCA makes a CA with the script and returns it with its key.
func scriptCA(t *testing.T, dir string, permit ...string) (*x509.Certificate, crypto.Signer) {
	t.Helper()
	args := []string{"ca", "-t", "p256", "--no-passphrase", "-o", dir}
	for _, p := range permit {
		args = append(args, "--permit", p)
	}
	if stdout, stderr, status := certScript(t, nil, args...); status != 0 {
		t.Fatalf("ca: exit %d:\n%s%s", status, stdout, stderr)
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "kula-ca.pem"), filepath.Join(dir, "kula-ca.key"))
	if err != nil {
		t.Fatal(err)
	}
	return pair.Leaf, pair.PrivateKey.(crypto.Signer)
}

// TestCertScriptPermitClosesTheOtherKind: a CA limited to domains is believed
// for no address, and one limited to networks for no DNS name, by a client
// that is shown a certificate made with the CA's key and not by the script,
// as whoever steals the key would. The script signs what the CA is believed
// for, an address alone included, and nothing else.
func TestCertScriptPermitClosesTheOtherKind(t *testing.T) {
	for _, tc := range []struct {
		name             string
		permit           []string
		believed, beyond []string
	}{
		{"a domain", []string{"lan"}, []string{"kula.lan"}, []string{"203.0.113.7", "fd00::1", "www.bank.example"}},
		{"a network", []string{"192.0.2.0/24"}, []string{"192.0.2.10"}, []string{"www.bank.example", "203.0.113.7", "fd00::1"}},
		{"an IPv6 network", []string{"fd00::/8"}, []string{"fd00::1"}, []string{"www.bank.example", "192.0.2.10"}},
		{"both", []string{"lan", "192.0.2.0/24"}, []string{"kula.lan", "192.0.2.10"}, []string{"www.bank.example", "203.0.113.7", "fd00::1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			caDir := filepath.Join(root, "ca")
			ca, caKey := scriptCA(t, caDir, tc.permit...)
			pool := x509.NewCertPool()
			pool.AddCert(ca)
			for i, name := range slices.Concat(tc.believed, tc.beyond) {
				want := i < len(tc.believed)
				template := serverTemplate(name)
				leaf := issueCertificate(t, template, ca, caKey)
				if _, err := leaf.cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: name}); (err == nil) != want {
					t.Errorf("a client believes a certificate for %s: %t (%v), want %t", name, err == nil, err, want)
				}
				out := filepath.Join(root, "issued-"+strings.ReplaceAll(name, ":", "-"))
				_, stderr, status := certScript(t, nil, "issue", "-c", caDir, "-n", name, "-o", out)
				if want && status != 0 || !want && (status != 1 || !strings.Contains(stderr, "is not believed for all of")) {
					t.Errorf("issue for %s: exit %d: %s", name, status, stderr)
				}
			}
		})
	}
}

// issued is a certificate made by a test, with its key.
type issued struct {
	cert *x509.Certificate
	key  crypto.Signer
}

// serverTemplate is a sound server certificate for one name or address.
func serverTemplate(name string) *x509.Certificate {
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(name); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.Subject.CommonName, template.DNSNames = name, []string{name}
	}
	return template
}

// issueCertificate signs template, for a new key, with the CA's key, or with
// the new key itself where there is no CA.
func issueCertificate(t *testing.T, template, ca *x509.Certificate, caKey crypto.Signer) issued {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if ca == nil {
		ca, caKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, key.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return issued{cert, key}
}

// TestCertScriptCheckNamesWhatClientsRefuse: Kula serves each of these pairs,
// and curl or a browser refuses it, or it endangers who trusts it: check says
// which, once, and is silent about a sound pair. So does Kula's log.
func TestCertScriptCheckNamesWhatClientsRefuse(t *testing.T) {
	authority := func(name string) issued {
		return issueCertificate(t, &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour),
			KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
		}, nil, nil)
	}
	issuer, other, namesake := authority("Issuer"), authority("Other"), authority("Issuer")
	const day = 24 * time.Hour
	lasts := func(age, left time.Duration) func(*x509.Certificate) {
		return func(c *x509.Certificate) { c.NotBefore, c.NotAfter = time.Now().Add(-age), time.Now().Add(left) }
	}
	atCA := func(c *x509.Certificate) { c.IssuingCertificateURL = []string{"http://ca.example/issuer.cer"} }

	for _, tc := range []struct {
		name   string
		change func(*x509.Certificate) // of a sound certificate
		by     *issued                 // its issuer; nil: itself
		chain  []issued                // sent after it
		mode   os.FileMode             // of the key; 0: 0600
		says   string                  // in both; "": nothing
	}{
		{name: "sound", mode: 0o640},
		{name: "sound, with its issuer", change: atCA, by: &issuer, chain: []issued{other, issuer}},
		{name: "a private root's, without a word of where it is", by: &issuer},
		{name: "no intermediate", change: atCA, by: &issuer, says: "alone: a client that does not have"},
		{name: "another intermediate", by: &issuer, chain: []issued{other}, says: ": a client that does not have"},
		{name: "one of the same name", by: &issuer, chain: []issued{namesake}, says: ": a client that does not have"},
		{name: "no host name", change: func(c *x509.Certificate) { c.DNSNames, c.EmailAddresses = nil, []string{"root@kula.lan"} }, says: "names no host in subjectAltName"},
		{name: "for clients", change: func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }, says: "no serverAuth"},
		{name: "a key that may not sign", change: func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment }, says: "no digitalSignature"},
		{name: "must-staple", change: func(c *x509.Certificate) {
			c.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 1, 24}, Value: []byte{0x30, 3, 2, 1, 5}}}
		}, says: "must-staple"},
		{name: "a CA", change: func(c *x509.Certificate) { c.IsCA = true }, says: "certificate is a CA's"},
		{name: "a key for every user", mode: 0o644, says: "lets every user of this host read the key"},
		// Renewal is due with a fifth of the life left, and 14 days at most.
		{name: "six days, new", change: lasts(0, 6*day)},
		{name: "six days, one left", change: lasts(5*day, day), says: "ends soon"},
		{name: "a year, 15 days left", change: lasts(350*day, 15*day)},
		{name: "a year, 13 days left", change: lasts(352*day, 13*day), says: "ends soon"},
		{name: "ended", change: lasts(2*day, -day), says: "has ended"},
		{name: "not valid yet", change: lasts(-day, 30*day), says: "not valid until"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			template := serverTemplate("kula.lan")
			if tc.change != nil {
				tc.change(template)
			}
			var pair issued
			if tc.by == nil {
				pair = issueCertificate(t, template, nil, nil)
			} else {
				pair = issueCertificate(t, template, tc.by.cert, tc.by.key)
			}
			var chainPEM []byte
			for _, c := range append([]issued{pair}, tc.chain...) {
				chainPEM = append(chainPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw})...)
			}
			keyDER, err := x509.MarshalPKCS8PrivateKey(pair.key)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			cert, key := filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
			mode := tc.mode
			if mode == 0 {
				mode = 0o600
			}
			for _, err := range []error{
				os.WriteFile(cert, chainPEM, 0o644),
				os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600),
				os.Chmod(key, mode),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
			store, err := newCertStore(cert, key)
			if err != nil {
				t.Fatalf("Kula refuses the pair: the test is about one it serves: %v", err)
			}
			stdout, stderr, status := certScript(t, nil, "check", dir)
			want := 1
			if tc.says == "" {
				want = 0
			}
			if status != 0 || strings.Count(stdout, "Warning: ") != want || !strings.Contains(stdout, tc.says) {
				t.Errorf("check: exit %d, want 0 and %d warnings (%q):\n%s%s", status, want, tc.says, stdout, stderr)
			}
			// Kula words the dates in its own way (TestCertificateEndIsLoggedOnce).
			lines := store.warnings("the TLS certificate")
			if len(lines) > 0 && !strings.Contains(lines[0], tc.says) {
				t.Errorf("Kula's log does not say %q: %q", tc.says, lines)
			}
			if dates := dateWarning(store.leaf(), time.Now()); dates != "" {
				lines = append(lines, dates)
			}
			if len(lines) != want {
				t.Errorf("Kula's log has %d warnings, want %d: %q", len(lines), want, lines)
			}
		})
	}
}

// TestCertScriptKeepsToSafeDirectories: a key is made in no directory that
// another user can change, below one, behind a link in one, or in one that a
// ".." after a link leads to: whoever may rename what is there can put a
// directory of their own in the way and read the key. The sticky bit, as on
// /tmp, makes such a directory safe, but for one that somebody else makes in
// it once the script has looked.
func TestCertScriptKeepsToSafeDirectories(t *testing.T) {
	root := t.TempDir()
	mine, open := filepath.Join(root, "mine"), filepath.Join(root, "open")
	for _, err := range []error{
		os.MkdirAll(filepath.Join(mine, "fullchain.pem"), 0o700),
		os.Mkdir(open, 0o700),
		os.Symlink(mine, filepath.Join(open, "link")),
		os.Mkdir(filepath.Join(open, "below"), 0o700),
		os.Symlink(filepath.Join(open, "below"), filepath.Join(mine, "link")),
		os.Chmod(open, 0o777),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{open, filepath.Join(open, "new"), filepath.Join(open, "link"), mine + "/link/.."} {
		if _, stderr, status := certScript(t, nil, "key", "-o", dir); status != 1 || !strings.Contains(stderr, "another user can change what is in "+open) {
			t.Errorf("key in %s: exit %d: %s", dir, status, stderr)
		}
	}
	if err := os.Chmod(open, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if _, stderr, status := certScript(t, nil, "key", "-o", open); status != 0 {
		t.Errorf("key in a directory like /tmp: exit %d: %s", status, stderr)
	}
	// The somebody else is a mkdir that makes it open to all, just before.
	mkdir, err := exec.LookPath("mkdir")
	if err != nil {
		t.Fatal(err)
	}
	first := "mkdir() { [ \"$1\" != -p ] || " + mkdir + " -m 777 \"$2\"; " + mkdir + " \"$@\"; }\n"
	hook := filepath.Join(root, "first.sh")
	if err := os.WriteFile(hook, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	raced := filepath.Join(open, "raced")
	if _, stderr, status := certScript(t, []string{"BASH_ENV=" + hook}, "key", "-o", raced); status != 1 || !strings.Contains(stderr, "another user can change what is in "+raced) {
		t.Errorf("key in a directory that somebody else made first: exit %d: %s", status, stderr)
	}
	// A directory in the place of a file: renamed there, the file would end
	// up inside it.
	if _, stderr, status := certScript(t, nil, "selfsigned", "--force", "-n", "kula.lan", "-o", mine); status != 1 || !strings.Contains(stderr, "fullchain.pem is a directory") {
		t.Errorf("a directory named fullchain.pem: exit %d: %s", status, stderr)
	}
}

// TestCertScriptDryRunWritesNothing: with --dry-run each command names the
// files that it then writes without it, refuses what it refuses, and leaves
// everything as it was. The CA's key is not used: its passphrase, which is
// neither asked for nor in the environment, is not needed.
func TestCertScriptDryRunWritesNothing(t *testing.T) {
	root, tmp := t.TempDir(), t.TempDir()
	files := func() map[string]string {
		t.Helper()
		found := map[string]string{}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				found[path] = "a directory"
				return err
			}
			content, err := os.ReadFile(path)
			found[path] = string(content)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	ca, pair, request := filepath.Join(root, "ca"), filepath.Join(root, "pair"), filepath.Join(root, "request")
	for _, tc := range []struct {
		args   []string
		status int
		writes []string
	}{
		{[]string{"ca", "--permit", "lan", "-o", ca}, 0, []string{"kula-ca.key", "kula-ca.pem"}},
		{[]string{"ca", "-o", ca}, 1, nil},
		{[]string{"key", "-o", filepath.Join(root, "new", "key")}, 0, []string{"privkey.pem"}},
		{[]string{"selfsigned", "-n", "kula.lan", "-o", pair}, 0, []string{"privkey.pem", "fullchain.pem"}},
		{[]string{"selfsigned", "-n", "kula.lan", "-o", pair}, 1, nil},
		{[]string{"issue", "-c", ca, "-n", "kula.lan", "-o", pair, "--reuse-key"}, 0, []string{"kula.csr", "fullchain.pem"}},
		{[]string{"issue", "-c", ca, "-n", "192.0.2.10", "-o", filepath.Join(root, "beyond")}, 1, nil},
		{[]string{"csr", "-n", "kula2.lan", "-o", request}, 0, []string{"privkey.pem", "kula.csr"}},
		{[]string{"sign", filepath.Join(request, "kula.csr"), "-c", ca}, 0, []string{"fullchain.pem"}},
	} {
		what := strings.Join(tc.args, " ")
		before := files()
		stdout, stderr, status := certScript(t, []string{"TMPDIR=" + tmp, "KULA_CA_PASSPHRASE="}, append(tc.args, "--dry-run")...)
		if status != tc.status {
			t.Fatalf("%s --dry-run: exit %d, want %d:\n%s%s", what, status, tc.status, stdout, stderr)
		}
		if !maps.Equal(before, files()) {
			t.Fatalf("%s --dry-run changed the files", what)
		}
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Errorf("%s --dry-run left temporary files behind: %v %v", what, left, err)
		}
		var named []string
		for line := range strings.Lines(stdout) {
			if does, file, _ := strings.Cut(strings.TrimSpace(line), " "); does == "write" || does == "replace" {
				file, _, _ = strings.Cut(file, ", mode ")
				named = append(named, filepath.Base(file))
			}
		}
		if status == 0 && !slices.Equal(named, tc.writes) {
			t.Errorf("%s --dry-run names %q, want %q:\n%s", what, named, tc.writes, stdout)
		}

		stdout, stderr, status = certScript(t, []string{"KULA_CA_PASSPHRASE=a passphrase of the test's"}, tc.args...)
		if status != tc.status {
			t.Fatalf("%s: exit %d, and with --dry-run %d:\n%s%s", what, status, tc.status, stdout, stderr)
		}
		var written []string
		for path, content := range files() {
			if content != "a directory" && before[path] != content {
				written = append(written, filepath.Base(path))
			}
		}
		slices.Sort(written)
		if want := slices.Sorted(slices.Values(tc.writes)); !slices.Equal(written, want) {
			t.Errorf("%s wrote %q, want %q", what, written, want)
		}
	}
}
