# kula-scan — black-box, catalog-driven

It judges a running Kula over the wire and imports nothing from `internal/`, only the root `kula`
package for its version. A rule that names a test fails that test when it is broken; expect nothing
to catch the others. The reasons, and the steps for a new check, are in `docs/dev/13-kula-scan.md`;
the reference for users is `README.md` here.

## Findings

- Every finding ID has one entry in `catalog` (`catalog.go`) and is declared by exactly one check in
  `allChecks()`, or by `discover()` for discovery's own (`TestCatalogCoversEveryEmittedID`,
  `TestRegistryDeclaresEveryCatalogID`). A title never varies; the detail does.
- PASS only when every request sent was answered. With some unanswered and nothing wrong in the
  rest, it is an ERROR that names them (`unansweredDetail`, exit 3).
- **Never FAIL a correct Kula.** An operator's choice is a WARN tagged `expecting(key)`, which
  `-expect` gates, and the ID goes in that key's `expectKeys` entry
  (`TestExpectKeysNameTheirFindings`). A flag value under which a correct Kula would FAIL is a
  usage error (`limitsError`: a `-dos-wait` not over `minDoSWait`).
- SKIP only where there is nothing to judge, and leave a finding out where its absence is the pass,
  as `AUTH-000` with auth on. `requireJudged` makes ERRORs of the SKIPs of a declared `-expect` key
  that no finding judged (`TestRequireJudged`, `TestExpectationNothingJudgedIsAnError`).
- An option that shapes a run is recorded in `ReportOptions` or `TargetInfo`, in the JSON, JUnit and
  SARIF reports alike. What the run did not learn is `null`, never `false`
  (`TestTargetInfoIsNullForWhatWasNotLearnt`). The text report prints a `fix:` for an ERROR too.
- `TLS-001` and `TLS-005` pass only on the `protocol_version` alert. A handshake ended any other way
  is an ERROR: a server that speaks the version with suites Go's client does not offer ends it the
  same way (`TestTLSRefusalsOtherThanProtocolVersionAreErrors`).
- `TLS-003` goes by the same rules as Kula and `scripts/kula-cert.sh`: change the three together
  (the table in `internal/web/AGENTS.md`).

## Adding a check

- A new safeguard, route or limit of the server needs its check. `TestScanJudgesTheRealKula`
  (`integration_test.go`) boots the real `kula serve` per posture and requires every ID its tables
  do not name to PASS. `go test -short` skips it; `KULA_SCAN_SLOW=1` adds the slow DoS probes.
- A new deliberate 5xx of Kula needs an entry in `deliberate5xx` (`checks_fuzz.go`), or `-fuzz`
  reports it as an anomaly.
- A check that still judges something without the API (`web.ui: false`, an unreadable
  `/api/auth/status`) goes in `runsWithoutAPI`, and one that does under a refused `Host` name in
  `runsUnderRefusedHost`. Otherwise it is silently skipped there.

## Logins and order

- A default run spends one login, through `ensureSession()`, and logs out. It never sends a wrong
  password for the supplied account (`TestDefaultRunLogsInOnceAndOut`).
- Every probe that posts to `/api/login` runs before `RATE-LOGIN` and `BYPASS-XFF`, which exhaust
  the login limiter; `FUZZ-LIVENESS` runs last. The comment in `allChecks()` is the budget: a probe
  that spends logins updates it and `TestLoginBudgetOrder`.

## Connections and hostile answers

- A WebSocket probe upgrades through `wsDialRetry` and ends its connection through `closeWS`, which
  waits until Kula has freed the per-address place; after a connection merely dropped, the next
  upgrade can get a 429 (`TestWebSocketChecksFitInOneSlot`). Only `WS-FLOOD` drops its connections,
  on purpose.
- Read a response on a raw connection through `readResponse` or `readRawResponse`: net/http parses a
  status of `000` as 0 without an error, and a `1xx` is no final answer
  (`TestStatusCodesUnder100AreNoAnswer`, `TestInformationalAnswersAreReadPast`). Code that calls
  `http.ReadResponse` itself refuses a status under 100 (`statusUnder100`).
- What a target sends is hostile input. A new parser of it gets a fuzz target, like
  `FuzzReadRawResponse`, `FuzzScanPageTags` and `FuzzH2Answers`.

## Fuzz probes

- An anomaly is the target's own. A 502 or 504 without Kula's JSON error is a gateway's
  (`gatewayAnswer`): counted apart, and a WARN (`TestFuzzPathThroughAProxyWithSmallBuffers`).
- Register a fuzz probe through `fuzzProbe`, and count what it sent into `s.fuzzSent` (`fuzzVerdict`
  does), or a crash it causes reads as an outage (`TestEveryFuzzProbeCountsWhatItSent`).
- `FUZZ-LIVENESS` FAILs a target that no longer answers only when it answered `/health` before the
  first fuzz probe and was sent a fuzz request since; otherwise it is an ERROR
  (`TestFuzzLivenessBlamesOnlyTheFuzzing`).
