# Kula 0.23.0 — Review of HTTPS

| | |
|---|---|
| **Commit** | `5acacee` (`main`) |
| **Date** | 2026-12-22 |
| **Reviewer** | Claude Opus 5.6 |
| **Scope** | The HTTPS listener (`web.tls`) and what belongs to it: certificates, the redirect, HSTS, the session cookie, the sandbox, `kula-scan`'s TLS checks, `kula-cert.sh` and the guide |
| **Status** | ✅ **Fixed**: all findings. What a fix cannot reach is under **Remains** in §3.2, §3.3, §3.4 and §3.8 |

## 1. Verdict

**The encrypted connection is state of the art.** Kula accepts TLS 1.3 only, uses a post-quantum key
exchange with every client that has one, refuses weak certificates and never falls back to plain
HTTP. It covers the strictest public profile (Mozilla's "Modern") and adds three key exchanges.

**The gaps were around the connection**, and are closed (§3): Kula did not report a certificate that
had expired or that browsers refuse, floods got it killed, and another service on the same host name
could lock users out.

**Worth adding next:** client certificates, as an option (§4).

## 2. What was checked

Tried with OpenSSL 4.1.1, curl, Chromium 159, Firefox 162 and `kula-scan`, on Go 1.27.5.

| Checked | Result |
|---|---|
| Versions | TLS 1.0, 1.1 and 1.2 refused with the `protocol_version` alert; 1.3 works |
| Ciphers | AES-128-GCM, AES-256-GCM and ChaCha20-Poly1305; AES-128-CCM refused |
| Key exchange | The seven documented ones work, six others are refused; post-quantum is preferred |
| Resumed sessions | A new key exchange each time, no 0-RTT, no ticket outlives the process |
| Plain HTTP on the port | A redirect, or 400 when the request carries credentials |
| HSTS | Sent only with `hsts: true` |
| Key types | Browsers open or refuse ML-DSA, P-521 and Ed25519 exactly as Kula's log says |
| Self-signed certificate | As documented; it names nothing of the host |
| Handshake flood | 4,200 handshakes a second on two CPUs, 90 ms at most for others, no sample lost: no limiter needed |
| Confinement | Works under Landlock and the packaged systemd unit |
| `kula-scan` | All eight TLS checks pass on a CA-signed instance |
| Existing tests | The 87 that concern TLS pass with `-race` |

## 3. Findings

All are ✅ **Fixed**.

| | Finding | Severity |
|---|---|---|
| §3.1 | A certificate expires without a word | Medium |
| §3.2 | Certificates that browsers refuse are served without a word | Medium |
| §3.3 | Idle connections get Kula killed, over plain HTTP too | Medium |
| §3.4 | Another service on the host name can lock users out | Low |
| §3.5 | Passwords over plain HTTP, and the log is silent | Low |
| §3.6 | `kula-scan` warns of every healthy short-lived certificate | Low |
| §3.7 | Two gaps in the guide | — |
| §3.8 | One client that reads no answers gets Kula killed, over HTTP/2 | Medium |

### 3.1 A certificate expires without a word

Kula looked at the dates only at a start and when the files changed. A certificate that ended in
between made every client refuse the connection, with nothing in the log or `/metrics`. Public
certificates are getting shorter: 100 days at most from March 2027, and 45 from Let's Encrypt in
February 2028.

✅ **Fixed.** Every five minutes Kula looks at the files, then at the dates. It logs a `Security
Warning` when a fifth of the lifetime is left (at most 14 days) and another at the end, once each.
`/metrics` has the date as `kula_tls_certificate_expiry_timestamp_seconds`.

### 3.2 Certificates that browsers refuse are served without a word

Kula served each of these and logged nothing. `kula-cert.sh check` found one of the eight,
`kula-scan` four:

| Certificate | Refused by |
|---|---|
| Intermediate missing (`cert.pem` instead of `fullchain.pem`) | curl, Chromium, Firefox |
| Wrong intermediate | curl, Chromium, Firefox |
| No host name in `subjectAltName` | curl, Chromium, Firefox |
| Issued for clients, not servers | curl, Chromium, Firefox |
| RSA key not allowed to sign (`keyUsage`) | Chromium |
| Demands OCSP stapling (must-staple) | Firefox |
| Is itself a CA certificate | Firefox |
| Key file readable by every user of the host | nobody |

**The CA certificate is a security problem too.** The usual `openssl req -x509` one-liner makes one,
and a device that trusts it also trusts any site signed with the key on the Kula host.

✅ **Fixed.** Kula's log and `kula-cert.sh check` warn of all eight and stay silent on sound
certificates. `TLS-003` warns of those a scanner can see, and `TLS-004` finds a missing or wrong
intermediate.

**Remains:** a missing intermediate looks the same as a certificate that a private root issued
directly, unless the certificate says where its issuer is found.

### 3.3 Idle connections get Kula killed, over plain HTTP too

Nothing limited the connections Kula holds. 26,298 idle ones over HTTPS, or 44,697 over plain HTTP,
ended the packaged service (1 GB of memory allowed) within 16 s. It takes one machine and no login,
and it can be repeated; each time costs about 6 s of samples and signs everybody out.

✅ **Fixed.** Kula holds at most 128 connections from one address and 1,024 in all, plus the
WebSocket limits: 133 and 1,124 by default. More are closed before TLS. An IPv6 client is counted by
its /64; behind `trust_proxy` and on a Unix socket only the total applies. The systemd unit has
`LimitNOFILE=8192`, and `DOS-CONNLIMIT` checks the limit. The same flood from several addresses, in
a virtual machine:

| | Before | After |
|---|---|---|
| HTTPS | killed after 12 s | 52 MB at most |
| Plain HTTP | killed after 7 s | 43 MB at most |

✅ **Fixed** too: requests that are never finished. 1,064 connections from eight addresses:

| Left unfinished | Before | After |
|---|---|---|
| Headers, HTTP/1.1 | killed | 223 MB |
| Headers, HTTPS | killed | 262 MB |
| Headers, HTTP/2 | killed | 223 MB |
| One frame, HTTP/2 | 1,026 MB, the limit | 102 MB |
| A body nobody reads, HTTP/2 | killed | 417 MB |

Kula takes 32 KB of headers, frames of 16 KB and 64 KB of unread body; `MaxHeaderBytes` alone does
not cover HTTP/2 frames and bodies. The table was measured with 64 KB of headers. Very small headers
take the most memory: about 480 MB in all with 32 KB, worked out and not tried. `DOS-HEADERBOMB`
warns of a server that reads 128 KB.

**Remains:** nine addresses or more can fill the total, and new clients are then refused while that
lasts. A firewall that admits only the networks Kula is for prevents it.

### 3.4 Another service on the host name can lock users out

Cookies ignore scheme and port, so any `http://` page under Kula's host name could set a
`kula_session` cookie of its own, also when Kula is served over HTTPS. In Chromium and Firefox this
locked the user out until the cookie was deleted, or put them into another account unnoticed.

✅ **Fixed.** Over HTTPS the cookie is `__Host-kula_session`, or `__Secure-kula_session` with
`base_path`, and Kula reads no other name there. Tried in both browsers, and through Caddy 2.11.
`AUTH-009` warns of a cookie without the prefix.

**Remains:** over plain HTTP a planted session of another account still works, as browsers protect a
cookie's name only over HTTPS.

### 3.5 Passwords over plain HTTP, and the log is silent

By default Kula listens on every address without HTTPS. With `auth` on, passwords and sessions then
cross the network readable; the guide said so, the log did not.

✅ **Fixed:** a warning at the start when `auth` is on, `web.tls` and `trust_proxy` are off, and the
address is neither a loopback one nor a Unix socket.

### 3.6 `kula-scan` warns of every healthy short-lived certificate

`TLS-003` warned below 14 days, and Let's Encrypt's certificates for IP addresses last six.

✅ **Fixed** with the rule of §3.1. Caddy's own 12-hour certificates pass too.

### 3.7 Two gaps in the guide

✅ **Fixed**, both in `docs/user/17-https.md` and tried on Debian 13 with the packaged unit:

- **The key as a systemd credential** (`LoadCredentialEncrypted=`): stored encrypted, and not
  readable by the `kula` group. A renewed certificate needs a restart.
- **A trusted certificate for an IP address.** Tried with certbot 5.12.1 against Pebble, Let's
  Encrypt's test server, not against Let's Encrypt itself.

### 3.8 One client that reads no answers gets Kula killed, over HTTP/2

An HTTP/2 client could ask for 100 files at once on one connection and take no byte of the answers.
Each request then held its memory for up to 60 s. 14 connections asking for compressed files killed
Kula, also with `auth` on, as the dashboard's files are served before the login. It takes `web.tls`,
so no release has it.

✅ **Fixed.** A review of the first fix (`5ebebc9`) found gaps, which are closed too:

- Each file of the dashboard is read and compressed once, at the start, and served from that copy.
- At most 16 answers have a compressor at a time, 4 of them one client's.
- Requests in progress are limited like the connections of §3.3, with the same numbers, and count
  until the client has taken the answer. One too many has its stream reset, or gets `503` over
  HTTP/1.1.
- An HTTP/2 connection carries 16 requests at once, not 100, and is closed when it takes no byte for
  30 s.
- One client can hold one of the two places of `/api/history`. Before, two unread requests held
  both, and everybody else got `503`.

`DOS-UNREAD` checks the limit.

| Gap in the first fix | Severity | Fixed in |
|---|---|---|
| Short answers and the memory of their headers did not count | Medium | `b6f0889` |
| A client that stopped reading kept its requests as long as it liked | Medium | `790dd58` |
| `DOS-UNREAD` passed a server that answered only `503` afterwards | Low | `5dc5765` |
| Compressed files lacked `Vary: Accept-Encoding` behind nginx | Low | `6854161` |
| `DOS-UNREAD` did not recognise the limit of a proxy with an error page | Low | `2644d61` |
| One client could take every compressor | Low | `0be4a57` |

With the first fix, floods took 58 MB at most from one address and 286 MB from eight (1,064
connections); before, all but one of them killed Kula. They were not repeated after the review.

The price: 15 MB at rest instead of 13, and over a link with 50 ms of delay the dashboard opens in
750 ms instead of 645.

**Remains:** nine addresses or more can fill the total of requests, and two the places of
`/api/history`, which takes a login where `auth` is on. Behind a proxy without `trust_proxy`,
everybody counts as one client.

## 4. Measures Kula does not have

| Measure | Advice | Why |
|---|---|---|
| Client certificates (mTLS) | **Add**, off by default | The one measure left that keeps strangers away from the login form and the API. It must refuse to start without its CA file, follow that file, and resume no session from before a change of CA |
| Built-in Let's Encrypt (ACME) | **Later** | The usual checks need port 80 or 443 open to the internet. The one that fits, `dns-persist-01`, was put off in June 2026. Until then certbot and Kula's reload do the job |
| ML-DSA beside an ECDSA certificate | **Later** | Works in a trial, but protects nobody until browsers stop accepting ECDSA. The key exchange, which matters today, is post-quantum already |
| Encrypted Client Hello | No | It hides the host name, which Kula's address gives away |
| OCSP stapling | No | Let's Encrypt ended OCSP in August 2025 |
| HTTP/3 | No | No gain in security |
| The rest of "Modern" | No | HSTS for two years, the client's choice of cipher and 90-day certificates would not make Kula safer |
| FIPS 140-3 mode | Nothing to do | The listener works with `GODEBUG=fips140=on`; login was not tried |

## 5. Not checked

- Safari and mobile browsers.
- A certificate from a public CA: the test ones came from private CAs.
- Floods from another machine: client and server shared one, over loopback.
- HTTPS in Docker and in the snap.
- Whether earlier releases are killed the same way (§3.3).
