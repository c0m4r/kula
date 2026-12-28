# Testing & QA

Kula has unit tests, race tests, native fuzz targets, benchmarks, in-process runtime security
tests, and a black-box scanner, `kula-scan`, run against the real server by an integration test.
The canonical gate is `./addons/check.sh`.

## The check gate

```bash
./addons/check.sh       # -v or --verbose lists every test, the skipped ones too
```

Runs, in order (all must pass):

1. `govulncheck ./...` — known-vulnerability scan.
2. `gofmt -l .` — fails on any unformatted file.
3. `go vet ./...`.
4. `go test -race ./...` — full suite with the race detector, the `kula-scan` tests that start a
   real Kula in a run of their own.
5. `golangci-lint run ./...`.

CI runs the equivalent ([`.github/workflows/ci.yml`](../../.github/workflows/ci.yml)) plus
Semgrep ([`semgrep.yml`](../../.github/workflows/semgrep.yml)); CI itself has no standalone
`gofmt` step. zizmor ([`zizmor.yml`](../../.github/workflows/zizmor.yml)) audits the workflow
files when they change. A separate Frontend workflow
([`frontend.yml`](../../.github/workflows/frontend.yml)) runs the
[real-browser fixtures](#real-browser-fixtures) with Node.js 22 and the runner's Google Chrome.

`-v` prints everything a test logs, even when it passes. `dbsession_test.go` drives a database
session through thousands of failures, so its tests hold the session's log lines back: a
passing test reports how many it held, a failing one prints the last 50. Set `KULA_TEST_LOG=1`
to see every line, e.g. `KULA_TEST_LOG=1 go test -v -run TestDB ./internal/collector`.

Go repeats a package's last pass (`ok … (cached)`) until a file its tests were built from, or
opened or looked at themselves, changes. What only a child process reads does not count, so a test
that runs `go build`, `node` or `python3` looks at those files itself, as `buildRealKula`,
`frontendNode` and `inspectorPython` do; otherwise the gate repeats an old pass for a broken Kula.
`go test -count=1 ./...` ignores the cache.

## Unit tests

Notable suites:

| Area | Tests |
|------|-------|
| Collectors | `cpu_test.go`, `disk_test.go`, `network_test.go`, `memory_test.go`, `process_test.go`, `system_test.go`, `containers_test.go`, `app_test.go` |
| Storage | `store_test.go`, `tier_test.go`, `codec_test.go`, `snapshot_test.go`, `migration_test.go`, `readonly_test.go` |
| Web/security | `auth_test.go`, `server_test.go`, `tls_test.go`, `redirect_test.go`, `selfsigned_test.go`, `websocket_test.go`, `ollama_test.go`, `prometheus_test.go`, `runtime_security_test.go` |
| Config | `config_test.go` |
| Sandbox | `sandbox_test.go`, `rules_test.go`, `serve_sandbox_test.go` and `tui_sandbox_test.go` (cmd/kula) |
| Backup | `backup_test.go`, `cron_test.go` |
| i18n | `i18n_test.go` |
| TUI | `tui_test.go`, `chart_test.go`, `history_test.go` |

Collectors are driven against synthetic `/proc` and `/sys` fixture trees under
[`internal/collector/testdata/`](../../internal/collector/testdata/), so they run deterministically
on any machine. `TestCollectFillsTheWholeSample` runs the whole collector on such a host twice, two
seconds apart, and requires every part of the sample. The sandbox tests are mostly *negative* tests
— they assert that forbidden writes/exec/network actually fail once Landlock is enforced, as far as
the kernel's Landlock ABI enforces it — and `TestServeUnderTheSandbox` checks that every collector
and listener still reaches its target under it, running `kula serve` four times: with the web
server on a Unix socket, on TCP, over HTTPS (`web.tls`, whose certificate directory must be the one
grant it adds and whose certificate must be announced in the log), and over HTTPS with its own
certificate (no grant added; Kula must write the self-signed pair into its storage directory under
the sandbox, the key `0600`, and serve it to a client that verifies it as `kula.local`). Over
HTTPS, a plain request to the port must be redirected to the same URL over `https://`.
`TestWebTLSGrants` (`rules_test.go`) pins what `web.tls` grants, and
`TestSandboxKeepsRenewedTLSFilesReadable` (`sandbox_test.go`) renews the certificate and key from
outside an enforced child process in each way a deployment does (renamed over, certbot's symlinks
moved, a mounted secret's directory swapped, rewritten in place) and requires the child to read the
new files and nothing beside them. See [Landlock
Sandbox](09-sandbox.md#the-https-certificate-webtls).

[`tls_test.go`](../../internal/web/tls_test.go) starts the real `Server` with `web.tls` on a
loopback port and a certificate from a test CA. The listener must:

- complete a handshake at TLS 1.3 only, with one of its three AEAD suites, and refuse clients
  capped at TLS 1.2, 1.1 and 1.0 whatever suites they offer (`TestTLSListenerSpeaksOnlyTLS13`);
- agree a hybrid post-quantum key exchange with a client that supports one, ML-KEM-1024 alone
  before a curve and after a hybrid, each listed group alone, and refuse P-521
  (`TestTLSListenerPrefersPostQuantumKeyExchange`; Go's client sends its key share for the
  group agreed, so the listener's request for another share is not exercised), and keep its
  set under `GODEBUG=tlsmlkem=0` (`TestTLSKeyExchangesDoNotFollowGODEBUG`);
- serve a sound certificate that not every browser accepts, with a warning in the log
  (`TestCertificateBrowsersRefuseIsServedWithAWarning`; for a post-quantum ML-DSA key,
  `TestMLDSACertificateIsServedWithAWarning`), and warn of one that clients refuse in the use it
  is for as `kula-cert.sh check` does (`TestCertScriptCheckNamesWhatClientsRefuse`);
- serve HTTP/2 with HSTS (`web.tls.hsts` on) and a `Secure`, `HttpOnly`, `SameSite=Strict`
  session cookie recorded as issued over HTTPS, and HTTP/1.1 to a client that asks only for it
  (`TestTLSServesHTTP2WithHSTSAndASecureCookie`), and the live stream over `wss`
  (`TestTLSWebSocket`);
- keep a user signed in whatever `kula_session` another service on the host name has set, on
  Kula's own TLS listener and behind a trusted proxy, with and without a base path
  (`TestSessionCookieAnotherServiceCannotReplace`);
- warn at a start with auth on that serves other hosts without HTTPS, and only then
  (`TestPasswordsOverPlainHTTPAreWarnedOf`);
- send `Strict-Transport-Security` only with `web.tls.hsts` and security headers on, never by
  default, and behind a trusted proxy without `web.tls` on `X-Forwarded-Proto: https` alone
  (`TestHSTSIsSentOnlyWhenAsked`);
- refuse a state-changing request and a WebSocket upgrade whose `Origin` (or, without one,
  `Referer`) is `http://` on its own host and port, or has no scheme, and accept `https://`
  (`TestOriginOverHTTPSMustBeHTTPS`); `TestSameOrigin` pins when the scheme counts: on Kula's own
  TLS listener and behind a trusted proxy that says `https`, never over plain HTTP;
- answer a `HEAD` of the dashboard page over HTTP/2, whose response ends at its headers, with a
  `200` and log it as one: the page is rendered whole before it is sent, where written piece by
  piece its second write failed and was logged as a template error and a `500`
  (`TestTLSHeadOfThePageOverHTTP2`);
- answer a plain HTTP request with nothing of Kula's, on each listener of a dual-stack bind
  too: a redirect to `https://` with `redirect_http`, a `400` without, and TLS 1.3 on the same
  port either way (`TestTLSListenerServesNothingInTheClear`);
- load what [`scripts/kula-cert.sh`](../../scripts/kula-cert.sh) makes with `openssl`, for
  every key type it offers, self-signed and signed by its CA, and warn of the same types as
  the script does; its `check` refuses the pairs Kula refuses and warns of those clients
  refuse, its CA signs nothing a request asks for beyond its key, and one limited with
  `--permit` is believed for nothing else, also when its key is used without the script. A dry
  run writes nothing and names what the same command then writes. The script runs with only the
  commands it looks for in its `PATH`, so one missing from its list `TOOLS` fails every test
  (`cert_script_test.go`, skipped without `bash` and `openssl`; the ML-DSA cases need
  OpenSSL 3.5);
- not start, with the port left closed, on a missing certificate or key, a key of another
  certificate, a file that is no certificate, a 1024-bit RSA key, a file over 1 MiB, a FIFO or
  a directory in place of a file, a key protected by a passphrase (named as that, in both PEM
  forms), or a Unix socket (`TestTLSStartFailsClosed`);
- present a certificate and key renamed over the old ones, keeping the old certificate while
  only one of the two is new and logging that once (`TestTLSListenerPresentsARenewedCertificate`);
- log failed handshakes, and connections that agreed on HTTP/2 and sent something else, only
  at `web.logging.level: debug`, and other server errors at every level
  (`TestTLSHandshakeErrorsAreLoggedAtDebugLevelOnly`);
- not log a JSON answer a `HEAD` over HTTP/2 did not take, while a value `encoding/json`
  refuses is still logged (`TestWriteJSONLogsNoFailedWrite`);
- stop when `Shutdown` comes before `Start` has begun serving, the redirect server with it,
  without a data race (`TestTLSShutdownRacingStart`).

`TestCertStoreKeepsTheCertificateItCannotReplace` drives the certificate store through every
state its files can be in: unchanged, within the check interval, missing, torn, restored,
rewritten in place, weak, expired, unreadable and then readable. `TestWeakChain` pins the
weak-chain rules, `TestDescribeCertificate` the startup line and the validity warning, and
`TestPlainListenerStaysPlain` that nothing changes without `web.tls`. `TestLoadValidatesWebTLS`
(`internal/config`) pins the refusals at config load (a certificate without its key and the
reverse, relative paths, a Unix socket, `KULA_UNIX_SOCKET` included), that `redirect_http` is
on and `hsts` off unless set, and that `web.tls` with neither certificate nor key loads.
`TestLoadSessionsDropsThoseIssuedInTheClearBehindTLS` (`auth_test.go`) restores, behind
`web.tls`, only the sessions whose cookie was issued with `Secure`, logs how many it dropped,
and restores all of them without `web.tls`.

[`redirect_test.go`](../../internal/web/redirect_test.go) covers plain HTTP on the HTTPS port:

- `TestPlainHTTPIsRedirectedToHTTPS` pins the answer to each kind of plain request: a `307` to
  the same host, port, path and query for a `GET` or `HEAD` (by address, by name with and
  without a port, by IPv6 address, over HTTP/1.0 with a `Host`, with a cookie, with a path like
  `//evil.example/x`), with no body; a `400` for a `POST`, a `DELETE`, a bearer token, a
  password, no `Host`, another server's URL, a `Host` with a path or a user, `OPTIONS *` and
  bytes that are not HTTP. Every answer closes the connection and carries no page, data or
  HSTS header.
- `TestPlainHTTPLinkEndsAtTheHTTPSPage`: a client that follows an `http://` link arrives at the
  page over TLS 1.3, and the access log shows `[HTTP] 127.0.0.1 GET /health 307 …`.
- `TestPlainRequestsAreLoggedByTheirPeer`: with `trust_proxy` on, that line still names the
  connection's address, not the `X-Forwarded-For` a plain request carries.
- `TestSilentConnectionsDoNotHoldUpTheListener`: twenty connections that send nothing do not
  delay a TLS handshake or a plain request, and are closed after `firstByteTimeout`.
- `TestIdleConnectionsAreLimited` ([`connlimit_test.go`](../../internal/web/connlimit_test.go)):
  connections that send nothing count against their address's limit, over plain HTTP and before
  a TLS handshake; another address is still served, and one that ends gives its place back.
- `TestConnectionHoldsLittleOfARequest`: headers over 32 KB get a 431 over plain HTTP and HTTPS,
  and the server's HTTP/2 `SETTINGS` and window allow no more than its own limits.
- `TestAnswersNobodyTakesAreLimited`: requests for the page and for `/health` over HTTP/2, on
  streams with a window of 0, count against their address's limit until their answers are taken;
  one more is reset, another address is still served, and requests that end give their places back.
- `TestStalledHTTP2ConnectionIsClosed`: a client that stops reading its HTTP/2 connection loses it,
  and its request, after `http2WriteStall`.
- `TestPlainSideStopsOnItsOwn`: closing the plain side ends its `Accept` (which
  `http.Server.Close` waits for), drops plain connections after it, leaves the TLS side
  accepting with the first byte given back, and closing the listener ends both.
- `TestRedirectableHost` pins which `Host` values may go into a `Location`, and
  `TestRedirectIsOffWithoutTheSetting` that `redirect_http: false` leaves no redirect server and
  `net/http`'s own `400`.

[`selfsigned_test.go`](../../internal/web/selfsigned_test.go) covers the certificate Kula makes
without `cert` and `key`:

- `TestSelfSignedCertificateIsMadeKeptAndPresented`: a start makes it in the storage directory
  and presents it; a client that trusts it verifies it as `kula.local` and as `localhost`; it
  is ECDSA P-384, not a CA, for server auth only, valid 730 days and not weak by `weakChain`;
  the key is `0600` in a `0700` directory; the log has the reason, the startup line, the two
  names and the fingerprint; the next start, with another listen address and `allowed_hosts`,
  presents the same certificate and makes none.
- `TestSelfSignedCertificateSaysNothingOfTheHost`: with every address bound and names and
  addresses in `allowed_hosts`, the certificate names `kula.local` and `localhost` alone, no
  address (loopback included), subject and issuer `CN=kula.local,O=Kula self-signed`, and its
  bytes hold neither the machine's name nor the configured ones.
- `TestSelfSignedCertificateIsRemadeOnlyWhenItMust` drives `ensure` through each case: none,
  kept, 30 days before the end and not a day earlier, one that names a host (as an earlier
  build made them), a torn file, another certificate's key, and a directory it cannot write to.
- `TestSelfSignedCertificateIsRenewedWhileRunning`: a running server that finds its own
  certificate ten days from its end presents a new one, the one kept, logs its fingerprint, and
  does not replace it again.
- `TestSelfSignedCertificateFollowsAClockSetBack`: a store whose clock read a time past the
  certificate's start, and reads one before it now, makes a new one, once; a certificate that
  is not valid yet when Kula finds it is kept, by `ensure` and by the running store, and the
  start's `Security Warning` names the directory to delete.
- `TestSelfSignedStartFailsClosed`: a certificate Kula cannot write stops `Start` with the port
  closed, and a certificate without its key is not taken for none.

`TestServeThatCannotServeHTTPSClosesItsStore` (`cmd/kula`) starts `kula serve`, under its
sandbox, with a directory as `web.tls.key`: it must exit with status 1 and
`… is not a regular file`, without saying that it started, and with the seek indexes a closed
store saves.

Tests never use the real `~/.kula`. A config loaded without a storage directory falls back from
`/var/lib/kula` to `$HOME/.kula`, creating it and writing a probe file there, so a test that
loads one gives it a directory of its own: `ownStorage` in `internal/config`, `KULA_DIRECTORY`
for a child process. That package's `TestMain` points `HOME` at an empty directory and fails
when a test writes to it, and `HOME=/nonexistent go test ./...` passes.
[`cli_test.go`](../../cmd/kula/cli_test.go) runs the built command as a child process with
`HOME`, `KULA_DIRECTORY` and `KULA_UNIX_SOCKET` inside its temporary directory, and kills it
after 20 s. It covers `--help` after every command, a refused extra argument, a `-config` after
the command, and the exit status of `inspect`.
`TestExampleConfigShowsTheDefaults` (`internal/config`) fails when `config.example.yaml` shows a
value that is not the built-in default, but for the few it names.
`TestEveryMetricReportsItsField` compares each line of `/metrics` with
[`testdata/metrics.txt`](../../internal/web/testdata/metrics.txt), by the field of the sample its
value comes from: dashboards and alerts depend on these names and labels.
`TestPageHasTheElementsItsModulesLookUp`, `TestPageSpeaksToScreenReaders` and
`TestPagesAskOnlyForKnownTranslations` (`static_assets_test.go`) check the embedded pages against
the dashboard's modules and `en.json`: every element looked up by id exists, buttons that show
only a symbol have a translated name, and every translation key used is a known one.
`TestLandingPagePinsItsScript` (root package) fails when the integrity hash
`landing/index.html` pins for `landing.js` is stale; `landing/gen_sri.sh` regenerates it.

When Node.js is available, `server_test.go` runs `history_frontend_test.mjs`. It checks request
cancellation and stale responses, envelope preservation, formatter reuse, missing-data breaks,
viewport batching and culling, gestures, keyboard exploration and complete formula-safe CSV.
Its last test loads the real Chart.js the way `index.html` does: a chart that loses a dataset
while its update is deferred must keep accepting points.
It also runs `chart_bundle_test.mjs`. That test checks that the vendored Chart.js bundle registers
only the dashboard's components and keeps time-axis ticks on local hours across a DST switch. It
also covers the calendar math of the native `Date` adapter.
`ollama_test.go` runs [`ai_stream_test.mjs`](../../internal/web/testdata/ai_stream_test.mjs), which
feeds the AI panel's stream reader the chat's Server-Sent Events byte by byte, and checks the
answer's length cap, that its repaints are coalesced into animation frames, and that a chat
request keeps to the server's limits, which the Go test passes in from its constants. It also
checks that only answered questions are sent back (so turns alternate), the error messages chosen
for each failure, and the chart CSV of `ai-chart-csv.js` (row times, mean and max buckets).
`TestAIMarkdownFrontend` runs [`ai_markdown_test.mjs`](../../internal/web/testdata/ai_markdown_test.mjs)
on both the source and the served, minified `ai-markdown.js`: code blocks stay verbatim, every
output passes an allowlist of tags and attributes, and 32 KiB adversarial inputs render within a
budget of CPU time, which a busy CI runner does not use up.
`TestHistoryResponsesMatchDashboardContract` (storage) checks the `/api/history` contract from
both sides. It queries real stores the way the dashboard does (unaligned millisecond bounds and
its point budget): raw and 2s-bucketed five-minute views, a right-edge clip, an outage, an empty
window, and tier-1 history with legacy, current and mixed buckets. It asserts the server
metadata, then runs [`history_contract_test.mjs`](../../internal/web/testdata/history_contract_test.mjs)
on the encoded responses. The dashboard's own modules must reach the expected live-streaming
decision, aggregation choices and gap markers. They must also draw every CPU bucket in Max, and
the test checks that partial extrema profiles name real JSON fields. Every resolution the server
can format must parse in each frontend parser. Add a scenario when a change alters tier choice,
output steps, clipping or extrema profiles.
Storage tests cover sparse contributing statistics through multiple reductions, disk round
trips, malformed metadata, old records and parity with the Python decoder. API tests retain
the 31-day range cap even when more data exists on disk.

Legacy compatibility fixtures encode the actual pre-policy binary layout, verify the scalar
allowlist, preserve rounded legacy extrema across decode batches, and reject promotion of
lossy Data-only coarse records. Frontend and browser tests cover mixed legacy/current
history, unavailable connection/device extrema, selector visibility, split charts, chart
explanations and CSV provenance. Section filtering and cached metadata retain ownership.
Regression cases also reject inherited properties and nested wildcards in partial profiles,
keep unavailable replication lag out of lines, bands and CSV, and check that filesystem
tooltip byte counts follow Avg/Min/Max in both single and split charts.

## Fuzzing

Go-native fuzz targets (each with a committed seed corpus that also runs under plain
`go test`):

| Package | Target |
|---------|--------|
| `config` | `FuzzNormalizeBasePath`, `FuzzValidateOllamaURL`, `FuzzParseSize`, `FuzzParseRetention` |
| `web` | `FuzzValidateOrigin`, `FuzzGetClientIP`, `FuzzRedirectToHTTPS`, `FuzzMinifyJS`, `FuzzMinifyCSS` |
| `collector` | `FuzzParseNginxStatus`, `FuzzParseApache2Status`, `FuzzParseUintBytes`, `FuzzCustomMessage`, `FuzzCollectProcessesStat` |
| `storage` | `FuzzDecodeSample`, `FuzzReadRecord`, `FuzzExtractTimestamp`, `FuzzEncodeDecodeRoundTrip`, `FuzzSeekSidecar`, `FuzzOpenTier` |
| `cmd/kula-scan` | `FuzzReadRawResponse`, `FuzzScanPageTags`, `FuzzH2Answers` (what the scanner reads from a target, which may be hostile) |

Run mutation-based fuzzing across all targets:

```bash
./addons/fuzz.sh            # 30s per target, all targets
./addons/fuzz.sh 2m         # 2 minutes per target
./addons/fuzz.sh -t 2m      # same as the bare duration argument
./addons/fuzz.sh 1m Decode  # only targets matching "Decode"
./addons/fuzz.sh -r 1m      # with the race detector
./addons/fuzz.sh -l         # list discovered targets
```

The decode fuzzers are particularly important: the codec must **never panic** on malformed
on-disk records. Crashers are saved under `testdata/fuzz/`.

## Benchmarks

The storage engine has a benchmark suite:

```bash
./addons/benchmark.sh                 # 3s per bench, single pass, pretty output
./addons/benchmark.sh 5s              # longer for tighter numbers
./addons/benchmark.sh -c 5 -o new.txt # 5 runs, benchstat-compatible output
benchstat old.txt new.txt             # compare two runs
```

`BenchmarkAggregation` isolates policy reduction from storage and caching, using both raw
60-sample windows and cascades of five rollups. `BenchmarkDownsampling` includes minimal and
all-section metric fixtures, each with separate `Cold` and `Cache` cases. Cold cases clear
the query cache outside the timed region; cache cases warm the result and extend its TTL so
they measure result cloning consistently. The older repeated `BenchmarkQueryRange_Small`,
`Large`, and `Wrapped` cases mostly measure cache hits.

### Realistic mock history

[`cmd/gen-mock-data`](../../cmd/gen-mock-data/main.go) writes the complete metric schema into
the configured tier store. It uses `collection.interval`, so generated timestamps and storage
aggregation ratios remain consistent when testing a non-default collection rate. An explicit
`-config` must exist: rather than fall back to the defaults, whose storage directory may hold a
real host's history, the generator stops before it opens any storage.

```bash
# Repeatable six-hour fixture in an isolated directory.
KULA_DIRECTORY=/tmp/kula-mock go run ./cmd/gen-mock-data \
  -config config.example.yaml -duration 6h -yes \
  -seed 1263881281 -start 2026-09-07T00:00:00Z

# Seven days ending near now, with normal workload variation but no faults.
KULA_DIRECTORY=/tmp/kula-steady go run ./cmd/gen-mock-data \
  -config config.example.yaml -days 7 -profile steady -yes
```

The default `realistic` profile combines weekday/day-night traffic, nightly backups, thermal
lag, memory/cache pressure, filesystem growth, monotonic counters, and correlated application
activity. It also schedules and prints the exact windows for a traffic surge, disk saturation,
memory leak, rolling deployment, packet loss, replication lag, mains outage, and reboot. These
transitions exercise min/max rollups, counter resets, absent metric sections, persistent disk
IDs, container identity changes, and variable record sizes. `-profile steady` retains the
ordinary correlated workload but omits those fault transitions.

When `applications.custom` contains chart definitions, the generator mirrors those group and
metric names and chooses bounded, workload-correlated values using their names, units, and
configured maxima. With no custom definitions it still encodes built-in request-pipeline and
Go-runtime groups for storage/API coverage.

The default seed is fixed. Set both `-seed` and `-start` to reproduce metric values and
timestamps exactly. `-duration` is useful for short fixtures and overrides `-days`; `-yes`
supports unattended runs. The generator does not clear its destination, and the bounded ring
files may replace data already retained there, so use an isolated `KULA_DIRECTORY` for tests.

Two focused history benchmarks are also available:

```bash
go test ./internal/storage -run '^$' \
  -bench '^BenchmarkQueryRange_SourceBudget$' -benchmem -benchtime=3x
go test ./internal/web -run '^$' \
  -bench '^BenchmarkHistoryPayloadEncoding$' -benchmem -benchtime=3x
```

Aggregation schema policies are enforced by `TestAggregationPoliciesCoverSampleSchema` during
the test suite; `go build` alone does not validate aggregation tags. Storage regressions also
cover nested sample ownership under concurrent callers and bounded history decode batches,
including complete 30-day views, sub-resolution observations, wrapped tiers, and writes
between batches. Cross-batch reduction must preserve means, extrema, and contributor counts.

The source-budget benchmark clears the query cache outside the timed region and reads 7,500
raw records. On an AMD Ryzen 5 5600H with Go 1.26.7, compiling reducer plans and reusing field
buffers reduced the median from 112.8 to 41.7 ms/op, 103.2 to 33.4 MB/op, and 660,613 to
101,988 allocs/op (three runs at `-benchtime=5x`). Cold 3,600-record queries measured 54.8 to
20.1 ms/op for the minimal fixture and 244.3 to 77.4 ms/op with all metric sections present.
These are cumulative allocations, not peak live memory. The application-heavy 120-bucket
JSON fixture measured:

| Shape | Encoded size | Parsed JSON nodes | Encode time | Encoder allocation |
|---|---:|---:|---:|---:|
| Full | 5,857,996 B | 356,896 | 14.60 ms/op | 11.79 MB/op |
| Summary sections | 724,087 B | 59,543 | 2.77 ms/op | 1.65 MB/op |

The same section selection is only a 1.1× reduction for the committed bare-host fixture; its
benefit depends on disks, filesystems, GPUs, containers, applications, and custom metrics.
Timing/allocation figures are short diagnostic runs, not production service-level guarantees;
encoder pooling, garbage collection, and hardware affect them.

`TestAggregatedRecordSizeBudget` measures a 60-observation rollup with eight intermittent
containers and sixteen intermittent custom metrics. It currently encodes to **8,190 bytes**,
including 72 sparse mean statistics (4,926 bytes above the same envelope without statistics).
The test enforces a 10 KiB ceiling to make material retention regressions visible. This is not
a universal record-size bound: deployment cardinality and identity-string lengths matter.
At this fixture's size, default 150 MiB minute and 50 MiB five-minute tiers hold roughly 13.3
and 22.2 days respectively, including the four-byte record prefix. Measure real tiers with
`kula inspect` before relying on a specific retention window; fixed-size files do not promise
a fixed number of days.

### Real-browser fixtures

Run the dashboard regression against actual frontend modules and a controlled local API:

```bash
node internal/web/testdata/history_dashboard_test.mjs
```

It requires Node.js 22+, Chromium/Chrome, and localhost access. It exercises the real grid/list
transition, legend and instance preservation, Data opt-in/opt-out, two accelerated hours of rolling
24-hour history, failed refreshes, a 5,000-observation response with extra gap markers, horizontal
time labels, visible sampling tiers, custom-range validation and time zone conversion, the Back,
Forward, Zoom out and Live buttons, frozen custom ranges, sub-three-hour tier-0 aggregation/zoom,
slow collection cadence, sensor reorder/disappearance, application gaps, live language switching,
and the translations a login brings. The browser runs in the `Europe/Warsaw` time zone, since in
UTC, as on a CI runner, nothing tells local time from UTC. One check reads the pixels of a chart:
the Min/Max band and the time without observations must be painted, and nothing else behind the
lines.
Card placement checks require every card to go through `card-layout.js` with no CSS `order`. They
feed a battery and Postgres replication late, and check Focus Mode's combined grid, its round trip,
and leaving it with nothing selected. They also check that a split card built during Focus Mode and
re-created cards keep their places. Rearrange mode is driven by keyboard: arrow keys, Home/End and
RTL, then Cancel, Done, Reset and the announcements.
History replay reports median preparation time and enforces a DOM-mutation budget proportional
to chart count. Device-selection checks preserve unrelated datasets and shared gap metadata;
all chart coordinates must remain valid for disabled Chart.js parsing.
Startup must build each chart once (the `/api/config` Graph Bounds default reaches its chart in
place), and applying a bound from a card's menu must keep the chart and fetch no history.
A container that stops must leave its charts, which are off-screen by then, once its last point
has left the window, and the charts must keep streaming.
Three network split/join cycles check that document click listeners do not accumulate and the
Chart.js instance count returns to baseline. Each cycle also checks that Graph Bounds opens
and dismisses on both a body click and an unrelated theme-button click.
Timing is diagnostic; assertions check behavior rather than host-specific
millisecond limits. The fixture uses temporary browser data and cleans it up on exit.

`history_performance.html` separately measures 46 charts with three 1,200-point datasets each.
Run it with a fixed DevTools viewport:

```bash
node internal/web/testdata/history_performance_test.mjs
```

Its JSON result must report
`status: "pass"`, fewer updated charts than registered charts, the same visible count for
crosshair renders, working keyboard gestures, exact UTC tooltips, off-by-default Data controls,
and a lazy 50-row table with CSV after opt-in. The fixture also appends and trims points on an
off-screen chart for 60 simulated updates. Each controller flush must leave zero retained
Chart.js mutation records without a full chart update, and a hidden point must move from index
500 to 440 after trimming. A subsequent full update must retain the expected element count.
These assertions cover the controller's dependency on Chart.js's private `_updateHiddenIndices()`
method; run them when upgrading the vendored library.

[`live_dashboard_test.mjs`](../../internal/web/testdata/live_dashboard_test.mjs) runs the real
`kula serve` with the shipped `config.example.yaml`, overriding only storage, address and port
through `KULA_DIRECTORY`, `KULA_LISTEN` and `KULA_PORT`. It drives the dashboard over live
WebSocket data. A phone-width 5-minute view must load 2s buckets, keep Max, refresh its snapshot
and never draw blank points. A desktop 5-minute view must be raw and stream without history
requests. Narrowing again must restore Max, and a desktop hour must stay drawn in Max. TV mode
restored from storage must fit the Focus Mode cards on screen and keep streaming while the
cursor rests on a chart. <kbd>Esc</kbd> must return to Focus Mode.
Rearranging uses real input. A mouse drag on a card body must move Processes first without
zooming its chart, and the Swap gauge last. <kbd>Esc</kbd> must abandon a drag, and arrow keys
must move a focused grip. The order must survive a reload and order a Focus Mode selection.
Reset must restore the template order. Last, every access to
`localStorage` is made to throw, as blocked site data does: the dashboard must still start and
stream, its layout and theme toggles and a keyboard rearrangement must work, and the game,
when the build still serves it, must start and toggle mute. The test builds kula with the Go
toolchain unless `KULA_BINARY` names a binary, and takes about a minute.

[`session_expiry_test.mjs`](../../internal/web/testdata/session_expiry_test.mjs) runs the real
`kula serve` with authentication and signs in through the login form, which must not keep the
password once the overlay hides. It then restarts the
server without its `sessions.json`, so the open page's session is gone and every reconnect is
refused with 401, which a page sees only as a socket closing before it opens. The dashboard
must show the login screen, stop reconnecting behind it, and stream again after signing in.
Last, it restarts the server with `web.tls` on, which answers the page's reconnects with a
redirect to `https://`: the page, still open at `http://`, must load itself again at the same
URL over HTTPS, once, ask to sign in there (its session was issued in the clear), and stream
again. It takes about twenty seconds.

[`ai_panel_test.mjs`](../../internal/web/testdata/ai_panel_test.mjs) runs the real `kula serve`
with the AI assistant pointed at a fake Ollama on loopback and drives the AI panel. An answer
must stream and render as markdown, and a chat must run on the model picked in the panel,
carrying only `system`, `user` and `assistant` turns. A failing backend must show a generic
error without its address. A 1 MiB answer in 8-byte chunks must end within seconds, cut at the
panel's cap with its notice, without stopping the page for two seconds, and the next question
must still be answered. It also covers what the 0.22.0 UX review found: an answer streaming
in one session must still show after switching sessions and back, Stop must end it, reasoning
must arrive collapsed and code blocks verbatim, a model refusing tools must be retried without
them with a note, a failed question must not be sent again, a composing or empty Enter and a
draft typed while the backend was down must send nothing, and a series hidden through the
chart legend must not be in the chart's CSV. It makes ten chats, the server's per-minute limit,
and takes about half a minute.

[`hub_test.mjs`](../../internal/hub/testdata/hub_test.mjs) runs the real [`kula-hub`](17-kula-hub.md),
with a login and below a base path, and two real Kulas, one of them with a login and its
self-signed certificate. A wrong password must be refused, and the certificate shown with the
fingerprint that Kula logs before it is accepted. Both dashboards must be live side by side and keep
their per-host preferences apart. When one Kula stops, the hub must say so, and its dashboard must
recover in the same frame once it is back. An instance goes only at the second press of Remove, and
signing out must leave no card behind. `KULA_HUB_BINARY` names a built hub. It takes a few seconds.

Run all six fixtures with
[`addons/test-frontend-regressions.sh`](../../addons/test-frontend-regressions.sh), which needs
Node.js 22+, a Chromium/Chrome executable and Go. Without Node.js or the browser it runs nothing,
names what is missing and exits with status 1. `./addons/check.sh` does not run the
fixtures. Set `KULA_CHROMIUM` when the browser lives at a non-standard path.

CI runs them in the separate Frontend workflow, so a hung browser cannot delay the main CI
results. Each fixture is its own step with a timeout several times its local duration, and the
job has an overall ceiling. Teardown sends SIGTERM to Chromium (and `kula serve`) and escalates
to SIGKILL after five seconds, so a process that ignores the signal cannot hold a finished run
open. [`addons/ci-local.sh`](../../addons/ci-local.sh) reproduces that job locally, browser
included: `./addons/ci-local.sh run frontend`.

## Feature showcase (Docker)

[`addons/docker/showcase/`](../../addons/docker/showcase/README.md) runs Kula in Docker with
every feature on, against nginx, Apache, PostgreSQL, MariaDB, the Docker socket, a custom
metrics producer, Prometheus, a Caddy HTTPS proxy and, optionally, Ollama, all under generated
load, then checks each feature over the wire:

```bash
cd addons/docker/showcase
./showcase.sh up --build   # this checkout, built as kula:showcase
./showcase.sh test         # PASS/FAIL per feature, then kula-scan; up to ~6 minutes
./showcase.sh down
```

It needs only Docker with Compose. A test run ends with `kula-scan -aggressive`
([below](#black-box-scanning-kula-scan)), which locks login out from its address for five
minutes: run `test` again after that.

## Runtime security tests

[`internal/web/runtime_security_test.go`](../../internal/web/runtime_security_test.go) spins up a
real server in-process and probes it (e.g. raw-socket path traversal) — verifying defenses end to
end, not just unit logic.

## Black-box scanning (kula-scan)

[`kula-scan`](13-kula-scan.md) verifies the same defenses in the field, over the wire, against a
running instance; it imports nothing from `internal/`. Use it as a CI or release gate against a
stood-up instance ([exit statuses](../../cmd/kula-scan/README.md#exit-status)). It is tested at
three levels:

- **Unit tests** in `cmd/kula-scan` judge every check against mock servers that hold or break
  each safeguard, and cover the transport, report formats and exit statuses.
- **Integration test.** `TestScanJudgesTheRealKula`
  ([`integration_test.go`](../../cmd/kula-scan/integration_test.go)) builds this checkout's
  `kula` (so it needs the `go` command), hashes a random password with `kula hash-password`, and
  boots `kula serve` on 127.0.0.1 per posture, each with its own config, storage and
  `KULA_DIRECTORY`. It runs the scanner in-process with `-json` against each and asserts the exit
  status and, for every catalog ID, FAIL, WARN, ERROR, SKIP or not reported; any ID a table does
  not name must PASS. It also reads each instance's log: nothing panicked, no page failed to
  render, and with the AI assistant on, no scan started a chat. The postures: auth off, and
  under a `Host` name Kula refuses (exit 3, `DISC-003`); auth on with a metrics token and the
  assistant, with `-fuzz`, and with `-aggressive -fuzz`; auth off with `-aggressive -fuzz`;
  `web.tls` (Kula's own HTTPS listener, with a certificate from the test's CA) with
  `redirect_http` off and `hsts` on, under `-aggressive -fuzz` and
  `-expect tls,tls13,pq,hsts`, where `HDR-008`, `AUTH-009`, `TLS-001` to `TLS-008`, `CSRF-005`,
  `WS-003`, `DOS-UNREAD`, `DOS-PLAINSLOW` and `DOS-PLAINBOMB` must PASS (`TLS-007` on the `400`); `web.tls`
  with the redirect on and `hsts` off, as by default, under `-aggressive -fuzz`, where the same
  must PASS (`TLS-007` on the redirect) but `HDR-008`, which warns and, under `-expect hsts`,
  fails (exit 1), and where a scan of the port's `http://` URL ends on `DISC-001` (exit 2);
  `web.tls` with the self-signed certificate Kula makes, scanned with `-insecure`, where
  `HDR-008` and `TLS-004` warn and, under `-expect tls`, `TLS-004` fails (exit 1);
  `web.base_path` (and its root, which is not Kula: exit 2); `web.unix_socket` with `-unix`;
  refused credentials (exit 3), a mistyped `-only` and an unreachable port (exit 2); and three
  weakened servers the scan must notice, origin validation off, `allowed_hosts: ["*"]` and
  security headers off, the first two also with the matching `-expect`. It runs with
  `go test ./cmd/kula-scan` and so in `./addons/check.sh` (about 10 s with a warm build cache),
  and `go test -short` skips it. `KULA_SCAN_SLOW=1` adds `DOS-SLOWLORIS`, `DOS-CONNFLOOD` and
  `DOS-SILENT`, which wait out Kula's 30 s read timeout or its wait for a connection's first
  byte (about a minute and a half more):

  ```bash
  go test -race -run TestScanJudgesTheRealKula -v ./cmd/kula-scan
  KULA_SCAN_SLOW=1 go test -race -run TestScanJudgesTheRealKula ./cmd/kula-scan
  ```

  Two more tests boot `kula serve` on the same harness, and `go test -short` skips them too:
  `TestScanJudgesAKulaWithoutTheUI` scans `web.ui: false`, where the checks that need the UI or
  API must skip rather than read its 404 as auth off, and `TestWebSocketChecksFitInOneSlot` runs
  the WebSocket probes against a Kula that admits one connection per address, directly and
  through a proxy that lets go of upstream connections late.

- **Showcase.** `./showcase.sh test` ([Feature showcase](#feature-showcase-docker)) ends by
  building the scanner as its own image, `kula-scan:showcase`, and scanning the showcase's Kula
  with `-aggressive -fuzz`, directly under its base path and through Caddy over HTTPS. It keeps
  the reports in `reports/`, and `test/scan_test.py` checks each scan's exit status and its FAIL
  and WARN findings; the expected ones and why are in the
  [showcase README](../../addons/docker/showcase/README.md#the-test).

A new safeguard, route or limit in `internal/web` needs its scanner check, and a line in the
integration test's tables wherever it does not PASS against a sound Kula
([Adding a check](13-kula-scan.md#adding-a-check)).

## Python helpers

The operator/build Python scripts are checked with:

```bash
black addons/*.py addons/ci-local/*.py
pylint addons/*.py addons/ci-local/*.py
mypy --strict addons/*.py addons/ci-local/*.py
```

`mypy --strict` needs the `types-PyYAML` and `types-requests` stubs; without them it reports
only the missing-stub lines.

The `addons/ci-local.sh` step runner has its own tests — expression tables that pin GitHub's
semantics (literals, loose equality, implicit `success()`) and small workflows run end to end.
They need only the standard library (the end-to-end part also PyYAML, and skips without it) and
run in `ci.yml`:

```bash
python3 -m unittest discover -s addons/ci-local -v
```

## Chart.js bundle inputs

[`addons/chartjs/verify-lock.test.js`](../../addons/chartjs/verify-lock.test.js) runs
`verify-lock.js` (see [Building](03-building.md#updating-dependencies)) with `fetch` replaced by
a stand-in registry that agrees with the committed lockfile. The committed lockfile must pass;
crafted ones must be refused for the expected reason: a `resolved` URL with dot segments, `%2e`,
backslashes, a query or a fragment, a version field that differs from the tarball, an integrity
other than the registry's, aliases, links, git, `file:` and plain-http sources, releases under
14 days old and loose direct pins. It needs only Node.js and no network:

```bash
node addons/chartjs/verify-lock.test.js
```

The `chartjs-bundle` job of `ci.yml` runs it, then rebuilds the bundle with
`./addons/build-chartjs.sh` (which checks the committed lockfile against the real registry first)
and fails when `chartjs-bundle.min.js` differs from the rebuild. Locally:
`./addons/ci-local.sh run ci chartjs-bundle`.

Next: [kula-scan](13-kula-scan.md).
