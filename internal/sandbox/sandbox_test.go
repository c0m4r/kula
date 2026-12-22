package sandbox

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"kula/internal/config"

	llsyscall "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// A copy of this test binary that a test starts exits at once: under -race it
// would wait a second first.
func init() { _ = os.Setenv("GORACE", "atexit_sleep_ms=0 "+os.Getenv("GORACE")) }

// helperSkipCode is the exit status the sandboxed helper uses to tell the parent
// that Landlock can't be meaningfully exercised in this environment, so the
// parent should t.Skip instead of failing.
const helperSkipCode = 2

func TestLandlockEnforcement(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		runHelperProcess()
		return
	}

	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.yaml")
	_ = os.WriteFile(configPath, []byte("test: 1"), 0644)
	storageDir := filepath.Join(tempDir, "storage")
	_ = os.Mkdir(storageDir, 0750)
	caDir := filepath.Join(tempDir, "tls")
	_ = os.Mkdir(caDir, 0750)
	mysqlCA := filepath.Join(caDir, "mysql-ca.pem")
	_ = os.WriteFile(mysqlCA, []byte("ca"), 0644)
	_ = os.WriteFile(filepath.Join(caDir, "other.pem"), []byte("other"), 0644)

	// Run the helper process which will enforce the sandbox and then try to
	// break out of it.
	cmd := exec.Command(os.Args[0], "-test.run=TestLandlockEnforcement")
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1",
		"TEST_CONFIG_PATH="+configPath,
		"TEST_STORAGE_DIR="+storageDir,
		"TEST_MYSQL_CA="+mysqlCA)

	output, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == helperSkipCode {
			t.Skipf("Landlock not enforceable in this environment:\n%s", output)
		}
		t.Fatalf("Helper process failed: %v\nOutput: %s", err, string(output))
	}
	t.Logf("helper output:\n%s", output)
}

func runHelperProcess() {
	configPath := os.Getenv("TEST_CONFIG_PATH")
	storageDir := os.Getenv("TEST_STORAGE_DIR")

	// Landlock capabilities are ABI-gated, so we only assert a restriction the
	// running kernel can actually enforce:
	//   ABI >= 1: filesystem read/write/execute restrictions
	//   ABI >= 4: TCP connect/bind restrictions (Linux 6.7+)
	// On older kernels (e.g. 6.6 = ABI v3) the network simply isn't restricted,
	// so a dial there is governed purely by real connectivity — asserting it was
	// the source of the flaky pass/fail.
	abi, abiErr := llsyscall.LandlockGetABIVersion()
	if abiErr != nil || abi < 1 {
		fmt.Printf("SKIP: Landlock unavailable (abi=%d, err=%v)\n", abi, abiErr)
		os.Exit(helperSkipCode)
	}

	// Sources the sandbox must keep readable, when this host has them.
	_, utmpErr := os.ReadFile("/run/utmp")
	_, sessionsErr := os.ReadDir("/run/systemd/sessions")
	// Stat (unlike reading) does not load crypto/x509's cached roots.
	_, bundleErr := os.Stat("/etc/ssl/certs/ca-certificates.crt")

	// An https:// target makes Enforce load the system roots first. Its
	// connect rule (port 8443) leaves the dial assertion below intact.
	apps := config.ApplicationsConfig{Nginx: config.NginxConfig{Enabled: true, StatusURL: "https://127.0.0.1:8443/status"}}
	// MySQL over TLS with its own CA file, which it reads at connect time.
	mysqlCA := os.Getenv("TEST_MYSQL_CA")
	apps.Mysql = config.MysqlConfig{Enabled: true, Host: "127.0.0.1", Port: 8444, SSLMode: "verify-full", SSLRootCert: mysqlCA}
	webCfg := config.WebConfig{Enabled: true, Port: 27999}
	if err := Enforce(configPath, storageDir, webCfg, apps, config.OllamaConfig{}); err != nil {
		fmt.Printf("SKIP: Enforce failed: %v\n", err)
		os.Exit(helperSkipCode)
	}

	// 1. Network: outbound TCP connect is only restricted on ABI v4+. On v4+ the
	// connect is denied by the kernel at the syscall level (deterministic,
	// independent of connectivity). Below v4 there is nothing to assert.
	if abi >= 4 {
		conn, err := net.DialTimeout("tcp", "8.8.8.8:53", 2*time.Second)
		if err == nil {
			_ = conn.Close()
			fmt.Printf("FAIL: network dial succeeded unexpectedly (ABI %d must block connect)\n", abi)
			os.Exit(1)
		}
	} else {
		fmt.Printf("INFO: ABI %d < 4, skipping network-restriction assertion\n", abi)
	}

	// 2. Write outside the storage directory must be denied (ABI v1+).
	if err := os.WriteFile("/tmp/kula-sandbox-test", []byte("leak"), 0644); err == nil {
		_ = os.Remove("/tmp/kula-sandbox-test")
		fmt.Printf("FAIL: write outside storage directory succeeded unexpectedly\n")
		os.Exit(1)
	}

	// 3. Executing a binary outside allowed paths must be denied (ABI v1+).
	if err := exec.Command("/usr/bin/id").Run(); err == nil {
		fmt.Printf("FAIL: execute outside allowed paths succeeded unexpectedly\n")
		os.Exit(1)
	}

	// 4. Writing inside the storage directory must still succeed.
	if err := os.WriteFile(filepath.Join(storageDir, "test.txt"), []byte("ok"), 0644); err != nil {
		fmt.Printf("FAIL: write to storage directory failed: %v\n", err)
		os.Exit(1)
	}

	// 5. The logged-in user count keeps its sources (utmp, logind sessions).
	if utmpErr == nil {
		if _, err := os.ReadFile("/run/utmp"); err != nil {
			fmt.Printf("FAIL: /run/utmp readable before the sandbox but not after: %v\n", err)
			os.Exit(1)
		}
	}
	if sessionsErr == nil {
		if _, err := os.ReadDir("/run/systemd/sessions"); err != nil {
			fmt.Printf("FAIL: logind sessions readable before the sandbox but not after: %v\n", err)
			os.Exit(1)
		}
	}

	// 6. The MySQL CA file stays readable, and only that file of its directory.
	if _, err := os.ReadFile(mysqlCA); err != nil {
		fmt.Printf("FAIL: MySQL sslrootcert unreadable under the sandbox: %v\n", err)
		os.Exit(1)
	}
	if _, err := os.ReadFile(filepath.Join(filepath.Dir(mysqlCA), "other.pem")); err == nil {
		fmt.Printf("FAIL: a file beside the MySQL sslrootcert is readable under the sandbox\n")
		os.Exit(1)
	}

	// 7. TLS targets still verify: the system roots were loaded before the
	// CA bundle became unreadable.
	if bundleErr == nil {
		pool, err := x509.SystemCertPool()
		if err != nil || len(pool.Subjects()) == 0 { //nolint:staticcheck // counting roots
			fmt.Printf("FAIL: no system CA roots under the sandbox with an https target configured: %v\n", err)
			os.Exit(1)
		}
	}

	fmt.Printf("OK: sandbox assertions passed (ABI %d)\n", abi)
	os.Exit(0)
}

// TestSandboxKeepsRenewedTLSFilesReadable runs the real Enforce in a child
// process with web.tls on, replaces the certificate and key from outside the
// way each kind of deployment renews them, and checks the child reads the new
// ones: the web server loads a renewed certificate under the sandbox. A file
// beside them that is not theirs stays unreadable.
func TestSandboxKeepsRenewedTLSFilesReadable(t *testing.T) {
	if os.Getenv("KULA_SANDBOX_TLS_HELPER") == "1" {
		runTLSHelper()
		return
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// rename puts a new file or symlink at path the atomic way.
	rename := func(t *testing.T, path string, create func(tmp string) error) {
		t.Helper()
		tmp := path + ".new"
		if err := create(tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	symlink := func(target string) func(string) error {
		return func(tmp string) error { return os.Symlink(target, tmp) }
	}

	for _, tc := range []struct {
		name string
		// setup lays out the first certificate and key under dir, and returns
		// their paths, a file that must stay unreadable and how to renew.
		setup func(t *testing.T, dir string) (cert, key, beside string, renew func())
	}{
		{"renamed over, in a directory of their own", func(t *testing.T, dir string) (string, string, string, func()) {
			cert, key := filepath.Join(dir, "kula", "tls", "fullchain.pem"), filepath.Join(dir, "kula", "tls", "privkey.pem")
			write(t, cert, "cert 1")
			write(t, key, "key 1")
			beside := filepath.Join(dir, "other", "secret.pem")
			write(t, beside, "secret")
			return cert, key, beside, func() {
				rename(t, cert, func(tmp string) error { return os.WriteFile(tmp, []byte("cert 2"), 0o600) })
				rename(t, key, func(tmp string) error { return os.WriteFile(tmp, []byte("key 2"), 0o600) })
			}
		}},
		{"certbot: symlinks moved to new files", func(t *testing.T, dir string) (string, string, string, func()) {
			live, archive := filepath.Join(dir, "letsencrypt", "live", "kula"), filepath.Join(dir, "letsencrypt", "archive", "kula")
			write(t, filepath.Join(archive, "fullchain1.pem"), "cert 1")
			write(t, filepath.Join(archive, "privkey1.pem"), "key 1")
			if err := os.MkdirAll(live, 0o750); err != nil {
				t.Fatal(err)
			}
			cert, key := filepath.Join(live, "fullchain.pem"), filepath.Join(live, "privkey.pem")
			rename(t, cert, symlink("../../archive/kula/fullchain1.pem"))
			rename(t, key, symlink("../../archive/kula/privkey1.pem"))
			// Another name's key, as certbot keeps them side by side.
			beside := filepath.Join(dir, "letsencrypt", "archive", "other", "privkey1.pem")
			write(t, beside, "secret")
			return cert, key, beside, func() {
				write(t, filepath.Join(archive, "fullchain2.pem"), "cert 2")
				write(t, filepath.Join(archive, "privkey2.pem"), "key 2")
				rename(t, cert, symlink("../../archive/kula/fullchain2.pem"))
				rename(t, key, symlink("../../archive/kula/privkey2.pem"))
			}
		}},
		{"a mounted secret: a directory swapped behind a symlink", func(t *testing.T, dir string) (string, string, string, func()) {
			mount := filepath.Join(dir, "run", "secrets", "kula-tls")
			write(t, filepath.Join(mount, "..v1", "tls.crt"), "cert 1")
			write(t, filepath.Join(mount, "..v1", "tls.key"), "key 1")
			rename(t, filepath.Join(mount, "..data"), symlink("..v1"))
			cert, key := filepath.Join(mount, "tls.crt"), filepath.Join(mount, "tls.key")
			rename(t, cert, symlink("..data/tls.crt"))
			rename(t, key, symlink("..data/tls.key"))
			beside := filepath.Join(dir, "run", "secrets", "other", "tls.key")
			write(t, beside, "secret")
			return cert, key, beside, func() {
				write(t, filepath.Join(mount, "..v2", "tls.crt"), "cert 2")
				write(t, filepath.Join(mount, "..v2", "tls.key"), "key 2")
				rename(t, filepath.Join(mount, "..data"), symlink("..v2"))
			}
		}},
		{"rewritten in place, in a shared directory", func(t *testing.T, dir string) (string, string, string, func()) {
			shared := filepath.Join(dir, "shared")
			cert, key, beside := filepath.Join(shared, "kula.crt"), filepath.Join(shared, "kula.key"), filepath.Join(shared, "other.key")
			write(t, cert, "cert 1")
			write(t, key, "key 1")
			write(t, beside, "secret")
			if err := os.Chmod(shared, 0o1777); err != nil {
				t.Fatal(err)
			}
			return cert, key, beside, func() {
				write(t, cert, "cert 2")
				write(t, key, "key 2")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "config.yaml")
			write(t, configPath, "test: 1")
			cert, key, beside, renew := tc.setup(t, dir)

			cmd := exec.Command(os.Args[0], "-test.run=^TestSandboxKeepsRenewedTLSFilesReadable$")
			cmd.Env = append(os.Environ(), "KULA_SANDBOX_TLS_HELPER=1",
				"TEST_CONFIG_PATH="+configPath,
				"TEST_STORAGE_DIR="+filepath.Join(dir, "storage"),
				"TEST_TLS_CERT="+cert, "TEST_TLS_KEY="+key, "TEST_TLS_BESIDE="+beside)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = cmd.Stdout
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// The child reads the first pair under its sandbox and says so;
			// the renewal then happens out here, and the child reads again.
			reader := bufio.NewReader(stdout)
			var output strings.Builder
			for {
				line, err := reader.ReadString('\n')
				output.WriteString(line)
				if strings.HasPrefix(line, "READY") || err != nil {
					break
				}
			}
			renew()
			_, _ = io.WriteString(stdin, "renewed\n")
			_ = stdin.Close()
			rest, _ := io.ReadAll(reader)
			output.Write(rest)
			if err := cmd.Wait(); err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) && exitErr.ExitCode() == helperSkipCode {
					t.Skipf("Landlock not enforceable in this environment:\n%s", output.String())
				}
				t.Fatalf("helper failed: %v\n%s", err, output.String())
			}
			t.Logf("helper output:\n%s", output.String())
		})
	}
}

func runTLSHelper() {
	abi, abiErr := llsyscall.LandlockGetABIVersion()
	if abiErr != nil || abi < 1 {
		fmt.Printf("SKIP: Landlock unavailable (abi=%d, err=%v)\n", abi, abiErr)
		os.Exit(helperSkipCode)
	}
	cert, key, beside := os.Getenv("TEST_TLS_CERT"), os.Getenv("TEST_TLS_KEY"), os.Getenv("TEST_TLS_BESIDE")
	webCfg := config.WebConfig{Enabled: true, Port: 27999, TLS: config.TLSConfig{Enabled: true, Cert: cert, Key: key}}
	if err := Enforce(os.Getenv("TEST_CONFIG_PATH"), os.Getenv("TEST_STORAGE_DIR"), webCfg, config.ApplicationsConfig{}, config.OllamaConfig{}); err != nil {
		fmt.Printf("SKIP: Enforce failed: %v\n", err)
		os.Exit(helperSkipCode)
	}
	failed := false
	expect := func(path, want string) {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			fmt.Printf("FAIL: %s reads %q, %v; want %q\n", path, got, err, want)
			failed = true
		}
	}
	expect(cert, "cert 1")
	expect(key, "key 1")
	fmt.Println("READY")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	expect(cert, "cert 2")
	expect(key, "key 2")
	if _, err := os.ReadFile(beside); err == nil {
		fmt.Printf("FAIL: %s, a file that is not the certificate's, is readable under the sandbox\n", beside)
		failed = true
	}
	if failed {
		os.Exit(1)
	}
	fmt.Printf("OK: the renewed certificate and key are readable (ABI %d)\n", abi)
	os.Exit(0)
}

// TestSandboxConfinesSocketsUDPAndSignals runs the real Enforce in a child
// process and checks what the newer Landlock ABIs confine: a Unix socket
// outside every grant, UDP (DNS only when a target needs it), and signals and
// abstract Unix sockets reaching outside the sandbox. Each assertion is
// skipped on a kernel whose ABI cannot enforce it.
func TestSandboxConfinesSocketsUDPAndSignals(t *testing.T) {
	if os.Getenv("KULA_SANDBOX_CONFINE_HELPER") == "1" {
		runConfineHelper()
		return
	}

	for _, dnsName := range []string{"", "kula-sandbox-test.invalid"} {
		name := "IP targets only"
		if dnsName != "" {
			name = "a target named by a DNS name"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			storageDir := filepath.Join(dir, "storage")
			configPath := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(configPath, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Listeners set up outside the sandbox: a container runtime
			// socket in a directory of its own (granted), a socket next to
			// it in another directory (not granted), a MySQL socket directly
			// in the shared temporary directory (granted as that file) and
			// a neighbour there (not granted), an abstract socket and a UDP
			// port.
			listen := func(path string) {
				t.Helper()
				ln, err := net.Listen("unix", path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ln.Close() })
			}
			for _, sub := range []string{"docker", "other"} {
				if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			dockerSock := filepath.Join(dir, "docker", "docker.sock")
			otherSock := filepath.Join(dir, "other", "other.sock")
			listen(dockerSock)
			listen(otherSock)
			sharedMysql, sharedOther := "", ""
			if tmp := os.TempDir(); !dedicatedSocketDir(tmp) {
				prefix := filepath.Join(tmp, fmt.Sprintf("kula-sandbox-test-%d-%s", os.Getpid(), filepath.Base(dir)))
				sharedMysql, sharedOther = prefix+"-mysql.sock", prefix+"-other.sock"
				listen(sharedMysql)
				listen(sharedOther)
			}
			abstract := fmt.Sprintf("@kula-sandbox-test-%d-%s", os.Getpid(), filepath.Base(dir))
			listen(abstract)
			udp, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = udp.Close() }()

			cmd := exec.Command(os.Args[0], "-test.run=^TestSandboxConfinesSocketsUDPAndSignals$")
			cmd.Env = append(os.Environ(), "KULA_SANDBOX_CONFINE_HELPER=1",
				"TEST_CONFIG_PATH="+configPath,
				"TEST_STORAGE_DIR="+storageDir,
				"TEST_DOCKER_SOCK="+dockerSock,
				"TEST_OTHER_SOCK="+otherSock,
				"TEST_SHARED_MYSQL_SOCK="+sharedMysql,
				"TEST_SHARED_OTHER_SOCK="+sharedOther,
				"TEST_ABSTRACT_SOCK="+abstract,
				"TEST_UDP_ADDR="+udp.LocalAddr().String(),
				"TEST_DNS_NAME="+dnsName)
			output, err := cmd.CombinedOutput()
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) && exitErr.ExitCode() == helperSkipCode {
					t.Skipf("Landlock not enforceable in this environment:\n%s", output)
				}
				t.Fatalf("helper failed: %v\n%s", err, output)
			}
			t.Logf("helper output:\n%s", output)
		})
	}
}

func runConfineHelper() {
	abi, abiErr := llsyscall.LandlockGetABIVersion()
	if abiErr != nil || abi < 1 {
		fmt.Printf("SKIP: Landlock unavailable (abi=%d, err=%v)\n", abi, abiErr)
		os.Exit(helperSkipCode)
	}
	failed := false
	fail := func(format string, args ...any) {
		fmt.Printf("FAIL: "+format+"\n", args...)
		failed = true
	}
	dial := func(network, addr string) error {
		conn, err := net.DialTimeout(network, addr, 2*time.Second)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	// mustDeny checks a denial the kernel's ABI enforces: EACCES for a
	// Landlock access right, EPERM for a scope.
	mustDeny := func(minABI int, what string, err, want error) {
		switch {
		case abi < minABI:
			fmt.Printf("INFO: ABI %d < %d, not checking that %s is denied\n", abi, minABI, what)
		case err == nil:
			fail("%s succeeded under ABI %d", what, abi)
		case !errors.Is(err, want):
			fail("%s: %v, want %v", what, err, want)
		}
	}
	mustAllow := func(what string, err error) {
		if err != nil {
			fail("%s: %v", what, err)
		}
	}

	dnsName := os.Getenv("TEST_DNS_NAME")
	apps := config.ApplicationsConfig{
		Containers: config.ContainersConfig{Enabled: true, SocketPath: os.Getenv("TEST_DOCKER_SOCK")},
	}
	if dnsName != "" {
		apps.Nginx = config.NginxConfig{Enabled: true, StatusURL: "http://" + dnsName + ":8080/status"}
	}
	sharedMysql, sharedOther := os.Getenv("TEST_SHARED_MYSQL_SOCK"), os.Getenv("TEST_SHARED_OTHER_SOCK")
	if sharedMysql != "" {
		apps.Mysql = config.MysqlConfig{Enabled: true, Host: sharedMysql}
	}
	webCfg := config.WebConfig{Enabled: true, Port: 27998}
	if err := Enforce(os.Getenv("TEST_CONFIG_PATH"), os.Getenv("TEST_STORAGE_DIR"), webCfg, apps, config.OllamaConfig{}); err != nil {
		fail("Enforce: %v", err)
		os.Exit(1)
	}

	// Pathname Unix sockets (ABI 9+): the granted ones connect, the rest,
	// the D-Bus system bus among them, do not.
	mustAllow("connecting to the container runtime socket", dial("unix", os.Getenv("TEST_DOCKER_SOCK")))
	mustDeny(9, "connecting to a Unix socket outside every grant", dial("unix", os.Getenv("TEST_OTHER_SOCK")), syscall.EACCES)
	if sharedMysql != "" {
		mustAllow("connecting to the MySQL socket in the shared temporary directory", dial("unix", sharedMysql))
		mustDeny(9, "connecting to another socket in the shared temporary directory", dial("unix", sharedOther), syscall.EACCES)
	}
	if _, err := os.Stat("/run/dbus/system_bus_socket"); err == nil {
		mustDeny(9, "connecting to the D-Bus system bus", dial("unix", "/run/dbus/system_bus_socket"), syscall.EACCES)
	}

	// UDP (ABI 10+): nothing but DNS, and DNS only for a target that needs
	// it. Connecting a UDP socket sends nothing.
	mustDeny(10, "sending UDP to an arbitrary port", dial("udp", os.Getenv("TEST_UDP_ADDR")), syscall.EACCES)
	if dnsName == "" {
		mustDeny(10, "sending UDP to port 53 with no target to resolve", dial("udp", "127.0.0.1:53"), syscall.EACCES)
		mustDeny(4, "connecting to TCP port 53 with no target to resolve", dial("tcp", "127.0.0.1:53"), syscall.EACCES)
	} else {
		mustAllow("sending UDP to port 53 to resolve "+dnsName, dial("udp", "127.0.0.1:53"))
		if err := dial("tcp", "127.0.0.1:53"); errors.Is(err, syscall.EACCES) {
			fail("TCP to port 53 to resolve %s: %v", dnsName, err)
		}
	}

	// Scopes (ABI 6+): no signal to, and no abstract socket of, a process
	// outside the sandbox. The parent test process is one.
	mustDeny(6, "signalling a process outside the sandbox", syscall.Kill(os.Getppid(), 0), syscall.EPERM)
	mustDeny(6, "connecting to an abstract Unix socket outside the sandbox", dial("unix", os.Getenv("TEST_ABSTRACT_SOCK")), syscall.EPERM)
	mustAllow("signalling itself", syscall.Kill(os.Getpid(), 0))

	if failed {
		os.Exit(1)
	}
	fmt.Printf("OK: sockets, UDP and scopes confined as ABI %d allows\n", abi)
	os.Exit(0)
}

// TestEnforceTUI runs the real EnforceTUI in a child process: storage stays
// readable but nothing can be written, created or listened on, and the
// collectors' socket still connects while others, UDP and outside signals
// are denied, as far as the kernel's ABI enforces it.
func TestEnforceTUI(t *testing.T) {
	if os.Getenv("KULA_SANDBOX_TUI_HELPER") == "1" {
		runTUIHelper()
		return
	}
	dir := t.TempDir()
	storageDir := filepath.Join(dir, "storage")
	if err := os.Mkdir(storageDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storageDir, "tier_0.dat"), []byte("tier"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"docker", "other"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(dir, sub, sub+".sock"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestEnforceTUI$")
	cmd.Env = append(os.Environ(), "KULA_SANDBOX_TUI_HELPER=1",
		"TEST_STORAGE_DIR="+storageDir,
		"TEST_DOCKER_SOCK="+filepath.Join(dir, "docker", "docker.sock"),
		"TEST_OTHER_SOCK="+filepath.Join(dir, "other", "other.sock"))
	output, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == helperSkipCode {
			t.Skipf("Landlock not enforceable in this environment:\n%s", output)
		}
		t.Fatalf("helper failed: %v\n%s", err, output)
	}
	t.Logf("helper output:\n%s", output)
}

func runTUIHelper() {
	abi, abiErr := llsyscall.LandlockGetABIVersion()
	if abiErr != nil || abi < 1 {
		fmt.Printf("SKIP: Landlock unavailable (abi=%d, err=%v)\n", abi, abiErr)
		os.Exit(helperSkipCode)
	}
	failed := false
	check := func(minABI int, what string, err error, wantDenied bool) {
		switch {
		case wantDenied && abi < minABI:
			fmt.Printf("INFO: ABI %d < %d, not checking that %s is denied\n", abi, minABI, what)
		case wantDenied && err == nil:
			fmt.Printf("FAIL: %s succeeded under ABI %d\n", what, abi)
			failed = true
		case !wantDenied && err != nil:
			fmt.Printf("FAIL: %s: %v\n", what, err)
			failed = true
		}
	}
	dial := func(network, addr string) error {
		conn, err := net.DialTimeout(network, addr, 2*time.Second)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}

	storageDir := os.Getenv("TEST_STORAGE_DIR")
	apps := config.ApplicationsConfig{
		Containers: config.ContainersConfig{Enabled: true, SocketPath: os.Getenv("TEST_DOCKER_SOCK")},
	}
	if err := EnforceTUI(storageDir, apps); err != nil {
		fmt.Printf("FAIL: EnforceTUI: %v\n", err)
		os.Exit(1)
	}

	_, err := os.ReadFile(filepath.Join(storageDir, "tier_0.dat"))
	check(1, "reading a tier file", err, false)
	_, err = os.ReadFile("/proc/self/stat")
	check(1, "reading /proc", err, false)
	f, err := os.OpenFile(filepath.Join(storageDir, "tier_0.dat"), os.O_WRONLY, 0)
	if err == nil {
		_ = f.Close()
	}
	check(1, "opening a tier file for writing", err, true)
	check(1, "creating a file in the storage directory", os.WriteFile(filepath.Join(storageDir, "new"), nil, 0o600), true)
	ln, err := net.Listen("unix", filepath.Join(storageDir, "kula.sock"))
	if err == nil {
		_ = ln.Close()
	}
	check(1, "listening on a Unix socket in the storage directory", err, true)
	// Plain TCP: Landlock does not see Multipath TCP, net.Listen's default.
	var lc net.ListenConfig
	lc.SetMultipathTCP(false)
	tcp, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err == nil {
		_ = tcp.Close()
	}
	check(4, "listening on TCP", err, true)
	check(1, "executing a program", exec.Command("/bin/true").Run(), true)
	check(1, "connecting to the container runtime socket", dial("unix", os.Getenv("TEST_DOCKER_SOCK")), false)
	check(9, "connecting to a Unix socket outside every grant", dial("unix", os.Getenv("TEST_OTHER_SOCK")), true)
	check(10, "sending UDP", dial("udp", "127.0.0.1:53"), true)
	check(6, "signalling a process outside the sandbox", syscall.Kill(os.Getppid(), 0), true)

	if failed {
		os.Exit(1)
	}
	fmt.Printf("OK: TUI sandbox assertions passed (ABI %d)\n", abi)
	os.Exit(0)
}

func TestNeedsSystemRoots(t *testing.T) {
	https := config.ApplicationsConfig{Nginx: config.NginxConfig{Enabled: true, StatusURL: "https://web/status"}}
	for _, tc := range []struct {
		name   string
		apps   config.ApplicationsConfig
		ollama config.OllamaConfig
		want   bool
	}{
		{"nothing outbound", config.ApplicationsConfig{}, config.OllamaConfig{}, false},
		{"nginx over http", config.ApplicationsConfig{Nginx: config.NginxConfig{Enabled: true, StatusURL: "http://web/status"}}, config.OllamaConfig{}, false},
		{"nginx over https", https, config.OllamaConfig{}, true},
		{"https nginx disabled", config.ApplicationsConfig{Nginx: config.NginxConfig{StatusURL: "https://web/status"}}, config.OllamaConfig{}, false},
		{"apache over https", config.ApplicationsConfig{Apache2: config.Apache2Config{Enabled: true, StatusURL: "HTTPS://web/server-status"}}, config.OllamaConfig{}, true},
		{"ollama over https", config.ApplicationsConfig{}, config.OllamaConfig{Enabled: true, URL: "https://llm:11434"}, true},
		{"postgres require", config.ApplicationsConfig{Postgres: config.PostgresConfig{Enabled: true, SSLMode: "require"}}, config.OllamaConfig{}, false},
		{"postgres verify-full", config.ApplicationsConfig{Postgres: config.PostgresConfig{Enabled: true, SSLMode: "verify-full"}}, config.OllamaConfig{}, true},
		{"postgres verify-ca", config.ApplicationsConfig{Postgres: config.PostgresConfig{Enabled: true, SSLMode: "verify-ca"}}, config.OllamaConfig{}, true},
		{"mysql require", config.ApplicationsConfig{Mysql: config.MysqlConfig{Enabled: true, SSLMode: "require"}}, config.OllamaConfig{}, false},
		{"mysql verify-ca", config.ApplicationsConfig{Mysql: config.MysqlConfig{Enabled: true, SSLMode: "verify-ca", SSLRootCert: "/etc/kula/ca.pem"}}, config.OllamaConfig{}, false},
		{"mysql verify-full", config.ApplicationsConfig{Mysql: config.MysqlConfig{Enabled: true, SSLMode: "verify-full"}}, config.OllamaConfig{}, true},
		{"mysql verify-full with a CA file", config.ApplicationsConfig{Mysql: config.MysqlConfig{Enabled: true, SSLMode: "verify-full", SSLRootCert: "/etc/kula/ca.pem"}}, config.OllamaConfig{}, false},
		{"mysql verify-full beside postgres", config.ApplicationsConfig{
			Postgres: config.PostgresConfig{Enabled: true, SSLMode: "disable"},
			Mysql:    config.MysqlConfig{Enabled: true, SSLMode: "verify-full"},
		}, config.OllamaConfig{}, true},
	} {
		if got := needsSystemRoots(tc.apps, tc.ollama); got != tc.want {
			t.Errorf("%s: needsSystemRoots = %v, want %v", tc.name, got, tc.want)
		}
	}

	// sslrootcert=system through the environment verifies against the system
	// roots whatever the configured mode.
	t.Setenv("PGSSLROOTCERT", "system")
	if !needsSystemRoots(config.ApplicationsConfig{Postgres: config.PostgresConfig{Enabled: true, SSLMode: "require"}}, config.OllamaConfig{}) {
		t.Error("PGSSLROOTCERT=system: needsSystemRoots = false, want true")
	}
}

// TestURLConnectPort pins the port each HTTP target is allowed to connect to:
// the one the client dials, so a URL without a port gets its scheme's default
// (an Ollama URL behind an HTTPS proxy on 443 used to be allowed 11434).
func TestURLConnectPort(t *testing.T) {
	for raw, want := range map[string]uint16{
		"http://localhost/status":    80,
		"https://localhost/status":   443,
		"HTTPS://localhost/status":   443,
		"http://127.0.0.1:8080/":     8080,
		"https://[::1]:8443/x":       8443,
		"http://localhost:11434":     11434,
		"https://localhost":          443,
		"http://localhost:0/":        0,
		"http://localhost:70000/":    0,
		"http://localhost:port/":     0,
		"http://local host:8080/bad": 0,
	} {
		got, ok := urlConnectPort(raw)
		if want == 0 {
			if ok {
				t.Errorf("urlConnectPort(%q) = %d, want rejected", raw, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("urlConnectPort(%q) = %d, %v, want %d", raw, got, ok, want)
		}
	}
}

// TestPickContainerSocket mirrors the collector's choice: the first candidate
// that accepts a connection, else the first that exists.
func TestPickContainerSocket(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.sock")
	dead := filepath.Join(dir, "dead.sock")
	if err := os.WriteFile(dead, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "live.sock")
	listener, err := net.Listen("unix", live)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	for _, tc := range []struct {
		candidates []string
		want       string
	}{
		{[]string{missing, dead, live}, live},
		{[]string{missing, dead}, dead},
		{[]string{missing}, ""},
	} {
		if got := pickContainerSocket(tc.candidates); got != tc.want {
			t.Errorf("pickContainerSocket(%v) = %q, want %q", tc.candidates, got, tc.want)
		}
	}
}
