# Kula

Lightweight, self-contained Linux® server monitoring tool. A single CGO-free Go binary samples
`/proc` and `/sys` every second, stores samples in a tiered ring-buffer storage engine, and
serves a web dashboard, a terminal UI, and a Prometheus endpoint. No external database and no
runtime dependency.

## Commands

| Task | Command |
|---|---|
| Build (current arch) | `./addons/build.sh` |
| Cross-compile amd64 / arm64 / riscv64 | `./addons/build.sh cross` |
| Full gate — required before a change is done | `./addons/check.sh` |
| Browser frontend regressions (needs node + Chromium) | `./addons/test-frontend-regressions.sh` |
| GitHub Actions workflows locally, in Docker | `./addons/ci-local.sh [run WORKFLOW [JOB]]` |
| Every feature against real services, in Docker | `addons/docker/showcase/showcase.sh up [--build] [--ai]`, then `test`, `down` |
| Native fuzzing over every `Fuzz*` target | `./addons/fuzz.sh [duration] [filter]` |
| Storage engine benchmarks | `./addons/benchmark.sh` |
| Rebuild the vendored Chart.js bundle (needs node + npm) | `./addons/build-chartjs.sh [--update]` |
| Readable diff of the Chart.js bundle between two revisions | `addons/chartjs/diff-bundle.sh [OLD [NEW]]` |
| Packaging helpers still leave a tree that vets and passes the web tests | `./addons/packaging/check_helpers.sh` |

`./addons/check.sh` runs, in order: `govulncheck` → `gofmt -l .` → `go vet ./...` →
`go test -v -race ./...` → `golangci-lint`. All of it must be clean. Run `gofmt -w .`
before the gate. Tests run with `-race` — a plain `go test ./...` pass is not the gate.

It and CI run govulncheck and golangci-lint from `addons/tools/`, which pins each tool and every
module it is built from by version and hash, and never an installed one. Change a pin only with
`./addons/go_modules_updates.py --pin-tool PACKAGE@vX.Y.Z`; do not use `go install tool@version`,
which checks nothing against the repository.

## Invariants

Each item below is enforced by a test, or fails silently and corrupts stored history.

### Storage codec — positional, append-only, flag-gated

`internal/storage/codec.go`. Records have no keys, no TLV, no length prefixes: every metric is
identified by its byte offset in a fixed sequence, so **section order is the contract**.

- A new metric type gets a **new preamble flag bit** and its section is appended **after every
  existing section** (after the TCP extension). Never insert a section between existing ones.
- Next free flag bit: **14**. Used: 0–4, 8–13. Free: 5–7, 14–15. Never reuse a bit.
- Growing an existing block does not add a flag: bump that section's **version-tagged presence
  byte** (`0` absent, `1` v1, `2` v2) and dispatch on it. The section's position never moves.
- The record-level contributing-statistics trailer (bit 11) follows **all** Data/Min/Max blocks.
- Mirror every codec change in the Python decoder `addons/inspect_tier.py` (same flag constants,
  same order) or it mis-decodes records.
- Records are written as kind `0x03`: the encoded sample framed by `encodeSampleV` with a
  CRC-32 trailer over the length prefix and payload (`record_checksum.go`). Kind `0x02`
  (pre-0.22.0, no checksum) stays readable. Decode tier records only through
  `Tier.readRecord`, which verifies the checksum; calling `decodeSample` on a payload skips it.
- One element never fails a record: names are bounded to the 255 bytes a one-byte length holds
  (`collector.BoundString`, applied in `Collect()` and again by `appendStr`), and a list past its
  `u16` count keeps its first 65,535 entries (`storedCount`).
- `FuzzDecodeSample` and `FuzzReadRecord` must never panic on malformed input.
- `TestCodecPersistsEveryField` fails when a field of a sample does not survive
  encode → decode; a new field needs a codec home, not just an `agg` tag.

Full walkthrough: [Adding a Metric Type](docs/dev/14-adding-metrics.md),
[Binary Codec](docs/dev/06-storage-codec.md).

### Tier write order

A record the header of a tier lists never changes. Views in another process (the TUI) rely on it
to tell what they read whole (`readOnlyScan`), and so does an owner that is killed. So
`writePayload` has the header drop the oldest records (`moveTail`) before their bytes or the
sentinel overwrite them, and list the new one only once it is written. Write to an open tier file
through `Tier.writeAt` only: its `wroteFile` hook lets `TestReadOnlyViewBetweenTheOwnersWrites` and
`TestTierReopensAfterACrashBetweenAnyTwoWrites` check the file between any two writes, and
`TestTierReadsItsHistoryAfterAFailedWrite` fail each of them.

### Tier seek index

`internal/storage/tier_index.go` keeps a sparse record index per tier and saves it at clean
shutdown as `tier_N.idx`, adopted only when it matches the tier header exactly. `Tier.Write`
maintains it; any other code that writes records into an open tier (test helpers simulating
older writers) must go through `writePayload`, which calls `seekAppend` like `Write` does, or
seeking scans skip those records.
`TestSeekIndexScansMatchFullScans` requires seeking scans to equal full scans; read-only
tiers (the TUI) build and extend their own index, checked by
`TestReadOnlySeekIndexMatchesFullScans`, `TestReadOnlySeekIndexSurvivesAnUnseenLap` and
`TestReadOnlySeekIndexBuiltAsAPassBegins`.
The index also tracks each pass's newest backstep (a record written below an earlier
timestamp, after the clock stepped back) and greatest timestamp: a scan stops at the first
record past its window only beyond the backstep, and skips the previous pass only when its
greatest timestamp precedes the window (`TestScansFindRecordsWrittenAfterAClockStep`,
`TestScansReadThePreviousPassAcrossAClockStep`). Without an index a scan reads every record.

`Tier.SnapshotTo` (backups) copies a tier without its lock, then re-copies only the header and
the ring range written since. Code that changes any other byte of an open tier file at runtime
must extend that patch, or backups silently diverge (`TestSnapshotCopiesWritesMadeDuringTheCopy`).

### Aggregation — schema-driven

Declare a policy for **every numeric field** of a collector type with an `agg` struct tag:
`mean` (duration-weighted), `mean_nonnegative` (excludes negative unavailable sentinels), or
`last` (monotonic counters, identities, fixed capacities). Mark the stable key of each element in
a dynamic slice with `identity` (`identity_fallback` only when the primary key can be empty).
`TestAggregationPoliciesCoverSampleSchema` fails on any omission. Do not hand-write deep-copy or
per-application reducer branches.

### Collectors

- **Return `nil` on failure** — never break the whole sample because one subsystem is missing.
- For cumulative counters that reset on restart, guard the delta against rollback
  (`internal/collector/nginx.go`, `internal/collector/apache2.go`). A reset must not produce an
  absurd rate.
- A new outbound connection needs a Landlock grant in `internal/sandbox/sandbox.go`
  (`addURL`/`addTCPConnect` for TCP, `addHostName` for DNS, `addUnixSocket` for a Unix socket),
  or the sandbox blocks it at runtime; `TestServeUnderTheSandbox` (cmd/kula) re-tests the
  collectors under it.

### HTTPS listener — fixed protocol, fail closed

`internal/web/tls.go`, `selfsigned.go`, `redirect.go`. `web.tls` has five settings (`enabled`,
`cert`, `key`, `redirect_http`, `hsts`) and none for the protocol, on purpose.

- TLS 1.3 only, with the key exchanges `tlsKeyExchanges` names (the post-quantum hybrids,
  ML-KEM-1024 alone, then the curves alone). Do not add a setting for versions, cipher suites
  or key exchanges, and do not leave the set to Go's defaults.
  `TestTLSListenerSpeaksOnlyTLS13` and `TestTLSListenerPrefersPostQuantumKeyExchange` pin both.
  `GODEBUG=tlsmlkem=0` changes Go's defaults, not a set that is named
  (`TestTLSKeyExchangesDoNotFollowGODEBUG`).
- With `web.tls` on, `Start` serves HTTPS or returns an error. No failure may leave the port
  serving Kula in the clear, and every listener `createListeners` opens is wrapped
  (`TestTLSStartFailsClosed`, `TestSelfSignedStartFailsClosed`,
  `TestTLSListenerServesNothingInTheClear`).
- The certificate is read again while Kula runs (`certStore`), under the sandbox. A Landlock
  grant on a file follows that file, not its path, and a renewed certificate is renamed into
  place: `addWebTLS` grants the directory when it is the certificate's own. Any other file read
  at runtime that may be replaced needs the same (`TestSandboxKeepsRenewedTLSFilesReadable`).
- Clients that refuse a certificate do not tell Kula, so `housekeep` looks at it every five minutes
  without a connection, files before dates, and logs its near end and its end once each
  (`TestCertificateEndIsLoggedOnce`). When an end is near (`endsSoon`), `TLS-003` and
  `kula-cert.sh check` decide by the same rule: change the three together.
- `weakChain` refuses the chains kula-scan's `TLS-003` fails as weak; change them together.
  A sound chain that browsers refuse (a P-521 or Ed25519 key, an Ed25519 signature, an ML-DSA
  key or signature) is served with a warning, `browserRefusal`, and `TLS-003` warns of it
  (`browserRefusals`): never refuse it, tools connect to it
  (`TestCertificateBrowsersRefuseIsServedWithAWarning`,
  `TestMLDSACertificateIsServedWithAWarning`). `scripts/kula-cert.sh` makes every key type
  with `openssl` and warns of the same ones: a type added or judged differently changes it
  too (`TestCertScriptMakesWhatKulaPresents`). The same goes for a certificate clients refuse in
  the use it is for (`useRefusals` here and in the scanner, `judge_use` and `judge_issuer` in the
  script), which `TestCertScriptCheckNamesWhatClientsRefuse` holds the script and Kula to. A
  command it runs is in its `TOOLS`, and what it
  writes goes through `stage` and `publish`, or `--dry-run` writes
  (`TestCertScriptDryRunWritesNothing`).
- Without `cert` and `key`, Kula presents a self-signed certificate it keeps in
  `<storage>/tls`. Anyone who reaches the port reads it before any login, so it names
  `kula.local` and `localhost` and nothing of the host: no host name, no address, nothing from
  the configuration (`TestSelfSignedCertificateSaysNothingOfTheHost`). Its fingerprint is all a
  user can check, so a new one is made only when it must be
  (`TestSelfSignedCertificateIsRemadeOnlyWhenItMust`). One that is not valid yet at a start is
  kept, with a warning: the clock may be what is wrong, as at a boot before it is synchronised.
  Only a clock set back while Kula runs replaces it
  (`TestSelfSignedCertificateFollowsAClockSetBack`). It is not a CA certificate; keep it so.
- `Strict-Transport-Security` on Kula's own listener is `web.tls.hsts`, off by default: a
  browser that trusts the certificate then refuses plain HTTP for the host name, on every port
  and for its subdomains, for a year. Without `web.tls`, behind a trusted proxy, the header
  follows `X-Forwarded-Proto` as before (`sendsHSTS`, `TestHSTSIsSentOnlyWhenAsked`).
- Over HTTPS (`requestIsHTTPS`: Kula's listener, or a trusted `X-Forwarded-Proto`) an `Origin`
  or `Referer` is the request's own only with the `https` scheme: the `http://` page of the
  same host and port is one anybody on the network can serve. Compare origins through
  `sameOrigin` only (`TestOriginOverHTTPSMustBeHTTPS`, `TestSameOrigin`).
- Over HTTPS the session cookie is `__Host-kula_session` (`__Secure-` with a base path), which no
  `http://` page can set, and Kula reads no other name there. Take a request's session from its
  cookies through `cookieSessionToken` only, so that auth and the CSRF token go by the same one
  (`TestSessionCookieAnotherServiceCannotReplace`).
- With `web.tls` on, a restart drops the sessions whose cookie was issued without `Secure`
  (`TestLoadSessionsDropsThoseIssuedInTheClearBehindTLS`). A login issues its session through
  `CreateSessionFor`, with the flag its cookie carries.
- A plain HTTP request to the port is told from TLS by its first byte (`splitListener`), read on
  a goroutine of the connection's own, never in `Accept`. Only a GET or HEAD without
  `Authorization` is redirected, and only to the request's own `Host`; everything else is a 400,
  and nothing of Kula's is ever answered in the clear (`TestPlainHTTPIsRedirectedToHTTPS`).
  `plainListener.Close` must end its `Accept`: `http.Server.Close` waits for it
  (`TestPlainSideStopsOnItsOwn`).
- HTTP/2 is offered behind TLS. A handler that takes over the connection (the WebSocket
  upgrade) works on HTTP/1.1 only, which browsers use for it, and a response to `HEAD` ends at
  its headers there: a handler's later write fails, which is not its error
  (`TestTLSHeadOfThePageOverHTTP2`).
- What a client alone can cause is not logged for every request it sends: a failed handshake
  and an HTTP/2 preface that never came are logged at the debug level only (`serverErrorLog`),
  and a response the client did not take is not logged at all (`writeJSON`). A JSON answer goes
  out through `writeJSON` (`TestTLSHandshakeErrorsAreLoggedAtDebugLevelOnly`,
  `TestWriteJSONLogsNoFailedWrite`).

### Embedded assets and i18n

- `internal/web/static/`, `internal/i18n/locales/`, `VERSION` and `config.example.yaml` are
  `//go:embed`ed — rebuild for edits to take effect.
- SRI hashes are computed at startup by walking every `static/**/*.js`, but a hash protects
  only a script the page names with it: a new classic script needs its `<script integrity>` tag,
  and a new module needs a `<link rel="modulepreload" integrity>` in every page that imports it,
  directly or not, or the browser runs it unchecked. `TestPagesLoadEveryScriptWithIntegrity`
  walks each page's import graph and fails on a module without one. Both need CSP clearance.
- Served `.css`/`.js` (except vendored `*.min.*`) is minified at startup by
  `internal/web/minify.go`, and SRI hashes cover the minified bytes. `TestEmbeddedAssetsMinify`
  fails if a shipped asset no longer minifies (it would silently be served unminified). Tests
  that assert on source text must read `staticFS`, not the served response.
- 26 locale files. `TestCurrentUITranslationsCoverEveryLocale` requires every locale to carry
  every key of `internal/i18n/locales/en.json`, non-empty, and rejects keys `en.json` no longer
  has. Adding, renaming or removing a UI string means editing **all** locale files.

### Dashboard chart lifecycle

- Off-screen charts defer layout and drawing, but must drain Chart.js mutation records during
  controller flushes. `chart-controller.js` calls the vendored private `_updateHiddenIndices()`
  method to preserve hidden-point indices when data is trimmed; do not simply clear
  `_dataChanges`. The x-axis tick callback in `charts-init.js` reads the private time-scale
  `_unit`. `TestChartBundle` asserts both exist; recheck them when upgrading Chart.js.
- Chart.js binds its dataset controllers again only in `update()`, which an off-screen chart
  defers. Remove a dataset from a chart only through `dropDatasets()` (`chart-envelope.js`),
  which updates the chart at once; after assigning a filtered `datasets` array yourself, the
  next live point throws and no chart is drawn again.
  `TestChartDatasetsAreDroppedThroughTheHelper` fails on a module that does.
- Dashboard cards enter the page only through `card-layout.js` `placeCard()`, and only
  `arrangeCards()` moves them. The layout must stay a function of the cards present, the stored
  order (`kula_card_order`) and the mode. Never append a card yourself or give it a persistent
  CSS `order`; expand's temporary orders are the exception. A new application group goes in
  `APP_GROUPS` (`card-order.js`). `history_dashboard_client.js` requires every card to carry
  `data-card-section` and a computed `order` of 0.
- A chart's time window is set only through `setChartWindow()` (`charts-init.js`), which sets
  the tick unit with it (`chartTimeUnit`, `format.js`). Left to Chart.js the unit follows how
  many labels fit a card, and cards of different widths tick one window in different units.
- Split-card Graph Bounds menus reuse `main.js`'s shared outside-click handler. Do not add
  per-card document listeners that retain discarded cards. Keep opening and menu interactions
  from dismissing the dropdown, and preserve dismissal on unrelated bubbling icon clicks.
- Run `./addons/test-frontend-regressions.sh` when changing viewport culling, split-card
  teardown/dropdowns, card placement or Rearrange mode, the AI panel, or the vendored Chart.js
  version. It covers mutation retention, point visibility after trimming, split-card
  listener/instance cleanup and card placement, and drives the real `kula serve` in Chromium to
  check live streaming versus bucketed refreshes, rearranging with real input, and the AI
  panel against a fake Ollama. These browser
  fixtures require Node.js 22+, Chromium/Chrome and Go. The separate Frontend workflow
  (`.github/workflows/frontend.yml`) runs each with its own timeout; `./addons/check.sh` does not.
- `js/chartjs/chartjs-bundle.min.js` is generated from `addons/chartjs/` by
  `./addons/build-chartjs.sh`; never hand-edit it. CI's `chartjs-bundle` job rebuilds it from the
  lockfile and fails when the committed file differs. It registers only the line controller,
  line/point elements, linear/time scales, Legend, Tooltip and zoom, with a native-`Date` time
  adapter. Any other chart type, scale or plugin (e.g. Filler for `fill`) must be added to
  `addons/chartjs/entry.js` and rebuilt. `TestChartBundle` pins the registered set. A distro
  build swaps the bundle for the upstream UMD trio with
  `addons/packaging/replace_chartjs.sh`, which rewrites the template, the fixtures and those
  tests accordingly — the "never hand-edit" rule applies to this repo, not to that helper.
- npm is used only through `addons/build-chartjs.sh` and `addons/chartjs/diff-bundle.sh` (or by
  hand in `addons/chartjs/`, whose `.npmrc` applies the same guards): `ignore-scripts=true`,
  `min-release-age=14`, exact pins.
  `verify-lock.js` rejects a lockfile older than v2 (no `packages` map), a direct dependency
  of any kind that is not an exact pin or not locked, and any locked package whose `resolved`
  and sha512 `integrity` are not exactly the registry's `dist.tarball` and `dist.integrity`
  for its name and version, or that is under 14 days old. `addons/chartjs/verify-lock.test.js`
  checks it offline against crafted lockfiles. Do not bypass it or add npm dependencies
  elsewhere.
- Dashboard modules keep preferences through `js/app/prefs.js`, never `localStorage` directly:
  blocked site data makes every access throw, which would stop the dashboard.
  `TestDashboardStorageGoesThroughPrefs` enforces it; only the import-free `tv-mode.js` guards
  its own calls.
- `/api/history` metadata is a contract with the dashboard's live-refresh and aggregation logic.
  `TestHistoryResponsesMatchDashboardContract` (storage) feeds real responses to the frontend
  modules; add a scenario there when a change alters tiers, steps, clipping or extrema profiles.

### kula-scan — black-box, catalog-driven

`cmd/kula-scan/` judges a running Kula over the wire and imports nothing from `internal/` (only
the root `kula` package, for its version).

- Every finding ID has one entry in `catalog` (`catalog.go`) and is declared by exactly one check
  in `allChecks()`; discovery's come from `discover()`. `TestCatalogCoversEveryEmittedID` and
  `TestRegistryDeclaresEveryCatalogID` fail otherwise. A title never varies; the detail does.
- A check passes only when every request it sent was answered: some unanswered, with nothing
  wrong in the rest, is an ERROR naming them (`unansweredDetail`, exit 3). It never FAILs a
  correct Kula: an operator's choice is a WARN tagged `expecting(key)`, which `-expect` gates,
  and that key's `expectKeys` entry lists the ID (`TestExpectKeysNameTheirFindings`). A flag
  value under which a correct Kula would FAIL is a usage error (`limitsError`: a `-dos-wait`
  not over `minDoSWait`).
- A declared `-expect` key is shown or the run is inconclusive: `requireJudged` makes ERRORs of
  its SKIPs when no finding of the key judged anything. So a check SKIPs only where it has
  nothing to judge, and leaves a finding out where the absence is the pass, as `AUTH-000` with
  auth on (`TestRequireJudged`, `TestExpectationNothingJudgedIsAnError`).
- `ReportOptions` and `TargetInfo` go into the JSON, JUnit and SARIF reports alike: an option
  that shapes a run is recorded there, and what the run did not learn is `null`, never `false`
  (`TestTargetInfoIsNullForWhatWasNotLearnt`). The text report prints a `fix:` for an ERROR too.
- With the auth posture unknown (`web.ui: false`, an unreadable `/api/auth/status`) only the
  checks `runsWithoutAPI` names run, and under a refused `Host` name only those
  `runsUnderRefusedHost` names. A new check that still judges something there goes in the list,
  or it is silently skipped.
- WebSocket probes upgrade through `wsDialRetry` and end a connection through `closeWS`, which
  waits for the target to end it and so for Kula to free its per-address place; after a merely
  dropped one the next upgrade can get a 429 under a limit of one
  (`TestWebSocketChecksFitInOneSlot`). Only `WS-FLOOD` drops its connections, on purpose.
- A default run spends one login, through `ensureSession()`, and logs out; it never sends a
  wrong password for the supplied account (`TestDefaultRunLogsInOnceAndOut`).
- Every probe that posts to `/api/login` runs before `RATE-LOGIN` and `BYPASS-XFF`, which exhaust
  the login limiter; `FUZZ-LIVENESS` runs last. The comment in `allChecks()` is the budget and
  `TestLoginBudgetOrder` the order; a probe that spends logins updates both.
- A response on a raw connection is read through `readResponse` or `readRawResponse`: net/http
  parses a status line of `000` as status 0 without an error, and a `1xx` is no final answer
  (`TestStatusCodesUnder100AreNoAnswer`, `TestInformationalAnswersAreReadPast`). Code that
  calls `http.ReadResponse` itself refuses a status under 100 too (`statusUnder100`). What a
  target sends is hostile input: `FuzzReadRawResponse`, `FuzzScanPageTags` and `FuzzH2Answers`
  cover those readers, the SRI page scanner and the reader of HTTP/2 frames, and a new parser
  of a target's bytes gets a target too.
- A fuzz anomaly is the target's own. A 502 or 504 without Kula's JSON error is the answer of a
  gateway in front (`gatewayAnswer`), counted apart and a WARN
  (`TestFuzzPathThroughAProxyWithSmallBuffers`). `FUZZ-LIVENESS` FAILs a target that no longer
  answers only when it answered `/health` before the first fuzz probe and was sent a fuzz
  request since; otherwise it is an ERROR (`TestFuzzLivenessBlamesOnlyTheFuzzing`). A fuzz
  probe is registered through `fuzzProbe` and counts what it sent into `s.fuzzSent`
  (`fuzzVerdict` does), or a crash it causes reads as an outage
  (`TestEveryFuzzProbeCountsWhatItSent`).
- `TLS-001` and `TLS-005` pass only on the `protocol_version` alert. A handshake ended any
  other way is an ERROR: a server that speaks the version with suites Go's client does not
  offer ends it the same way (`TestTLSRefusalsOtherThanProtocolVersionAreErrors`).
- A new server safeguard, route or limit needs its scanner check. `TestScanJudgesTheRealKula`
  (`integration_test.go`) boots the real `kula serve` per posture and requires every ID its
  tables do not name to PASS (`go test -short` skips it; `KULA_SCAN_SLOW=1` adds the slow DoS
  probes). A new deliberate 5xx needs an entry in `deliberate5xx` (`checks_fuzz.go`), or `-fuzz`
  reports it as an anomaly.

### kula-hub — an instance sends data, never a page

`cmd/kula-hub`, `internal/hub`, on `internal/web/site.go`. The hub shows an instance with Kula's
dashboard from its own build, so whoever controls one instance does not get the hub's session.
It is in beta for now; `docs/dev/17-kula-hub.md` lists where that is said.

- Pass on a route of an instance only through `proxied` (`proxy.go`), and nothing of its headers but
  what `passOn` picks. Never serve HTML, a script or a redirect of an instance
  (`TestOnlyDataOfAnInstanceReachesTheBrowser`).
- A password goes only to the origin it was entered for, over a verified or pinned certificate. A
  changed origin or fingerprint asks for it again, and no redirect is followed. There is no setting
  that skips verification.
- One WebSocket for each instance, whatever the number of viewers: Kula allows 5 per address.
- The dashboard's modules run against older instances too: a field they read that is new in Kula may
  be missing.
- A preference that concerns one host's devices goes in the list of `storageKey()` (`prefs.js`).
- A `hub_*` string goes in all 26 files of `internal/hub/locales/`, and one no page shows is refused
  (`TestLocales`).
- The hub's example config is its defaults (`TestHubExampleConfigShowsTheDefaults`), and it never
  listens beyond loopback without a login by default (`TestHubIsNotOpenByAccident`).
- Run `internal/hub/testdata/hub_test.mjs` after a change to it (the frontend regressions do).

### Build and lint

- **CGO-free** (`CGO_ENABLED=0`). Do not introduce cgo dependencies.
- `goimports` uses `local-prefixes: kula`, so project imports form their own group. `gofumpt` is
  deliberately disabled — do not enable it (the module path `kula` has no dot, so gofumpt
  classifies project imports as stdlib and fights goimports in an unfixable loop).
- Security defaults stay strict (headers, CSRF, rate limits, sandbox). Relaxations are opt-in
  through config, never the new default.
- Keep dependencies minimal — self-containment is the product.
- Tests never use the real `~/.kula`: a config loaded without a storage directory falls back
  to it. A test that loads one sets `KULA_DIRECTORY` (`ownStorage` in `internal/config`, whose
  `TestMain` fails when a test writes to `HOME`); `HOME=/nonexistent go test ./...` must pass.
- A GET-only API route is registered through `readOnly()` (`internal/web/server.go`), which
  answers other methods with a JSON 405; add it to `TestReadOnlyRoutesRefuseOtherMethods`.
- An API route is mounted through `logged()` (`buildHandler`): the access log is its outermost
  layer, so a request that CORS, auth or CSRF refuses has its line
  (`TestAccessLogShowsRefusedRequests`).
- Every listener is served through `limitedListener` (`internal/web/connlimit.go`), below TLS and
  the first-byte split, so that a connection counts from `Accept` on
  (`TestIdleConnectionsAreLimited`). A wrapper around a connection passes on `CloseWrite`.
  What one connection can have Kula hold of a request is bounded there too, for HTTP/2 by sizes of
  its own that `MaxHeaderBytes` does not cover (`TestConnectionHoldsLittleOfARequest`).
- An answer a client takes no byte of waits up to `WriteTimeout`, with what was made for it, or
  over HTTP/2 up to `http2WriteStall` where the client does not read its socket: `WriteTimeout`
  cannot end it there (`TestStalledHTTP2ConnectionIsClosed`).
  `limitRequests` is the outermost handler and counts the requests in progress as
  `limitedListener` counts connections. `net/http` keeps a request, headers and all, until its
  answer is sent, also once its handler has returned: so the place is given back only after a
  flush, and a request refused over HTTP/2 is reset, never answered
  (`TestAnswersNobodyTakesAreLimited`). A static file is
  answered from the one copy, and the one gzip of it, that `servedStatic` and `gzippedStatic`
  hold, never read or compressed for a request (`TestStaticAssetsRevalidate`), and a compressor
  is taken through `gzipResponseWriter` only, which has `maxCompressing` of them, a share of them
  for one client (`TestGzipMiddlewareResponses`).
- Once the store is open, `runServe` returns a failure and never calls `log.Fatalf`, which
  skips the deferred `store.Close()`. What can keep the web server from starting goes in
  `Server.Listen`, which `kula serve` calls before it collects or says that it started
  (`TestServeThatCannotServeHTTPSClosesItsStore`).
- The Ansible role's `config.yaml.j2`, rendered with its `defaults/main.yaml`, is
  `config.example.yaml`: a change to the example goes into the template too
  (`TestAnsibleTemplateFollowsExampleConfig`).
- Published installers (`addons/install.sh`, `install_v2.sh`, …) never change: copies of the
  instructions pin their sha256. Changes go into a new `install_vN.sh`, and the URL and pinned
  checksum in README, `docs/user/02-installation.md` and `landing/` move to it.
- `landing/index.html` pins `landing/landing.js` with an integrity hash, and a browser refuses
  a script that no longer matches it: run `landing/gen_sri.sh` after every change to
  `landing.js`. `TestLandingPagePinsItsScript` fails when the two disagree.

## Where things live

| You want to change… | Edit |
|---|---|
| A metric or its source parsing | `internal/collector/` (plus the codec, via the guide above) |
| Record format, tiers, aggregation | `internal/storage/` |
| HTTP routes, API, middleware | `internal/web/server.go` |
| Auth, sessions, CSRF | `internal/web/auth.go` |
| HTTPS listener, TLS policy, certificate reload | `internal/web/tls.go` |
| Self-signed certificate, plain-HTTP redirect on the HTTPS port | `internal/web/selfsigned.go`, `internal/web/redirect.go` |
| Limits on open connections and requests in progress | `internal/web/connlimit.go` |
| AI proxy / Prometheus endpoint | `internal/web/ollama.go`, `internal/web/prometheus.go` |
| Dashboard SPA | `internal/web/static/js/app/` |
| Chart.js bundle contents, time-scale date adapter | `addons/chartjs/`, then `./addons/build-chartjs.sh` |
| Terminal UI | `internal/tui/` |
| Config schema and defaults | `internal/config/config.go` + `config.example.yaml` |
| Filesystem / network confinement | `internal/sandbox/sandbox.go` |
| Translations | `internal/i18n/locales/` |
| Tier-file inspector (Python) | `addons/inspect_tier.py` |
| Black-box security scanner binary | `cmd/kula-scan/` |
| Many instances in one place | `internal/hub/`, `cmd/kula-hub/`, `internal/web/site.go` |

Three binaries beyond `cmd/kula/`: `cmd/kula-hub/` (many instances in one place),
`cmd/kula-scan/` (scanner, imports nothing from `internal/`) and `cmd/gen-mock-data/` (multi-day
fixture generator).

## Documentation

The `docs/` tree is the deep reference: read the relevant page before re-deriving behavior from
code, and trust the code when the two disagree.

| Topic | Page |
|---|---|
| Architecture, project layout | `docs/dev/01-architecture.md`, `docs/dev/02-project-layout.md` |
| Build, test, fuzz, benchmarks | `docs/dev/03-building.md`, `docs/dev/12-testing.md` |
| Collector subsystem | `docs/dev/04-collector.md` |
| Storage engine, binary codec | `docs/dev/05-storage-engine.md`, `docs/dev/06-storage-codec.md` |
| Web server & API, security, sandbox | `docs/dev/07-web-server-api.md`, `docs/dev/08-security.md`, `docs/dev/09-sandbox.md` |
| Frontend, i18n | `docs/dev/10-frontend.md`, `docs/dev/11-i18n.md` |
| kula-scan | `cmd/kula-scan/README.md` (reference), `docs/dev/13-kula-scan.md` (internals) |
| Adding a metric type | `docs/dev/14-adding-metrics.md` |
| kula-hub | `docs/user/18-kula-hub.md`, `docs/dev/17-kula-hub.md` |
| Packaging, release, contributing | `docs/dev/15-packaging.md`, `docs/dev/16-contributing.md` |
| User-facing behavior and config reference | `docs/user/` |

When behavior changes, update the page that documents it, and `config.example.yaml` plus
`README.md` when the change is user-facing.
