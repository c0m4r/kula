package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"kula/internal/config"
	"kula/internal/storage"

	llsyscall "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// runServeMain runs main() with the arguments in KULA_TEST_SERVE_ARGS, for
// the tests that start `kula serve` in a child process.
func runServeMain() {
	flag.CommandLine = flag.NewFlagSet("kula", flag.ExitOnError)
	os.Args = append([]string{"kula"}, strings.Split(os.Getenv("KULA_TEST_SERVE_ARGS"), "\x1f")...)
	main()
	os.Exit(0)
}

// startKula starts `kula <args>` in a child process (main in the test
// binary, entered through the named test) and returns it with the file its
// log goes to.
func startKula(t *testing.T, testName, dir string, args ...string) (*exec.Cmd, string) {
	t.Helper()
	logPath := filepath.Join(dir, "kula.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }()
	cmd := exec.Command(os.Args[0], "-test.run=^"+testName+"$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "KULA_TEST_SERVE_ARGS="+strings.Join(args, "\x1f"))
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd, logPath
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fakeTargets records which fake servers Kula reached.
type fakeTargets struct {
	mu   sync.Mutex
	seen map[string]string
}

func (f *fakeTargets) hit(name, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.seen[name]; !ok {
		f.seen[name] = detail
	}
}

func (f *fakeTargets) missing(names []string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var missing []string
	for _, name := range names {
		if _, ok := f.seen[name]; !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

// serveHTTP answers HTTP on ln, recording each request under name.
func (f *fakeTargets) serveHTTP(t *testing.T, name string, ln net.Listener, body string) {
	t.Helper()
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.hit(name, r.URL.Path)
			_, _ = io.WriteString(w, body)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// acceptAndClose records each connection to ln under name and closes it: a
// database server that refuses the handshake.
func (f *fakeTargets) acceptAndClose(t *testing.T, name string, ln net.Listener) {
	t.Helper()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.hit(name, conn.LocalAddr().String())
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
}

func listenTCP(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func listenUnix(t *testing.T, path string) net.Listener {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func portOf(ln net.Listener) int { return ln.Addr().(*net.TCPAddr).Port }

// TestServeUnderTheSandbox runs `kula serve` with every collector and listener
// pointed at fakes outside its sandbox, and checks each is still reached
// under the rules the kernel enforces: the container runtime socket (in a
// directory of its own, and as a file in a shared directory), PostgreSQL and
// MySQL over TCP and over a Unix socket, nginx and Apache2 status pages by IP
// and by a hosts-file name, the custom-metrics socket, the web server on a
// Unix socket, on TCP and over HTTPS (web.tls, with a certificate and key it
// reads under the sandbox, and with the self-signed one it makes there; a
// plain request to that port is redirected), /metrics, the Ollama proxy at
// localhost, tier writes and the session file written at shutdown.
func TestServeUnderTheSandbox(t *testing.T) {
	if os.Getenv("KULA_TEST_SERVE_ARGS") != "" {
		runServeMain()
	}
	if testing.Short() {
		t.Skip("starts kula serve four times")
	}

	for _, variant := range []string{"web on a Unix socket", "web on TCP", "web over HTTPS", "web over HTTPS with its own certificate"} {
		t.Run(variant, func(t *testing.T) {
			unixWeb := variant == "web on a Unix socket"
			selfSigned := variant == "web over HTTPS with its own certificate"
			https := variant == "web over HTTPS" || selfSigned
			dir := t.TempDir()
			storageDir := filepath.Join(dir, "storage")
			fakes := &fakeTargets{seen: map[string]string{}}

			// Container runtime: a socket in a directory of its own, or
			// one directly in the shared temporary directory.
			dockerSock := filepath.Join(dir, "docker", "docker.sock")
			if !unixWeb {
				dockerSock = filepath.Join(os.TempDir(), fmt.Sprintf("kula-e2e-%d-%s-docker.sock", os.Getpid(), filepath.Base(dir)))
			}
			fakes.serveHTTP(t, "containers", listenUnix(t, dockerSock), "[]")

			// Databases: PostgreSQL over TCP and MySQL over a socket, or
			// the other way round.
			var pgHost, mysqlHost string
			var pgPort, mysqlPort int
			if unixWeb {
				ln := listenTCP(t)
				pgHost, pgPort = "127.0.0.1", portOf(ln)
				fakes.acceptAndClose(t, "postgres", ln)
				mysqlHost = filepath.Join(dir, "mysqld", "mysqld.sock")
				fakes.acceptAndClose(t, "mysql", listenUnix(t, mysqlHost))
			} else {
				pgHost = filepath.Join(dir, "postgresql")
				fakes.acceptAndClose(t, "postgres", listenUnix(t, filepath.Join(pgHost, ".s.PGSQL.5432")))
				ln := listenTCP(t)
				mysqlHost, mysqlPort = "localhost", portOf(ln)
				fakes.acceptAndClose(t, "mysql", ln)
			}

			// Status pages, one by IP and one by a hosts-file name.
			nginxLn, apacheLn := listenTCP(t), listenTCP(t)
			fakes.serveHTTP(t, "nginx", nginxLn, "Active connections: 1 \nserver accepts handled requests\n 1 1 1 \nReading: 0 Writing: 1 Waiting: 0 \n")
			fakes.serveHTTP(t, "apache2", apacheLn, "Total Accesses: 10\nTotal kBytes: 1\nBusyWorkers: 1\nIdleWorkers: 2\n")
			nginxURL := fmt.Sprintf("http://127.0.0.1:%d/status", portOf(nginxLn))
			apacheURL := fmt.Sprintf("http://localhost:%d/server-status?auto", portOf(apacheLn))
			if !unixWeb {
				nginxURL = fmt.Sprintf("http://localhost:%d/status", portOf(nginxLn))
				apacheURL = fmt.Sprintf("http://127.0.0.1:%d/server-status?auto", portOf(apacheLn))
			}

			ollamaLn := listenTCP(t)
			fakes.serveHTTP(t, "ollama", ollamaLn, `{"models":[{"name":"e2e-model:latest"}]}`)

			webSock := filepath.Join(dir, "run", "kula.sock")
			if err := os.Mkdir(filepath.Dir(webSock), 0o700); err != nil {
				t.Fatal(err)
			}
			webListen := fmt.Sprintf("  unix_socket: %q\n", webSock)
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", webSock)
				},
			}}
			base := "http://kula"
			if !unixWeb {
				ln := listenTCP(t)
				port := portOf(ln)
				_ = ln.Close()
				webListen = fmt.Sprintf("  listen: 127.0.0.1\n  port: %d\n", port)
				client = &http.Client{Timeout: 5 * time.Second}
				base = fmt.Sprintf("http://127.0.0.1:%d", port)
			}
			// The certificate is the test's, in a directory of its own that
			// the sandbox grants, or one Kula makes in its storage directory.
			tlsDir := filepath.Join(dir, "tls")
			plainBase := base
			// name is what the certificate is verified for, when that is not
			// the address in the URL.
			trusting := func(roots *x509.CertPool, name string) *http.Client {
				return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
					TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: name, MinVersion: tls.VersionTLS13},
				}}
			}
			if https {
				webListen += "  tls:\n    enabled: true\n"
				if !selfSigned {
					certPath, keyPath, roots := writeTestCertificate(t, tlsDir)
					webListen += fmt.Sprintf("    cert: %q\n    key: %q\n", certPath, keyPath)
					client = trusting(roots, "")
				}
				base = "https" + strings.TrimPrefix(base, "http")
			}

			configPath := filepath.Join(dir, "config.yaml")
			cfg := fmt.Sprintf(`storage:
  directory: %q
  tiers:
    - resolution: 1s
      max_size: 1MB
    - resolution: 1m
      max_size: 1MB
    - resolution: 5m
      max_size: 1MB
web:
%s  prometheus_metrics:
    enabled: true
applications:
  containers:
    enabled: true
    socket_path: %q
  postgres:
    enabled: true
    host: %q
    port: %d
    user: kula
    dbname: postgres
    sslmode: disable
  mysql:
    enabled: true
    host: %q
    port: %d
    user: kula
  nginx:
    enabled: true
    status_url: %q
  apache2:
    enabled: true
    status_url: %q
  custom:
    e2e:
      - name: value
        unit: x
        max: 100
ollama:
  enabled: true
  url: "http://localhost:%d"
`, storageDir, webListen, dockerSock, pgHost, pgPort, mysqlHost, mysqlPort, nginxURL, apacheURL, portOf(ollamaLn))
			if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}

			cmd, logPath := startKula(t, "TestServeUnderTheSandbox", dir, "-config", configPath, "serve")
			get := func(path string) (int, string, error) {
				resp, err := client.Get(base + path)
				if err != nil {
					return 0, "", err
				}
				defer func() { _ = resp.Body.Close() }()
				body, err := io.ReadAll(resp.Body)
				return resp.StatusCode, string(body), err
			}
			waitFor := func(what string, ok func() bool) {
				t.Helper()
				deadline := time.Now().Add(20 * time.Second)
				for !ok() {
					if time.Now().After(deadline) {
						t.Fatalf("timed out waiting for %s\nlog:\n%s", what, readLog(t, logPath))
					}
					if cmd.ProcessState != nil {
						t.Fatalf("kula exited waiting for %s\nlog:\n%s", what, readLog(t, logPath))
					}
					time.Sleep(100 * time.Millisecond)
				}
			}

			if selfSigned {
				// Kula writes its certificate under the sandbox, then serves.
				waitFor("the self-signed certificate", func() bool {
					data, err := os.ReadFile(filepath.Join(storageDir, "tls", "cert.pem"))
					roots := x509.NewCertPool()
					if err != nil || !roots.AppendCertsFromPEM(data) {
						return false
					}
					// It names no address of the host: a client asks for
					// the name it carries on every host.
					client = trusting(roots, "kula.local")
					return true
				})
			}
			waitFor("the web server", func() bool {
				code, _, err := get("/health")
				return err == nil && code == http.StatusOK
			})
			if https {
				// A plain request to the HTTPS port is sent on to https.
				plain := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				}}
				resp, err := plain.Get(plainBase + "/health")
				if err != nil {
					t.Fatalf("a plain request to the HTTPS port: %v\nlog:\n%s", err, readLog(t, logPath))
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != base+"/health" {
					t.Errorf("a plain request to the HTTPS port was answered %d, Location %q; want a redirect to %s/health",
						resp.StatusCode, resp.Header.Get("Location"), base)
				}
			}
			targets := []string{"containers", "postgres", "mysql", "nginx", "apache2"}
			waitFor("every collector to reach its target", func() bool { return len(fakes.missing(targets)) == 0 })

			// The custom-metrics socket, which Kula created in its storage
			// directory, takes a reading from outside.
			waitFor("the custom-metrics socket", func() bool {
				conn, err := net.Dial("unix", filepath.Join(storageDir, "kula.sock"))
				if err != nil {
					return false
				}
				defer func() { _ = conn.Close() }()
				_, err = io.WriteString(conn, `{"custom":{"e2e":[{"value":42}]}}`+"\n")
				return err == nil
			})
			waitFor("the custom metric in /metrics", func() bool {
				code, body, err := get("/metrics")
				return err == nil && code == http.StatusOK && strings.Contains(body, `source="e2e",name="value"} 42`)
			})

			// The Ollama proxy reaches its backend at localhost.
			code, body, err := get("/api/ollama/models")
			if err != nil || code != http.StatusOK || !strings.Contains(body, "e2e-model:latest") {
				t.Errorf("GET /api/ollama/models = %d %q, %v; want the fake backend's model\nlog:\n%s", code, body, err, readLog(t, logPath))
			}

			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			switch code := waitExit(cmd, 20*time.Second); code {
			case 0:
			case -1:
				t.Fatalf("kula serve did not stop\nlog:\n%s", readLog(t, logPath))
			default:
				t.Errorf("kula serve exited with status %d", code)
			}

			logText := readLog(t, logPath)
			if abi, err := llsyscall.LandlockGetABIVersion(); err == nil && abi >= 1 && !strings.Contains(logText, "Landlock sandbox enforced") {
				t.Errorf("the sandbox was not enforced:\n%s", logText)
			}
			// The certificate's directory is the one grant web.tls adds,
			// and none for the certificate Kula keeps in its own storage.
			if granted := strings.Contains(logText, " "+tlsDir+"/[ro]"); granted != (https && !selfSigned) {
				t.Errorf("the certificate's directory is granted: %v, want %v:\n%s", granted, https && !selfSigned, logText)
			}
			if served := strings.Contains(logText, "TLS 1.3 only, with the certificate for "); served != https {
				t.Errorf("HTTPS announced in the log: %v, want %v:\n%s", served, https, logText)
			}
			if made := strings.Contains(logText, "Made a self-signed TLS certificate: there was none"); made != selfSigned {
				t.Errorf("a self-signed certificate made: %v, want %v:\n%s", made, selfSigned, logText)
			}
			if selfSigned {
				if info, err := os.Stat(filepath.Join(storageDir, "tls", "key.pem")); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("the self-signed key: %v, mode %v; want 0600", err, info.Mode().Perm())
				}
			}
			scanner := bufio.NewScanner(strings.NewReader(logText))
			for scanner.Scan() {
				if line := scanner.Text(); strings.Contains(line, "permission denied") || strings.Contains(line, "operation not permitted") {
					t.Errorf("denied under the sandbox: %s", line)
				}
			}
			for _, name := range []string{"tier_0.dat", "sessions.json"} {
				if info, err := os.Stat(filepath.Join(storageDir, name)); err != nil || info.Size() == 0 {
					t.Errorf("%s not written under the sandbox: %v", name, err)
				}
			}
			if _, err := os.Stat(webSock); unixWeb && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("web socket not removed at shutdown: %v", err)
			}
		})
	}
}

// writeTestCertificate writes a self-signed certificate for 127.0.0.1 and its
// key into dir, and returns their paths and a pool that trusts it.
func writeTestCertificate(t *testing.T, dir string) (certPath, keyPath string, roots *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "kula e2e"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	certPath, keyPath = filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	for path, block := range map[string]*pem.Block{
		certPath: {Type: "CERTIFICATE", Bytes: der},
		keyPath:  {Type: "PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	roots.AddCert(cert)
	return certPath, keyPath, roots
}

// waitExit waits up to timeout for cmd to exit and returns its exit status,
// or -1 after killing it when it is still running.
func waitExit(cmd *exec.Cmd, timeout time.Duration) int {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		if err != nil {
			return -2
		}
		return 0
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
		return -1
	}
}

// TestServeOpensStorageUnderTheSandbox: `kula serve` applies its sandbox
// before it opens storage, so whatever opening the tier files does —
// parsing headers, migrating, rebuilding seek indexes — already runs
// confined. The child records the order of the two steps.
func TestServeOpensStorageUnderTheSandbox(t *testing.T) {
	if os.Getenv("KULA_TEST_SERVE_ARGS") != "" {
		enforced := false
		enforce := enforceSandbox
		enforceSandbox = func(configPath, storageDir string, webCfg config.WebConfig, appCfg config.ApplicationsConfig, ollamaCfg config.OllamaConfig) error {
			err := enforce(configPath, storageDir, webCfg, appCfg, ollamaCfg)
			enforced = err == nil
			return err
		}
		openStore = openStoreAndExit(&enforced)
		runServeMain()
	}

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf("storage:\n  directory: %q\nweb:\n  unix_socket: %q\napplications:\n  containers:\n    enabled: false\n",
		filepath.Join(dir, "storage"), filepath.Join(dir, "run", "kula.sock"))
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd, logPath := startKula(t, "TestServeOpensStorageUnderTheSandbox", dir, "-config", configPath, "serve")
	code := waitExit(cmd, 10*time.Second)
	if logText := readLog(t, logPath); code != 0 || !strings.Contains(logText, "storage opened, sandbox enforced before: true") {
		t.Errorf("exit %d; want storage opened only once the sandbox is enforced:\n%s", code, logText)
	}
}

// openStoreAndExit replaces openStore in a child process: it reports whether
// the sandbox was enforced before storage opened, then exits.
func openStoreAndExit(enforced *bool) func(config.StorageConfig) (*storage.Store, error) {
	return func(config.StorageConfig) (*storage.Store, error) {
		fmt.Printf("storage opened, sandbox enforced before: %v\n", *enforced)
		os.Exit(0)
		return nil, nil
	}
}

// TestServeLeavesOutAGrantThatCannotBeApplied: a grant the config asks for
// that cannot be applied — a PostgreSQL socket directory that is a regular
// file — is logged with its setting and left out, and Kula starts under the
// rest of the sandbox.
func TestServeLeavesOutAGrantThatCannotBeApplied(t *testing.T) {
	if os.Getenv("KULA_TEST_SERVE_ARGS") != "" {
		enforced := false
		enforce := enforceSandbox
		enforceSandbox = func(configPath, storageDir string, webCfg config.WebConfig, appCfg config.ApplicationsConfig, ollamaCfg config.OllamaConfig) error {
			err := enforce(configPath, storageDir, webCfg, appCfg, ollamaCfg)
			enforced = err == nil
			return err
		}
		openStore = openStoreAndExit(&enforced)
		runServeMain()
	}
	if abi, err := llsyscall.LandlockGetABIVersion(); err != nil || abi < 1 {
		t.Skip("no Landlock in this kernel: Kula starts unconfined by design")
	}

	dir := t.TempDir()
	notADir := filepath.Join(dir, "postgresql")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf(`storage:
  directory: %q
web:
  unix_socket: %q
applications:
  postgres:
    enabled: true
    host: %q
    port: 0
`, filepath.Join(dir, "storage"), filepath.Join(dir, "run", "kula.sock"), notADir)
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd, logPath := startKula(t, "TestServeLeavesOutAGrantThatCannotBeApplied", dir, "-config", configPath, "serve")
	code := waitExit(cmd, 15*time.Second)
	logText := readLog(t, logPath)
	if code != 0 || !strings.Contains(logText, "storage opened, sandbox enforced before: true") {
		t.Errorf("exit %d; want storage opened under the sandbox:\n%s", code, logText)
	}
	if !strings.Contains(logText, "Warning: sandbox: applications.postgres.host: ") ||
		!strings.Contains(logText, "Landlock sandbox enforced") {
		t.Errorf("want a warning naming applications.postgres.host, then the sandbox enforced:\n%s", logText)
	}
}

// TestServeStartsWhenTheSandboxCannotBeEnforced: a sandbox the kernel refuses,
// such as under a container's syscall filter that denies Landlock, leaves Kula
// unconfined with a warning, and Kula starts.
func TestServeStartsWhenTheSandboxCannotBeEnforced(t *testing.T) {
	if os.Getenv("KULA_TEST_SERVE_ARGS") != "" {
		enforced := false
		enforceSandbox = func(string, string, config.WebConfig, config.ApplicationsConfig, config.OllamaConfig) error {
			return errors.New("sandbox: enforcing landlock: operation not permitted")
		}
		openStore = openStoreAndExit(&enforced)
		runServeMain()
	}

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf("storage:\n  directory: %q\nweb:\n  enabled: false\napplications:\n  containers:\n    enabled: false\n",
		filepath.Join(dir, "storage"))
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd, logPath := startKula(t, "TestServeStartsWhenTheSandboxCannotBeEnforced", dir, "-config", configPath, "serve")
	code := waitExit(cmd, 10*time.Second)
	logText := readLog(t, logPath)
	if code != 0 || !strings.Contains(logText, "storage opened, sandbox enforced before: false") ||
		!strings.Contains(logText, "Warning: Landlock sandbox not enforced, Kula runs unconfined: sandbox: enforcing landlock: operation not permitted") {
		t.Errorf("exit %d; want a warning and Kula started unconfined:\n%s", code, logText)
	}
}

// TestServeThatCannotServeHTTPSClosesItsStore: a certificate Kula cannot
// present ends `kula serve` with status 1 before it collects anything or
// says that it started, and with the store closed, which the seek indexes it
// saves then show. The web server used to fail on a goroutine of its own,
// after "started", and to exit from there, the tiers left as they were.
//
// The key here is a directory, which the sandbox refuses to open as
// "permission denied": the error says what is wrong with the path all the
// same.
func TestServeThatCannotServeHTTPSClosesItsStore(t *testing.T) {
	if os.Getenv("KULA_TEST_SERVE_ARGS") != "" {
		runServeMain()
	}

	dir := t.TempDir()
	certPath, _, _ := writeTestCertificate(t, filepath.Join(dir, "tls"))
	keyDir := filepath.Join(dir, "tls", "key")
	if err := os.Mkdir(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ln := listenTCP(t)
	port := portOf(ln)
	_ = ln.Close()
	storageDir := filepath.Join(dir, "storage")
	configPath := filepath.Join(dir, "config.yaml")
	cfg := fmt.Sprintf("storage:\n  directory: %q\nweb:\n  listen: 127.0.0.1\n  port: %d\n  tls:\n    enabled: true\n    cert: %q\n    key: %q\napplications:\n  containers:\n    enabled: false\n",
		storageDir, port, certPath, keyDir)
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd, logPath := startKula(t, "TestServeThatCannotServeHTTPSClosesItsStore", dir, "-config", configPath, "serve")
	code := waitExit(cmd, 15*time.Second)
	logText := readLog(t, logPath)
	if want := "Web server error: web.tls.key: " + keyDir + " is not a regular file"; code != 1 || !strings.Contains(logText, want) {
		t.Errorf("exit %d; want 1 and %q in the log:\n%s", code, want, logText)
	}
	if strings.Contains(logText, "started (collecting") {
		t.Errorf("Kula said that it started, and did not:\n%s", logText)
	}
	if _, err := os.Stat(filepath.Join(storageDir, "tier_0.idx")); err != nil {
		t.Errorf("the store was not closed, its seek index is not saved: %v\n%s", err, logText)
	}
}
