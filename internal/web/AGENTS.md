# Web server and dashboard

A rule that names a test fails that test when it is broken; expect nothing to catch the others.
The reasons are in `docs/dev/07-web-server-api.md`, `docs/dev/08-security.md` and
`docs/dev/10-frontend.md`.

This file is not in `static/`, because everything there is embedded and served.

## Routes and answers

- Mount an API route through `logged()` (`buildHandler`): the access log is its outermost layer,
  so a request that CORS, auth or CSRF refuses has its line (`TestAccessLogShowsRefusedRequests`).
- Register a GET-only API route through `readOnly()` (`server.go`), which answers other methods
  with a JSON 405, and add it to `TestReadOnlyRoutesRefuseOtherMethods`.
- A new safeguard, route or limit needs its scanner check, and a new deliberate 5xx an entry in
  `deliberate5xx`: read `cmd/kula-scan/AGENTS.md`.
- Send a JSON answer through `writeJSON`. It does not log an answer the client did not take
  (`TestWriteJSONLogsNoFailedWrite`).
- Never log, above the debug level, what a client alone can cause with every request, such as a
  failed handshake or an HTTP/2 preface that never came (`serverErrorLog`,
  `TestTLSHandshakeErrorsAreLoggedAtDebugLevelOnly`).
- HTTP/2 is offered behind TLS. There a response to `HEAD` ends at its headers, and a handler's
  later write fails, which is not its error (`TestTLSHeadOfThePageOverHTTP2`). A handler that
  takes over the connection (the WebSocket upgrade) works on HTTP/1.1 only.

## Connection and request limits

`connlimit.go`. They keep a client without a login from having Kula killed.

- Serve every listener through `limitedListener`, below TLS and the first-byte split, so that a
  connection counts from `Accept` on (`TestIdleConnectionsAreLimited`). A wrapper around a
  connection passes on `CloseWrite`.
- Bound what one connection can have Kula hold of a request. HTTP/2 has sizes of its own for it,
  which `MaxHeaderBytes` does not cover (`TestConnectionHoldsLittleOfARequest`).
- A client that takes no byte of its answer must not hold memory for long. `WriteTimeout` ends the
  answer, except over HTTP/2 when the client does not read its socket: there `http2WriteStall`
  closes the connection (`TestStalledHTTP2ConnectionIsClosed`).
- Keep `limitRequests` the outermost handler. `net/http` keeps a request, headers and all, until
  its answer is sent, even after its handler has returned. So give its place back only after a
  flush, and reset a request refused over HTTP/2 instead of answering it
  (`TestAnswersNobodyTakesAreLimited`).
- Answer a static file from the one copy in `servedStatic` and its one gzip in `gzippedStatic`.
  Never read or compress it for a request (`TestStaticAssetsRevalidate`).
- Take a compressor through `gzipResponseWriter` only: there are `maxCompressing` in all, and a
  share of them for one client (`TestGzipMiddlewareResponses`).

## HTTPS — fixed protocol, fail closed

`tls.go`, `selfsigned.go`, `redirect.go`. `web.tls` has five settings (`enabled`, `cert`, `key`,
`redirect_http`, `hsts`) and none for the protocol, on purpose.

### Listener

- TLS 1.3 only, with the key exchanges `tlsKeyExchanges` names. Add no setting for versions, cipher
  suites or key exchanges, and do not leave the set to Go's defaults, which follow `GODEBUG`
  (`TestTLSListenerSpeaksOnlyTLS13`, `TestTLSListenerPrefersPostQuantumKeyExchange`,
  `TestTLSKeyExchangesDoNotFollowGODEBUG`).
- With `web.tls` on, `Start` serves HTTPS or returns an error. No failure leaves the port serving
  Kula in the clear, and every listener `createListeners` opens is wrapped
  (`TestTLSStartFailsClosed`, `TestSelfSignedStartFailsClosed`,
  `TestTLSListenerServesNothingInTheClear`).
- `splitListener` tells plain HTTP from TLS by the first byte. Read that byte on a goroutine of the
  connection's own, never in `Accept`, where one silent client would hold up the rest.
- Redirect only a plain GET or HEAD without `Authorization`, and only to the request's own `Host`.
  Everything else is a 400, and nothing of Kula's is answered in the clear
  (`TestPlainHTTPIsRedirectedToHTTPS`).
- `plainListener.Close` ends its `Accept`: `http.Server.Close` waits for it
  (`TestPlainSideStopsOnItsOwn`).

### Certificates

- The certificate is read again while Kula runs (`certStore`), under the sandbox. A Landlock grant
  on a file follows that file, not its path, and a renewed certificate is renamed into place: so
  `addWebTLS` grants the directory when it is the certificate's own. Any other file read at
  runtime that may be replaced needs the same (`TestSandboxKeepsRenewedTLSFilesReadable`).
- `housekeep` looks at the certificate every five minutes, files before dates, since clients that
  refuse it do not tell Kula. It logs the near end and the end once each
  (`TestCertificateEndIsLoggedOnce`).
- **These change together**, in `tls.go`, kula-scan's `TLS-003` and `scripts/kula-cert.sh`:

  | Rule | Kula | kula-scan | `kula-cert.sh` |
  |---|---|---|---|
  | An end is near | `endsSoon` | `endsSoon` | `check` |
  | Refused as weak | `weakChain` | `TLS-003` FAILs | |
  | Served with a warning: browsers refuse it | `browserRefusal` | `browserRefusals` | makes every key type, warns of the same ones |
  | Served with a warning: refused in the use it is for | `useRefusals` | `useRefusals` | `judge_use`, `judge_issuer` |

  (`TestCertScriptMakesWhatKulaPresents`, `TestCertScriptCheckNamesWhatClientsRefuse`)
- Never refuse a sound chain because browsers do (a P-521 or Ed25519 key, an Ed25519 signature, an
  ML-DSA key or signature): tools connect to it
  (`TestCertificateBrowsersRefuseIsServedWithAWarning`, `TestMLDSACertificateIsServedWithAWarning`).
- In `scripts/kula-cert.sh`, every command it runs is in its `TOOLS`, and everything it writes goes
  through `stage` and `publish`, or `--dry-run` writes (`TestCertScriptDryRunWritesNothing`).

### Self-signed certificate

Kula's own, in `<storage>/tls`, when `cert` and `key` are not set. It is not a CA certificate; keep
it so.

- It names `kula.local` and `localhost` and nothing of the host or the configuration: anyone who
  reaches the port reads it before any login (`TestSelfSignedCertificateSaysNothingOfTheHost`).
- Make a new one only when it must be: its fingerprint is all a user can check
  (`TestSelfSignedCertificateIsRemadeOnlyWhenItMust`).
- Keep one that is not valid yet at a start, with a warning: the clock may be wrong, as before it is
  synchronised at boot. Only a clock set back while Kula runs replaces it
  (`TestSelfSignedCertificateFollowsAClockSetBack`).

### Origins, sessions and HSTS

`requestIsHTTPS` says whether a request came over HTTPS: on Kula's listener, or with a trusted
`X-Forwarded-Proto`.

- Compare origins through `sameOrigin` only. Over HTTPS an `Origin` or `Referer` is the request's
  own only with the `https` scheme: anybody on the network can serve the `http://` page of the same
  host and port (`TestOriginOverHTTPSMustBeHTTPS`, `TestSameOrigin`).
- Take a request's session from its cookies through `cookieSessionToken` only, so that auth and the
  CSRF token go by the same one. Over HTTPS the cookie is `__Host-kula_session` (`__Secure-` with a
  base path), which no `http://` page can set, and Kula reads no other name there
  (`TestSessionCookieAnotherServiceCannotReplace`).
- A login issues its session through `CreateSessionFor`, with the `Secure` flag its cookie carries.
  With `web.tls` on, a restart drops the sessions issued without it
  (`TestLoadSessionsDropsThoseIssuedInTheClearBehindTLS`).
- `web.tls.hsts` stays off by default: a browser that trusts the certificate and has seen
  `Strict-Transport-Security` refuses plain HTTP for the host name for a year, on every port and
  for its subdomains. Without `web.tls`, behind a trusted proxy, the header follows
  `X-Forwarded-Proto` (`sendsHSTS`, `TestHSTSIsSentOnlyWhenAsked`).

## Embedded assets

- A script is protected only by a hash the page names with it. A new classic script needs its
  `<script integrity>` tag, and a new module a `<link rel="modulepreload" integrity>` in every page
  that imports it, directly or not (`TestPagesLoadEveryScriptWithIntegrity`). Both need CSP
  clearance.
- `minify.go` minifies the served `.css` and `.js` at startup, except the vendored `*.min.*`, and
  the SRI hashes cover the minified bytes. An asset it cannot follow is served unminified
  (`TestEmbeddedAssetsMinify`).
- A test that asserts on source text reads `staticFS`, not the served response.

## Dashboard

`static/js/app/`. Run `./addons/test-frontend-regressions.sh` after a change to viewport culling,
split cards, card placement, Rearrange mode, the AI panel or the Chart.js version: the gate does
not run it.

- An off-screen chart defers layout and drawing, but still drains Chart.js's mutation records
  through its private `_updateHiddenIndices()` (`chart-controller.js`). Never just clear
  `_dataChanges`: hidden points lose their place when data is trimmed.
- That method and the private `_unit` of the time scale, which the tick callback in
  `charts-init.js` reads, must exist after an upgrade of Chart.js (`TestChartBundle`).
- Remove a dataset only through `dropDatasets()` (`chart-envelope.js`), which updates the chart at
  once. After a filtered `datasets` array is assigned by hand, the next live point throws and no
  chart is drawn again (`TestChartDatasetsAreDroppedThroughTheHelper`).
- A card enters the page only through `placeCard()` (`card-layout.js`), and only `arrangeCards()`
  moves it. Never append a card yourself or give it a persistent CSS `order`; the temporary ones of
  expand are the exception. The layout stays a function of the cards present, the stored order
  (`kula_card_order`) and the mode.
- Every card has a `data-card-section` and a computed `order` of 0 (the browser fixture
  `history_dashboard_client.js`). A new application group goes in `APP_GROUPS` (`card-order.js`).
- Set a chart's time window only through `setChartWindow()` (`charts-init.js`), which sets the tick
  unit with it (`chartTimeUnit`, `format.js`). Chart.js's own choice follows the width of the card,
  so that cards tick one window in different units.
- Split-card Graph Bounds menus use the shared outside-click handler of `main.js`. Add no document
  listener per card: it retains discarded cards. A click that opens a menu or lands in it must not
  dismiss it, and one on an unrelated icon must.
- Keep preferences through `prefs.js`, never `localStorage` directly: where site data is blocked,
  every access throws and stops the dashboard. Only the import-free `tv-mode.js` guards its own
  calls (`TestDashboardStorageGoesThroughPrefs`).
- `/api/history` metadata is a contract with live refresh and aggregation
  (`TestHistoryResponsesMatchDashboardContract`, in `internal/storage`).

## Chart.js bundle and npm

- `static/js/chartjs/chartjs-bundle.min.js` is generated from `addons/chartjs/` by
  `./addons/build-chartjs.sh`. Never edit it by hand: CI rebuilds it from the lockfile and fails
  when it differs. (`addons/packaging/replace_chartjs.sh` swaps it in a distro build, never here.)
- It registers only the line controller, line and point elements, linear and time scales, Legend,
  Tooltip and zoom, with a native-`Date` time adapter. Add any other chart type, scale or plugin
  (Filler for `fill`, say) to `addons/chartjs/entry.js` and rebuild (`TestChartBundle`).
- Use npm only through `addons/build-chartjs.sh` and `addons/chartjs/diff-bundle.sh`, or by hand in
  `addons/chartjs/`, whose `.npmrc` has the same guards: `ignore-scripts=true`,
  `min-release-age=14`, exact pins. Add no npm dependency elsewhere.
- Do not bypass `verify-lock.js`, which holds the lockfile to exact pins, to the registry's own
  tarballs and hashes, and to releases at least 14 days old (`addons/chartjs/verify-lock.test.js`;
  rules in `docs/dev/03-building.md`).
