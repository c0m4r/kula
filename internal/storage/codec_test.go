package storage

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"kula/internal/collector"
)

// ---- helpers ----------------------------------------------------------------

func makeSampleFull(ts time.Time) *AggregatedSample {
	return &AggregatedSample{
		Timestamp: ts,
		Duration:  time.Second,
		Data: &collector.Sample{
			Timestamp: ts,
			CPU: collector.CPUStats{
				Total: collector.CPUCoreStats{
					User:   25.5,
					System: 10.2,
					Usage:  35.7,
				},
				NumCores: 8,
			},
			LoadAvg: collector.LoadAvg{
				Load1:  1.5,
				Load5:  1.2,
				Load15: 0.8,
			},
			Memory: collector.MemoryStats{
				Total:       16 * 1024 * 1024 * 1024,
				Used:        8 * 1024 * 1024 * 1024,
				Free:        4 * 1024 * 1024 * 1024,
				Shmem:       512 * 1024 * 1024,
				UsedPercent: 50.0,
			},
			Network: collector.NetworkStats{
				Interfaces: []collector.NetInterface{
					{Name: "eth0", RxMbps: 1.5, TxMbps: 0.3},
				},
				TCP:     collector.TCPStats{CurrEstab: 42, InErrs: 0.1, OutRsts: 0.5, Retrans: 2.5},
				Sockets: collector.SocketStats{TCPInUse: 42, UDPInUse: 5, TCPTw: 3},
			},
			System: collector.SystemStats{
				Hostname:    "test-host",
				Entropy:     256,
				ClockSource: "tsc",
				ClockSync:   true,
				UserCount:   2,
			},
		},
	}
}

func TestAggregationVersionFlagRoundTrip(t *testing.T) {
	now := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	current := makeSampleFull(now)
	current.AggregationVersion = currentAggregationVersion

	encoded, err := encodeSample(current)
	if err != nil {
		t.Fatalf("encode current reducer record: %v", err)
	}
	flags := binary.LittleEndian.Uint16(encoded[16:18])
	if flags&flagReducerV2 == 0 {
		t.Fatalf("current reducer record flags = %#x, missing flagReducerV2", flags)
	}
	decoded, err := decodeSample(encoded)
	if err != nil {
		t.Fatalf("decode current reducer record: %v", err)
	}
	if decoded.AggregationVersion != currentAggregationVersion {
		t.Fatalf("decoded aggregation version = %d, want %d", decoded.AggregationVersion, currentAggregationVersion)
	}

	legacy := makeSampleFull(now)
	encoded, err = encodeSample(legacy)
	if err != nil {
		t.Fatalf("encode legacy reducer record: %v", err)
	}
	flags = binary.LittleEndian.Uint16(encoded[16:18])
	if flags&flagReducerV2 != 0 {
		t.Fatalf("legacy reducer record flags = %#x, unexpectedly has flagReducerV2", flags)
	}
	decoded, err = decodeSample(encoded)
	if err != nil {
		t.Fatalf("decode legacy reducer record: %v", err)
	}
	if decoded.AggregationVersion != 0 {
		t.Fatalf("legacy decoded aggregation version = %d, want 0", decoded.AggregationVersion)
	}
}

func TestHistoryBucketMetadataIsNotPersisted(t *testing.T) {
	now := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	original := makeSampleFull(now)
	original.BucketStart = now.Add(-time.Minute)
	original.BucketEnd = now
	original.SampleCount = 60
	original.Coverage = 0.9

	encoded, err := encodeSample(original)
	if err != nil {
		t.Fatalf("encode sample with query metadata: %v", err)
	}
	decoded, err := decodeSample(encoded)
	if err != nil {
		t.Fatalf("decode sample with query metadata: %v", err)
	}
	if !decoded.BucketStart.IsZero() || !decoded.BucketEnd.IsZero() ||
		decoded.SampleCount != 0 || decoded.Coverage != 0 {
		t.Fatalf("query-only metadata entered the positional codec: %+v", decoded)
	}
}

// ---- TestDecodeInvalid ------------------------------------------------------

func TestDecodeInvalid(t *testing.T) {
	cases := []struct {
		name  string
		input []byte
	}{
		{"empty", []byte{}},
		{"truncated-preamble", []byte{0x01, 0x02, 0x03}}, // < 18 bytes
		// Preamble OK with flagHasData set, but no fixed block follows.
		{"flagged-no-fixed-block", func() []byte {
			b := make([]byte, 18)
			binary.LittleEndian.PutUint16(b[16:], flagHasData)
			return b
		}()},
		// Preamble OK, flagHasData set, but fixed block is truncated.
		{"truncated-fixed-block", func() []byte {
			b := make([]byte, 18+10) // need 218 bytes for fixed block
			binary.LittleEndian.PutUint16(b[16:], flagHasData)
			return b
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeSample(tc.input)
			if err == nil {
				t.Errorf("decodeSample(%q) expected error, got nil", tc.name)
			}
		})
	}
}

// ---- TestEncodeNilData ------------------------------------------------------

func TestEncodeNilData(t *testing.T) {
	s := &AggregatedSample{
		Timestamp: time.Now(),
		Duration:  time.Second,
		Data:      nil,
	}
	encoded, err := encodeSample(s)
	if err != nil {
		t.Fatalf("encodeSample() with nil Data: %v", err)
	}

	decoded, err := decodeSample(encoded)
	if err != nil {
		t.Fatalf("decodeSample() error: %v", err)
	}
	if decoded.Data != nil {
		t.Error("Decoded Data should be nil")
	}
}

// ---- TestDecodeOldAggregatedRecord ------------------------------------------
// Regression test: records written before flagHasApps was introduced have
// Data+Min+Max blocks without the app metrics section. The decoder must NOT
// attempt to read app metrics from the remaining bytes (which belong to the
// next fixed+variable block), avoiding corrupt reads and silent record skipping.

func TestDecodeOldAggregatedRecord(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	sample := makeSampleFull(now)

	// Encode a single block's variable section (includes 8 bytes of app metrics).
	varBuf, err := appendVariable(nil, sample.Data)
	if err != nil {
		t.Fatalf("appendVariable: %v", err)
	}

	// An empty variable tail has exactly 19 trailing bytes:
	// 1 (nginx=0) + 2 (containers=0) + 1 (postgres=0) + 1 (mysql=0) + 1 (apache2=0) +
	// 2 (custom=0) + 3 (psu version + count=0) + 3 (disk IDs version + count=0) +
	// 5 (TCP extension version + retrans).
	const emptyTailSize = 19
	oldVarBuf := varBuf[:len(varBuf)-emptyTailSize]

	// Append 218 bytes of "next fixed block" — simulates a min/max block
	// that immediately follows the variable section in aggregated records.
	padded := make([]byte, len(oldVarBuf)+fixedBlockSize)
	copy(padded, oldVarBuf)

	// With hasApps=false, decodeVariable must consume only sections 1-6
	// and NOT touch the trailing 218 bytes.
	target := &collector.Sample{}
	n, err := decodeVariable(padded, target, false, false, false, false, false, false)
	if err != nil {
		t.Fatalf("decodeVariable(hasApps=false) error: %v", err)
	}
	if n != len(oldVarBuf) {
		t.Errorf("consumed %d bytes, want %d", n, len(oldVarBuf))
	}
	if target.System.Hostname != "test-host" {
		t.Errorf("Hostname = %q, want %q", target.System.Hostname, "test-host")
	}

	// Full round-trip: build an old-format multi-block record manually.
	fixedBuf := appendFixed(nil, sample.Data)
	var record []byte
	// Preamble: 18 bytes with flagHasData|flagHasMin|flagHasMax (no flagHasApps).
	var preamble [18]byte
	binary.LittleEndian.PutUint64(preamble[0:], uint64(now.UnixNano()))
	binary.LittleEndian.PutUint64(preamble[8:], uint64(time.Second))
	binary.LittleEndian.PutUint16(preamble[16:], flagHasData|flagHasMin|flagHasMax)
	record = append(record, preamble[:]...)
	// Three identical blocks, each without app metrics.
	for range 3 {
		record = append(record, fixedBuf...)
		record = append(record, oldVarBuf...)
	}

	decoded, err := decodeSample(record)
	if err != nil {
		t.Fatalf("decodeSample of old aggregated record: %v", err)
	}
	if decoded.Data == nil || decoded.Min == nil || decoded.Max == nil {
		t.Fatalf("expected Data/Min/Max non-nil, got Data=%v Min=%v Max=%v",
			decoded.Data != nil, decoded.Min != nil, decoded.Max != nil)
	}
	if decoded.Data.System.Hostname != "test-host" {
		t.Errorf("Data.Hostname = %q, want %q", decoded.Data.System.Hostname, "test-host")
	}
	if decoded.Min.System.Hostname != "test-host" {
		t.Errorf("Min.Hostname = %q, want %q", decoded.Min.System.Hostname, "test-host")
	}
}

// ---- extractTimestamp -------------------------------------------------------

func TestExtractTimestamp_TooShort(t *testing.T) {
	_, err := extractTimestamp([]byte{0x01, 0x02, 0x03})
	if err == nil {
		t.Error("extractTimestamp() with < 8 bytes should return error")
	}
}

// TestExtractTimestamp_KindByte exercises the kind-byte fast path: the
// on-disk format written by encodeSampleV has the kind byte at [0] and the
// timestamp at [1:9]. This is the path taken on every real disk read.
func TestExtractTimestamp_KindByte(t *testing.T) {
	ts := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	s := &AggregatedSample{
		Timestamp: ts,
		Duration:  time.Second,
		Data:      &collector.Sample{Timestamp: ts},
	}

	disk, err := encodeSampleV(s)
	if err != nil {
		t.Fatalf("encodeSampleV: %v", err)
	}
	if disk[0] != recordKindChecksummed {
		t.Fatalf("disk[0] = %02x, want recordKindChecksummed", disk[0])
	}

	got, err := extractTimestamp(disk)
	if err != nil {
		t.Fatalf("extractTimestamp(kind-byte payload): %v", err)
	}
	if !got.Equal(ts) {
		t.Errorf("extractTimestamp = %v, want %v", got, ts)
	}

	// Ensure it agrees with a full decode of the checked body.
	body, err := checkedRecordBody(disk)
	if err != nil {
		t.Fatalf("checkedRecordBody: %v", err)
	}
	full, err := decodeSample(body)
	if err != nil {
		t.Fatalf("decodeSample(body): %v", err)
	}
	if !got.Equal(full.Timestamp) {
		t.Errorf("extractTimestamp %v != decodeSample %v", got, full.Timestamp)
	}

	// Records written before checksums carry the timestamp at the same place.
	unchecked := append([]byte{recordKindBinary}, body...)
	if old, err := extractTimestamp(unchecked); err != nil || !old.Equal(ts) {
		t.Errorf("extractTimestamp(0x02 payload) = %v, %v; want %v", old, err, ts)
	}
}

// ---- TestTimestampOffset ----------------------------------------------------

// TestTimestampOffset verifies the timestamp layout in both payload formats:
//   - encodeSample()  (raw, no kind byte): timestamp at payload[0:8]
//   - encodeSampleV() (on-disk format):   kind byte at [0], timestamp at [1:9]
func TestTimestampOffset(t *testing.T) {
	ts := time.Date(2026, 3, 19, 12, 0, 0, 999999999, time.UTC)
	s := &AggregatedSample{
		Timestamp: ts,
		Duration:  time.Second,
		Data:      &collector.Sample{Timestamp: ts},
	}

	// Raw payload (encodeSample): timestamp at [0:8], no kind byte.
	raw, err := encodeSample(s)
	if err != nil {
		t.Fatalf("encodeSample: %v", err)
	}
	if len(raw) < 8 {
		t.Fatalf("raw payload too short: %d", len(raw))
	}
	ns := int64(binary.LittleEndian.Uint64(raw[0:8]))
	if ns != ts.UnixNano() {
		t.Errorf("raw payload[0:8] = %d, want %d (ts.UnixNano)", ns, ts.UnixNano())
	}

	// On-disk payload (encodeSampleV): kind byte at [0], timestamp at [1:9].
	disk, err := encodeSampleV(s)
	if err != nil {
		t.Fatalf("encodeSampleV: %v", err)
	}
	if len(disk) < 9 {
		t.Fatalf("disk payload too short: %d", len(disk))
	}
	if disk[0] != recordKindChecksummed {
		t.Errorf("disk[0] = %02x, want recordKindChecksummed (%02x)", disk[0], recordKindChecksummed)
	}
	if len(disk) != 1+len(raw)+recordChecksumSize {
		t.Errorf("disk payload = %d bytes, want kind + %d + checksum", len(disk), len(raw))
	}
	nsOnDisk := int64(binary.LittleEndian.Uint64(disk[1:9]))
	if nsOnDisk != ts.UnixNano() {
		t.Errorf("disk payload[1:9] = %d, want %d (ts.UnixNano)", nsOnDisk, ts.UnixNano())
	}
}

// ---- TestRecordSizeReduction ------------------------------------------------

// TestRecordSizeReduction checks that a representative binary tier-0 record is
// well under the old JSON size (~3 KB). Target: < 1200 bytes.
func TestRecordSizeReduction(t *testing.T) {
	s := makeSampleFull(time.Now())
	s.Data.CPU.Sensors = []collector.CPUTempSensor{{Name: "Tctl", Value: 62.5}}
	s.Data.Disks.Devices = []collector.DiskDevice{{Name: "sda", Utilization: 15.3}}
	s.Data.Disks.FileSystems = []collector.FileSystemInfo{
		{Device: "/dev/sda1", MountPoint: "/", FSType: "ext4", Total: 500e9, Used: 200e9},
	}
	data, err := encodeSample(s)
	if err != nil {
		t.Fatalf("encodeSample: %v", err)
	}
	t.Logf("binary record size: %d bytes (JSON equivalent ~3 KB)", len(data))
	if len(data) > 1200 {
		t.Errorf("record too large: %d bytes, want < 1200", len(data))
	}
}

func TestAggregatedRecordSizeBudget(t *testing.T) {
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	raw := make([]*AggregatedSample, 60)
	for i := range raw {
		sample := makeSampleFull(base.Add(time.Duration(i) * time.Second))
		sample.AggregationVersion = currentAggregationVersion
		sample.Data.Apps.Custom = make(map[string][]collector.CustomMetricValue)
		for group := 0; group < 4; group++ {
			for metric := 0; metric < 4; metric++ {
				if (i+group+metric)%5 == 0 {
					continue
				}
				sample.Data.Apps.Custom[fmt.Sprintf("group_%d", group)] = append(
					sample.Data.Apps.Custom[fmt.Sprintf("group_%d", group)],
					collector.CustomMetricValue{
						Name:  fmt.Sprintf("metric_%d", metric),
						Value: float64(i + metric),
					},
				)
			}
		}
		for container := 0; container < 8; container++ {
			if (i+container)%4 == 0 {
				continue
			}
			sample.Data.Apps.Containers = append(sample.Data.Apps.Containers, collector.ContainerStats{
				ID:      fmt.Sprintf("container-%d", container),
				Name:    fmt.Sprintf("service-%d", container),
				CPUPct:  float64(i + container),
				MemUsed: uint64(1000 + i + container),
			})
		}
		raw[i] = sample
	}

	aggregated := (&Store{}).aggregateAggregated(raw, 0)
	if aggregated == nil || len(aggregated.MeanStats) == 0 {
		t.Fatal("rich aggregate did not exercise sparse contributing statistics")
	}
	encoded, err := encodeSample(aggregated)
	if err != nil {
		t.Fatalf("encode rich aggregate: %v", err)
	}
	t.Logf("rich aggregate: %d bytes, %d sparse mean statistics", len(encoded), len(aggregated.MeanStats))
	// Leave modest schema growth headroom over the measured ~8 KiB while
	// making a retention-changing size regression an explicit review decision.
	if len(encoded) > 10*1024 {
		t.Fatalf("rich aggregate record = %d bytes, want <= 10 KiB", len(encoded))
	}
	withoutStats := *aggregated
	withoutStats.MeanStats = nil
	withoutStats.MeanWeightsComplete = false
	baseline, err := encodeSample(&withoutStats)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("without sparse statistics: %d bytes; contributing-statistics overhead: %d bytes",
		len(baseline), len(encoded)-len(baseline))
}

// ---- Benchmarks -------------------------------------------------------------

func BenchmarkEncodeSample(b *testing.B) {
	s := makeSampleFull(time.Now())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = encodeSample(s)
	}
}

func BenchmarkDecodeSample(b *testing.B) {
	s := makeSampleFull(time.Now())
	data, _ := encodeSample(s)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = decodeSample(data)
	}
}

func BenchmarkExtractTimestamp(b *testing.B) {
	s := makeSampleFull(time.Now())
	data, _ := encodeSample(s)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = extractTimestamp(data)
	}
}

// BenchmarkExtractVsFullDecode shows the speedup of the fixed-offset fast path.
func BenchmarkExtractVsFullDecode(b *testing.B) {
	s := makeSampleFull(time.Now())
	data, _ := encodeSample(s)

	b.Run("ExtractTimestamp", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = extractTimestamp(data)
		}
	})
	b.Run("FullDecode", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = decodeSample(data)
		}
	})
}

// TestEncodePSUCapacityClamped verifies an out-of-range capacity cannot wrap
// the byte cast into a plausible-looking percentage.
func TestEncodePSUCapacityClamped(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	for _, tc := range []struct {
		in, want int
	}{{-5, 0}, {300, 100}, {100, 100}} {
		sample := makeSampleFull(now)
		sample.Data.PSU = []collector.PowerSupplyStats{{Name: "BAT0", Type: "Battery", Capacity: tc.in}}
		encoded, err := encodeSample(sample)
		if err != nil {
			t.Fatalf("encodeSample(capacity=%d): %v", tc.in, err)
		}
		decoded, err := decodeSample(encoded)
		if err != nil {
			t.Fatalf("decodeSample(capacity=%d): %v", tc.in, err)
		}
		if got := decoded.Data.PSU[0].Capacity; got != tc.want {
			t.Errorf("Capacity %d encoded/decoded as %d, want %d", tc.in, got, tc.want)
		}
	}
}

// ---- TestDecodeRecordWithoutPSUSection ---------------------------------------
// Regression test: records written before flagHasPSU end after the custom
// metrics section. The decoder must not read supplies out of the bytes that
// follow — in an aggregated record those belong to the next min/max block.

func TestDecodeRecordWithoutPSUSection(t *testing.T) {
	now := time.Now().Truncate(time.Millisecond)
	sample := makeSampleFull(now)

	varBuf, err := appendVariable(nil, sample.Data)
	if err != nil {
		t.Fatalf("appendVariable: %v", err)
	}
	// Strip the trailing TCP extension (version + retrans) and the disk IDs and PSU
	// sections (each version + zero count) to get the exact bytes a pre-flagHasPSU
	// encoder would have written.
	const psuEmptySize = tcpExtEncodedSize + 6
	oldVarBuf := varBuf[:len(varBuf)-psuEmptySize]

	fixedBuf := appendFixed(nil, sample.Data)
	var record []byte
	var preamble [18]byte
	binary.LittleEndian.PutUint64(preamble[0:], uint64(now.UnixNano()))
	binary.LittleEndian.PutUint64(preamble[8:], uint64(time.Second))
	binary.LittleEndian.PutUint16(preamble[16:],
		flagHasData|flagHasMin|flagHasMax|flagHasApps|flagHasApache2|flagHasMysql)
	record = append(record, preamble[:]...)
	for range 3 {
		record = append(record, fixedBuf...)
		record = append(record, oldVarBuf...)
	}

	decoded, err := decodeSample(record)
	if err != nil {
		t.Fatalf("decodeSample of pre-PSU aggregated record: %v", err)
	}
	if decoded.Data == nil || decoded.Min == nil || decoded.Max == nil {
		t.Fatalf("expected Data/Min/Max non-nil, got Data=%v Min=%v Max=%v",
			decoded.Data != nil, decoded.Min != nil, decoded.Max != nil)
	}
	for name, block := range map[string]*collector.Sample{
		"Data": decoded.Data, "Min": decoded.Min, "Max": decoded.Max,
	} {
		if block.System.Hostname != "test-host" {
			t.Errorf("%s.Hostname = %q, want %q", name, block.System.Hostname, "test-host")
		}
		if len(block.PSU) != 0 {
			t.Errorf("%s.PSU = %+v, want empty", name, block.PSU)
		}
	}
}

// TestUserCountUnknownAndClamped pins the user-count byte: -1 (unknown) uses
// the reserved 255 and comes back as -1; counts past the byte saturate
// instead of wrapping.
func TestUserCountUnknownAndClamped(t *testing.T) {
	for _, tc := range []struct{ in, want int }{{-1, -1}, {0, 0}, {7, 7}, {254, 254}, {255, 254}, {300, 254}} {
		sample := makeSampleFull(time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC))
		sample.Data.System.UserCount = tc.in
		encoded, err := encodeSample(sample)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeSample(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if got := decoded.Data.System.UserCount; got != tc.want {
			t.Errorf("user count %d round-tripped as %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestSixteenBitCountsSaturate pins the 16-bit fixed counts: a value past the
// field reads back as its bound, never as the wrapped remainder.
func TestSixteenBitCountsSaturate(t *testing.T) {
	for _, tc := range []struct{ in, want int }{{-1, 0}, {0, 0}, {65535, 65535}, {65536, 65535}, {70000, 65535}} {
		sample := makeSampleFull(time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
		sample.Data.CPU.NumCores = tc.in
		sample.Data.Self.FDs = tc.in
		sample.Data.LoadAvg.Running = tc.in
		sample.Data.LoadAvg.Total = tc.in
		encoded, err := encodeSample(sample)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeSample(encoded)
		if err != nil {
			t.Fatal(err)
		}
		d := decoded.Data
		for name, got := range map[string]int{
			"cpu.num_cores": d.CPU.NumCores, "self.fds": d.Self.FDs,
			"loadavg.running": d.LoadAvg.Running, "loadavg.total": d.LoadAvg.Total,
		} {
			if got != tc.want {
				t.Errorf("%s %d round-tripped as %d, want %d", name, tc.in, got, tc.want)
			}
		}
	}
}

// TestAppendVariableRefusesNilSample: a missing block has no encoding (its
// flag is simply absent), so asking for one is an error, not a shape no
// decoder reads.
func TestAppendVariableRefusesNilSample(t *testing.T) {
	if _, err := appendVariable(nil, nil); err == nil {
		t.Fatal("encoded a variable block for a nil sample")
	}
}

// TestOverlongNamesKeepTheRecord: a name too long for its one-byte length is
// stored bounded (collector.BoundString), never failing the record. One such
// name, a long mount path or a container name chosen by whoever ran it, used
// to stop all history recording.
func TestOverlongNamesKeepTheRecord(t *testing.T) {
	sample := makeSampleFull(time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC))
	long := "/var/lib/kubelet/pods/" + strings.Repeat("p", 4000)
	sample.Data.Disks.FileSystems = []collector.FileSystemInfo{{Device: "/dev/sdz1", MountPoint: long, FSType: "ext4"}}
	sample.Data.System.Hostname = strings.Repeat("h", 300)
	sample.Data.Apps.Containers = []collector.ContainerStats{{ID: "0123456789ab", Name: strings.Repeat("c", 300)}}

	encoded, err := encodeSample(sample)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := decodeSample(encoded)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	d := decoded.Data
	for name, pair := range map[string][2]string{
		"mount point":    {d.Disks.FileSystems[0].MountPoint, long},
		"hostname":       {d.System.Hostname, strings.Repeat("h", 300)},
		"container name": {d.Apps.Containers[0].Name, strings.Repeat("c", 300)},
	} {
		if got, want := pair[0], collector.BoundString(pair[1]); got != want {
			t.Errorf("%s stored as %q, want %q", name, got, want)
		}
	}
}

// TestSectionCountsNeverWrap: a list past its uint16 count keeps its first
// 65535 entries, and every section after it still decodes. A wrapped count
// used to leave the rest of the list where the next section was expected.
func TestSectionCountsNeverWrap(t *testing.T) {
	sample := makeSampleFull(time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC))
	sensors := make([]collector.CPUTempSensor, 65537)
	for i := range sensors {
		sensors[i] = collector.CPUTempSensor{Name: "t", Value: 40}
	}
	sample.Data.CPU.Sensors = sensors
	devices := make([]collector.DiskDevice, 65536)
	for i := range devices {
		devices[i] = collector.DiskDevice{Name: "d", ID: "serial:x"}
	}
	sample.Data.Disks.Devices = devices

	encoded, err := encodeSample(sample)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := decodeSample(encoded)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	d := decoded.Data
	if len(d.CPU.Sensors) != 65535 || len(d.Disks.Devices) != 65535 {
		t.Fatalf("kept %d sensors and %d disks, want 65535 of each", len(d.CPU.Sensors), len(d.Disks.Devices))
	}
	if d.Disks.Devices[65534].ID != "serial:x" {
		t.Error("disk identities no longer line up with the disks stored")
	}
	if d.System.Hostname != sample.Data.System.Hostname {
		t.Errorf("hostname after the lists = %q, want %q", d.System.Hostname, sample.Data.System.Hostname)
	}
}
