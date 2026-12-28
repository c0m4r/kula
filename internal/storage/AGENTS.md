# Storage: codec, tiers, snapshots

Mistakes here corrupt stored history. A rule that names a test fails that test when it is broken;
expect nothing to catch the others. The reasons are in `docs/dev/05-storage-engine.md` and
`docs/dev/06-storage-codec.md`, and the steps for a new metric in `docs/dev/14-adding-metrics.md`.

## Codec — positional, append-only, flag-gated

`codec.go`. Records have no keys, no TLV, no length prefixes: every metric is identified by its
byte offset in a fixed sequence, so **section order is the contract**.

- A new metric type gets a **new preamble flag bit**, and its section goes **after every existing
  section** (after the TCP extension). Never insert a section between existing ones.
- Next free flag bit: **14**. Used: 0–4, 8–13. Free: 5–7, 14–15. Never reuse a bit.
- Growing an existing block adds no flag: bump that section's **version-tagged presence byte**
  (`0` absent, `1` v1, `2` v2) and dispatch on it. The section's position never moves.
- The contributing-statistics trailer of the record (bit 11) follows **all** Data/Min/Max blocks.
- Mirror every codec change in the Python decoder `addons/inspect_tier.py` (same flag constants,
  same order), or it mis-decodes records.
- A new field needs a place in the codec, not just an `agg` tag (`TestCodecPersistsEveryField`).
- Decode a tier record only through `Tier.readRecord`, which verifies its checksum; `decodeSample`
  on a payload skips it. Records are written as kind `0x03`: the sample framed by `encodeSampleV`,
  with a CRC-32 trailer over the length prefix and payload (`record_checksum.go`). Kind `0x02`
  (before 0.22.0, no checksum) stays readable.
- One element never fails a record. A name is cut to the 255 bytes a one-byte length holds
  (`collector.BoundString`, in `Collect()` and again in `appendStr`), and a list past its `u16`
  count keeps its first 65,535 entries (`storedCount`).
- Malformed input never panics (`FuzzDecodeSample`, `FuzzReadRecord`).

## Writing to an open tier

- **A record the header lists never changes.** The TUI, in another process, and an owner that is
  killed rely on it. So `writePayload` first has the header drop the oldest records (`moveTail`),
  then overwrites their bytes, and lists the new record only once it is written
  (`TestReadOnlyViewBetweenTheOwnersWrites`, `TestTierReopensAfterACrashBetweenAnyTwoWrites`,
  `TestTierReadsItsHistoryAfterAFailedWrite`).
- Write to the file through `Tier.writeAt` only: those tests check the file between any two writes
  through its `wroteFile` hook, and miss a write that goes around it.
- Write a record through `Tier.Write` or `writePayload`, in test helpers that simulate older
  writers too. Both call `seekAppend`; without it, seeking scans skip the record.
- `Tier.SnapshotTo` (backups) copies a tier without its lock, then copies again only the header and
  the ring range written since. Code that changes any other byte of an open tier file must extend
  that patch, or backups silently diverge (`TestSnapshotCopiesWritesMadeDuringTheCopy`).

## Seek index

`tier_index.go` keeps a sparse record index per tier. A clean shutdown saves it as `tier_N.idx`,
which is adopted only when it matches the tier header exactly.

- A seeking scan returns what a full scan does (`TestSeekIndexScansMatchFullScans`).
- A read-only tier (the TUI) builds and extends an index of its own
  (`TestReadOnlySeekIndexMatchesFullScans`, `TestReadOnlySeekIndexSurvivesAnUnseenLap`,
  `TestReadOnlySeekIndexBuiltAsAPassBegins`).
- Timestamps can go backwards within a pass, after the clock stepped back. So a scan stops at the
  first record past its window only beyond the pass's newest backstep, and skips the previous pass
  only when that pass's greatest timestamp precedes the window
  (`TestScansFindRecordsWrittenAfterAClockStep`, `TestScansReadThePreviousPassAcrossAClockStep`).
- Without an index, a scan reads every record.

## History API

`/api/history` metadata is a contract with the dashboard. A change to tiers, steps, clipping or
extrema profiles adds a scenario to `TestHistoryResponsesMatchDashboardContract`, which feeds real
responses to the frontend modules.
