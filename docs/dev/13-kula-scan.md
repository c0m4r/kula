# kula-scan

Source: [`cmd/kula-scan/`](../../cmd/kula-scan/) · Reference:
[`cmd/kula-scan/README.md`](../../cmd/kula-scan/README.md)

`kula-scan` is a black-box safeguard scanner for a running Kula instance: it probes a live URL
over HTTP, raw sockets, TLS and WebSocket and reports per finding whether each safeguard holds
in that deployment. The [README](../../cmd/kula-scan/README.md) is the operator's reference,
and the only page that lists flags, statuses, exit statuses, `-expect` keys, report formats,
what each category sends and judges, and what a run costs the target. This page is how the
scanner is built, the rules a check follows, and how to add one.

In brief: a separate binary in this module (so `go vet ./...` and `go test ./...` cover it),
built by `./addons/build.sh` and shipped in each release as
`kula-scan-linux-<version>-<arch>.gz`, outside the packages and the Docker image
([Release orchestration](15-packaging.md#release-orchestration)). It imports nothing from
`internal/`, only the root `kula` package for its version: every judgement is made over the
wire. Exit status 0 is clean, 1 a gating FAIL or an unmet `-expect`, 2 a usage error or a target
that is unreachable or not Kula, 3 inconclusive (an ERROR), 130 interrupted.

## Files

| File | Holds |
|------|-------|
| `main.go` | Flags, `printUsage`, `credentialsError`, `limitsError`, the `-insecure`, `-aggressive` and `-fuzz` banners, `runCLI` (stdout gets the report and nothing else) |
| `catalog.go` | `catalog`: every finding ID with its category, mode, title and description; `-list` |
| `expect.go` | `expectKeys` (each key with the findings that judge it), `unjudgedExpectations`, `applyExpectations` and `requireJudged` (`-expect`) |
| `selection.go` | `-only`, `-skip`, `-ignore` |
| `scanner.go` | `Scanner`, `NewScanner`, the transport helpers, `discover` and the auth posture (`apiState`, `runsWithoutAPI`), `ensureSession`, `assistantEnabled`, `allChecks`, `Run`, the closing logout |
| `headers.go` | `-H` parsing, the refused names, adding the headers to every request |
| `util.go` | `printable` (terminal-safe text), small helpers |
| `report.go`, `report_format.go` | `Report`, the text and JSON formats, `exitCode`, `exitReason`, `-o` |
| `report_junit.go`, `report_sarif.go` | The JUnit and SARIF formats |
| `checks.go` | headers, auth, csrf, cors, traversal, metrics, input |
| `checks_host.go` | `HOST-001`, `DISC-003` and the refused-`Host` rules (`runsUnderRefusedHost`) |
| `checks_ws.go`, `checks_sri.go`, `checks_tls.go` | WebSocket gates, `wsDialRetry` and `closeWS`; subresource integrity (with its own HTML tag scanner); TLS, plain HTTP on the TLS port (`TLS-007`) and HTTP/2's stream bound (`TLS-008`) |
| `checks_bypass.go` | `REDIR-001`, `BYPASS-XFF` |
| `checks_aggressive.go`, `checks_dos.go`, `checks_limits.go` | The aggressive probes: rate limits, WebSocket flood, DoS, AI chat and history limits |
| `checks_fuzz.go` | The fuzz probes and the anomaly oracle |

## A run

1. `runCLI` parses every flag before anything is sent: an unknown category, ID, `-expect` key or
   format, a bad `-H`, `-connect` or base path, half a set of credentials
   (`credentialsError`), and a `-timeout` or `-fuzz-iter` of zero or less or a `-dos-wait` that
   ends before Kula drops a stalled connection (`limitsError`, `minDoSWait`) are exit 2. `NewScanner` folds a URL path into the base path and decides
   where every connection goes (`dialTarget`: the URL's address, `-connect` or `-unix`).
   `unjudgedExpectations` refuses, with exit 2 too, a declared `-expect` key whose findings the
   selection, `-ignore` or the modes all leave out. With `-o`, the file is opened now.
2. `Run` narrows `allChecks()` to the selection: a check runs when any ID it declares is
   selected, and reports only those.
3. `discover` reads `/health`, `/api/auth/status` and `/api/config` and emits `DISC-001`
   (reachable and Kula, or an ERROR that ends the scan; `httpsPortFinding` makes the ERROR of an
   `http://` URL whose port redirects plain HTTP to `https://` or refuses it, as Kula's own
   listener does, name the `https://` URL), `DISC-002` and `DISC-003`. A refused
   `Host` name leaves only the checks `runsUnderRefusedHost` names; the rest are SKIPs. It also
   sets `s.api`: `apiServed` when `/api/auth/status` tells the posture (or the `Host` check
   refused it, which Kula does only with auth off), `apiAbsent` for a plain 404 that is not
   Kula's JSON (`web.ui: false`), `apiUnreadable` for anything else. While it is not
   `apiServed`, only the checks `runsWithoutAPI` names run; `apiSkippedFindings` reports the
   rest as SKIPs, but for `AUTH-000` (`authPosture`: an ERROR when unreadable) and the findings
   of a declared `-expect` key (ERRORs). An unreadable posture that kept a selected check from
   running adds `AUTH-000` even when it is not selected, unless `-skip` names it or `auth`.
4. Each check in registry order: one of a mode not enabled reports a SKIP per ID
   (`skippedFindings`); the others run, and `applyExpectations` turns a WARN tagged with a
   declared `-expect` key into a FAIL.
5. `closeSession` logs out the session `ensureSession` opened; when the auth check ran, that
   logout is also the `AUTH-010` probe. A deferred logout covers a check that panics.
6. `markIgnored` flags the `-ignore` findings, and `requireJudged` then makes an ERROR of every
   SKIP of a declared `-expect` key that no finding of the run judged, unless the run was
   interrupted. `newReport` and `exitCode` (checked in the order 130, 2, 1, 3) produce the
   report; `exitReason` explains a non-zero exit on stderr.

An interrupt cancels the run's context: requests in flight abort (`dialRaw` and `wsDial`
connections are closed through `closeOnCancel`), the check cut short loses its findings, no
further check starts, and the logout still goes out under a fresh 5-second context. The run's
own login is the exception: `sessionLogin` sends it under `context.WithoutCancel`, bounded by
`-timeout` alone, since Kula opens the session whether or not the client reads the cookie;
seeing the answer through lets the logout end it. `ensureSession` starts no login once the
context is cancelled.

## Catalog and registry

A finding's ID is its stable name: `-only`, `-skip`, `-ignore`, baselines and SARIF rules all
refer to it. `finding(id, severity, status, detail)` takes the category and title from the
catalog, so the title never varies with the outcome; what varies goes in the detail, evidence
and remediation. A `check` in the registry is `{ids, run, hint}`: `ids` are every ID it can
emit, and they agree on category and mode, which the runner reads from the first. Discovery's IDs
come from `discover`, not from a check.

Three tests hold this together:

- `TestCatalogCoversEveryEmittedID` parses the package's sources for every string passed as
  the ID to `finding()` (or to a helper that forwards its first parameter to it) and requires
  each to be in the catalog, and each catalog entry to be emitted.
- `TestRegistryDeclaresEveryCatalogID` requires every non-discovery ID to be declared by exactly
  one registry check, with one category and mode per check.
- `TestCatalogEntriesAreComplete`: IDs are upper case with a hyphen, unique, and never collide
  with a category name (both share the `-only` namespace).

## Judging rules

What makes the scanner usable as a gate is that its statuses mean the same thing everywhere:

- **A PASS needs every request answered, and the answers to show the safeguard.** A request
  that got no answer proves nothing: a probe that found nothing wrong in the answers it got,
  while some requests got none, is an ERROR naming them (`unansweredDetail`), never a PASS; a
  FAIL or WARN found in the answers stands and names them too (`unreachedNote`). `undelivered`
  counts raw requests that drew nothing: not delivered, met with silence until `-timeout`, or
  answered with informational (1xx) responses alone (`errNoAnswer` from `rawExchange` and
  `readResponse`; `hostRequest` reports it as `silent`). A close or reset without a response is
  still a refusal at the protocol layer, and so is an answer that is not HTTP: `net/http` reads a
  status code of `000`, `+00` or `-00` as 0 without an error, which `readResponse` refuses and
  `readRawResponse` reports as status 0. `readResponse` reads past up to five informational
  answers to the final one, and the HTTP client reads no body of a 101, whose connection is no
  longer under `-timeout`. `tally` counts the answers of a
  burst and `fuzzTally` the fate of each fuzz request; a burst that got no 429 because its
  requests failed is an ERROR, not a FAIL either, and so is a `DOS-HISTORY` burst not wholly
  sent. A TLS probe is refused only by the target, with an alert or a close or reset after the
  ClientHello (`sentConn`, `remoteAlert`); a handshake the scanner's own client could not build
  (`handshake.local`, as in FIPS 140 mode), or a suite or key exchange it leaves out of its
  offer, leaves the check an ERROR. A refused version is more: `TLS-001` and `TLS-005` pass only
  on the `protocol_version` alert (`handshake.versionRefused`), which a server sends when it
  speaks no version offered. A server that speaks the version only with suites Go's client does
  not offer (DHE) ends the handshake with `handshake_failure` or a close, which the scanner
  cannot tell from a refused version: an ERROR naming it (`refusalName`). `clientOffer` reads
  what a ClientHello really carries by sending it to an in-process server, never the target:
  Go's client drops what it will not offer without an error, so the configuration alone does
  not say. Both go through `probeClient`, which tests replace to make the client fail.
  `TLS-007`'s plain requests to the TLS port (`plainExchange`) are refused by a close, a reset
  or an answer that is not HTTP (a TLS alert, a status code under 100), and drew nothing when
  not delivered, met with silence until `-timeout`, answered with informational responses
  alone or switched to another protocol (101).
- **A correct Kula never FAILs.** What an operator may turn off (auth, origin validation, frame
  protection, the `/metrics` token, the Host check, HTTPS), turn on for a proxy
  (`web.trust_proxy`: `BYPASS-XFF`, which a scan of the backend port meets) or leave to a proxy
  (TLS 1.2, a classical key exchange: `TLS-005`, `TLS-006`, which Kula's own listener never
  allows) is a WARN tagged with `expecting(key)`, which `-expect key` turns into a FAIL. A new posture needs
  its key in `expectKeys`, which lists every finding a check tags with that key:
  `unjudgedExpectations` refuses a key none of whose findings the run judges,
  `requireJudged` makes ERRORs of the SKIPs of a key whose findings all skipped, and
  `TestExpectKeysNameTheirFindings` keeps the list and the tags in step. So a check SKIPs only
  where it has nothing to judge, and leaves a finding out where the absence is the pass
  (`AUTH-000` with auth on). A check with no WARN to
  upgrade asks `s.expects(key)` itself (`HDR-008`, `TLS-001`, `TLS-005` and `TLS-006` over plain
  HTTP). `hsts` is such a choice for Kula's own listener too: it sends HSTS only with
  `web.tls.hsts`, off by default, and `HDR-008`'s WARN names that setting. A WARN no setting of
  Kula's can produce or clear has no key: `TLS-007`'s, a proxy that redirects a plain request
  carrying credentials or a body, which Kula refuses whatever its configuration, and whose
  secret crossed the wire before any answer; `TLS-008`'s, a proxy that allows over 1000
  streams, or announces no bound at all.
- **A SKIP says why**: `noSessionReason`, `refusedHostReason`, `apiMissing`, the feature that is
  off.
- **Another gate's answer is not the safeguard's.** Kula's Host-check refusal is recognised by
  its JSON error text (`hostCheckRefusal`); under it (`DISC-003`) the checks that would read its
  403 as their own PASS are skipped. The fuzz oracle tells the auth and CSRF gates' 401 and 403
  from the code under test the same way (`gateRefusal`), so a request stopped at a gate does not
  count as coverage. Nor does a missing API mean auth off: an `/api/auth/status` without
  `auth_required` leaves the posture unknown (`s.api`) and `TargetInfo.AuthEnabled` nil.
- **One session per run.** A check that needs one calls `ensureSession()`, which logs in once,
  lazily, and never retries. Besides that login, `AUTH-006`, `INPUT-AGG`, `FUZZ-BODY`,
  `RATE-LOGIN` and `BYPASS-XFF` post to `/api/login` on purpose; `CSRF-001`, `CSRF-002` and
  `FUZZ-SMUGGLE` send it requests that the CSRF gate or `net/http` refuse, and that reach the
  limiter only with origin validation off. A further probe of the origin check posts to
  `/api/logout` without a session, or a body that never decodes to the chat
  (`foreignOriginFinding`), which no login limiter counts. A probe that ends the session (a CSRF token gate that
  accepts a logout) calls `markSessionLost`, so later checks skip instead of misreporting.
- **No chat starts.** Nothing posts a body that decodes to `/api/ollama/chat`: one that decodes
  takes a chat slot and calls the model. The chat probes send JSON that never decodes. Whether
  the assistant is on comes from `assistantEnabled()`: discovery's read of `/api/config` with
  auth off, and behind auth one read with the run's session, which never logs in itself.
- **Every connection goes through the scanner's helpers** (`do`, `doContext`, `rawTCP`,
  `rawExchange`, `rawRequest`, `hostRequest`, `dialRaw`, `dialTLS`, `tryHandshake`, `wsDial`,
  `plainExchange`), so `-connect`, `-unix`, `-H`, the base path, `-timeout` and the interrupt
  apply. Never `http.Get` or a client of its own. The exception to `-H` is what speaks to the
  TLS port without TLS (`plainExchange`, and `dialPlain` for `DOS-SILENT`, `DOS-PLAINSLOW` and
  `DOS-PLAINBOMB`): its requests cross the wire in the clear, so they carry no `-H` header,
  session or real credential. `hostRequest` sends no `-H` header under any name but the target's
  own either: a proxy may route it to another application. `TLS-008`'s `http2Settings` dials
  through `Scanner.dial` too.
- **What the target sends is bounded**: status line and headers at 2 MiB (`readResponse`,
  `MaxResponseHeaderBytes`, a byte budget on the WebSocket handshake), bodies and WebSocket
  messages at 1 MiB. The SRI page reader (`scanPageTags`) works in time linear in the page and
  stops on interrupt. The text and JUnit reports write every quoted field through `printable`,
  and the JSON and SARIF encoder escapes the same characters, so a hostile target can neither
  grow the scanner's memory nor rewrite the report on a terminal.

## Transport

The HTTP client has no cookie jar (cookies are set per probe) and does not follow redirects, so
301, 401 and 403 are observed directly. It dials through `Scanner.dial`, whatever the URL names,
and its TLS server name is always the URL's host. Traversal, path and query fuzzing, request
smuggling, `HOST-001`, `INPUT-CHAT` and the DoS probes write their requests by hand over a raw
TCP or TLS connection, so nothing normalises the path or the framing; `rawHeaderLines` adds the
`-H` headers to them. `DOS-SLOWLORIS` and `DOS-CONNFLOOD` ask for `/health` the same way
(`freshHealth`), since a pooled connection from before the flood says nothing of a new client.
`DOS-CONNLIMIT` opens its connections without TLS whatever the scheme (`dialPlain`), since Kula
counts one before its handshake, and ends only once a new one is answered (`servedAgain`), so
that the next check does not meet the limit it filled. `DOS-HEADERBOMB` sends a second, smaller
header block, since the 2 MiB of the first are refused by Go's default limit too. Kula's limits on
HTTP/2 frames and unread bodies are not probed: a proxy in front announces larger ones as a matter
of course.
`DOS-UNREAD` speaks HTTP/2 by hand (`h2Open`, `h2Get`): its `SETTINGS` give every stream a window
of 4 KB (`unreadWindow`), so the server may send the headers of an answer and no more than that of
its body. It asks for the page, which is far larger, and tells the answers by their frames alone
(`h2Answers`): an answer whose stream ends, or is reset, is a request the target ended at once, one
that does not is one that waits. The 4 KB let a proxy's refusal end, which has a short error page
where Kula's has no body; one with a longer page counts as waiting. No header is decoded, so it
needs no HPACK table, and the request names entries of the static table and spells out the rest.
WebSocket probes use `gorilla/websocket`, the server's own library. They upgrade through
`wsDialRetry`, which tries once more 500 ms after a 429, and end a connection through `closeWS`:
a close frame, then a wait of up to 2 s (or `-timeout`, if shorter) for the target to end it, by
which time Kula has freed the connection's per-address place, so the next upgrade fits under a
limit of one. Only `WS-FLOOD`, which fills the limit on purpose, dials `wsDial` and drops its
connections. The TLS probes (`tryHandshake`) offer one version or suite set per handshake and
send no data; `TLS-006`'s names its key exchanges itself (the three hybrids, then X25519, P-256,
P-384 and P-521) and reads its offer back (`clientOffer`). A `GODEBUG` in the scanner's
environment cannot change that offer: `tlsmlkem=0` and `tlssecpmlkem=0` apply to Go's default
set only (`TestPostQuantumProbeIgnoresGODEBUG`). An offer that lacks the hybrids all the same,
from a Go patched to a policy of its own, leaves `TLS-006` an ERROR. `TLS-003` reads a
post-quantum ML-DSA key or signature through `mldsaKey` and `mldsaSignature` (`mldsa.go`).
`TLS-007`
writes four plain HTTP requests to the TLS port, each on a connection of its own with no TLS
(`plainExchange`): `GET /health` and `GET /` under the base path, `/health` again with a
made-up bearer token, and `POST /health` with a small JSON body. A 2xx, or a redirect that a
browser reads as `http://`, a relative URL or another host (`plainRedirectProblem`, on
`locationHost` and `locationScheme`), FAILs; the credentialed request or the POST redirected to
`https://` on the same host WARNs. `TLS-008` (`http2Settings`) sends HTTP/2's client preface on
a TLS connection that offers `h2` and reads the server's first `SETTINGS` frame, never a
request. Against Kula's own listener (`web.tls`) the HTTP client speaks HTTP/2
(`ForceAttemptHTTP2`), while the raw requests and WebSocket upgrades offer no ALPN and get
HTTP/1.1. `CSRF-005` and `WS-003` send the target's own host over `http://` as the origin:
over HTTPS that is another origin, which Kula refuses only where it sees the scheme (its own
listener, or `web.trust_proxy` with `X-Forwarded-Proto: https`).

## Run order and the login budget

The catalog's order is what `-list` and `-h` show, not the run order. `allChecks()` runs the
default checks by category, then most aggressive checks, then the fuzz checks, and orders the end
of the run by the login and chat budgets, which the comment there spells out and the README's
[Run order and login budget](../../cmd/kula-scan/README.md#run-order-and-login-budget) explains:
every probe that posts to `/api/login` runs before `RATE-LOGIN` and `BYPASS-XFF`, which exhaust
the address's 15 attempts on purpose; `RATE-CHAT` runs after `FUZZ-BODY`; `FUZZ-LIVENESS` is
last. `TestLoginBudgetOrder` checks the order, `TestAggressiveFuzzRunKeepsTheLoginBudget` that
every judgement still holds when the attempts are spent, with origin validation on and off,
`TestDefaultRunLogsInOnceAndOut` that a default run logs in once and out, and
`TestFuzzBannerStatesTheLoginCost` the `-fuzz` banner's numbers. A probe that starts spending
login attempts goes before the lockout probes, and its cost goes into that comment and the
README table.

## The fuzz oracle

`classify` judges each fuzz request as reached (the code under test answered), gated, throttled,
unavailable, unsent, failed, answered by a gateway or an anomaly (unexpected 5xx, a dropped
connection, a hang).
`deliberate5xx` lists the 5xx answers `internal/web` gives on purpose, matched by status, route,
JSON error text and code, and `Retry-After`; a new deliberate 5xx in Kula needs an entry there,
or `-fuzz` reports it as an anomaly. `parserRefusal` recognises `net/http`'s own refusals before
routing, and `gateRefusal` Kula's gates. `fuzzTally` counts each probe's requests into its
coverage line, and `verdict` turns it into the finding (FAIL on an anomaly; SKIP or ERROR when
nothing reached the code; WARN when a gateway answered for Kula, or under half reached it; else
PASS).

An anomaly is the target's own, so two things are kept out of it:

- **A gateway's answer** (`gatewayAnswer`): a 502 or 504 without Kula's JSON error. Those
  statuses are a gateway's, and Kula is one only to its AI backend, where `deliberate5xx`
  knows its answer. A reverse proxy gives them when Kula's answer did not pass it: Kula gave
  none, or one the proxy has no room for. nginx takes 4 or 8 KiB of response headers
  (`proxy_buffer_size`), and `net/http`'s redirect of a path that is not clean carries the path
  in `Location`, so `FUZZ-PATH`'s 4 KiB token met nginx's 502 in a third of its runs. The
  answer does not say which, so the probe warns (`TestFuzzPathThroughAProxyWithSmallBuffers`)
  and says to scan Kula directly.
- **An outage that was there before.** The registry wraps each fuzz probe in `fuzzProbe`, which
  asks `/health` before the first of them (`s.fuzzBaseline`), and `fuzzVerdict` counts the
  requests the probes sent (`s.fuzzSent`). `FUZZ-LIVENESS` FAILs a target that no longer answers
  only when it answered then and a fuzz request was sent since; otherwise the outage is an
  ERROR, as it is to a run without `-fuzz` (`TestFuzzLivenessBlamesOnlyTheFuzzing`). A probe
  that reports through `fuzzTally` goes through `fuzzVerdict`; one that does not adds to
  `s.fuzzSent` itself.

## Adding a check

1. Add the ID to `catalog` in its category, with mode, a title that holds for every outcome and
   a one-line description of what it verifies. `-list`, `-h` and the SARIF rules follow the
   catalog's order.
2. Declare it in the `ids` of exactly one check, in its category's registry function, and put a
   new check where it belongs in `allChecks()` (login budget, limiters it spends). A check that
   judges something without the UI and API goes in `runsWithoutAPI`, and one that still does
   under a refused `Host` name in `runsUnderRefusedHost`; any other is skipped in those cases.
3. Follow the judging rules: PASS only when every request was answered, ERROR when some were
   not, a WARN with `expecting(key)` for an operator choice (and the ID in that key's
   `expectKeys` entry), a SKIP that says why, and a remediation that names the config key or the
   Kula version. A WebSocket probe upgrades through `wsDialRetry` and closes through `closeWS`.
4. Test it against a mock that holds the safeguard and one that does not: `secureMock` and
   `insecureMock` (`checks_test.go`), or `kulaMock` (`fuzz_mock_test.go`), which emulates
   `internal/web`'s routes, method checks, gates, limiters and body decoding.
5. Run `TestScanJudgesTheRealKula` (`integration_test.go`). Every catalog ID it does not name
   must PASS against the real Kula, so a check that warns, skips or goes unreported in some
   posture needs a line in that posture's table; the lists at the top of the file say why each
   ID is there (see [Testing](12-testing.md#black-box-scanning-kula-scan)).
6. Document it in the README's category table, and in `-expect`'s table when it adds a key or
   a finding to one.

A new safeguard, route or limit on the server side needs the same: a check here and its line in
the integration test, or the scanner silently stops covering the surface.

## Tests

Every check is unit-tested against mock servers in this package (`go test ./cmd/kula-scan`): the
secure and insecure mocks, `kulaMock` for the fuzz and limit probes, `dualTarget` and
`dualTargetWith` for `TLS-007` and the plain-side DoS probes (TLS and plain HTTP on one port,
told apart by the first byte as Kula's listener does, or, to show the fault, in the accept
loop), and targeted tests for each transport path, report format, exit status and the
interrupt. `FuzzReadRawResponse` and `FuzzScanPageTags` fuzz what the scanner reads from a
target: the answer on a raw connection and the UI page the integrity checks take apart. A test that must show nothing was dialed listens without accepting
(`unacceptedListener`): the kernel has queued a connection before `Dial` returns.
`TestScanJudgesTheRealKula` builds and boots the real `kula serve` in thirteen postures and
asserts every finding's status; `KULA_SCAN_SLOW=1` adds the three probes that wait out one of
Kula's timeouts (`DOS-SLOWLORIS`, `DOS-CONNFLOOD`, `DOS-SILENT`), and `go test -short` skips
it. Three postures serve `web.tls`. Two present a
certificate for 127.0.0.1 from a CA the test makes (`newRealCA`, `issue`) and are scanned with
`-aggressive -fuzz`: with `web.tls.redirect_http: false` and `web.tls.hsts` on, under every TLS
`-expect` key, where plain HTTP on the port gets net/http's 400; and with the redirect on and
HSTS off, as by default, where it gets Kula's 307 to `https://`, `HDR-008` WARNs and
`-expect hsts` fails it, and an `http://` URL of the port is a `DISC-001` ERROR that names the
`https://` one. `TLS-007`, `TLS-008`, `CSRF-005`, `WS-003` and the plain-side DoS probes pass in
both. The third sets neither `cert` nor `key`, so Kula makes its own certificate, which names
`localhost` and no address: the harness trusts it once Kula has written it to
`<storage>/tls/cert.pem` (`trustSelfSigned`) and asks for `localhost` in its handshakes. Two
default scans, where `TLS-004` is a WARN, and with `-expect tls` a FAIL that exits 1, and
everything else passes as with the CA's certificate. The scans run in-process, whose system roots cannot be swapped, so they pass
`-insecure` and the test sets `verifyRoots` to its CA before the postures start: `TLS-004` then
verifies the chain itself. On the same harness, `TestScanJudgesAKulaWithoutTheUI` scans a Kula
with `web.ui: false`, where only `runsWithoutAPI`'s checks judge anything and `-expect auth` is
an ERROR, and `TestWebSocketChecksFitInOneSlot` runs the WebSocket probes against a Kula that
admits one connection per address, directly and through a proxy that lets go of upstream
connections late. The Docker showcase scans a full deployment under its base path and through
Caddy.
All are described in [Testing](12-testing.md#black-box-scanning-kula-scan).

Next: [Adding a Metric Type](14-adding-metrics.md).
