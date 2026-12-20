package collector

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// TestMysqlDriverLogsThroughKulasLog: go-sql-driver/mysql logged to stderr
// through a logger of its own, each line led by its source position
// ("packets.go:60 unexpected EOF"), past Kula's log and over the TUI. The
// Config mysqlConfig builds carries Kula's logger: a line comes out prefixed,
// without the position, escaped, and once until it changes or a poll
// succeeds.
func TestMysqlDriverLogsThroughKulasLog(t *testing.T) {
	logs := captureLog(t)
	cfg := mysqlConfig("127.0.0.1", 3306, "kula", "secret", "", "disable", "", newDBTimeouts(time.Second))
	driverLog, ok := cfg.Logger.(*mysqlDriverLog)
	if !ok {
		t.Fatalf("the driver configuration logs through %T, want Kula's", cfg.Logger)
	}
	mc := newMysqlCollector("127.0.0.1", 3306, "kula", "secret", "", "disable", "", false, time.Second)
	if mc.driverLog == nil || mc.config.Logger != mc.driverLog {
		t.Fatal("the collector cannot reset the logger its configuration carries")
	}

	lines := func() []string {
		t.Helper()
		var out []string
		for _, line := range strings.Split(strings.TrimRight(logs.String(), "\n"), "\n") {
			if line != "" {
				out = append(out, line)
			}
		}
		return out
	}

	// As connection.go's log hands it over: the position, then the message.
	forged := errors.New("unexpected EOF\n2026/12/20 12:00:00 [web] forged line \x1b[31mred")
	driverLog.Print("packets.go:60 ", forged)
	driverLog.Print("packets.go:60 ", forged)
	got := lines()
	want := `[mysql] driver: unexpected EOF\n2026/12/20 12:00:00 [web] forged line \x1b[31mred`
	if len(got) != 1 || !strings.HasSuffix(got[0], want) {
		t.Fatalf("logged %q, want one line ending in %q", got, want)
	}
	if strings.Contains(logs.String(), "packets.go") {
		t.Errorf("the driver's source position reached the log: %q", logs.String())
	}

	driverLog.Print("connection.go:197 ", "closing connection:", errors.New("use of closed network connection"))
	driverLog.reset()
	driverLog.Print("packets.go:60 ", forged)
	// A server chooses the auth plugin's name: it is no position.
	driverLog.Print("could not use requested auth plugin 'a.go:1': ", "not supported")
	got = lines()[1:]
	for i, want := range []string{
		"[mysql] driver: closing connection: use of closed network connection",
		`[mysql] driver: unexpected EOF\n`,
		"[mysql] driver: could not use requested auth plugin 'a.go:1': not supported",
	} {
		if i >= len(got) || !strings.Contains(got[i], want) {
			t.Fatalf("logged %q, want line %d to hold %q", got, i, want)
		}
	}
	if len(got) != 3 {
		t.Fatalf("logged %q, want 3 lines", got)
	}
}

// TestMysqlDriverLinesOfAServerGoingAway: a server that closes connections
// mid-packet, as one shutting down does, made the driver print "packets.go:60
// unexpected EOF" to stderr at every connection attempt. The line is now
// Kula's, prefixed, and logged once while the server stays that way.
func TestMysqlDriverLinesOfAServerGoingAway(t *testing.T) {
	logs := captureLog(t)
	srv := startFakeDB(t, func(conn net.Conn) bool {
		_, _ = conn.Write([]byte{74, 0}) // half a packet header, then the connection ends
		return false
	})
	mc := newMysqlCollector("127.0.0.1", srv.port(), "kula", "secret", "", "disable", "", false, time.Second)
	for range 3 {
		mc.session.retryAt = time.Time{} // no backoff between attempts
		if got := within(t, 30*time.Second, "a poll of a server going away", func() *MysqlStats {
			return mc.poller.run(context.Background(), mc.poll)
		}); got != nil {
			t.Fatalf("a poll of a server going away returned %+v", got)
		}
	}
	got := logs.String()
	if n := strings.Count(got, "[mysql] driver: "+io.ErrUnexpectedEOF.Error()); n != 1 {
		t.Errorf("three attempts logged the driver's line %d times, want once:\n%s", n, got)
	}
	if strings.Contains(got, "packets.go") {
		t.Errorf("the driver's source position reached the log:\n%s", got)
	}
}
