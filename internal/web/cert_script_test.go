package web

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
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
func certScript(t *testing.T, env []string, args ...string) (stdout, stderr string, status int) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "kula-cert.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skipf("no helper script: %v", err)
	}
	for _, tool := range []string{"bash", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), env...)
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
