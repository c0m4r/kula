package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"kula/internal/collector"
)

// TestDecodeRefusesUnknownSectionVersions requires a PostgreSQL, MySQL or
// Apache2 version byte newer than the decoder knows to fail the record, in Go
// and in the Python inspector alike. Read as another layout, it would
// misalign every section after it: Apache2 used to read nothing at all and
// decode the bytes that followed as custom metrics.
func TestDecodeRefusesUnknownSectionVersions(t *testing.T) {
	full := makeSampleFull(time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
	full.Data.Apps.Postgres = &collector.PostgresStats{ActiveConns: 1}
	full.Data.Apps.Mysql = &collector.MysqlStats{ThreadsConnected: 1}
	full.Data.Apps.Apache2 = &collector.Apache2Stats{BusyWorkers: 1}
	fullPayload, err := encodeSample(full)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeSample(fullPayload); err != nil {
		t.Fatalf("record with every section: %v", err)
	}

	sections := []struct {
		name    string
		drop    func(*collector.Sample)
		unknown byte
	}{
		{"postgres", func(s *collector.Sample) { s.Apps.Postgres = nil }, 4},
		{"mysql", func(s *collector.Sample) { s.Apps.Mysql = nil }, 4},
		{"apache2", func(s *collector.Sample) { s.Apps.Apache2 = nil }, 3},
	}
	var corrupted []string
	for _, section := range sections {
		data := *full.Data
		data.Apps = full.Data.Apps
		section.drop(&data)
		without := *full
		without.Data = &data
		payload, err := encodeSample(&without)
		if err != nil {
			t.Fatal(err)
		}
		// The first byte where the two records differ is the section's
		// presence byte: 0 here, its version in the full record.
		at := 0
		for at < len(payload) && payload[at] == fullPayload[at] {
			at++
		}
		if at == len(payload) || payload[at] != 0 {
			t.Fatalf("%s: presence byte not found", section.name)
		}
		bad := bytes.Clone(payload)
		bad[at] = section.unknown
		if _, err := decodeSample(bad); err == nil || !strings.Contains(err.Error(), "unsupported "+section.name) {
			t.Errorf("%s version %d: decode error = %v, want unsupported version", section.name, section.unknown, err)
		}
		corrupted = append(corrupted, hex.EncodeToString(bad))
	}

	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is unavailable")
	}
	input, _ := json.Marshal(corrupted)
	cmd := exec.Command(python, "-c", `import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("inspect_tier", "../../addons/inspect_tier.py")
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
results = []
for payload in json.load(sys.stdin):
    try:
        module.decode_v2_record(bytes.fromhex(payload))
        results.append("decoded")
    except ValueError as err:
        results.append(str(err))
print(json.dumps(results))`)
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Python decoder: %v: %s", err, out)
	}
	var results []string
	if err := json.Unmarshal(out, &results); err != nil {
		t.Fatalf("Python output %q: %v", out, err)
	}
	for i, section := range sections {
		if !strings.Contains(results[i], "unsupported "+section.name) {
			t.Errorf("Python %s version %d: %q, want unsupported version", section.name, section.unknown, results[i])
		}
	}
}

// TestOldApplicationBlocksStillDecode: the database and Apache2 blocks grew
// over the releases. A record with an earlier layout reads as it was written,
// with what that layout lacked empty, and the sections behind the block are
// found where they are.
func TestOldApplicationBlocksStillDecode(t *testing.T) {
	block := func(version byte, fields ...any) []byte {
		b := []byte{version}
		for _, field := range fields {
			var err error
			if b, err = binary.Append(b, binary.LittleEndian, field); err != nil {
				t.Fatal(err)
			}
		}
		return b
	}
	for _, tt := range []struct {
		name  string
		apps  collector.ApplicationsStats
		old   []byte
		today int // the size of the block as it is written now
	}{
		{"postgres v1", collector.ApplicationsStats{Postgres: &collector.PostgresStats{
			ActiveConns: 1, IdleConns: 2, MaxConns: 3, TxCommitPS: 4, TxRollbackPS: 5, TupFetchedPS: 6,
			TupInsertedPS: 7, TupUpdatedPS: 8, TupDeletedPS: 9, BlksHitPct: 10, DeadTuples: 11, DBSizeBytes: 12,
		}}, block(1, []int32{1, 2, 3}, []float32{4, 5, 6, 7, 8, 9, 10}, []int64{11, 12}), 1 + 121},
		{"postgres v2", collector.ApplicationsStats{Postgres: &collector.PostgresStats{
			ActiveConns: 1, IdleConns: 2, IdleInTxConns: 3, WaitingConns: 4, MaxConns: 5, TxCommitPS: 6, TxRollbackPS: 7,
			TupFetchedPS: 8, TupReturnedPS: 9, TupInsertedPS: 10, TupUpdatedPS: 11, TupDeletedPS: 12, BlksReadPS: 13, BlksHitPS: 14,
			BlksHitPct: 15, DeadlocksPS: 16, BufCheckpointPS: 17, BufBackendPS: 18, DeadTuples: 19, LiveTuples: 20, AutovacuumCount: 21, DBSizeBytes: 22,
		}}, block(2, []int32{1, 2, 3, 4, 5}, []float32{6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18}, []int64{19, 20, 21, 22}), 1 + 121},
		{"mysql v1", collector.ApplicationsStats{Mysql: &collector.MysqlStats{
			ThreadsConnected: 1, ThreadsRunning: 2, ThreadsCached: 3, MaxConnections: 4, QueriesPS: 5, ComSelectPS: 6, ComInsertPS: 7,
			ComUpdatePS: 8, ComDeletePS: 9, SlowQueriesPS: 10, InnodbBufferPoolHitPct: 11, InnodbBPReadsPS: 12, TableLocksWaitedPS: 13,
			RowLockWaitsPS: 14, ReplicaSecondsBehind: -1, // not known
		}}, block(1, []int32{1, 2, 3, 4}, []float32{5, 6, 7, 8, 9, 10, 11, 12, 13, 14}), 1 + 74 + 1},
		{"mysql v2", collector.ApplicationsStats{Mysql: &collector.MysqlStats{
			ThreadsConnected: 1, ThreadsRunning: 2, ThreadsCached: 3, MaxConnections: 4, QueriesPS: 5, ComSelectPS: 6, ComInsertPS: 7,
			ComUpdatePS: 8, ComDeletePS: 9, SlowQueriesPS: 10, InnodbBufferPoolHitPct: 11, InnodbBPReadsPS: 12, TableLocksWaitedPS: 13,
			RowLockWaitsPS: 14, ReplicaCount: 15, ReplicaSQLRunning: true, ReplicaSecondsBehind: 16,
		}}, block(2, []int32{1, 2, 3, 4}, []float32{5, 6, 7, 8, 9, 10, 11, 12, 13, 14}, int32(15), []bool{false, true}, int32(16)), 1 + 74 + 1},
		{"apache2 v1", collector.ApplicationsStats{Apache2: &collector.Apache2Stats{
			BusyWorkers: 1, IdleWorkers: 2, TotalAccesses: 3, TotalKBytes: 4, AccessesPS: 5, KBytesPS: 6, ReqPerSec: 7,
			BytesPerSec: 8, BytesPerReq: 9, CPULoad: 10, Uptime: 11, Waiting: 12, Reading: 13, Sending: 14, Keepalive: 15,
		}}, block(1, []int32{1, 2}, []int64{3, 4}, []float32{5, 6, 7, 8, 9, 10}, int64(11), []int32{12, 13, 14, 15}), 1 + 100},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sample := makeSampleFull(time.Now()).Data
			sample.Apps = collector.ApplicationsStats{Custom: map[string][]collector.CustomMetricValue{"rack": {{Name: "inlet", Value: 21.5}}}}
			sample.PSU = []collector.PowerSupplyStats{{Name: "BAT0", Capacity: 80}}
			without, err := appendVariable(nil, sample)
			if err != nil {
				t.Fatal(err)
			}
			custom := sample.Apps.Custom
			sample.Apps = tt.apps
			sample.Apps.Custom = custom
			with, err := appendVariable(nil, sample)
			if err != nil {
				t.Fatal(err)
			}
			at := 0 // the block's version byte is the first to differ
			for with[at] == without[at] {
				at++
			}
			old := slices.Concat(with[:at], tt.old, with[at+tt.today:])

			got := &collector.Sample{}
			n, err := decodeVariable(old, got, true, true, true, true, true, true)
			if err != nil || n != len(old) {
				t.Fatalf("read %d of %d bytes: %v", n, len(old), err)
			}
			if !reflect.DeepEqual(got.Apps, sample.Apps) || !reflect.DeepEqual(got.PSU, sample.PSU) {
				t.Errorf("read %+v, %+v\nwant %+v, %+v", got.Apps, got.PSU, sample.Apps, sample.PSU)
			}
		})
	}
}
