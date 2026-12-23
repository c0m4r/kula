# Security Model

Security is a core design pillar of Kula, applied in layers: application-level auth and request
hardening, browser-facing headers and integrity, an in-process Landlock sandbox, and a hardened
systemd unit. This page covers the application-level mechanisms; the OS sandbox has its own page
([Landlock Sandbox](09-sandbox.md)).

Most of this lives in [`internal/web/auth.go`](../../internal/web/auth.go) and
[`internal/web/server.go`](../../internal/web/server.go), and is verified both by unit tests and
by the black-box scanner [kula-scan](13-kula-scan.md), which probes a running instance over the
wire.

## Authentication

- **Argon2id** password hashing with configurable cost (defaults: memory 32 MB, time 3, threads
  4 — double the OWASP minimum).
- **Multiple users** supported (`web.auth.users`), each with its own hash/salt.
- **Constant-time comparison** (`crypto/subtle.ConstantTimeCompare`) for both username and
  password-hash verification — resists timing-based username enumeration.
- The `hash-password` command reads the password in **raw terminal mode** with asterisk
  masking, never echoing plaintext.

## Sessions

- **Token-only validation** — sessions are *not* bound to client IP or User-Agent (so they
  survive roaming/proxying); validated purely on expiry/validity.
- **No sessions without auth** — with `web.auth.enabled: false`, `/api/login` answers `404`
  and `ValidateCredentials` accepts nothing, so no session can be minted. Sessions are not
  loaded either, and the empty set saved at shutdown clears `sessions.json`.
- **Bound to the credential** — each session records a fingerprint of the account it was
  issued for (SHA-256 over username and Argon2id hash; the hash is keyed by the salt, so
  the salt itself stays out). A session read from `sessions.json` is dropped on load unless
  that fingerprint matches the config: a removed
  account, a changed password or salt, or a session saved by a version before 0.22.0 (which
  also minted sessions with auth disabled) does not come back.
- **Behind TLS, only sessions issued over it** — each session records whether its cookie was
  issued with `Secure`. With [`web.tls`](#https-webtls) on, `LoadSessions` drops those that were
  not (and those saved before the flag existed), and logs how many, not counting those it
  drops anyway: such a cookie is also sent to `http://`, in the clear, where the HTTPS port's
  redirect answers it. Users signed in before `web.tls` was turned on sign in again
  (`TestLoadSessionsDropsThoseIssuedInTheClearBehindTLS`).
- **SHA-256 token hashing at rest** — plaintext token only on the wire; only its hash is stored
  in `sessions.json` (mode `0600`).
- **Sliding expiration** — a successful request extends the session by `session_timeout`.
- **Absolute lifetime** — a session is rejected and deleted once `now - created_at` exceeds
  `session_max_lifetime` (default 7 days), enforced in `ValidateSession`, `CleanupSessions`
  and on load from disk; the sliding extension is clamped to that deadline. `0` disables it.
- **Live WebSocket re-validation** — auth is enforced at the `/ws` upgrade *and* every 30 s
  for the life of the connection (`wsSessionRecheckInterval`), so an established socket
  cannot outlive its session.
- **Bearer token** accepted in the `Authorization` header wherever the cookie is
  (`authenticatedSessionToken`, cookie first): protected routes, `/ws`, `/api/auth/status`;
  `/api/logout` revokes both. CSRF tokens are checked only for cookie sessions, for the very
  session the cookies authenticate (`cookieSessionToken`).
- **Housekeeping** (`Server.housekeep`) purges expired sessions every 5 minutes.
- **Cookie flags:** `HttpOnly`, `SameSite=Strict`, and `Secure` (conditional on TLS, i.e.
  [`web.tls`](#https-webtls), or trusted `X-Forwarded-Proto: https`). With `allowed_origins`,
  cookies switch to `SameSite=None; Secure`.
- **Cookie name:** `kula_session` over plain HTTP; over HTTPS (`requestIsHTTPS`)
  `__Host-kula_session`, or `__Secure-kula_session` with `base_path`, whose `Path` the first
  does not allow. Cookies ignore scheme and port, so any `http://` page under the host name can
  set a `kula_session`, and one with a longer `Path` is sent first. That shut a user out after a
  login that succeeded, or, with a session of the attacker's, signed them in as somebody else.
  Browsers take the prefixed names from `https://` only, and over HTTPS Kula reads no other
  (`sessionCookies`). A request not known to be over HTTPS may carry either name, as a proxy may
  send `X-Forwarded-Proto` for some paths only. Of several cookies of one name, the first valid
  one counts (`TestSessionCookieAnotherServiceCannotReplace`).
- **Auth without HTTPS** is logged as a `Security Warning` at startup when a listener is bound
  to more than loopback, with neither `web.tls` nor `trust_proxy`
  (`TestPasswordsOverPlainHTTPAreWarnedOf`).

## Rate limiting

- **Login:** 15 attempts per 5 minutes per IP, and 5 per IP+username pair (the per-account
  counter is keyed on the pair, so one attacker cannot lock out an account for everyone).
  An IPv6 client is counted by its /64 (`loginClientKey`): one host routinely has the whole
  /64, and counted per address it had a fresh budget from each, and could fill the IP
  limiter's 16,384-key table (which refuses new addresses when full) with malformed requests
  that never reach the password hash. An address in the NAT64 well-known prefix `64:ff9b::/96`
  counts as the IPv4 address it carries, or every IPv4 client of a translator would share one
  /64.
- **Password hashing:** a process-wide semaphore (`hashSlots`) bounds concurrent Argon2id
  computations to a quarter of `GOMAXPROCS`, between 1 and 4, and to as many as fit in 128 MiB
  of `argon2.memory` (at least one). Every attempt hashes, unknown
  usernames included, so the per-IP limits alone would let many addresses keep hundreds of
  `argon2.memory`-sized hashes in flight. A login that finds no free slot within 2 s gets
  `503` with `Retry-After: 1`, and its attempt is refunded to both login limiters
  (`RateLimiter.Refund`): no password was checked. The slot is released by a deferred call, so
  a hash that panics cannot keep it (`TestLoginReleasesHashSlotOnPanic`).
- **Ollama:** 10 chat requests/IP/minute; 60 metadata requests/IP/minute; at most 4 chats
  streaming at once server-wide (`ollamaMaxChats`), a fifth is answered `429`.

## CSRF protection

- **Origin/Referer validation** on every non-`GET`/`HEAD`/`OPTIONS` request (`ValidateOrigin`,
  when `origin_validation` is on). Empty Origin headers are rejected (since 0.9.1). Listed
  `allowed_origins` also pass.
- **The scheme counts over HTTPS** (`sameOrigin`): on Kula's own TLS listener, or with a trusted
  `X-Forwarded-Proto: https`, an `Origin` or `Referer` is the request's own only with the
  `https` scheme. A page from `http://` on the same host and port is another origin, one that
  anybody on the network path can serve in Kula's place, so its state-changing request gets
  `403 invalid origin` and its WebSocket upgrade a `403`. Over plain HTTP the scheme is not
  compared: a proxy Kula was not told to trust may speak HTTPS to the browser, whose `Origin`
  then says `https` (`TestSameOrigin`, `TestOriginOverHTTPSMustBeHTTPS`).
- **Synchronizer token** pattern — a CSRF token delivered to the client and required in the
  `X-CSRF-Token` header on state-changing authenticated requests, validated constant-time.

## CORS

`corsMiddleware` never reflects an arbitrary Origin and never emits `Access-Control-Allow-Origin:
*` together with credentials. It sends `Vary: Origin`, and only echoes origins explicitly listed
in `web.security.allowed_origins`.

## DNS rebinding

With auth disabled, a page on another site can point its own domain at the address Kula
listens on. The browser then treats Kula as that site, so the page's script can read the
dashboard, the API and `/ws`, and the Origin check passes as well (Origin and `Host` name the
same site). The request still carries the attacker's name in `Host`. `hostCheckMiddleware`
([`host_check.go`](../../internal/web/host_check.go)) therefore answers, while auth is
disabled on a TCP listener, only names a public DNS server cannot answer for: IP addresses,
`localhost`, single-label names,
`.local`/`.lan`/`.home`/`.corp`/`.localdomain`/`.internal`/`.test`/`.home.arpa` names, the
machine's hostname (`os.Hostname`) and `global.hostname`, each matched exactly, the hosts of
`http`/`https` `allowed_origins` (an app or extension origin names no server), and
`web.security.allowed_hosts` (normalized at load; `"*"` disables the check). Anything else gets
a JSON `403`, logged once per name for up to 64 names. It wraps every route inside the base
path except `/health`, `/status` and a `/metrics` that asks for a bearer token (a rebinding page
cannot supply it). With auth enabled the page has no session cookie to send, so only a
`/metrics` without a token, the one route with data and no credential of its own, is checked. A
Unix socket has no browser connecting directly and is never checked.

The check assumes the resolver is not the attacker's. A local resolver answers the local-only
and single-label names, so one an attacker runs (a hostile Wi-Fi network's DHCP-provided DNS)
can rebind those too; the protection there is auth, not the `Host` check.

## HTTPS (`web.tls`)

Kula's own HTTPS listener ([`tls.go`](../../internal/web/tls.go); the plumbing is in
[Web Server & API](07-web-server-api.md#https-webtls)) has a fixed protocol:

- **TLS 1.3 only** (`MinVersion: tls.VersionTLS13`). Each TLS 1.3 suite is an AEAD
  (AES-128-GCM, AES-256-GCM, ChaCha20-Poly1305, chosen by Go) and each key exchange ephemeral,
  and the version has no renegotiation and no compression; Go's server implements no 0-RTT
  early data. There is no CBC, RC4, 3DES or static RSA to switch off.
- **Key exchanges** (`tlsKeyExchanges`): the hybrids X25519MLKEM768, SecP256r1MLKEM768 and
  SecP384r1MLKEM1024, ML-KEM-1024 alone (MLKEM1024, which CNSA 2.0 names and Go's defaults
  leave out), then X25519, P-256 and P-384 for clients without any of them. Go's server agrees
  a post-quantum one whenever the client supports one, with a HelloRetryRequest when the client
  sent no key share for it: a round trip spent against traffic recorded now and decrypted
  later. Of the post-quantum ones it takes one the client sent a key share for, and a hybrid
  before ML-KEM-1024 alone, so a client gets ML-KEM-1024 without a curve beside it only when it
  has no hybrid or sent its key share for that one. Naming the set in `CurvePreferences` pins
  it against Go's defaults, and against `GODEBUG`: `tlsmlkem=0` and `tlssecpmlkem=0` in Kula's
  environment take the hybrids out of Go's default set only
  (`TestTLSKeyExchangesDoNotFollowGODEBUG`).
- **ALPN** `h2` and `http/1.1`; HTTP/2 at most 16 concurrent streams per connection
  ([why](#connections-and-timeouts)).

None of this is configurable. The clients the dashboard and `/metrics` serve (browsers,
Prometheus, curl) have spoken TLS 1.3 for years, so a setting for versions, suites or key
exchanges could only weaken it. A client that needs TLS 1.2 gets a reverse proxy, which has such
settings.

- **Fail closed.** `validateWebTLS` refuses at config load a `cert` without its `key` or a
  `key` without its `cert` (with neither, Kula makes its own), a relative path (the sandbox
  grants by path, and a service's working directory is not the config's), or `web.unix_socket`.
  `Start` loads the pair, or makes its own, before it opens a listener and returns its error,
  which stops Kula; no path leads from `web.tls.enabled` to a plaintext listener
  (`TestTLSStartFailsClosed` and `TestSelfSignedStartFailsClosed` check that the port stays
  closed).
- **Weak certificates refused** (`weakChain`): an RSA key under 2048 bits, an ECDSA key on a curve
  TLS 1.3 does not sign with (anything but P-256, P-384, P-521), or an MD2, MD5 or SHA-1
  signature, on the server's certificate or an intermediate. A self-signed root sent along is
  skipped: clients verify against their own copy. Every chain kula-scan's `TLS-003` calls weak
  is among these, so Kula never presents one its own scanner fails. A sound chain that not
  every browser accepts is presented with a warning in the log, at startup and at a reload
  (`browserRefusal`): a P-521 or Ed25519 key on the server's certificate, which Chrome ends as
  `ERR_SSL_VERSION_OR_CIPHER_MISMATCH` (Firefox takes P-521), an Ed25519 signature below
  the root, or a post-quantum ML-DSA key or signature, which Chrome accepts and Firefox does
  not. So is one that clients refuse in the use it is for (`useRefusals`): without a host in
  `subjectAltName`, not for a server, with a key that may not sign, with must-staple, or a CA's,
  and one whose issuer is not in the chain (`issuerMissing`). `certStore.warnings` has the lines
  for all of it, with one for a key file that every user of the host can read. `TLS-003` warns of
  the same, but for the issuer, which `TLS-004` finds missing by verifying the chain, and the file,
  which it cannot see. ML-DSA is read through `mldsaKey` and `mldsaSignature`
  (`mldsa.go`). A path that is not a regular file (opened without blocking, so a FIFO cannot
  hang the start) and a file over 1 MiB (`maxPEMFile`) are refused before parsing. A reload
  applies the same checks and keeps the old certificate.
- **Dates are not enforced.** A certificate outside its validity dates is presented, with a
  `Security Warning` at startup or a `Warning` at reload, and another `Security Warning` when its
  end comes near or passes while Kula runs: refusing it would let a clock that is
  wrong at boot take the dashboard down, and clients refuse such a certificate anyway. Kula's
  own certificate is kept too when it is not valid yet at a start, for the same wrong clock,
  and replaced when the clock is set back while Kula runs
  ([Web Server & API](07-web-server-api.md#https-webtls)).
- **Handshake errors at debug only.** Anyone who reaches the port can fail a handshake, and every
  scanner that offers TLS 1.2 does (as does plain HTTP with `redirect_http: false`); anyone can
  agree on HTTP/2 and then not speak it. So `serverErrorLog` drops the
  `http: TLS handshake error` and `http2: server: error reading preface` lines unless
  `web.logging.level` is `debug`; every other server error is logged as before. For the same
  reason `writeJSON` does not log a write that failed: a `HEAD` over HTTP/2 fails one with
  every JSON answer past 4 KiB.
- **Scheme-dependent behavior follows `r.TLS`** (`requestIsHTTPS`), as for a trusted
  `X-Forwarded-Proto: https`: the cookie's `Secure` flag and name, and the `https` an `Origin`
  must have ([CSRF](#csrf-protection)). With `allowed_origins`, the startup warning that cross-origin
  cookies need HTTPS is not logged when `web.tls` is on.
- **HSTS only when asked** (`web.tls.hsts`, default off; `sendsHSTS`). A browser that trusts
  the certificate and gets `Strict-Transport-Security: max-age=31536000; includeSubDomains`
  refuses plain HTTP for the whole host name, on every port and for its subdomains, for a year,
  and keeps doing so after `web.tls` is turned off. That reaches services Kula knows nothing
  of, so it is the operator's choice, logged as a `Security Note` when on. Behind a trusted
  proxy without `web.tls`, the header still follows `X-Forwarded-Proto: https`
  (`TestHSTSIsSentOnlyWhenAsked`).

### Plain HTTP on the HTTPS port

With `web.tls.redirect_http` (the default), a plain request on the HTTPS port reaches a server
of its own ([plumbing](07-web-server-api.md#plain-http-on-the-https-port)) whose one handler,
`redirectToHTTPS`, answers a redirect to the same URL over `https://` or a `400`. Nothing of
Kula's is answered in the clear either way: that server has no route, session, page or header
of the dashboard's, and the redirect has no body.

- **What is redirected:** a `GET` or `HEAD` without an `Authorization` header, whose target is
  a path and whose `Host` holds host-name characters only. The `Location` is the request's own
  `Host` and path, so it sends a client nowhere but to the name it asked for, over HTTPS: a
  `Host` like `evil.example/x` or `user@evil.example`, or CR/LF, cannot pass `redirectableHost`,
  and a path like `//evil.example/x` stays a path after `https://<Host>`. Someone who sets their
  own `Host` only redirects themselves.
- **What is refused (`400`):** any `Authorization` header and every other method. A program
  sends those: one that sends a token, a password or a body to `http://` must fail and be
  fixed, not be redirected and send it in the clear again at every request. Also refused: a
  request without `Host`, or with an absolute URL in its request line, as sent to a proxy.
- **A cookie is redirected:** a session cookie set over HTTPS carries `Secure`, which browsers
  never send to `http://`, so one that arrives in the clear is from before `web.tls` was on, and
  has crossed the network already whatever the answer. Its session is gone: the restart that
  turned `web.tls` on dropped it ([Sessions](#sessions)), so the cookie is worth nothing to
  whoever read it.
- **Temporary (`307`), not permanent:** a `301` or `308` is kept by browsers, and would point at
  HTTPS after `web.tls` is turned off. HSTS is the lasting instruction, sent over HTTPS only (as
  browsers ignore it otherwise) and only with `web.tls.hsts`; a browser that stored it does not
  find plain HTTP back after `web.tls` is turned off.
- **The limit of any answer:** the first request has crossed the network in the clear, and a
  machine in the middle can answer it in Kula's place (SSL stripping). The redirect does not
  prevent that; HSTS from a trusted certificate, or a client that starts with `https://`, does.
- **Bounded:** a connection that sends no byte for 10 s is closed, and the redirect server
  allows 5 s and 8 KiB of headers per request, one request per connection; the first byte is
  read on a goroutine of the connection's own, so silent connections do not hold up the
  listener. Its parse errors are not logged: the port is open to anyone's noise.

`redirect_http: false` removes the server and the split. A plain request then fails the TLS
handshake: `net/http` answers it with its own `400` when it starts with `GET /`, `HEAD `,
`POST `, `PUT /` or `OPTIO`, and closes any other unanswered; a silent connection is closed at
the 30 s handshake timeout. Nothing is served in the clear either way.

### Self-signed certificate

With neither `cert` nor `key`, Kula makes a certificate
([`selfsigned.go`](../../internal/web/selfsigned.go)) and keeps it in
`<storage.directory>/tls/`. It encrypts and proves nothing by itself: no browser trusts it.

- **Not a CA.** Basic constraints say CA:false, the key usage is digital signature only and the
  extended key usage server auth only. A device that is told to trust the certificate (imported
  into its store) trusts this one server: the key, readable by Kula's user, cannot sign a
  certificate for another site that device would accept, as it could if it were a trusted root.
- **Stable, because its fingerprint is the only check.** The user's one defence against a
  machine in the middle is comparing the fingerprint the browser shows with the one Kula logs
  (`Security Note` at every start, and after a renewal). A certificate that changed often would
  train users to accept warnings unread, so it is kept, and replaced only when there is none,
  when the one kept cannot be loaded, 30 days before it ends, or when it names more than its two
  names (one made by an earlier build, which named the host). Nothing about the host or the
  configuration counts. Every new one is logged with its fingerprint, and one made at a start
  with its reason.
- **Says nothing of the host.** Anyone who reaches the port reads the certificate before any
  login, so a host name or address in it would tell a scanner what the machine is called and
  where else it can be reached. It names `kula.local` and `localhost` (subject
  `CN=kula.local, O=Kula self-signed`), the same on every host; nothing of the configuration,
  the host or a client (no `Host`, no SNI) goes into it. Browsers therefore also warn that it
  does not name the address typed; the fingerprint check is the same. A client that verifies
  it asks for `kula.local` or reaches Kula as `localhost`, and the `Host` check answers
  `kula.local`, a `.local` name, with auth off too
  (`TestSelfSignedCertificateSaysNothingOfTheHost`).
- **Kept like the other secrets in storage:** the directory `tls/` `0700`, the key `0600`, each
  file written to a new one and renamed into place. The key is ECDSA P-384, signed with
  SHA-384: the curve CNSA asks for where post-quantum signatures are not yet available, and one
  every TLS 1.3 client verifies. 730 days of validity stay within the 825 days Apple's platforms
  allow a certificate their user chose to trust.
- **HSTS does not stick to it:** browsers ignore `Strict-Transport-Security` over a certificate
  they do not trust, so every `http://` link takes the redirect, in the clear, `web.tls.hsts`
  or not.

## Web security headers

When `web.security.headers` is on (default), responses carry:

- `X-Content-Type-Options: nosniff`
- `X-Frame-Options: DENY` (when `frame_protection`)
- `Content-Security-Policy` with a **fresh random nonce per request**:
  `default-src 'self'; script-src 'self' 'nonce-<rand>'; style-src 'self'; object-src 'none';
  base-uri 'self'; form-action 'self';`
  plus `frame-ancestors 'none'` when `frame_protection`, and on the game page alone
  `connect-src 'self' <origin>` when `game_score_url` is configured (`handleGame` replaces the
  policy; `contentSecurityPolicy` builds both). `base-uri` and `form-action` do not fall back to
  `default-src`: an injected `<base>` could otherwise move the nonce'd scripts' relative URLs
  to another origin, and the `web.base_path` `<base>` is same-origin. Styles come only from the
  served stylesheets: no inline `style` attribute, `<style>` element or
  `setAttribute('style', …)` works, so the frontend sets styles through the CSSOM
  (`element.style.x = …`), which the policy allows. The Chromium fixtures
  (`watchCSPViolations` in `chromium_test_helper.mjs`) fail on any violation.
- `Referrer-Policy: strict-origin-when-cross-origin`
- `Permissions-Policy: geolocation=(), microphone=(), camera=()`
- `Strict-Transport-Security: max-age=31536000; includeSubDomains` (HSTS): with
  [`web.tls`](#https-webtls), over its listener when `web.tls.hsts` is on; without it, when the
  request came with a trusted `X-Forwarded-Proto: https` (since 0.15.0)

The templated pages are sent with `Cache-Control: no-store` whether `headers` is on or not: each
carries its response's nonce, which no browser or shared cache copy may serve again.

## Subresource Integrity (SRI)

Every script a page loads carries an `integrity="sha384-..."` hash computed at startup
(`calculateSRIs`, `sha512.Sum384`) and injected into the templated HTML, so a tampered asset
won't execute. The hashes cover the bytes actually served — the minified form when
`web.minify_assets` is on.

A browser checks a hash only where the page names the script. Classic scripts and the entry
module carry it on their `<script>` tag; a module that is imported, directly or through another
module, is checked only through a `<link rel="modulepreload" integrity=...>` in the page head,
and without one it is fetched and run unchecked. A preload fills the module map that imports
and entry scripts then take the module from, so every preload needs the hash too.
`TestPagesLoadEveryScriptWithIntegrity` renders every page template, walks the import graph
from its entry modules, and fails on any script, preload or imported module without the hash
of its served bytes.

## WebSocket security

- Origin validation on upgrade (CSWSH protection), with the scheme over HTTPS as for
  [CSRF](#csrf-protection); non-browser clients without an Origin header are permitted.
- Global (default 100) and per-IP (default 5) connection limits.
- 4096-byte read limit on incoming messages; 60s read deadline with pong refresh.
- `sync.Once` unregister to prevent double-counting.

## Input validation & limits

- Error responses use `json.Marshal` (not `fmt.Sprintf`) → no JSON injection.
- Body size caps: login body 4096 bytes; Ollama chat 32 KB.
- History caps: ≤5000 output points and ≤31 days for every requested interval; at most two
  history queries at once, one of them one client's, each further request waiting up to 10 s for
  a slot before a `503` with `Retry-After: 2`; the response is streamed rather than built whole; the query cache holds
  at most 2000 samples across its entries. Peak memory under a flood of long-window requests no
  longer grows with the number in flight.
- The storage directory comes only from the operator (the config file or `KULA_DIRECTORY`) and
  is made absolute once at startup (`filepath.Abs`) so the store and the Landlock rules name the
  same directory. Kula builds every file name inside it itself (`tier_N.dat`, `sessions.json`,
  `backup/…`, `tls/cert.pem`); no request parameter reaches a filesystem path.
- Static handler resists byte-level path-traversal payloads (encoded, dot-dot, backslash) and
  serves no directory listings.

## Ollama / AI hardening

- **SSRF prevention:** the Ollama URL is validated at config load to name a loopback host
  (`localhost`, `127.0.0.1`, `::1`), and checked again on every connection: the proxy's
  dialer (`ollamaTransport`, `dialLoopbackOnly`) refuses any address a name resolves to that
  is not loopback, so neither the resolver nor a rebinding can send the chat, metrics
  included, to another host. No HTTP proxy is used and redirects are not followed.
- **What the client sends to the model** (`handleOllamaChat`, `chatHistory`): the request body
  is capped at 32 KB. Of the conversation history only `user` and `assistant` turns are kept,
  as text: a `system` or `tool` turn, tool calls and tool-call IDs are dropped, since the
  server alone writes those. The newest 20 turns are kept; the prompt and each user turn are
  clamped to 2000 runes, each assistant turn to 8000. The session context (metrics snapshot
  or chart CSV), which goes into the system prompt, is clamped to 16,000 runes, and `lang`
  reaches it only as a language tag (`en`, `pt-BR`). Null bytes are stripped and whitespace
  trimmed throughout. Beyond the client's part, the model sees only what the server writes:
  its fixed system prompt, the latest sample when the client sends no context, and tool
  results.
- **Load:** 10 chat requests per address per minute, and at most 4 chats streaming at once
  server-wide (`ollamaMaxChats`); one more is answered `429` (see [Rate limiting](#rate-limiting)).
  A chat counts from when its request has been read, so clients sending their bodies slowly
  cannot hold the slots.
- **Model restriction:** a chat runs on the configured model or on one the backend lists in
  its latest `/api/ollama/models` listing (fetched on demand if none has been); any other name
  falls back to the configured model. Names must also match `^[A-Za-z0-9._:/-]{1,200}$`.
- **Backend errors:** a failed model listing answers `502 AI backend unavailable` and a failed
  chat streams an `error` event that carries one of three fixed words for the kind of failure
  (`timeout`, `unreachable`, `failed`); the detail (the backend's address, its answer) is
  logged, `%q`-escaped, the model-list failure once until its reason changes.
- **SSE framing:** every `data:` payload of the chat stream is a JSON string, so a CR or LF
  in the model's output or a backend error cannot end a line and pose as an event.
- **Response cap:** 10 MB; **tool loop cap:** 5 rounds. Each of the first four runs at most
  8 tool calls (one per `get_metrics` resource; further calls in a round are dropped), and
  the last offers no tools, so the model answers with what it fetched.
- **The dashboard's side** (`ai-stream.js`): the panel keeps at most 32 KiB of an answer
  (`AI_MAX_ANSWER`); past it the answer is cut with a notice and the stream closed. It repaints
  the answer at most once per animation frame, and after each repaint waits three times as long
  as it took, so an answer streamed in tiny chunks cannot stall the tab. Its requests hold no
  more than the server keeps (`chatRequestBody`, limits checked against the server's
  constants by `TestAIStreamFrontend`): each turn and the context clamped, and the oldest
  turns left out while the body is over 32 KB, so a long conversation is not refused.

## Prometheus security

Optional bearer token on `/metrics`, constant-time compared.

## Config & filesystem security

- `KULA_POSTGRES_PASSWORD` is single-quoted and escaped (backslashes and single quotes) to
  prevent libpq connection-string injection (since 0.16.0).
- The storage directory is created `0750`, and every file Kula creates in it `0600`: tiers,
  seek indexes, `sessions.json`, a migration's copy and backups (their directories `0750`), and
  the key of `web.tls`'s self-signed certificate, in its own directory `tls/` (`0700`). The
  exceptions are the custom-metrics socket `kula.sock`, `0660` so that clients in Kula's group
  can write to it, and that certificate itself, which is public, `0644` less the umask. Kula
  never changes the mode of a directory or file that already exists: a storage directory
  created before 0.8.3 stays `0755`, and tier files created before 0.4.0 stay `0644`, until
  changed by hand.
- Tier files, their seek-index sidecars and a migration's temporary copy are opened with
  `O_NOFOLLOW` and must be regular files (`openRegular`): a symbolic link or FIFO planted in
  place of one is refused, never followed or waited on. The storage directory itself may be a
  link. The terminal UI (often run as root) and `kula inspect` open tiers the same way, so a
  FIFO no longer blocks them before they draw anything. Backup files are created with
  `O_EXCL|O_NOFOLLOW` in the run directory each backup makes afresh. `sessions.json` is written
  to a new `0600` file beside it and renamed over it, so a link planted there is replaced, never
  written through, and is read only as a regular file (`TestSessionsFileIsKulasOwn`).
- An explicit `-config` that does not exist is seeded from the packaged example (created
  exclusively, never through a link left at the path); one that cannot be created or read stops
  startup instead of falling back to built-in defaults, which would serve with auth off.
- Packages and the guided installer install `/etc/kula` as `root:kula 0750` and seed
  `config.yaml` as `root:kula 0640` (the snap: `0600` root), and set those modes again on
  upgrade: the secrets in it reach root and the `kula` group only, and the daemon cannot rewrite
  its own config. OpenRC and the packages keep `/var/lib/kula` at `0750`.
- That group is also what a client of `kula.sock`, or a proxy on a `web.unix_socket` in
  `/run/kula` (`0750` too), needs, so each of them can read the config and a TLS key in
  `/etc/kula/tls`. No group opens the sockets alone; the user pages of
  [custom metrics](../user/09-custom-metrics.md#2-send-data-to-the-socket) and the
  [reverse proxy](../user/13-reverse-proxy.md#unix-socket-listener) warn of it.

## Connections and timeouts

An open connection costs about 20 KB over plain HTTP and 40 KB over HTTPS before it has sent
anything, and the timeouts below end it only after seconds. So Kula also limits how many are
open, in all and per client ([plumbing](07-web-server-api.md#connection-limit)): without that, one
machine that only connected had it killed at the unit's `MemoryMax`, with no login
(`TestIdleConnectionsAreLimited`, `TestConnLimiterCountsAllClients`). The limit does not keep
Kula reachable for new clients under a flood from nine addresses or more, which together fill
the limit in all. The unit's `LimitNOFILE` is a backstop behind it.

The limit counts connections, so what each can hold is limited as well: 32 KB of headers, which are
up to 440 KB in memory where they are many small ones, and over HTTP/2 frames of 16 KB and 64 KB of unread body. With Go's defaults of 1 MB, about a thousand
connections with requests that never ended were enough
(`TestConnectionHoldsLittleOfARequest`).

Over HTTP/2 a connection carries several requests at once, and a client can leave every answer
unread: each then waits up to `WriteTimeout`. One address that did so with 14 connections had
Kula killed, without a login, as the dashboard's files are served before it. So the requests in
progress are limited like the connections, per client and in all, and one too many is ended
without an answer; a request counts until the client has taken its answer; static files are
answered from one copy each, compressed once; at most 16 answers have a compressor at a time, 4 of one client; and
a connection carries 16 requests at once, not 100
([plumbing](07-web-server-api.md#requests-in-progress), `TestAnswersNobodyTakesAreLimited`).

`ReadTimeout 30s`, `WriteTimeout 60s` and `IdleTimeout 120s` mitigate slowloris. Over HTTP/2
`WriteTimeout` ends a request only while the connection takes what is written, so one that takes no
byte for 30 s (`http2WriteStall`) is closed. With `web.tls`, a TLS handshake
must finish within the shorter of `ReadTimeout` and `WriteTimeout`, 30 s. With
`web.tls.redirect_http`, a connection must send its first byte within 10 s, and the redirect
server allows 5 s to read and write a request and 8 KiB of headers. The rightmost
(most-trusted) `X-Forwarded-For` address of the header's last line is used when `trust_proxy` is
set; an entry that is not an address counts as the proxy's own, so made-up values share one
limiter key.

## Governance & process

- [`SECURITY.md`](../../SECURITY.md) — private vulnerability reporting policy.
- [`.github/CODE_OF_CONDUCT.md`](../../.github/CODE_OF_CONDUCT.md),
  [`.github/CONTRIBUTING.md`](../../.github/CONTRIBUTING.md).
- CI runs Semgrep ([`.github/workflows/semgrep.yml`](../../.github/workflows/semgrep.yml)) and
  `govulncheck` (via `check.sh`).
- [zizmor](https://docs.zizmor.sh/)
  ([`.github/workflows/zizmor.yml`](../../.github/workflows/zizmor.yml)) audits the workflows
  themselves and fails when one leaves its token's permissions at the default, lets checkout
  persist credentials, expands untrusted input into a script, or uses an action that is not an
  `actions/*` one pinned to a full commit SHA. Its scan step is the only one in the workflows
  that is handed the `GITHUB_TOKEN` — the read-only `contents: read` one — because the audits
  that check the pinned actions against the GitHub API (impostor commits, known-vulnerable
  versions, a version comment that does not match its SHA) need an authenticated client.
  `addons/ci-local.sh` has no token and runs the offline audits only.

## Test coverage

Security-critical paths have dedicated tests:

- `auth_test.go` — hashing determinism, salt generation, credential validation, session
  lifecycle/hashing/legacy-loading, sessions from before `web.tls` dropped, client-IP
  extraction, Origin validation, CSRF middleware.
- `server_test.go` — template/nonce/CSP injection prevention, SRI verification.
- `runtime_security_test.go` — in-process runtime probes (raw-socket traversal, etc.).
- `websocket_test.go` — connection limits.
- `ollama_test.go` — model validation, prompt sanitization, rate limiting, tool execution.
- `prometheus_test.go` — bearer auth, label escaping.
- `tls_test.go` — the HTTPS listener: TLS 1.3 only, the post-quantum key exchanges, also
  under `GODEBUG`, HTTP/2 with a `Secure` cookie, HSTS only with `web.tls.hsts`, an `http://`
  origin refused over HTTPS, WebSocket over `wss`, nothing served in the clear on any listener
  (redirected or refused), a start that fails closed, renewal and half-replaced pairs, the
  warnings before and after a certificate's end, weak
  chains, an ML-DSA certificate, handshake-error logging.
- `redirect_test.go` — plain HTTP on the HTTPS port: which requests are redirected and which
  refused, no body or header of Kula's in either answer, `Host` values that cannot go into a
  `Location`, silent connections that do not hold up the listener, no redirect server without
  the setting.
- `selfsigned_test.go` — the self-signed certificate: not a CA, P-384, its two names and nothing
  of the host, file modes, the fingerprint logged, kept across starts and replaced only when it
  must be, renewed while running, a start that fails closed.
- `sandbox_test.go` — writes, exec, TCP, Unix sockets, UDP (DNS only when a target needs it),
  signals and abstract sockets outside the allowed set fail; `serve_sandbox_test.go` (cmd/kula)
  runs every collector and listener under the real sandbox.
- `host_check_test.go` — DNS rebinding: refused and answered `Host` names, when the check
  applies, bounded logging.
- `config_test.go` — YAML parsing, env overrides, tier validation, `allowed_origins` and
  `allowed_hosts` normalization, the `web.tls` refusals.

Plus the **[kula-scan](13-kula-scan.md)** scanner, which verifies these defenses over the wire
against a *running* instance; its integration test runs it against the real `kula serve` in
several postures, so a change that weakens a safeguard fails `go test`
([Testing](12-testing.md#black-box-scanning-kula-scan)). A new safeguard, route or limit needs
its scanner check there too.

Next: [Landlock Sandbox](09-sandbox.md).
