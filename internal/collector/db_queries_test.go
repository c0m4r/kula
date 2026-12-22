package collector

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sql-driver/mysql"
)

// fakeSQL is a database server for the statements the collectors themselves
// send: query answers one, its white space collapsed, with rows, or with an
// error as a server does that does not know it. exec is told of the others.
type fakeSQL struct {
	query func(query string, args []any) (*fakeSQLRows, error)
	exec  func(statement string) error
}

func (s *fakeSQL) Connect(context.Context) (driver.Conn, error) { return fakeSQLConn{s}, nil }
func (s *fakeSQL) Driver() driver.Driver                        { return fakeDBDriver{} }

type fakeSQLConn struct{ srv *fakeSQL }

func (fakeSQLConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (fakeSQLConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (fakeSQLConn) Close() error                        { return nil }

func (c fakeSQLConn) ExecContext(_ context.Context, statement string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), c.srv.exec(statement)
}

func (c fakeSQLConn) QueryContext(_ context.Context, query string, named []driver.NamedValue) (driver.Rows, error) {
	var args []any
	for _, arg := range named {
		args = append(args, arg.Value)
	}
	rows, err := c.srv.query(strings.Join(strings.Fields(query), " "), args)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

type fakeSQLRows struct {
	columns []string
	rows    [][]driver.Value
}

func fakeRow(values ...driver.Value) *fakeSQLRows {
	return &fakeSQLRows{columns: make([]string, len(values)), rows: [][]driver.Value{values}}
}

func (r *fakeSQLRows) Columns() []string { return r.columns }
func (r *fakeSQLRows) Close() error      { return nil }

func (r *fakeSQLRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

// pgFigures are the counters of a fake PostgreSQL server by the name of their
// column, or an error for a column its version does not have.
type pgFigures map[string]int64

var pgFigureName = regexp.MustCompile(`COALESCE\(\(?(?:SELECT )?(?:SUM\()?([a-z_]+)`)

// row answers a query that reads counters, each in a COALESCE of its own, in
// the order the query names them.
func (f pgFigures) row(query string) (*fakeSQLRows, error) {
	var row []driver.Value
	for _, m := range pgFigureName.FindAllStringSubmatch(query, -1) {
		value, ok := f[m[1]]
		if !ok {
			return nil, fmt.Errorf("column %q does not exist", m[1])
		}
		row = append(row, value)
	}
	return fakeRow(row...), nil
}

// TestPostgresPollReadsEveryFigure polls a fake server of each kind twice, 2 s
// apart, and pins every figure to the column it comes from. Every counter
// grows by an amount of its own. The background writer's counters moved in
// PostgreSQL 17; a standby reports its lag in place of its standbys.
func TestPostgresPollReadsEveryFigure(t *testing.T) {
	want := PostgresStats{
		ActiveConns: 1, IdleConns: 2, IdleInTxConns: 3, WaitingConns: 4, MaxConns: 100,
		TxCommitPS: 10, TxRollbackPS: 2, TupFetchedPS: 3, TupReturnedPS: 4, TupInsertedPS: 5, TupUpdatedPS: 6, TupDeletedPS: 7,
		BlksReadPS: 25, BlksHitPS: 100, BlksHitPct: 85, DeadlocksPS: 1,
		DeadTuples: 11, LiveTuples: 1100, AutovacuumCount: 12, BufCheckpointPS: 30, BufBackendPS: 40, DBSizeBytes: 8_000_000,
	}
	primary, standby := want, want
	primary.ReplicaCount = 2
	standby.IsInRecovery, standby.ReplicationLagBytes, standby.ReplicationLagSeconds = true, 4096, 1.23

	modern := []string{"SET tcp_user_timeout = 30000", "SET idle_session_timeout = 60000", "SET client_connection_check_interval = 5000"}
	for _, tt := range []struct {
		name       string
		version    int64
		inRecovery bool
		settings   []string
		want       PostgresStats
	}{
		{"a primary of version 17", 170004, false, modern, primary},
		{"a primary of version 13", 130014, false, modern[:1], primary},
		{"a standby of version 11", 110022, true, nil, standby},
	} {
		t.Run(tt.name, func(t *testing.T) {
			figures := pgFigures{
				"xact_commit": 1000, "xact_rollback": 2000, "tup_fetched": 3000, "tup_returned": 4000, "tup_inserted": 5000,
				"tup_updated": 6000, "tup_deleted": 7000, "blks_read": 100, "blks_hit": 650, "deadlocks": 8000,
				"n_dead_tup": 11, "n_live_tup": 1100, "autovacuum_count": 12,
			}
			checkpoints, backends := "buffers_checkpoint", "buffers_backend"
			if tt.version >= 170000 {
				checkpoints, backends = "buffers_written", "writes"
			}
			figures[checkpoints], figures[backends] = 9000, 9500

			var settings []string
			srv := &fakeSQL{
				exec: func(statement string) error {
					settings = append(settings, statement)
					return nil
				},
				query: func(query string, args []any) (*fakeSQLRows, error) {
					switch {
					case strings.Contains(query, "pg_backend_pid()"):
						return fakeRow(int64(4242), "2026-01-01 00:00:00+00", tt.version), nil
					case strings.Contains(query, "FROM pg_stat_activity"):
						return fakeRow(int64(1), int64(2), int64(3), int64(4)), nil // active, idle, idle in transaction, waiting
					case query == "SHOW max_connections":
						return fakeRow("100"), nil
					case strings.Contains(query, "FROM pg_stat_database") && !slices.Equal(args, []any{"app"}),
						strings.Contains(query, "pg_database_size") && !slices.Equal(args, []any{"app"}):
						return nil, fmt.Errorf("asked about the database %q", args)
					case strings.Contains(query, "pg_database_size"):
						return fakeRow(int64(8_000_000)), nil
					case query == "SELECT pg_is_in_recovery()":
						return fakeRow(tt.inRecovery), nil
					case strings.Contains(query, "pg_wal_lsn_diff"):
						return fakeRow(int64(4096), 1.2345), nil
					case strings.Contains(query, "FROM pg_stat_replication"):
						return fakeRow(int64(2)), nil
					}
					return figures.row(query)
				},
			}
			clock := time.Unix(1_800_000_000, 0)
			pc := newPostgresCollector("localhost", 5432, "kula", "", "app", "disable", false, time.Second)
			pc.session.connector = srv
			pc.session.now = func() time.Time { return clock }
			pc.session.logf = sessionLog(t)
			defer pc.session.release()

			if first := pc.poll(t.Context()); first == nil || first.TxCommitPS != 0 || first.BufCheckpointPS != 0 {
				t.Fatalf("first poll: %+v, want figures without rates", first)
			}
			if !slices.Equal(settings, tt.settings) {
				t.Errorf("session settings %q, want %q", settings, tt.settings)
			}
			growth := pgFigures{
				"xact_commit": 20, "xact_rollback": 4, "tup_fetched": 6, "tup_returned": 8, "tup_inserted": 10, "tup_updated": 12,
				"tup_deleted": 14, "blks_read": 50, "blks_hit": 200, "deadlocks": 2, checkpoints: 60, backends: 80,
			}
			for name, by := range growth {
				figures[name] += by
			}
			clock = clock.Add(2 * time.Second)
			if got := pc.poll(t.Context()); got == nil || *got != tt.want {
				t.Errorf("second poll\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// mysqlFake is a fakeSQL server's state for the MySQL collector.
type mysqlFake struct {
	version   string
	started   time.Time
	status    map[string]string
	replica   *fakeSQLRows     // of the statement that names replicas as its version does
	replicas  int              // connected to it
	processes map[int64]string // the user of each connection
	statement []string         // executed
}

// server answers as a MySQL server does, or, by its version, as a MariaDB
// server older than 10.5 does, which knows only SHOW SLAVE STATUS and HOSTS.
func (m *mysqlFake) server() *fakeSQL {
	status, hosts := "SHOW REPLICA STATUS", "SHOW REPLICAS"
	if strings.Contains(m.version, "MariaDB") {
		status, hosts = "SHOW SLAVE STATUS", "SHOW SLAVE HOSTS"
	}
	return &fakeSQL{
		exec: func(statement string) error {
			m.statement = append(m.statement, statement)
			return nil
		},
		query: func(query string, args []any) (*fakeSQLRows, error) {
			switch query {
			case "SELECT CONNECTION_ID(), VERSION()":
				return fakeRow(int64(42), m.version), nil
			case "SELECT USER FROM information_schema.PROCESSLIST WHERE ID = CONNECTION_ID()":
				return fakeRow("kula"), nil
			case "SHOW GLOBAL STATUS LIKE 'Uptime'":
				return fakeRow("Uptime", fmt.Sprint(int64(time.Since(m.started).Seconds()))), nil
			case "SELECT UNIX_TIMESTAMP()":
				return fakeRow(time.Now().Unix()), nil
			case "SHOW GLOBAL STATUS":
				rows := &fakeSQLRows{columns: []string{"Variable_name", "Value"}}
				for name, value := range m.status {
					rows.rows = append(rows.rows, []driver.Value{name, value})
				}
				return rows, nil
			case "SELECT @@max_connections":
				return fakeRow("151"), nil
			case status:
				if m.replica == nil {
					return &fakeSQLRows{columns: []string{"Replica_IO_State"}}, nil
				}
				return &fakeSQLRows{columns: m.replica.columns, rows: slices.Clone(m.replica.rows)}, nil
			case hosts:
				return &fakeSQLRows{columns: []string{"Server_Id"}, rows: make([][]driver.Value, m.replicas)}, nil
			case "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE ID = ? AND USER = ?":
				var n int64
				if user, ok := m.processes[args[0].(int64)]; ok && user == args[1].(string) {
					n = 1
				}
				return fakeRow(n), nil
			}
			return nil, &mysql.MySQLError{Number: 1064, Message: "You have an error in your SQL syntax"}
		},
	}
}

// TestMysqlPollReadsEveryFigure polls a fake server of each kind twice, 2 s
// apart, and pins every figure to the status variable or column it comes from.
// Every counter grows by an amount of its own. Without replication, and where
// the server says NULL, the replica's delay is -1.
func TestMysqlPollReadsEveryFigure(t *testing.T) {
	want := MysqlStats{
		ThreadsConnected: 5, ThreadsRunning: 2, ThreadsCached: 3, MaxConnections: 151,
		QueriesPS: 50, ComSelectPS: 30, ComInsertPS: 10, ComUpdatePS: 5, ComDeletePS: 2, SlowQueriesPS: 1,
		InnodbBufferPoolHitPct: 92.5, InnodbBPReadsPS: 25, TableLocksWaitedPS: 3, RowLockWaitsPS: 4, ReplicaSecondsBehind: -1,
	}
	replica, broken := want, want
	replica.ReplicaIORunning, replica.ReplicaSQLRunning, replica.ReplicaSecondsBehind = true, true, 7
	replica.IOState = "Waiting for source to send event"
	broken.ReplicaIORunning, broken.LastIOErrno, broken.LastSQLErrno, broken.IOState = true, 2003, 1062, "Queueing master event"
	broken.ReplicaCount = 2

	for _, tt := range []struct {
		name    string
		server  mysqlFake
		setting string
		want    MysqlStats
	}{
		{"MySQL without replication", mysqlFake{version: "8.4.3"}, "SET SESSION max_execution_time = 5000", want},
		{"a MySQL replica", mysqlFake{version: "8.4.3", replica: &fakeSQLRows{
			columns: []string{"Replica_IO_State", "Source_Host", "Replica_IO_Running", "Replica_SQL_Running", "Last_IO_Errno", "Last_SQL_Errno", "Seconds_Behind_Source"},
			rows:    [][]driver.Value{{"Waiting for source to send event", "db1", "Yes", "Yes", "0", "0", "7"}},
		}}, "SET SESSION max_execution_time = 5000", replica},
		{"an older MariaDB whose replication stopped", mysqlFake{version: "10.4.34-MariaDB-log", replicas: 2, replica: &fakeSQLRows{
			columns: []string{"Slave_IO_State", "Master_Host", "Slave_IO_Running", "Slave_SQL_Running", "Last_IO_Errno", "Last_SQL_Errno", "Seconds_Behind_Master"},
			rows:    [][]driver.Value{{"Queueing master event", "db1", "Yes", "No", "2003", "1062", nil}},
		}}, "SET SESSION max_statement_time = 5", broken},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { // the collector times its polls by the clock
				srv := tt.server
				srv.started = time.Now()
				srv.status = map[string]string{
					"Threads_connected": "5", "Threads_running": "2", "Threads_cached": "3", "Questions": "1000", "Com_select": "2000",
					"Com_insert": "3000", "Com_update": "4000", "Com_delete": "5000", "Slow_queries": "6000", "Innodb_buffer_pool_reads": "100",
					"Innodb_buffer_pool_read_requests": "1000", "Table_locks_waited": "7000", "Innodb_row_lock_waits": "8000",
				}
				mc := newMysqlCollector("localhost", 3306, "kula", "", "", "disable", "", false, time.Second)
				mc.session.connector = srv.server()
				mc.session.logf = sessionLog(t)
				defer mc.session.release()

				if first := mc.poll(t.Context()); first == nil || first.QueriesPS != 0 || first.ThreadsConnected != 5 {
					t.Fatalf("first poll: %+v, want figures without rates", first)
				}
				if !slices.Equal(srv.statement, []string{tt.setting}) {
					t.Errorf("session settings %q, want %q", srv.statement, tt.setting)
				}
				for name, value := range map[string]string{
					"Questions": "1100", "Com_select": "2060", "Com_insert": "3020", "Com_update": "4010", "Com_delete": "5004", "Slow_queries": "6002",
					"Innodb_buffer_pool_reads": "150", "Innodb_buffer_pool_read_requests": "2000", "Table_locks_waited": "7006", "Innodb_row_lock_waits": "8008",
				} {
					srv.status[name] = value
				}
				time.Sleep(2 * time.Second)
				if got := mc.poll(t.Context()); got == nil || *got != tt.want {
					t.Errorf("second poll\n got %+v\nwant %+v", got, tt.want)
				}
			})
		})
	}
}

// TestAbandonedSessionsAreEndedAlone: a collector ends the session it gave up
// on, and never another client's: not one that has since been given the same
// id by the server, nor one of a server started anew, which has forgotten it.
// One that will not end is reported as still there, so that no session is
// opened beside it.
func TestAbandonedSessionsAreEndedAlone(t *testing.T) {
	const id = 7
	for _, tt := range []struct {
		name     string
		alive    bool // the session is still the one given up on
		restart  bool // the server started again since
		stubborn bool // the session outlives being ended
		refusal  error
		ends     bool // the server is told to end it
		gone     bool // it is no longer there
	}{
		{name: "a session still there", alive: true, ends: true, gone: true},
		{name: "a session already gone, its id another client's", gone: true},
		{name: "a session of a server that started again", alive: true, restart: true, gone: true},
		{name: "a session that does not end", alive: true, stubborn: true, ends: true},
		{name: "a session the server will not end", alive: true, stubborn: true, refusal: errors.New("permission denied"), ends: true},
	} {
		check := func(t *testing.T, gone bool, err error, ended int) {
			t.Helper()
			if gone != tt.gone || (err != nil) != (tt.refusal != nil) || (ended > 0) != tt.ends {
				t.Errorf("gone %t (%v), ended %d times; want gone %t, ended %t", gone, err, ended, tt.gone, tt.ends)
			}
		}
		connect := func(t *testing.T, srv *fakeSQL) *sql.Conn {
			t.Helper()
			db := sql.OpenDB(srv)
			t.Cleanup(func() { _ = db.Close() })
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return conn
		}

		t.Run("MySQL/"+tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := mysqlFake{version: "8.4.3", started: time.Now(), processes: map[int64]string{id: "somebody else"}}
				ref := dbSessionRef{id: id, user: "kula", started: fmt.Sprint(srv.started.Unix())}
				time.Sleep(time.Hour)
				if tt.alive {
					srv.processes[id] = "kula"
				}
				if tt.restart {
					srv.started = time.Now()
				}
				fake := srv.server()
				fake.exec = func(statement string) error {
					srv.statement = append(srv.statement, statement)
					if statement != "KILL CONNECTION 7" {
						t.Errorf("executed %q", statement)
					}
					if !tt.stubborn {
						delete(srv.processes, id)
					}
					return tt.refusal
				}
				gone, err := reapMysqlSession(t.Context(), connect(t, fake), ref)
				check(t, gone, err, len(srv.statement))
			})
		})
		t.Run("PostgreSQL/"+tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ref := dbSessionRef{id: id, started: "2026-01-01 00:00:00+00"}
				backends := map[string]bool{ref.started: tt.alive && !tt.restart} // of that pid, by when they started
				ended := 0
				fake := &fakeSQL{query: func(query string, args []any) (*fakeSQLRows, error) {
					if args[0] != int64(id) || !strings.HasSuffix(strings.TrimSuffix(query, ")"), "FROM pg_stat_activity WHERE pid = $1 AND backend_start = $2::timestamptz") {
						return nil, fmt.Errorf("a query for pid %v: %s", args[0], query)
					}
					alive := backends[args[1].(string)]
					if strings.HasPrefix(query, "SELECT EXISTS") {
						return fakeRow(alive), nil
					}
					if ended++; tt.refusal != nil {
						return nil, tt.refusal
					}
					if !tt.stubborn {
						delete(backends, ref.started)
					}
					return fakeRow(true), nil
				}}
				gone, err := reapPostgresSession(t.Context(), connect(t, fake), ref)
				check(t, gone, err, ended)
			})
		})
	}
}
