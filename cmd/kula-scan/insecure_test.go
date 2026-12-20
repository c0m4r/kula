package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// TestInsecureIsRecorded: a scan made with -insecure judged whoever answered
// at the address, and its report must say so in every format, not only in
// TLS-004's detail: a line under the text report's heading, a warning on
// stderr that names what was sent there, and options.insecure in the JSON,
// JUnit and SARIF reports.
func TestInsecureIsRecorded(t *testing.T) {
	ts := httptest.NewUnstartedServer(newKulaMock(false, false))
	ts.Config.ErrorLog = discardLog()
	ts.StartTLS()
	defer ts.Close()

	code, stdout, stderr := runCaptured(t, "-insecure", "-only", "headers", "-no-color",
		"-H", "X-Access-Token: hunter2", "-metrics-token", "s3cret", ts.URL)
	if code == exitUsage {
		t.Fatalf("exit %d; stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stdout, "\n"+insecureNote+"\n") {
		t.Errorf("the text report does not say the scan was made with -insecure:\n%s", stdout)
	}
	for _, want := range []string{"WARNING: INSECURE MODE", "does not know whom it speaks to", "the metrics token and the -H header values"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr does not say %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "the password") {
		t.Errorf("stderr names a password the run does not have:\n%s", stderr)
	}
	if strings.Contains(stdout+stderr, "hunter2") || strings.Contains(stdout+stderr, "s3cret") {
		t.Errorf("a secret is printed:\n%s\n%s", stdout, stderr)
	}

	_, stdout, _ = runCaptured(t, "-insecure", "-only", "headers", "-json", ts.URL)
	if !decodeReport(t, stdout).Options.Insecure {
		t.Errorf("the JSON report's options.insecure is not true:\n%s", stdout)
	}
	_, stdout, _ = runCaptured(t, "-insecure", "-only", "headers", "-format", "junit", ts.URL)
	if got := parseJUnit(t, stdout).properties()["options.insecure"]; got != "true" {
		t.Errorf("JUnit property options.insecure = %q, want true", got)
	}
	_, stdout, _ = runCaptured(t, "-insecure", "-only", "headers", "-format", "sarif", ts.URL)
	if got := sarifPath(parseSARIF(t, stdout), "runs", 0, "invocations", 0, "properties", "options", "insecure"); got != true {
		t.Errorf("SARIF options.insecure = %v, want true", got)
	}

	// Without the flag nothing says so; nor over plain HTTP, where there is
	// no certificate to skip, though the option is still recorded.
	plain := httptest.NewServer(newKulaMock(false, false))
	defer plain.Close()
	code, stdout, stderr = runCaptured(t, "-insecure", "-only", "headers", "-no-color", plain.URL)
	if strings.Contains(stdout, "-insecure:") || strings.Contains(stderr, "INSECURE") {
		t.Errorf("exit %d: -insecure over plain HTTP is reported as a scan of an unverified peer:\n%s\n%s", code, stdout, stderr)
	}
	_, stdout, _ = runCaptured(t, "-insecure", "-only", "headers", "-json", plain.URL)
	if !decodeReport(t, stdout).Options.Insecure {
		t.Errorf("options.insecure is not recorded over plain HTTP:\n%s", stdout)
	}
	_, stdout, _ = runCaptured(t, "-only", "headers", "-json", plain.URL)
	if decodeReport(t, stdout).Options.Insecure {
		t.Errorf("options.insecure is true without -insecure:\n%s", stdout)
	}
}

// TestInsecureBannerNamesWhatIsSent: the warning lists the secrets the run
// carries, and none it does not.
func TestInsecureBannerNamesWhatIsSent(t *testing.T) {
	for _, tc := range []struct {
		password, token, headers bool
		want                     string
	}{
		{false, false, false, "judges whoever answers at the address. TLS-004"},
		{true, false, false, "who is sent the password. TLS-004"},
		{true, true, false, "who is sent the password and the metrics token. TLS-004"},
		{true, true, true, "who is sent the password, the metrics token and the -H header values. TLS-004"},
	} {
		if got := insecureBanner(tc.password, tc.token, tc.headers); !strings.Contains(got, tc.want) {
			t.Errorf("insecureBanner(%v, %v, %v) = %q, want it to say %q", tc.password, tc.token, tc.headers, got, tc.want)
		}
	}
}
