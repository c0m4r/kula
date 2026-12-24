# Web Server & API

Package: [`internal/web`](../../internal/web/)

The web server hosts the dashboard SPA, the JSON REST API, the WebSocket live stream, the
Ollama proxy, the Prometheus exporter, and the health endpoints — all from one HTTP server with
a shared middleware chain.

## Files

| File | Role |
|------|------|
| [`server.go`](../../internal/web/server.go) | HTTP server, listeners, routing, middleware, templates, SRI, config endpoint |
| [`tls.go`](../../internal/web/tls.go) | The `web.tls` HTTPS listener: TLS configuration, certificate loading, checks and reload, handshake-error log filter |
| [`selfsigned.go`](../../internal/web/selfsigned.go) | The self-signed certificate `web.tls` presents without `cert` and `key`: its names, when it is made, writing it, its fingerprint |
| [`redirect.go`](../../internal/web/redirect.go) | Plain HTTP on the HTTPS port (`web.tls.redirect_http`): the listener split by first byte, the redirect server |
| [`history_sections.go`](../../internal/web/history_sections.go) | Optional history response section filtering |
| [`history_response.go`](../../internal/web/history_response.go) | History query slots and the streamed history response |
| [`system_info.go`](../../internal/web/system_info.go) | `/api/system-info` handler and hardware inventory response |
| [`auth.go`](../../internal/web/auth.go) | Argon2id hashing, sessions, rate limiting, CSRF, Origin validation |
| [`connlimit.go`](../../internal/web/connlimit.go) | The limits on open connections and on requests in progress, in all and per client |
| [`websocket.go`](../../internal/web/websocket.go) | WebSocket upgrade, broadcast, pause/resume, connection limits |
| [`prometheus.go`](../../internal/web/prometheus.go) | `/metrics` exposition + bearer auth |
| [`ollama.go`](../../internal/web/ollama.go) | Ollama/OpenAI-compatible AI proxy with tool calling |
| [`site.go`](../../internal/web/site.go) | What another program serves with this server in place of Kula's routes: [`kula-hub`](17-kula-hub.md) |

## Listeners

`Server.Listen()` opens either:

- **Dual-stack TCP** (IPv4 + IPv6) on `web.listen:web.port`, or
- a **Unix domain socket** at `web.unix_socket` (with `unix_socket_mode`), in which case the TCP
  listener is not opened. Stale sockets are safely removed first (after confirming nothing is
  listening). A socket whose mode cannot be set is closed (which removes it) and `Listen` fails:
  left at the umask's mode it could admit clients `unix_socket_mode` keeps out.

`web.listen` takes an IPv6 address with its brackets (`[::1]`) or without them.

`Server.Serve()` then serves on those listeners until `Shutdown`. `Start()` is the two in a
row, as the tests call it. `kula serve` calls `Listen` itself, before it collects a sample or
logs that it started, so that everything that can keep the web server from starting (the
sessions file aside, which only warns) fails there, with the store still to close; `Serve` runs
in a goroutine, and an error from it ends Kula through its ordinary shutdown.

`Server.Shutdown(ctx)` saves sessions to disk, closes the redirect server of
`web.tls.redirect_http` at once, and gracefully stops the HTTP server (called with a 5-second
timeout on `SIGINT`/`SIGTERM`).

### Connection limit

`Listen` wraps every listener `createListeners` opens in a `limitedListener`
([`connlimit.go`](../../internal/web/connlimit.go)), below TLS and below the split of the plain
side: a connection counts from the moment it is accepted, so those that never send a byte or
finish a handshake count too. One `connLimiter` counts them for all listeners: `maxConns` (1024)
plus `web.max_websocket_conns` in all, and `maxConnsPerClient` (128) plus
`web.max_websocket_conns_per_ip` per client, whom `loginClientKey` names as it does for the login
limits. With `trust_proxy`, and on a Unix socket, only the first applies. The WebSocket settings
are added so that raising them is enough: a WebSocket never runs into this limit before its own.

A connection too many is closed in `Accept`, not left in the kernel's queue, where it would hold
up every client behind it. Refusals are logged at most once a minute. `limitedConn` gives the
place back when it is closed, and passes on `CloseWrite`, without which `net/http` could lose
the answer to a request it did not read to its end.

What each connection can have Kula hold of a request is bounded in the same file. Go's defaults
are 1 MB for each of these:

| Constant | Size | Bounds |
|---|---|---|
| `maxHeaderBytes` | 32 KB | The headers of a request, on HTTP/1.1 (`net/http` reads 4 KB more before its 431) and HTTP/2 |
| `http2MaxFrame` | 16 KB | One HTTP/2 frame, whose memory is set aside before its content arrives |
| `http2MaxBody` | 64 KB | Request bodies an HTTP/2 connection sends before a handler reads them |
| `http2WriteStall` | 30 s | How long an HTTP/2 connection may take no byte of what is written to it |

### Requests in progress

Over HTTP/1.1 a connection carries one request at a time, so the connection limit bounds the
requests too. An HTTP/2 connection carries `http2MaxStreams` at once. A client that takes no
byte of the answers has each of them wait, with whatever was made for it: with a stream window of 0
until `WriteTimeout` resets the stream, and with a socket it does not read until `http2WriteStall`
closes the connection, as the reset would wait behind the write that is stuck
(`TestStalledHTTP2ConnectionIsClosed`). Three things bound what they hold:

- **`limitRequests`** (`connlimit.go`), the outermost handler `buildHandler` returns, counts the
  requests in progress with a second `connLimiter` (`newRequestLimiter`): as many per
  client, and in all, as there may be connections, the WebSocket settings included, since a
  WebSocket is a request that lasts. Over HTTP/2 it flushes the answer before it gives the place
  back: `net/http` sends the last 4 KB of an answer, and an answer that short as a whole, after
  the handler has returned, and keeps the request until the client takes them. That is about
  14 KB (its buffer, the goroutine) and the headers, which are up to 75 KB in memory where 32 KB
  of them are many small ones. One request too many is ended before anything is made for it, and
  without an answer, which would have `net/http` keep the request too: over HTTP/2 its stream is
  reset. Over HTTP/1.1 it gets a `503` with `Retry-After: 1`, as one connection holds one request;
  there the limit is met only beside HTTP/2 connections. Refusals are logged at most once a
  minute.
- **What a handler holds** is small or shared. Static files are read and compressed once per
  process and answered from those bytes ([Templates, SRI & embedding](#templates-sri--embedding)): read for each
  request, the chart library was a 180 KB copy for as long as the client waited. A compressor is
  close to 1 MB and is kept until its answer is sent, so only `maxCompressing` (16) answers have
  one, `maxCompressingPerClient` (4) of one client, and the rest go out uncompressed. What is left is the page a handler rendered (about
  64 KB) or the JSON it encoded; `/api/history` has two slots of its own, one for one client at most.
- **`http2MaxStreams`** is 16, so that one connection does not take every place its address has.
  It also bounds what no handler can count: the streams whose last, empty frame waits for the
  client's socket.

`TestAnswersNobodyTakesAreLimited` asks for the page and for `/health`, whose answer is short, over
HTTP/2 on streams with a window of 0.

### HTTPS (`web.tls`)

With `web.tls.enabled`, [`tls.go`](../../internal/web/tls.go) makes the TCP listeners HTTPS
ones. `Listen` gets the certificate (`openCertStore`) **before** `createListeners` opens a port,
so a pair it cannot present, or a self-signed certificate it cannot write, returns an error with
the port never opened (`runServe` logs `Web server error: …` and exits with status 1). It then
wraps every TCP listener, both of a dual-stack pair, in `tls.NewListener` (`tlsListeners`), so
no listener is left serving in the clear. A plain-HTTP request on the port goes to the redirect server
([below](#plain-http-on-the-https-port)); with `redirect_http: false` it fails the
handshake, and `net/http` answers it with its own `400 Bad Request`
(`Client sent an HTTP request to an HTTPS server.`) when its first five bytes are `GET /`,
`HEAD `, `POST `, `PUT /` or `OPTIO`, and closes any other unanswered. Either way none of Kula's
handlers run. Config loading refuses `web.tls` with `web.unix_socket` (`validateWebTLS`), and
`Start` refuses it again.

- **TLS configuration** (`newTLSConfig`): `MinVersion` TLS 1.3, `CurvePreferences` set to
  `tlsKeyExchanges` (X25519MLKEM768, SecP256r1MLKEM768, SecP384r1MLKEM1024, MLKEM1024, X25519,
  P-256, P-384), ALPN `h2` and `http/1.1`, and `GetCertificate` from the certificate store. Why
  it is fixed: [Security Model](08-security.md#https-webtls).
- **Files** (`readPEMFile`): each is opened `O_NONBLOCK`, so that a FIFO cannot hold the open,
  must be a regular file (`web.tls.key: <path> is not a regular file`), and is read up to
  `maxPEMFile` (1 MiB). The path is looked at before it is opened too: the sandbox refuses to
  open a directory where it granted a file, as `permission denied`. A key that is encrypted
  (`passphraseProtected`: a PKCS #8 `ENCRYPTED PRIVATE KEY` block, or the older `Proc-Type:
  4,ENCRYPTED` header) is refused by that name, where `crypto/tls` reports only the ASN.1 it
  could not parse.
- **HTTP/2.** `httpSrv.HTTP2` caps concurrent streams per connection at 16
  (`http2MaxStreams`; Go's default is 250): see
  [Requests in progress](#requests-in-progress). Only a TLS
  connection negotiates `h2`, so the plain listener stays HTTP/1.1. Go's HTTP/2 server leaves extended CONNECT (RFC 8441) off unless
  `GODEBUG=http2xconnect=1`, so browsers open `/ws` on an HTTP/1.1 connection of their own,
  which gorilla/websocket needs. A response to `HEAD` ends at its headers there, and a handler's
  later write fails: `renderTemplate` renders a page whole before sending it, `writeJSON` does
  not log a write that failed, and a handler that writes in pieces must not treat a failed
  write as its own error.
- **Certificate store** (`certStore`). `get` is `GetCertificate`: every handshake calls
  `refresh`, which at most once per `certCheckInterval` (10 s) stats both files and loads the pair
  again when either differs from the last load (`fileStamp`: the same file per `os.SameFile`,
  size, modification time and ctime, so a `chmod` or `chown` counts) or when that load failed.
  `check` makes the same look every five minutes for when nobody connects, from `housekeep`, which
  also drops expired sessions. The certificate in use is an `atomic.Pointer`; a handshake that
  finds another one looking (`TryLock`) presents it without waiting. The files are stamped before
  they are read, so one replaced during a load is loaded again at the next look. A failed load
  (`loadCertificate`: unreadable, over 1 MiB, not matching, or `weakChain`) keeps the certificate
  in use and is logged once per distinct error. A load of the same chain logs nothing; a new
  chain, or the first load after a failure, logs `TLS certificate reloaded: …`, plus a warning
  when its dates do not cover now. When the certificate is Kula's own (`own` set), a look first
  asks `ownOutdated` whether to replace the one presented: within `selfSignedRenewBefore` (30
  days) of its end, or not valid yet although the host's clock, at an earlier look of this
  process (`latest`), read a time at or past its start, which is a clock set back since. If so
  `own.make` writes a new pair into the same files, logged as `Made a self-signed TLS
  certificate: <why>`, which the same look then finds changed and loads; the reload also logs
  `Security Note: Kula made a new self-signed certificate, which browsers warn about again: its
  SHA-256 fingerprint is …`. A pair it cannot make logs `Warning: the self-signed TLS
  certificate could not be replaced (<why>): …` once per distinct error, and is tried again at
  each look.
- **The certificate's end.** `check` then judges the dates of the certificate in use
  (`dateWarning`): outside them, or with less than a fifth of its lifetime left and 14 days at most
  (`endsSoon`, the rule of `kula-cert.sh check`), it logs `Security Warning: the TLS certificate …`.
  `Listen` and a reload judge them too. `newDateWarning` keeps the last warning, so each is logged
  once per process and certificate. `/metrics` reports the end as
  `kula_tls_certificate_expiry_timestamp_seconds`.
- **Error log.** `httpSrv.ErrorLog` writes through `serverErrorLog`, which drops lines starting
  `http: TLS handshake error` or `http2: server: error reading preface` (a connection that
  agreed on HTTP/2 and sent something else) unless `web.logging` is enabled at level `debug`,
  and passes every other server error.
- **Log lines.** At startup `TLS 1.3 only, with the certificate for <names>, <key>, issued by
  "<CN>" | self-signed, valid until <date>` (`describeCertificate`), a `Security Warning` when
  the certificate is outside its dates or near its end (`dateWarning`), and
  `Web UI listening on https://<address><base_path>` per listener. With Kula's own certificate,
  `Made a self-signed TLS certificate: <reason>` before them when this start made one, and at
  every start a `Security Note` with the certificate's path, the two names it carries and its
  SHA-256 fingerprint (`fingerprint`: colon-separated hex pairs, as browsers and
  `openssl x509 -fingerprint` show it). With `web.tls.hsts` and `web.security.headers`, a
  `Security Note: web.tls.hsts is on: …`.

A handshake must finish within `net/http`'s TLS handshake timeout, the shorter of
`ReadTimeout` and `WriteTimeout`: 30 s, counted from when the connection reaches `httpSrv`; with
`redirect_http`, the client has first had up to 10 s to send its first byte.

Over TLS (`requestIsHTTPS`: `r.TLS != nil`, or a trusted `X-Forwarded-Proto: https`) the session
cookie gets `Secure` and a protected name (`sessionCookieName`;
[Security Model](08-security.md#sessions)), and `CreateSessionFor` records the flag on the
session (`secure`, saved in `sessions.json`). With `web.tls`, `NewServer` sets `auth.secureOnly`, and `LoadSessions` drops
every saved session without it, logging `Dropped N session(s) issued over plain HTTP, …`: a
cookie without `Secure` is also sent to `http://`, in the clear. `sendsHSTS` decides
`Strict-Transport-Security` (`max-age=31536000; includeSubDomains`, under
`web.security.headers`): with `web.tls`, `web.tls.hsts` on a request that came over TLS, and
nothing else; without it, a trusted `X-Forwarded-Proto: https`, as before `web.tls` existed.
Over TLS, `sameOrigin` also requires the `https` scheme of an `Origin` or `Referer` (CSRF and
the WebSocket upgrade; [Security Model](08-security.md#csrf-protection)).

#### Self-signed certificate

`openCertStore` takes `web.tls.cert` and `web.tls.key` when either is set; one without the other
is an error, which config loading reports first. With neither, `newSelfSigned` names the files
`<storage.directory>/tls/cert.pem` and `key.pem`, and `ensure` decides whether the pair there
will do.

The certificate names nothing of the host, by design: anyone who reaches the port reads it
before any login, so a host name, an `allowed_hosts` entry or an interface address in it would
tell them what the machine is called and where it is. It carries `selfSignedNames`
(`kula.local`, then `localhost`) and nothing else, the same on every host; the configuration and
the host are never read for it. A client that verifies it asks for one of the two (`curl
--resolve`, Prometheus's `tls_config.server_name`, a hosts-file entry), or reaches Kula as
`localhost`.

- **`ensure`** makes a new pair, returning the reason `openCertStore` logs, when there is none
  (`there was none`), when `loadCertificate` refuses the one kept (`the one kept cannot be used
  (…)`), when that one is within 30 days of its end (`the one kept ends on <date>`), or when it
  names anything but the two names (`namesNoHost`: the subject CN, the DNS names in order, no
  IP address, e-mail address or URI), as one an earlier build made does (`the one kept names
  more than kula.local and localhost`). Nothing about the host or its configuration is a reason
  for a new one. Nor is a certificate that is not valid yet: a start cannot tell a clock that
  was ahead when the certificate was made from one that is behind now, as before it is
  synchronised at boot, and a new certificate at each such boot would change the fingerprint
  each time. `Listen` logs a `Security Warning` that names the directory to delete; the running
  store does replace it when it sees the clock set back (`ownOutdated`, above;
  `TestSelfSignedCertificateFollowsAClockSetBack`).
- **`make`** writes an ECDSA P-384 key (`selfSignedCurve`) and a certificate signed by it with
  ECDSA-SHA384: a random 127-bit serial, subject and issuer `CN=kula.local, O=Kula self-signed`,
  the two DNS names, valid from an hour back (for clients whose clock is behind) for
  `selfSignedValidity` (730 days, within the 825 Apple's platforms allow a certificate their
  user trusts), key usage digital signature, extended key usage server auth, basic constraints
  present and not a CA. The directory is created `0700`. Each file is written to `<name>.new`
  and renamed over the old one (`writeFileAtomic`): the certificate (`0644`) first, the key
  (`0600`) last, so a reader between the two finds a pair that does not match, which the
  certificate store waits out.

The store returned has `own` set, so it renews the certificate while Kula runs (above).

#### Plain HTTP on the HTTPS port

With `web.tls.redirect_http` (default `true`), `NewServer` creates `redirectSrv`, and
`tlsListeners` puts a `splitListener` ([`redirect.go`](../../internal/web/redirect.go)) between
each TCP listener and `tls.NewListener`:

- **Split by the first byte.** The split listener's own goroutine accepts TCP connections and
  hands each to a goroutine of its own (`sort`), which reads the first byte under
  `firstByteTimeout` (10 s); a connection that sends nothing in that time, or closes, is closed.
  The byte is never read in `Accept`: one silent client would hold up every connection behind
  it (`TestSilentConnectionsDoNotHoldUpTheListener`). An `Accept` error other than a closed
  listener is waited out, 5 ms doubling up to 1 s, as `net/http`'s own accept loop does.
- **Two sides.** `0x16`, the record type of a TLS handshake, which no HTTP request starts with,
  sends the connection to the split listener's `Accept`, which `tls.NewListener` wraps for
  `httpSrv`. Any other byte sends it to `plainListener`, which `redirectSrv` serves.
  `firstByteConn` gives the byte read back to whoever reads the connection next.
- **Closing.** `plainListener.Close` closes the plain side only: `redirectSrv.Close` waits for
  its `Accept` loop, which must end while the TCP listener stays open for TLS, and plain
  connections that come after are dropped (`TestPlainSideStopsOnItsOwn`). Closing the TCP
  listener ends both sides.
- **The redirect server** (`newRedirectServer`): `ReadHeaderTimeout`, `ReadTimeout` and
  `WriteTimeout` 5 s, `MaxHeaderBytes` 8 KiB, keep-alives off (one request per connection, with
  `Connection: close`), `DisableGeneralOptionsHandler` (`net/http` would otherwise answer
  `OPTIONS *` with a `200` of its own), and an `ErrorLog` that discards: what it cannot parse is
  noise on the port, which `net/http` answers with its own `400`, unlogged. The handler is
  `redirectToHTTPS` in `loggingMiddleware` with the tag `HTTP`, and nothing else: none of Kula's
  routes, middleware, headers or sessions.
- **`redirectToHTTPS`** answers `307 Temporary Redirect`, `Location: https://<Host><RequestURI>`
  and no body, to a `GET` or `HEAD` without an `Authorization` header whose target is a path
  (not a proxy's absolute URL) and whose `Host` passes `redirectableHost`: present, at most 261
  bytes, letters, digits and `.-_:[]` only. Anything else gets `400` with `plainHTTPRefusal`,
  the words `net/http` answers a plain request on a TLS listener with. An HTTP/1.1 request
  without `Host`, or with one `net/http` finds malformed, never reaches it: the server answers
  `400 Bad Request: missing required Host header` (or `malformed Host header`) itself, unlogged.
  Why these rules:
  [Security Model](08-security.md#plain-http-on-the-https-port).

`Start` serves `redirectSrv` on each plain side, then `httpSrv` on the TLS listeners.
`Shutdown` closes `redirectSrv` (`Close`: a redirect has nothing to finish), then shuts
`httpSrv` down gracefully, which closes the TCP listeners and with them both sides. Both servers
are built in `NewServer`, so a `Shutdown` that comes before `Start` stops them too
(`TestTLSShutdownRacingStart`). Without `redirect_http` there is neither the split nor
`redirectSrv`: a plain request fails the handshake and gets `net/http`'s own `400` or a closed
connection ([above](#https-webtls); `TestRedirectIsOffWithoutTheSetting`), and a silent one is
closed at the 30 s handshake timeout.

## Routing & base path

Routes are registered on an inner mux, then wrapped so everything is served under
`web.base_path` if set (`http.StripPrefix`). When `web.ui` is false, only `/metrics` and
`/health`/`/status` are registered.

| Method | Route | Handler | Auth |
|--------|-------|---------|------|
| GET | `/`, `/index.html` | dashboard SPA | — |
| GET/HEAD | `/api/current` | latest sample (`Collector.Latest()`) | yes¹ |
| GET/HEAD | `/api/system-info` | current hardware inventory and utilization | yes¹ |
| GET/HEAD | `/api/history` | time-range history | yes¹ |
| GET/HEAD | `/api/config` | UI config (theme, langs, graph bounds, custom metrics, ollama) | yes¹ |
| POST | `/api/login` | login (`404` while `web.auth.enabled` is false) | public |
| POST | `/api/logout` | logout | public |
| GET/HEAD | `/api/auth/status` | whether auth is on / logged in | public |
| GET/HEAD | `/api/i18n?lang=` | locale strings | yes¹ |
| POST | `/api/ollama/chat` | AI chat (SSE stream) | yes¹ |
| GET/HEAD | `/api/ollama/models` | list local Ollama models | yes¹ |
| GET/HEAD | `/api/ollama/context` | metrics snapshot a new AI session pins as its context | yes¹ |
| GET | `/ws` | WebSocket live stream | yes¹ |
| GET/HEAD | `/metrics` | Prometheus exposition | bearer (optional) |
| GET | `/health`, `/status` | liveness (`200 kula is healthy`) | public |
| GET | static: `/js/`, `/fonts/`, `/style.css`, `/kula.svg`, `/favicon.ico`, `/game.*` (when `global.easter_egg`) | embedded assets | — |

¹ Protected by `AuthMiddleware` only when `web.auth.enabled` is true; otherwise open.

An API route answers a method it does not serve with a JSON `405` whose `Allow` header names
the ones it does: `GET, HEAD` for the read-only routes (wrapped in `readOnly` where they are
registered; `/api/system-info` checks after its own `404`), `POST` for login, logout and the
chat. The check runs in the handler, after CORS, auth and CSRF, so a request those refuse
keeps their `401` or `403`, and a CORS preflight from an allowed origin is answered by
`corsMiddleware` before it. `/metrics` answers a plain-text `405` with the same `Allow`.

`/api/login`, `/api/logout`, and `/api/auth/status` go through the CORS middleware but **not**
the auth middleware (you must reach them while logged out). Everything under `/api/` else goes
through `corsMiddleware → AuthMiddleware`.

## Middleware chain

`limitRequests` is the outermost handler ([Requests in progress](#requests-in-progress)). Inside
it, gzip (if `enable_compression`) wraps `securityMiddleware` (headers), then the base-path mount,
then, while auth is disabled on a TCP listener, the `Host` check against DNS rebinding (every
route but `/health` and `/status`; see [Security Model](08-security.md#dns-rebinding)); per
route the chain is logging (`[API]`/`[WEB]` tagged) → CORS → auth → CSRF → handler, so the
access log has a line for a request one of them refuses
(`TestAccessLogShowsRefusedRequests`). A refused `Host` is logged once per name instead.
Security headers, CSP nonce, and
SRI behavior are detailed in [Security Model](08-security.md). The redirect server of
`web.tls.redirect_http` has none of this chain, only its own `[HTTP]`-tagged logging
([above](#plain-http-on-the-https-port)), which names each request by its peer address whatever
`trust_proxy` says: a proxy in front of `web.tls` speaks TLS to it, so `X-Forwarded-For` on a
plain request is anyone's to write (`TestPlainRequestsAreLoggedByTheirPeer`).

## REST API details

### `GET /api/current`

Returns the latest `Sample` as JSON. `503 no data yet` before the first sample.

### `GET /api/system-info`

Returns a current snapshot with `ts`, optional `metrics_ts` and `live`, and the inventory
sections `system`, `cpu`, `disks`, `filesystems`, `network`, `pci`, `usb`, `sensors`, and
`power`. Hardware attribute maps omit unreadable values; optional numeric fields are omitted
when unknown. The response is available before the first metric collection; `live` and
`metrics_ts` are then absent. `live` contains selected fields from `Collector.Latest()`, never
storage. Time-range parameters do not select historical data.

`internal/sysinfo.Provider` serializes discovery and shares an immutable snapshot for five
seconds across clients. It starts no background workers. The hwmon/thermal sensors and the power
supplies are read no more often than the collector reads disk temperatures and power supplies
(`Collector.ReadingIntervals`: `collection.disk_temp_interval` and `power_supply_interval`, 10 s
by default), because an NVMe temperature read sends the drive a SMART command and a battery read
is an embedded-controller round trip; the snapshots in between repeat the last readings.
Discovery is best effort: unreadable
attributes are omitted rather than reported as measured zeros, filesystem space totals are
taken from the latest collector sample instead of re-statting mounts, and every disk,
filesystem, and interface carries a `tracked` flag saying whether the regular collector stores
its history. Interface entries carry the kernel name, driver, kind, MTU, and speed; IP and MAC
addresses are deliberately not collected. `Provider.Current` takes the `show_system_details`
flag: with it off, `disks`, `filesystems`, `network`, `pci`, `usb`, `sensors`, `power` (and
`live.hottest`, `live.gpu`) come back empty while `system`, `cpu`, and the remaining live
metrics are unchanged. Hidden sections are empty JSON arrays, never `null`, so the response
shape matches a full snapshot. A discovery without details reads none of the hidden sections:
the endpoint is unauthenticated while auth is off, and the sensor and battery reads cost the
device. A snapshot with details also answers a request without them; a request with details
after a summary-only snapshot discovers at once.

Responses send `Cache-Control: no-store`. Disabled `global.show_system_info` returns 404;
methods other than GET/HEAD return 405. Existing API authentication, base paths, and UI
enablement apply. Discovery uses the existing read-only `/proc` and `/sys` sandbox rules;
OS metadata is supplied from startup configuration. No storage schema/codec changes occur.

Sources: [Linux block statistics](https://docs.kernel.org/block/stat.html),
[network sysfs ABI](https://github.com/torvalds/linux/blob/master/Documentation/ABI/testing/sysfs-class-net),
and [DMTF SMBIOS specification, section 7.18](https://www.dmtf.org/sites/default/files/standards/documents/DSP0134_3.9.0.pdf).

### `GET /api/history?from=&to=&points=&sections=&tier=`

- `from`, `to` — RFC 3339 timestamps. Defaults: `to = now`, `from = to − 5m`.
- `points` — desired data points, default `450`, **capped at 5000** (min 1).
- `tier` — optional tier hint (a non-negative integer, else `400`). When that tier retains any
  of the window it is tried first, before the tier the window alone would select; a tier the
  store does not have is ignored, and `tier` in the response always names the tier used. The
  dashboard sends it when it refreshes the newest buckets of a view built from tier 1 or 2, so
  those few minutes are answered from the same tier rather than from raw data. The hint is
  followed only while what that tier retains of the window fits the 7,500-record target
  below; past it (`tier=0` on a month) the window is answered as if unhinted.
- `sections` — optional comma-separated top-level sample sections. Accepted values are
  `cpu,lavg,mem,swap,net,disk,sys,proc,self,gpu,psu,apps`. Unknown names return `400`.
- Inverted ranges and all windows over 31 days return `400`. A window ending in the future is
  accepted and keeps its bounds in the response; its source tier is chosen as if it ended now.
- At most two history queries run at once (`maxConcurrentHistory` in
  [`history_response.go`](../../internal/web/history_response.go)): each holds its whole result
  in memory until it is sent, up to 5000 buckets of Data, Min and Max samples, around 100 MB for
  a long window on a large host. A further request waits for a slot for up to 10 seconds
  (`historySlotWait`), or until its client goes away, and is then answered `503` with
  `Retry-After: 2`. Requests answered from the query cache wait like the others. One client, as
  the login limiters count it, has one of the slots at most (`maxHistoryPerClient`): it keeps a
  slot for as long as it does not take its answer, and with both it had everybody else answered
  `503`. Its requests wait for its own slot first, and hold none of the shared ones meanwhile
  (`historyLimiter`). Behind a trusted proxy the clients are those of `X-Forwarded-For`; clients
  that cannot be told apart, there without that header or on a Unix socket, are not limited one by
  one (`historyClientOf`, `TestHistorySlotsBoundConcurrentQueries`). The dashboard
  keeps one history request in flight at a time and sends a refused one again after
  `Retry-After` (see [Frontend](10-frontend.md#history-and-rendering)).
- The response is streamed: the samples are encoded one at a time and sent in pieces of about
  1 MiB (`writeHistoryJSON`), never built whole, because the JSON of a long window at full width
  is tens of megabytes, more than its decoded samples. The bytes are the ones `writeJSON` would
  send for the whole payload.
- A client must take the response within the server's `WriteTimeout`, 60 seconds from when its
  request was read, or the connection is cut. That is on purpose: the timeout is what frees one
  of the slots from a client that stopped reading, and a rolling deadline would let a slow
  reader hold it for as long as it liked.
- Returns `{ samples, tier, resolution, source_resolution, downsampled, requested_from, requested_to,
  actual_from, actual_to, complete, exact_complete, valid_aggregations }`. When `sections` is supplied, the same compatible envelope
  also includes the canonical ordered `sections` list, and each sample's Data/Min/Max tree
  contains only its timestamp plus those sections. Omitting the parameter preserves the full
  response for existing clients. A window the store holds nothing of answers `"samples": []`,
  never `null`.

  Each item in `samples` contains `ts`, `dur`, `data`, optional trusted `min`/`max`, and
  query-only presentation metadata: `bucket_start`, `bucket_end`, `sample_count`, and
  `coverage`. `sample_count` is the exact number of immediate records from the selected source
  tier that contributed to that output bucket (not an inferred raw-observation count).
  `coverage` is their summed observed duration divided by the bucket width, clamped to `[0,1]`.
  Source timestamps mark interval **ends**. History includes overlapping source intervals
  even when their endpoints fall after `to`. When downsampling, boundary-crossing intervals
  contribute proportionally to each overlapping output bucket; sums and weights are scaled
  together. A source record can therefore contribute to two buckets. Raw interval widths use
  their recorded duration; coarse records use native resolution because their duration is
  contributing weight, not a precise wall-clock span. Coarse boundary allocation and extrema
  remain limited to source resolution; this does not reconstruct missing raw observations.
  The selected source `tier`, its native `source_resolution`, and effective output `resolution`
  remain response-level metadata; section filtering preserves them and all bucket fields.

  The store chooses source quality with a fixed 7,500-record target independent of display
  density, then uses stable epoch-aligned output buckets and returns no more than `points`.
  Denser sources are processed in bounded decode batches, retaining all observations and
  their extrema. A 30-day range is supported even when it exceeds that selection target;
  the target does not cause HTTP 422 or silently truncate history.
  `downsampled` means records were reduced for presentation, including when `tier` is `0`.
  Usually output resolution exceeds native resolution; excess jittered observations can
  also require reduction at the native step, as does clipping an interval ending after `to`.
  Clients must not equate tier `0` with raw output.
  `complete` describes retention selection, tolerating one source interval at the left edge
  and two at the live edge for collection/rollup lag. `actual_from` and `actual_to` describe the
  represented source bounds **clipped to the request**, before presentation downsampling, and
  are omitted when no source interval overlaps it. `exact_complete` requires those bounds to
  reach both requested edges without tolerance. Neither completeness flag guarantees absence
  of interior gaps; inspect timestamps and per-bucket coverage as well. Exact/custom views use
  `exact_complete`; rolling live views tolerate normal lag using `complete`.
  `valid_aggregations` lists the
  envelope fields that are valid across every metric in the response. Trusted policy-reducer
  buckets return `["data","min","max"]`; raw points and legacy rollups return `["data"]`.
  Existing clients must honor this strict list. Compatibility-aware clients may instead use
  `available_aggregations`, which lists operations available for at least some fields/buckets.
  They must then check each sample's `extrema_profile` against the response's `extrema_profiles`
  map: `current: ["*"]`, `legacy`/`mixed`: exact supported scalar JSON paths, `none: []`.
  Unknown or missing profiles in this contract expose no extrema. Section filtering narrows
  these paths and available operations; it preserves bucket profiles and the strict list.
  No client may apply a partial profile to an entire sample or silently substitute Data for
  unavailable Min/Max. See [Storage Engine](05-storage-engine.md#aggregation-semantics) for
  legacy eligibility and field coverage. At `perf`/`debug` log level the chosen tier,
  effective resolution, sample count, and load time are logged.

### `GET /api/config`

Returns UI configuration: `auth_enabled`, `join_metrics`, OS/kernel/arch, hostname,
`show_system_info`, `show_system_details`, `show_version`, theme, aggregation, per-graph bounds
(`cpu_temp`, `disk_temp`, `network` with `mode`/`value`/`auto`-detected limit), split toggles, the
server-side defaults behind the customization menu (`appearance`, `accessibility` including the
`text_size_range`), language config, `ollama_enabled`/`ollama_model`, custom-metric definitions,
and (if shown) version.

`history` contains `collection_interval_ms` and `ranges: [{from,to}, ...]` for nonempty
storage tiers. These are inexpensive interval envelopes derived from in-memory tier headers
(the oldest end timestamp is extended left by that tier's native resolution),
not an index of every available day or proof of gap-free data. Every bound is written with the
server's local UTC offset, including a rollup tier's newest end, which the store computes as a
UTC window boundary. The date picker refreshes them
on opening; no retention scan or new endpoint is involved.

### `GET /api/i18n?lang=`

Returns the translation map for the requested language; junk/traversal language codes are
rejected.

### Error responses

Every error under `/api/` and `/ws` is a JSON object, `{"error":"<message>"}`, with
`Content-Type: application/json`: the handlers' own errors, the auth middleware's `401`, the CSRF
middleware's `403`, `404` for an unknown `/api/` path, `405` for a method a route does not serve,
and a refused WebSocket handshake (`403`
for a foreign Origin, `429` over a connection limit, `400` for a malformed upgrade).
`jsonError` writes them with `json.Marshal` (not `fmt.Sprintf`) to prevent JSON injection.
`/api/current` answers through `writeJSON`, which turns a sample that cannot be encoded (a NaN
or infinity) into a `500` instead of an empty `200`, and logs it; a write that fails is the
client's doing (it went away, or sent a `HEAD` over HTTP/2) and is not logged, since anyone who
reaches the port could add such a line with each request
(`TestWriteJSONLogsNoFailedWrite`). `/api/history` streams its samples
(`writeHistoryJSON`): such a sample is a `500` while nothing has been sent yet, within the first
MiB of the body; after that the response can only be cut short, and the failure is logged.
`/metrics` and the static assets answer errors in plain text.
`TestRuntimeErrorsAreJSON` drives each refusal through the production handler chain.

Every response from the API mux carries `Cache-Control: no-store` (`noStore`): the data is live
and session-bound, so neither a browser nor a proxy should keep it. A handler may set its own
policy instead (the Ollama chat stream sends `no-cache`).

## WebSocket (`/ws`)

[`websocket.go`](../../internal/web/websocket.go):

- Upgrades only same-origin requests (Origin validation; non-browser clients without an Origin
  header are allowed). Cross-origin upgrades are rejected (CSWSH protection), and over HTTPS so
  is an `http://` origin of the same host and port (`sameOrigin`).
- Enforces a **global** connection cap (`max_websocket_conns`, default 100) and a **per-IP** cap
  (`max_websocket_conns_per_ip`, default 5).
- `Server.BroadcastSample(sample)` fans the latest sample out to all non-paused clients. A
  sample that cannot be encoded (a NaN or infinity) reaches no client; that is logged when it
  starts and when samples are sent again, not on every tick.
- A **read pump** accepts JSON control commands: `{"action":"pause"}` and
  `{"action":"resume"}` (the dashboard auto-pauses while you zoom). Incoming messages are read
  with a 4096-byte limit and a 60-second deadline refreshed by pong handlers.
- The **write pump** sends each broadcast with a 10-second write deadline and pings every 50
  seconds; the latest sample sent on connect has the same deadline. A failed write ends the connection and is logged only at `web.logging.level: debug`:
  the client went away or stopped reading, and the error cannot say which (with compression,
  gorilla reports both as a flate stream error).
- Unregister is guarded by `sync.Once` to avoid double-decrementing the connection counters.

## Prometheus (`/metrics`)

[`prometheus.go`](../../internal/web/prometheus.go) renders all metrics in text exposition
format, with all series prefixed `kula_` and per-device labels. Disk series label `device` with
the persistent ID (or `kernel:<name>` when none is available), and `kula_disk_info` reports the
current `kernel_name` and `identity_source` alongside it. Optional bearer-token auth (scheme
name in any case, token constant-time compared). Samples are gathered per metric family and written family by family,
one `# HELP` and `# TYPE` each, since per-container series are produced container by container
(`TestMetricFamiliesAreGrouped`). `escapeLabel` makes label values valid UTF-8, as the format
requires: one invalid byte would fail the whole scrape. See
[Prometheus Exporter](../user/11-prometheus.md) for the metric catalog.

## Ollama proxy (`/api/ollama/*`)

[`ollama.go`](../../internal/web/ollama.go) is an OpenAI-compatible proxy to a **local** Ollama:

- `handleOllamaChat` — streams a chat completion as SSE, running an agentic tool-calling loop
  where the model can call `get_metrics` (≤5 rounds: ≤8 calls in each of the first four, no
  tools in the last), backed by `Collector.FormatForAI()`.
  Every `data:` payload is a JSON string (`writeSSE`), so no character of the model's output can
  end a line. The events, in the order they can come:

  | Event | `data` | When |
  |---|---|---|
  | `model` | the model the chat runs on (`chatModel`: the one asked for if the backend lists it, else the configured one) | first, as the stream opens |
  | `notools` | `""` | at most once: the chat runs without `get_metrics` because the model has no tool support |
  | `thinking` | reasoning text: Ollama's `message.thinking`; OpenAI-compatible `delta.reasoning_content`, else `delta.reasoning` | as it streams; never part of the answer |
  | unnamed (`message`) | answer text | as it streams |
  | `tool_call` | JSON text `{"resource":"cpu","from":"-6h","to":""}`, parsed with `JSON.parse` | once per call, just before it runs |
  | `tool_result` | `ok` when the call gave the model data, `none` for an error or an empty range | once per call, after it ran; "Data used" lists only the calls that got `ok` |
  | `error` | the kind of failure (`chatFailure`): `timeout` (a round took longer than `ollama.timeout`, which bounds it to the last byte of its answer), `unreachable` (no connection to the backend) or `failed` (a status other than 200, an unreadable stream); the detail goes to the log | when the chat fails, after whatever had streamed |
  | `done` | `""` | last, always |

  In a `tool_call` event, `resource` is the model's value only when it is one of the tool's
  resources, else `""`; `from` and `to` are the model's own text without control or format
  characters, at most 64 runes each. Arguments that are not such an object give empty fields.
  Thinking text counts against the 10 MB response cap like answer text.

  A backend answers a chat carrying tools for a model without tool support with `400` and
  "… does not support tools" (`lacksToolSupport`). The round is then sent once more without
  tools, with the system prompt for a chat without them, a `notools` event goes out, and the
  model is remembered on the `ollamaClient` (at most 64 models; the memory starts over when
  full, and forgets a model a later listing no longer has, except the configured one), so its
  next chats send no tools from the start and emit `notools` right after `model`. Any other
  `400` fails the chat as before.

  The system prompt keeps its terse style. Beyond the analysis instructions it states the
  markdown the panel renders, what `get_metrics` covers (or, without tools, that there is no
  history tool), and last, so that the rest stays a reusable prompt prefix, the server time to
  the minute with its zone. `get_metrics` answers CSV led by one comment line, as in
  `# cpu 21:14:03–22:14:03 CET, step 36s` (the step from the query result, or the samples'
  median gap); its timestamps are `15:04:05` when the range lies within one day (the comment
  then names the date, if not today), `01-02 15:04:05` within the current year, and
  `2006-01-02 15:04` otherwise.
- `handleOllamaModels` — lists locally available models.
- `handleOllamaContext` — returns `{"context": "...", "ts": "..."}`: the latest sample formatted
  for the model (`FormatForAI()`, which starts with the sample time, zone and host and names
  the CPU core count), which the dashboard pins as a new session's context, and `ts`, that
  sample's time in RFC 3339 (left out when there is no sample). A chart session sends the
  chart's CSV instead.

All three apply per-IP rate limiting and response-size caps; the chat path additionally caps the
request body, forwards only clamped user and assistant turns, and runs only a model the backend
lists (or the configured one). Every request to the backend goes through `ollamaTransport`,
which connects only to loopback addresses, and follows no redirect. See
[AI Assistant](../user/10-ai-assistant.md) and [Security Model](08-security.md).

Their JSON errors before a stream starts (`aiError`) carry a stable `code` beside the `error`
text, for the dashboard to show in its own language:

| `code` | Status | `error` | Endpoints |
|---|---|---|---|
| `disabled` | 503 | `ollama is not enabled` | all three |
| `rate_limited` | 429 | `rate limit exceeded` | all three (per-IP limiter) |
| `busy` | 429 | `too many AI chats in progress` | chat |
| `bad_request` | 400 | `invalid request body` | chat |
| `backend_unavailable` | 502 | `AI backend unavailable` | models |

Answers of the shared middleware (authentication, CSRF) and the `405` for another method carry
no `code`.

## Templates, SRI & embedding

`server.go` renders the HTML templates at request time, injecting a fresh CSP nonce per request
and `integrity="sha384-..."` SRI attributes computed at startup (`calculateSRIs`,
`sha512.Sum384`). The SPA, fonts, and icons are embedded with `//go:embed static`.

With `web.minify_assets` (default on), [`minify.go`](../../internal/web/minify.go) minifies every
embedded `.css` and `.js` file except the vendored `*.min.*` ones once per process, before SRI
hashes are computed, and `handleStatic` serves the minified bytes (`readStatic`). Both
minifiers are dependency-free and only remove comments and whitespace; they never rename or
rewrite tokens. The JavaScript lexer keeps every line break automatic semicolon insertion could
depend on, and re-lexes its output to require the exact input token stream. That re-check shares
the lexer's regex-or-division decision, so the decision itself must be right: a `/` after a
keyword that precedes an expression (`return`, `typeof`, `default`, …) starts a regular
expression unless the word is a property name (`a.of / 2`), and so does a `/` after the `)` of an
`if`, `for`, `for await`, `while` or `with` head. In CSS, a comment is not whitespace: next to
whitespace it collapses with it, beside a delimiter it is dropped, and between two tokens that
could merge it stays as `/**/`. A hex escape keeps the one whitespace character that ends it. A
file either minifier cannot follow is logged and served unminified. `TestEmbeddedAssetsMinify`
requires every shipped asset to minify, and checks each stylesheet with `cssGapsPreserved`, which
uses no code from the minifier. `TestMinifiedScriptsParseInNode` syntax-checks the output with
node, and `FuzzMinifyJS` / `FuzzMinifyCSS` cover arbitrary input.

Static assets carry a weak `ETag` of the bytes they are served as (`staticETags`, computed at
startup after minification) and `Cache-Control: no-cache`: the browser keeps its copy but
revalidates on every use, so an unchanged binary answers `304 Not Modified` without a body, and
an upgrade is picked up at once even though asset URLs carry no version. The templated pages
(`index.html`, `game.html`) carry a per-request nonce, so they get no `ETag` and are sent with
`Cache-Control: no-store` (`renderTemplate`): neither the browser nor a shared cache may keep a
copy that would serve the same nonce twice (`TestPagesAreNeverStored`). With
`enable_compression`, responses that may be gzipped add `Vary: Accept-Encoding`, also to a request
the middleware does not compress for (`Connection: upgrade`, `Accept: text/event-stream`), as a
static file is gzipped for it too; a 304 or 204 (or
a handler that writes nothing) goes out unencoded, and `.woff2` fonts and the `/api/ollama/` stream
(below any `base_path`) are never gzipped. Compressors come from a `sync.Pool` and are taken only
for a body, since each holds about 1 MB of deflate state, and at most `maxCompressing` (16) answers
have one at a time, `maxCompressingPerClient` (4) of one client: one more goes out as it is. Static files need none. Each is read and
compressed once per process (`servedStatic`, `gzippedStatic`), every request is answered from
those bytes, and `handleStatic` names the encoding itself, which makes the middleware leave the
body alone. Why: [Requests in progress](#requests-in-progress).

Next: [Security Model](08-security.md).
