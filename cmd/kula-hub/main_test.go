package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	llsyscall "github.com/landlock-lsm/go-landlock/landlock/syscall"
)

// hubCommand returns `kula-hub <args>`, run by the test binary in a directory
// of its own.
func hubCommand(t *testing.T, args ...string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMain$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "KULA_HUB_TEST_ARGS="+strings.Join(args, "\x1f"), "KULA_HUB_DIRECTORY="+t.TempDir())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	return cmd, &out
}

func TestMain(m *testing.M) {
	if args, ok := os.LookupEnv("KULA_HUB_TEST_ARGS"); ok {
		os.Exit(run(strings.Split(args, "\x1f"), os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// TestCommandLine: what a command answers, and with which exit code.
func TestCommandLine(t *testing.T) {
	for _, tc := range []struct {
		args, stdin string
		code        int
		want        string
	}{
		{"--help", "", 0, "Usage:"},
		{"serve\x1f--help", "", 0, "Usage:"},
		{"-version", "", 0, "Kula Hub v"},
		{"frob", "", 2, `unknown command "frob"`},
		{"serve\x1fnow", "", 2, `unexpected argument "now"`},
		{"hash-password", "a password\n", 0, "password_salt:"},
		{"hash-password", "\n", 1, "the password is empty"},
		{"-config\x1f/nonexistent/hub.yaml", "", 1, "cannot be created"},
	} {
		cmd, out := hubCommand(t, strings.Split(tc.args, "\x1f")...)
		cmd.Stdin = strings.NewReader(tc.stdin)
		_ = cmd.Run()
		if code := cmd.ProcessState.ExitCode(); code != tc.code || !strings.Contains(out.String(), tc.want) {
			t.Errorf("kula-hub %q: exit %d, %s; want %d with %q", tc.args, code, out, tc.code, tc.want)
		}
	}
}

// TestServeUnderTheSandbox: with the config it seeds, a confined hub reaches an
// instance on a port no grant could name before, keeps it, and stops on a
// signal with exit code 0.
func TestServeUnderTheSandbox(t *testing.T) {
	kula := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/status":
			_, _ = io.WriteString(w, `{"auth_required":false,"authenticated":true}`)
		case "/ws":
			up := websocket.Upgrader{}
			if ws, err := up.Upgrade(w, r, nil); err == nil {
				_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"ts":"2026-01-01T00:00:00Z"}`))
				_, _, _ = ws.ReadMessage()
				_ = ws.Close()
			}
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	defer kula.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	config := filepath.Join(t.TempDir(), "hub.yaml") // does not exist: seeded
	cmd, _ := hubCommand(t, "-config", config)
	logPath := filepath.Join(cmd.Dir, "log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Env = append(cmd.Env, fmt.Sprintf("KULA_HUB_PORT=%d", port))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	output := func() string {
		data, _ := os.ReadFile(logPath)
		return string(data)
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitFor(t, output, func() bool {
		resp, err := http.Get(base + "/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	req, _ := http.NewRequest("POST", base+"/api/hub/instances", strings.NewReader(`{"url":"`+kula.URL+`"}`))
	req.Header.Set("Origin", base)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("adding an instance = %d\n%s", resp.StatusCode, output())
	}
	waitFor(t, output, func() bool {
		resp, err := http.Get(base + "/api/hub/instances")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		var overview struct {
			Instances []struct{ State string }
		}
		return json.NewDecoder(resp.Body).Decode(&overview) == nil && len(overview.Instances) == 1 && overview.Instances[0].State == "online"
	})
	if version, err := llsyscall.LandlockGetABIVersion(); err == nil && version > 0 && !strings.Contains(output(), "Landlock sandbox enforced") {
		t.Errorf("the hub runs unconfined:\n%s", output())
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("stopped by SIGTERM: %v\n%s", err, output())
	}
}

func waitFor(t *testing.T, output func() string, holds func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if holds() {
			return
		}
	}
	t.Fatalf("timed out\n%s", output())
}
