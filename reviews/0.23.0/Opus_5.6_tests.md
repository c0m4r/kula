# Kula 0.23.0 — Review of the tests

| | |
|---|---|
| **Commit** | `decd5df` (`main`) |
| **Date** | 2026-12-22 |
| **Reviewer** | Claude Opus 5.6 |
| **Scope** | The 1,055 Go tests in 148 files, the five browser fixtures, the Node and Python checks the tests start, `check.sh` and the CI workflows |
| **Status** | ✅ **Fixed**: removals (§2) in `6912dda`, new tests (§3) in `468fb11`, the gate (§4.1) in `2c677e7`, faster runs (§4.3) in `ffcff3b`, CI (§5) in `5acacee`. The bugs found in Kula (§6) are open. |

## 1. Verdict

The suite is sound: every test passes, and none checks something Kula no longer does.

- **Unnecessary tests:** 52 removed (1,868 lines); later tests check the same and more.
- **Missing tests:** 44 added. Until now a wrong CPU percentage, two swapped figures in `/metrics`
  or a broken PostgreSQL query could pass the gate.
- **Running only what applies:** in four cases `./addons/check.sh` skipped tests that did apply, and
  passed a broken Kula (§4.1).
- **Run time:** the full race run takes 38 s instead of 65 on 12 CPUs, and 50 s instead of 84 on
  four.

The suite is as large as before: 1,043 tests in 52,559 lines.

**How it was judged.** Small bugs were put into Kula one at a time, 5,186 such *breakages* in eight
packages, and the tests run against each. A test is unnecessary only when every breakage it notices
is noticed by another test too.

## 2. Tests removed

| Package | Tests | What checks it now |
|---|---|---|
| `storage` | 19 | One table test for the old layouts, `TestCodecPersistsEveryField`, and the store, cache and migration tests |
| `collector` | 12 | The new tests that compare every figure between two readings |
| `web` | 10 | Known answers for password hashes, the `TestRuntime…` security tests, `TestHandleHistoryReadsItsQuery` |
| `web`, on the text of the dashboard's scripts | 7 | The browser fixture, extended (§3) |
| `config`, `i18n` | 2 and 2 | `TestExampleConfigShowsTheDefaults`, `TestDetectLangFollowsTheLocale`, `TestPagesAskOnlyForKnownTranslations` |

- **The first 45** (all but the seven on script text) notice 881 breakages, and every one is still
  noticed without them.
- **The seven on script text** broke when a line was reworded and not when a result was wrong. They
  alone noticed 25 breakages of the dashboard; 18 of those are still noticed. Of the other seven,
  five change nothing a user can see and two are cosmetic.

**Kept on purpose:** all 260 tests of `kula-scan`, every test `AGENTS.md` names, and small tests
that overlap but cost nothing.

## 3. Tests that were missing

| Area | Now checked |
|---|---|
| Collectors (18) | Every figure between two readings for CPU, disks, network, containers, nginx and Kula itself; memory, filesystems, GPUs, power supplies; CPU temperature on ten kinds of host; PostgreSQL and MySQL polls; container listing on events (#53) |
| Web (16) | Every line of `/metrics`; password hashes; additional users; login cookies for allowed origins; the history API's parameters; streamed AI answers; pausing the live stream; elements, labels and translation keys |
| Storage (5) | Every field of a sample survives being stored; older layouts; a rollup's share of a sample across its edge; a read-only view while the owner overwrites |
| Config, i18n, backup (5) | `config.example.yaml` shows the defaults; the AI server stays on this machine unless allowed; the language from the locale; the backup schedule |

- **What they add:** of 1,406 breakages in these packages that went unnoticed, they notice 290.
- **The browser fixture** also checks the Local/UTC switch, the Back, Forward, Zoom out and Live
  buttons, the Min/Max band, translations after a login and leaving Focus mode. It now runs in
  `Europe/Warsaw`: in GitHub's UTC a broken Local/UTC switch passed.
- **The terminal UI:** `TestHealthAssessment` pins the limits of its health line, where a missing
  "CPU 95%" warning went unnoticed. The 226 unnoticed breakages in the files that draw it stay.
- **`TestUnixSocketGrants`** no longer fails when another user with ID 1000 is logged in.
- **`kula-scan`** got no new tests. Its integration test takes too long for the breakage runs and
  was left out of them.

## 4. Running only what applies, and faster

### 4.1 The gate could pass a broken Kula

Go repeats a package's last result until a file changes that its tests were built from or opened
themselves. It cannot see what a program started by a test reads. After a change to these files,
`./addons/check.sh` printed `ok (cached)` for tests that would have failed:

| Changed file | Tests that were skipped |
|---|---|
| any Go file of Kula, or a dashboard script | `kula-scan` against the real Kula |
| `addons/inspect_tier.py` | the storage tests that run it |
| `internal/web/static/js/app/history-data.js` | the storage test of the history contract |
| `internal/web/testdata/*.mjs` | the web tests that run them |

All four were reproduced, and the gate now fails in each. GitHub was not affected.

### 4.2 What runs after a change

The gate's test step with everything else cached, on six CPUs:

| Changed | Before | Now | Runs now |
|---|---|---|---|
| a docs page | 9 s | 0.5 s | nothing |
| `internal/tui` | 30 s | 20 s | tui, kula, scan† |
| `cmd/kula-scan` | 67 s | 40 s | kula-scan |
| a dashboard script | 31 s | 39 s | web, kula, storage, scan† |
| `internal/web/server.go` | 31 s | 34 s | web, kula, scan† |
| `addons/inspect_tier.py` | 9 s | 20 s | storage |
| `internal/storage` | 72 s | 43 s | storage and 4 that use it, scan† |
| `internal/collector` | 72 s | 46 s | 8 packages, scan† |

† the three `kula-scan` tests that start a real Kula, which now get a run of their own

Three rows are slower because the tests skipped in §4.1 now run. `collector` ran every time before,
as one of its tests rewrote a file in the repository.

### 4.3 Faster tests

- 53 tests of `storage` and `kula-scan` that mostly wait, or write files of their own, run side by
  side.
- Eight storage tests use smaller files and notice the same breakages.
- Test programs that start themselves again no longer wait a second at every exit.

## 5. CI

- **Packaging helpers** (63–88 s in every run) have a workflow of their own, for changes to
  `internal/web`: 13 of the 23 pushes since 0.22.0.
- **Frontend** (4 min) no longer runs for changes that only touch Go tests, the terminal UI, backups
  or `kula-scan`. A small gain: 20 of the 23 pushes would still have run it.
- **CI also runs** for files its tests read but its filter did not list, such as
  `addons/inspect_tier.py`, `addons/ansible/` and `scripts/kula-cert.sh`.

Choosing single packages in CI is not worth it: most pushes touch several.

## 6. Bugs found in Kula

Not fixed.

1. **`kula_processes_total` counts threads**, and so does `kula_processes_running`.
   `internal/web/prometheus.go:130` reports the total of `/proc/loadavg`; `d.Process.Total` is the
   number of processes. A fix changes `internal/web/testdata/metrics.txt` too. Since `76335ab`.
2. **History stays empty after a first start with the clock ahead.** If the first samples of a new
   store were taken with the clock 10 minutes ahead, history shows no later ones until real time
   catches up. `planHistoryQuery` (`internal/storage/store.go:697`) takes the first record for the
   oldest. Rare.
3. **The landing page's Docker command opens Kula to the network without a password**, and so do
   those in `README.md` and `docs/user/02-installation.md`. `-e KULA_LISTEN=127.0.0.1`, or the
   warning of `addons/docker/DOCKERHUB.md`, would do.
4. **`addons/ci-local.sh` stops when a tracked file is deleted but not committed** (line 186): `tar`
   fails on the missing file.
5. **Minor:** `config.example.yaml` shows `ollama.timeout: "300s"` and the model `gemma4:e4b`;
   without them Kula uses `120s` and `llama3`.

## 7. Checks

| Check | Working tree (§3) | With §2, §4 and §5 |
|---|---|---|
| `./addons/check.sh`, and the race tests once more without the cache | pass | pass |
| The five browser fixtures; the dashboard one also in UTC | pass | same files |
| `go test -short -shuffle=on ./...`, twice | pass | pass |
| `./addons/packaging/check_helpers.sh`, `ci-local` unit tests | pass | pass |
| As on another host: empty `/run`, user 1000 logged in, no home directory | pass | — |
| New timing-dependent tests, race detector, 8 at once on 2 CPUs | 10,087 runs, no failure | — |
| Tests that now run side by side, race detector, 8 at once on 4–6 CPUs | — | 223 runs, no failure |
| The changed workflows in the local CI container: `ci` (both jobs), `packaging`, `zizmor` | — | pass |

One of 64 repeated runs against the real Kula failed, in `refused credentials`, on a busy machine.
Its output was not kept; 165 more runs of that part passed.
