# HTTPS

Kula serves HTTPS itself, with a certificate you give it or a self-signed one it makes. Nothing
else needs to run for it. A [reverse proxy](13-reverse-proxy.md) that terminates TLS is the
choice when Kula has to share port 443 with other sites, live under a path, leave
authentication to the proxy, have its certificate obtained by the proxy itself (Caddy,
Traefik), or serve clients that cannot speak TLS 1.3. A proxy can also stand
[in front of Kula's own HTTPS](13-reverse-proxy.md#a-proxy-in-front-of-native-https).

## Turning it on

```yaml
web:
  port: 27960
  tls:
    enabled: true
    cert: /etc/kula/tls/fullchain.pem   # PEM certificate chain, the server's certificate first
    key: /etc/kula/tls/privkey.pem      # its PEM private key
```

`config.example.yaml` has the `tls:` block with `enabled: false`: set it to `true`, and
uncomment `cert` and `key` for a certificate of your own. Both paths must be absolute. Leave
both out, and Kula makes a [self-signed certificate](#self-signed-certificate) and keeps it:
that needs nothing else, but no browser trusts it, and it does not name your host. A
certificate that does is [made by you](#making-your-own-self-signed-certificate) or
[issued by a CA](#a-certificate-from-a-certificate-authority). Restart Kula, and the log says
what it serves:

```
TLS 1.3 only, with the certificate for kula.example.com, ECDSA P-256 key, issued by "E7", valid until 2027-03-01
Web UI listening on https://0.0.0.0:27960
Web UI listening on https://[::]:27960
```

Every TCP listener then speaks HTTPS, on both address families when `listen` is empty, and
nothing of Kula's is answered in the clear: a plain `http://` request to the port is
[redirected to `https://` or refused](#plain-http-on-the-https-port), on that same port; no
second port is opened. `web.tls` does not apply to a `web.unix_socket`, which is local: Kula
refuses the two together.

Kula never falls back to plain HTTP. When the certificate or key is missing, unreadable, not a
regular file, does not match the other, or does not meet the
[requirements](#certificate-requirements), or when Kula cannot write its self-signed
certificate, Kula exits with `Web server error: …` naming the path and the reason. A
certificate outside its validity dates is still presented, with a `Security Warning` in the
log: a clock that is wrong at boot must not keep Kula down, and clients refuse such a
certificate anyway.

Over HTTPS, Kula sets the session cookie's `Secure` flag and gives it a
[name browsers protect](07-authentication.md#cookie-name-and-flags), without `trust_proxy`,
which stays for a proxy in front. A session signed in before, over plain HTTP, has a cookie without it, which
browsers send to `http://` too, in the clear. The restart that turns `web.tls` on drops those
sessions, and their users sign in once more:

```
Dropped 1 session(s) issued over plain HTTP, before web.tls was on: their cookies are sent in the clear, so their users sign in again
```

`Strict-Transport-Security` is not sent unless you ask for it: see [HSTS](#hsts).

## HSTS

```yaml
web:
  tls:
    enabled: true
    hsts: true
```

With `hsts: true` and `web.security.headers` on (the default), every response over HTTPS carries
`Strict-Transport-Security: max-age=31536000; includeSubDomains`, and the log says at startup
`Security Note: web.tls.hsts is on: …`. A browser that gets the header over a certificate it
trusts then insists on HTTPS for that host name, for a year from the last response that carried
it:

- **on every port and for every subdomain** of the name, not only Kula's: another plain-HTTP
  service under it (`http://kula.example.com:8080`, `http://nas.kula.example.com`) no longer
  opens in that browser, which goes to `https://` without asking;
- **after `web.tls` is turned off, too**: the [redirect](#plain-http-on-the-https-port) is
  temporary, HSTS is not. `http://` comes back for that browser only when it clears its HSTS
  entry for the name, or the year runs out.

That is why it is off by default. Turn it on when every service under the name and its
subdomains speaks HTTPS, and Kula is to stay on it. What it buys: a browser that knows the
name's HSTS never sends a request to it in the clear, so a machine in the middle has no first
request to answer in Kula's place, which the redirect cannot prevent. Browsers ignore the
header over a certificate they do not trust, Kula's [self-signed one](#self-signed-certificate)
included, and for a host reached by its IP address.

Without `web.tls`, behind a proxy with `trust_proxy`, the header follows the proxy's
`X-Forwarded-Proto: https` whatever `hsts` says
([Reverse Proxy](13-reverse-proxy.md#tls-termination-at-a-proxy)), with the same consequences.

## Plain HTTP on the HTTPS port

Kula tells a TLS handshake from a plain HTTP request by the first byte the client sends, so the
one port takes both. With `redirect_http: true` (the default), a plain request is answered:

- **`307 Temporary Redirect`**, to the same URL over `https://`, for a `GET` or `HEAD` without an
  `Authorization` header: the same host and port, as the request named them, the same path and
  query, and an empty body. A browser that follows an old `http://` link or bookmark lands on
  the dashboard. One that still sends the session cookie it had before `web.tls` was on is
  redirected too, and signs in again: that session was dropped ([above](#turning-it-on)). A
  dashboard that was open at `http://` when `web.tls` was turned on finds the redirect at its
  next reconnect and loads itself again over `https://`.
- **`400 Bad Request`**, with the body `Client sent an HTTP request to an HTTPS server.`, for
  anything else: another method, an HTTP/1.0 request without a `Host` header, a `Host` with
  characters no host name or address has, one with a full URL in place of the path (as sent to
  a proxy), and one that carries an `Authorization` header. The last is on purpose: a
  Prometheus scrape or a script that sends a bearer token or a password to `http://` fails and
  gets fixed, instead of being redirected and sending its secret in the clear at every request.
  The secret has crossed the network all the same: replace it.

An HTTP/1.1 request without a `Host` header, or with a malformed one, is answered by Go's HTTP
server before Kula sees it: `400 Bad Request: missing required Host header` (or
`malformed Host header`), with no line in the access log.

The answer carries nothing of Kula's: no page, no data, no cookie. The request itself has
crossed the network in the clear, as everything a client sends to `http://` does, and a machine
in the middle could answer it in Kula's place; only a client that starts with `https://` is out
of its reach. The redirect is temporary so that no browser keeps it: each asks again, and finds
plain HTTP back if `web.tls` is turned off, unless it stored Kula's [HSTS](#hsts) header. Such a
browser goes to `https://` by itself, without asking, until its entry expires or is cleared.

The access log tags these requests `[HTTP]`, apart from `[WEB]` and `[API]`, with the address
the connection came from (never `X-Forwarded-For`, even with `trust_proxy`):

```
[HTTP] 192.168.1.20 GET / 307 31.4µs
```

A connection that sends nothing for 10 seconds, so that Kula cannot tell which it is, is
closed.

With `redirect_http: false` there is no redirect and no `[HTTP]` line. Go's TLS server answers
a plain request with the same `400` only when it starts with `GET /`, `HEAD `, `POST `, `PUT /`
or `OPTIO`, and closes any other (a `DELETE`, a `GET` of a full URL) unanswered. A silent
connection is closed after 30 seconds, the time a TLS handshake may take. Nothing is served in
the clear either way.

## Protocol and clients

The protocol is fixed; no setting changes it:

- **TLS 1.3 only.** TLS 1.2 and older are refused. TLS 1.3 has no CBC, RC4 or 3DES suites, no
  static RSA key exchange, no renegotiation and no compression, and Go's server accepts no
  0-RTT early data, so there is nothing legacy to switch off.
- **Cipher suites:** the three of TLS 1.3, AES-128-GCM, AES-256-GCM and ChaCha20-Poly1305. Go
  picks among them.
- **Key exchange:** a post-quantum one for every client that supports one, even when that
  costs a round trip (a client that sent its first key share for a classic curve is asked for
  the post-quantum one). These are the hybrids X25519MLKEM768, SecP256r1MLKEM768 and
  SecP384r1MLKEM1024, and ML-KEM-1024 alone (MLKEM1024), which a client gets when it has no
  hybrid or sent its key share for it. X25519, P-256 and P-384 serve a client without any of
  them. A client that offers none of these is refused. The set is Kula's own, not Go's default
  one, which has no ML-KEM-1024, and Kula keeps it whatever `GODEBUG` says.
- **HTTP/2**, with at most 16 concurrent streams per connection, and HTTP/1.1, which the
  dashboard's WebSocket uses. No HTTP/3.

TLS 1.3 only means a client must speak TLS 1.3. Browsers have since 2018 and 2019 (Chrome 70,
Firefox 63, Safari 12.1), and so have tools built on OpenSSL 1.1.1 or later (curl, wget,
Python), Go programs such as Prometheus, and Java 11 or later. Internet Explorer cannot connect,
nor can a tool that uses Windows' own TLS before Windows 11 and Windows Server 2022, such as
PowerShell on Windows 10: Kula answers their handshake with a `protocol version` alert. For
such clients, put a [reverse proxy](13-reverse-proxy.md#tls-termination-at-a-proxy) in front.

## Self-signed certificate

```yaml
web:
  tls:
    enabled: true   # neither cert nor key
```

With neither `cert` nor `key`, Kula makes a certificate at its first start with `web.tls` and
keeps it in its storage directory, as `tls/cert.pem` and `tls/key.pem` (`/var/lib/kula/tls/`
with the packages; the log names the path). The directory is `0700` and the key `0600`: only
Kula's user can read it. A `cert` without its `key`, or a `key` without its `cert`, is refused
when the config is loaded.

The certificate says nothing about the host. Anyone who reaches the port reads it before any
login, so it must not give away the machine's name or its addresses: it names `kula.local` and
`localhost` and nothing else (subject `CN=kula.local, O=Kula self-signed`), the same on every
host. It has an ECDSA P-384 key and a SHA-384 signature, is valid for 730 days, and is signed by
its own key. It is not a CA certificate: a device told to trust it trusts this one server, and
nothing else its key could sign.

The first start logs:

```
Made a self-signed TLS certificate: there was none
TLS 1.3 only, with the certificate for kula.local, localhost, ECDSA P-384 key, self-signed, valid until 2028-12-15
Security Note: web.tls names no certificate, so Kula presents one it made itself (/var/lib/kula/tls/cert.pem), which names kula.local and localhost and not this host. Browsers warn about it: accept it only when they show the SHA-256 fingerprint A1:B2:C3:…:E5:F6. Set web.tls.cert and web.tls.key to present a certificate they trust.
```

and every later start the last two lines, with the same fingerprint.

**Kept, and replaced only when it must be.** A new certificate has a new fingerprint, and every
browser warns again. So Kula keeps the one it has and makes a new one only:

- when there is none, or the one kept cannot be loaded;
- 30 days before it ends, also while Kula keeps running: within five minutes of that point,
  without a restart;
- when the host's clock is set back, while Kula runs, to before the certificate begins: Kula
  made it while the clock was ahead, and clients refuse it until its start comes round;
- when the one kept names more than `kula.local` and `localhost`: one made by an earlier
  version of Kula, which named the host.

Nothing about the host or the configuration counts: a new host name, address or `allowed_hosts`
entry leaves the certificate as it is. A start that makes one logs why (`Made a self-signed TLS
certificate: the one kept names more than kula.local and localhost`); a renewal while Kula runs
logs that line too, then `TLS certificate reloaded: …` and a `Security Note` with the new
fingerprint. A certificate that is not valid yet when Kula starts is kept, with a
`Security Warning`: the clock may be what is wrong
([Troubleshooting](16-troubleshooting.md#https-webtls)). To have a new
one made, with a new key, delete the two files and restart Kula:

```bash
sudo rm /var/lib/kula/tls/cert.pem /var/lib/kula/tls/key.pem
sudo systemctl restart kula
```

**Accepting it.** Each browser warns twice over until you accept the certificate: no authority
it trusts issued it, and it does not name the address you typed (unless that was `localhost` on
the server itself, or `kula.local`, below). Neither warning tells you whether you reached your
Kula or a machine in the middle that presents a certificate of its own; the fingerprint does.
Before you accept it, open the certificate from the warning page and compare its SHA-256
fingerprint with the one in Kula's log, or with:

```bash
sudo openssl x509 -in /var/lib/kula/tls/cert.pem -noout -fingerprint -sha256
```

Compare again whenever the warning comes back, as it does when a browser forgets what you
accepted or Kula makes a new certificate: a fingerprint that is not the latest one in Kula's
log is not Kula's certificate. Browsers do not store the [HSTS](#hsts) header over a certificate
they do not trust, so an `http://` link goes through the
[redirect](#plain-http-on-the-https-port), in the clear, every time.

**Other clients** that verify the certificate need a copy of it, never of `key.pem`, and must
ask for one of its two names, whatever address they connect to:

```bash
sudo cat /var/lib/kula/tls/cert.pem > kula.pem
# on the server itself
curl --cacert kula.pem https://localhost:27960/health
# from another machine, with Kula at 192.0.2.10
curl --cacert kula.pem --resolve kula.local:27960:192.0.2.10 https://kula.local:27960/health
```

`--connect-to kula.local:27960:192.0.2.10:27960` does the same as `--resolve`. A client without
such an option reaches Kula as `https://kula.local:27960` through a hosts-file entry,
`192.0.2.10 kula.local`. Kula answers the `Host` name `kula.local` even with auth disabled, as a
[local name](04-configuration.md#websecurity). Prometheus takes the copy as `ca_file`, with
`server_name: kula.local` ([Scraping over HTTPS](11-prometheus.md#scraping-over-https)), and
[`kula-scan`](16-troubleshooting.md#diagnostics-checklist) as `SSL_CERT_FILE`.

**Without the warnings.** A certificate browsers accept for the name you reach Kula by comes
from a CA they trust: a public one for a real DNS name ([certbot](#lets-encrypt-with-certbot);
its DNS challenge needs no port open to the internet), or a
[CA of your own](#your-own-certificate-authority) that your devices are told to trust. Set it
as `cert` and `key`, and Kula presents it instead, leaving the files in `tls/` as they are.

## Certificate requirements

- `cert` is a PEM chain with the server's certificate first, then its intermediates in order
  toward the root (certbot's `fullchain.pem`). A self-signed root sent along is not judged:
  clients use their own copy.
- `key` is its PEM private key (PKCS #1, PKCS #8 or SEC 1), not protected by a passphrase:
  Kula has no way to ask for one, and refuses such a key by that name.
- Kula refuses a weak chain: an RSA key under 2048 bits, an ECDSA key on a curve other than
  P-256, P-384 or P-521, or an MD2, MD5 or SHA-1 signature, on the server's certificate or on
  any intermediate.
- **For browsers, the server's key is RSA, or ECDSA on P-256 or P-384**, in a chain signed with
  RSA or ECDSA. Kula presents other sound keys too, with a warning in its log, but not every
  browser opens the dashboard with them: see [Key types](#key-types).
- Each is a regular file of at most 1 MiB.

Kula presents these too, and its log warns of each at startup and when a renewed certificate is
loaded, because clients refuse them:

| The certificate | Refused by |
|---|---|
| comes without the intermediate that issued it, or with another one (`cert.pem` instead of `fullchain.pem`) | every client that does not have the intermediate |
| names no host in `subjectAltName` | browsers and most tools |
| is not for a server (`extendedKeyUsage` without `serverAuth`) | browsers and most tools |
| does not let its key sign (`keyUsage` without `digitalSignature`) | Chrome: `ERR_SSL_KEY_USAGE_INCOMPATIBLE` |
| demands a stapled OCSP answer (must-staple), which Kula does not send | Firefox: `MOZILLA_PKIX_ERROR_REQUIRED_TLS_FEATURE_MISSING` |
| is a CA's (`CA:TRUE`) | Firefox: `MOZILLA_PKIX_ERROR_CA_CERT_USED_AS_END_ENTITY` |

- **The last one is dangerous where it is accepted**: a device that is told to trust it believes
  every certificate its key signs, for any site. A plain `openssl req -x509` makes such a
  certificate; the [recipe](#making-your-own-self-signed-certificate) below does not.
- An intermediate that is missing is noticed when the certificate says where to find it, as those
  of public CAs do. If a root your devices trust issued yours directly, nothing is missing.
- The log also warns of a key file that every user of the host can read.

Keep the two files in a directory of their own that Kula's user can read: for the packaged
service, `/etc/kula/tls`, owned by root with group `kula`, the directory `0750` and the files
`0640`. A directory of their own is what lets Kula read a renewed file under its sandbox
([below](#renewal-without-a-restart)). The snap cannot read `/etc/kula/tls`: see [Snap](#snap).

## Key types

The key of the server's certificate signs every handshake, so the browser has to know its
type. This is what Kula does with each, and what browsers do (as Chromium 159 and Firefox 162
behave, each with the certificate's CA trusted):

| Key | Strength | Kula | Chrome and browsers built on it | Firefox | Use it |
|---|---|---|---|---|---|
| RSA, 2048 bits or more | 112 bits at 2048, 128 at 3072 | serves | opens | opens | yes |
| ECDSA P-256 | 128 bits | serves | opens | opens | yes |
| **ECDSA P-384** | 192 bits | serves | opens | opens | **yes, recommended** |
| ECDSA P-521 | 256 bits | serves, with a warning | `ERR_SSL_VERSION_OR_CIPHER_MISMATCH` | opens | no |
| Ed25519 | 128 bits | serves, with a warning | `ERR_SSL_VERSION_OR_CIPHER_MISMATCH` | refused | no |
| ML-DSA-44, -65, -87 | post-quantum | serves, with a warning | opens | refused | not yet |
| RSA under 2048 bits, any other curve | weak | refuses it | | | no |

Strength is the work of the best known attack without a quantum computer, as the size of a
symmetric key that costs the same: 128 bits is far out of reach, and nothing in the table
above the last row has ever been broken.

- **ECDSA P-384 is the recommended key**: the strongest one every browser accepts, with small
  certificates and fast handshakes. Kula's [own certificate](#self-signed-certificate) has one,
  and it is the curve U.S. government guidance (CNSA 1.0) asks for until post-quantum
  signatures take over.
- **P-256** is the usual key of public certificates, and as good a choice. certbot made it by default
  for years; certbot 5.12 makes P-384. **RSA** is for a client or a CA that knows nothing else; its
  keys and signatures are several times larger. Prefer 3072 bits to 2048 in a new key.
- **P-521 is not the next step after P-384.** The larger number does stand for a stronger
  curve, but Chrome has not accepted it since 2015 and no browser built on Chrome does, so the
  dashboard does not open in most browsers, and the error blames the protocol, not the key.
  Nothing is given up by staying at P-384: 192 bits are already beyond any attack, and a
  quantum computer that breaks P-384 breaks P-521 the same way.
- **Ed25519** is a fine modern key that tools accept (curl, Prometheus, `kula-scan`), and the
  rules that public CAs and browsers follow do not include it. Use it only when no browser
  opens that Kula.

The signatures in the chain matter as well, each made by the key one step up:

| The certificate, or an intermediate, is signed | Kula | Chrome and browsers built on it | Firefox |
|---|---|---|---|
| by an RSA, P-256 or P-384 key, with SHA-256 or stronger | serves | opens | opens |
| by a P-521 key | serves | opens | opens |
| with Ed25519 | serves, with a warning | `ERR_CERT_INVALID` | refused |
| with ML-DSA | serves, with a warning | opens | refused |
| with MD2, MD5 or SHA-1 | refuses it | | |

Kula's log names what it found, at startup and when such a certificate is loaded later:
`Warning: not every browser opens the dashboard with the TLS certificate: …`.
[`kula-scan`](16-troubleshooting.md#diagnostics-checklist) reports the same as a low `TLS-003`
warning.

### Post-quantum

A large quantum computer would break RSA and every elliptic curve, whatever their size. None
exists yet. It threatens two different things, and Kula treats them apart:

- **What is sent today, recorded and decrypted later.** That depends on the key exchange, not
  on the certificate. Kula agrees a hybrid post-quantum key exchange (X25519MLKEM768) with
  every client that offers one, as current browsers do, with any certificate in the table
  ([Protocol and clients](#protocol-and-clients)). Nothing has to be chosen for it. A client
  held to ML-KEM-1024 without a curve beside it, as U.S. government guidance (CNSA 2.0) asks
  for, gets that.
- **A server that is impersonated.** That depends on the certificate's key, and takes a quantum
  computer at the moment of the connection, during the certificate's lifetime. A recording is
  of no use for it, so an RSA or ECDSA certificate that ends in a year or two is not at risk
  from a machine built afterwards.

The post-quantum key for certificates is **ML-DSA** (FIPS 204), in three sizes: ML-DSA-44,
ML-DSA-65 and ML-DSA-87. It is not ready for a dashboard that browsers open:

- No public CA issues an ML-DSA certificate, and its use in TLS is still an IETF draft. It
  works with a [CA of your own](#your-own-certificate-authority) only.
- Chrome accepts the key and the signature from such a CA; Firefox refuses both. A client
  needs a TLS library that knows ML-DSA: OpenSSL 3.5 or later (curl), Go 1.27 or later
  (`kula-scan`, and a Prometheus built with it).
- The key file must hold the seed alone, which is not what `openssl genpkey` writes by default.
  The first command makes such a key, the second converts one that exists:

  ```bash
  openssl genpkey -algorithm ML-DSA-65 -provparam ml-dsa.output_formats=seed-only -out privkey.pem
  openssl pkey -in old.pem -provparam ml-dsa.output_formats=seed-only -out privkey.pem
  ```

- The certificates are several times larger: 2.3 kB with an ML-DSA-65 key signed by a P-256
  CA, against 0.4 kB with a P-256 key.

Until that changes, P-384 with Kula's key exchange is the strongest setup that works
everywhere.

## A script for the certificates

[`scripts/kula-cert.sh`](../../scripts/kula-cert.sh) runs the `openssl` commands of the three
sections that follow, which explain each choice it makes. It is in the release tarball, under
`scripts/`, and in the repository, and needs `bash`, `openssl` and the usual commands of a
Unix system: it looks for all of them before it starts, and names those that are missing. It
needs no root and installs nothing: it writes the files in the directory you name and prints
the commands that install them.

| To make | Run |
|---|---|
| A self-signed certificate | `kula-cert.sh selfsigned -n kula.lan -n 192.0.2.10` |
| A certificate authority of your own | `kula-cert.sh ca --permit lan --permit 192.0.2.0/24 -o ~/kula-ca` |
| A key and a certificate from that CA, in one step | `kula-cert.sh issue -c ~/kula-ca -n kula1.lan -n 192.0.2.11 -o kula1` |
| A key and a signing request, for a CA elsewhere | `kula-cert.sh csr -n kula.example.com -o kula` |
| A certificate for a request, signed by your CA | `kula-cert.sh sign kula/kula.csr -c ~/kula-ca` |
| A key alone | `kula-cert.sh key -t p256 -o kula` |

`kula-cert.sh check kula` says of a certificate and key whether Kula serves the pair, and what
browsers make of its key and signatures. It warns of what [Kula's log](#certificate-requirements)
warns of, before Kula has the pair: a certificate that clients refuse, a key file that every user
of the host can read, and [an end that is near](#when-the-certificate-ends).

`kula-cert.sh types` lists the key types, and the script without arguments its usage.

- **`-n`** names a DNS name or an IP address Kula is reached by, once for each: they all go
  into `subjectAltName`.
- **`-t`** is the key, `p384` unless you say otherwise: `p256`, `p384`, `p521`, `rsa2048`,
  `rsa3072`, `rsa4096`, `ed25519`, `mldsa44`, `mldsa65` or `mldsa87`, every type of the
  [table above](#key-types) that Kula serves. For the ones not every browser accepts, the
  script warns as Kula's log does. An ML-DSA key needs OpenSSL 3.5 or later.
- **`-o`** is the directory of the files, the current one by default: `privkey.pem` and
  `fullchain.pem`, the two that `web.tls` names, and `kula.csr`. The CA's are `kula-ca.key`
  and `kula-ca.pem`, in the directory `-c` names.
- **The CA's key** is protected by a passphrase, which `openssl` asks for, at `ca` and at each
  `issue` and `sign`. It is taken from the environment variable `KULA_CA_PASSPHRASE` when
  that is set, and `--no-passphrase` leaves the key without one.
- **`--permit`**, with `ca`, limits what the CA is believed for (`nameConstraints`): a domain
  such as `lan`, or a network such as `192.0.2.0/24`, once for each. A certificate for any
  other name or address is not signed, since no client would accept it. With domains alone the
  CA is believed for no address, and with networks alone for no DNS name: give both when you
  reach Kula by both.
- **`--dry-run`**, with any command, writes nothing and prints what the command would do: the
  files it would write or replace, the certificate's names and end, or the reason it would
  refuse. It does not use the CA's key or ask for its passphrase.
- **`sign`** signs for the names the request asks for, or for those given with `-n`, and
  copies nothing else from the request: one that asks to be a CA gets a server's certificate.
- **Files that exist are kept.** `--reuse-key` keeps `privkey.pem` and makes the certificate
  or the request again; `--force` replaces what is there, as `sign … --force` does at a
  renewal. Each file is renamed into place, so a running Kula that reads the directory
  presents the new pair [without a restart](#renewal-without-a-restart).
- **The directory must be safe for a key**: the script refuses one that another user can change,
  or that lies below such a directory, because that user could read the key while it is made.
  As root, that includes any directory that belongs to somebody else.
- A server's certificate is valid for 825 days and a CA's for ten years; `--days` changes it.

## Making your own self-signed certificate

With the [script](#a-script-for-the-certificates), steps 1 to 3 are
`kula-cert.sh selfsigned -n kula.lan -n 192.0.2.10`.

Kula's own certificate names no host. One you make names the host as you reach it, so the
browser's second warning goes; the first stays, as for any self-signed certificate, until a
device is told to trust it.

With more than one Kula, or to end the warning for good, make the key in step 1 and then have
a [certificate authority of your own](#your-own-certificate-authority) sign the certificate
instead of step 2: every device is told once to trust that CA, and each Kula's certificate is
then accepted without a warning.

1. **The key.** ECDSA P-384 is the curve current U.S. government guidance (CNSA) asks for where
   post-quantum signatures are not yet available. P-256, and RSA of 2048 bits or more, are
   accepted too (`-pkeyopt ec_paramgen_curve:P-256`, or
   `-algorithm RSA -pkeyopt rsa_keygen_bits:3072`). Not P-521 or Ed25519, which
   [browsers refuse](#key-types):

   ```bash
   openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384 -out privkey.pem
   ```

2. **The certificate**, signed with SHA-384 (`-sha256` with a P-256 or RSA key; SHA-1 and MD5
   are refused), with every name and address you reach Kula by in `subjectAltName` (browsers
   ignore the common name), not a CA (`CA:FALSE`), for a TLS server only, and valid for 825 days
   at most, the longest Apple's platforms accept for a certificate their user trusts:

   ```bash
   openssl req -new -x509 -key privkey.pem -sha384 -days 825 -subj "/CN=kula.lan" \
     -addext "subjectAltName=DNS:kula.lan,IP:192.0.2.10" \
     -addext "basicConstraints=critical,CA:FALSE" \
     -addext "keyUsage=critical,digitalSignature" \
     -addext "extendedKeyUsage=serverAuth" \
     -out fullchain.pem
   ```

   An `openssl` without `-addext` reads the same from a file, which also serves for a
   [CSR](#a-certificate-from-a-certificate-authority):

   ```bash
   cat > kula-cert.cnf <<'EOF'
   [req]
   prompt             = no
   distinguished_name = dn
   x509_extensions    = server
   req_extensions     = server

   [dn]
   CN = kula.lan

   [server]
   subjectAltName   = DNS:kula.lan, IP:192.0.2.10
   basicConstraints = critical, CA:FALSE
   keyUsage         = critical, digitalSignature
   extendedKeyUsage = serverAuth
   EOF
   openssl req -new -x509 -config kula-cert.cnf -key privkey.pem -sha384 -days 825 -out fullchain.pem
   ```

3. **Check the pair** before Kula reads it: the key belongs to the certificate when the first two
   commands print the same hash, and the third lists the names:

   ```bash
   openssl x509 -in fullchain.pem -noout -pubkey | openssl sha256
   openssl pkey -in privkey.pem -pubout | openssl sha256
   openssl x509 -in fullchain.pem -noout -ext subjectAltName
   ```

4. **Install** both in a directory of their own that Kula's user can read, the key `0640` or
   stricter. For the packaged service:

   ```bash
   sudo install -d -m 0750 -o root -g kula /etc/kula/tls
   sudo install -m 0640 -o root -g kula fullchain.pem privkey.pem /etc/kula/tls/
   ```

   In `web.tls` ([above](#turning-it-on)), set `enabled: true`,
   `cert: /etc/kula/tls/fullchain.pem` and `key: /etc/kula/tls/privkey.pem`, and restart Kula.

5. **Its fingerprint**, to compare with the one each browser shows in its warning:

   ```bash
   openssl x509 -in fullchain.pem -noout -fingerprint -sha256
   ```

Kula does not renew a certificate you made: make the next one before this one ends, and replace
the files; Kula presents it [without a restart](#renewal-without-a-restart). Its log
[warns when the end is near](#when-the-certificate-ends).

## Your own certificate authority

A self-signed certificate has to be accepted on every device, for every Kula, and again each
time it is replaced. A certificate authority (CA) of your own turns that into one step: a
device is told once to trust the CA, and it then accepts every certificate the CA signed, for
the Kula instances you have and the ones you add later, with no warning and with
[HSTS](#hsts) working.

With the [script](#a-script-for-the-certificates), step 1 is `kula-cert.sh ca`, and steps 2 to 4
are `kula-cert.sh issue` on the CA's machine, or `csr` on the Kula host and `sign` on the CA's.

The CA is a key and a certificate. Its certificate, `kula-ca.pem`, goes to every device and is
no secret. **Its key, `kula-ca.key`, stays in one place and never on a monitored host**:
whoever holds it can make a certificate that all those devices believe. Keep it on your own
machine or on removable storage, with a passphrase.

1. **The CA**, once, on the machine that keeps it. The first command asks for the passphrase
   of the key, the second for it again:

   ```bash
   openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384 -aes256 -out kula-ca.key
   openssl req -new -x509 -key kula-ca.key -sha384 -days 3650 -subj "/CN=Kula CA" \
     -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
     -addext "keyUsage=critical,keyCertSign,cRLSign" \
     -addext "nameConstraints=critical,permitted;DNS:lan,permitted;IP:192.0.2.0/255.255.255.0" \
     -out kula-ca.pem
   ```

   `pathlen:0` lets it sign server certificates and no further CA. `nameConstraints` limits
   what it is believed for: here the names under `lan` (`kula1.lan`, `a.b.lan`) and the
   addresses in 192.0.2.0/24. Put your own domain and network there, each as another
   `permitted;` entry. curl, Chrome and Firefox refuse a certificate from this CA for any other
   name, so a stolen CA key cannot stand in for your bank. Without that line the CA is believed
   for every site, which is all the more reason to guard the key; leave it out only when your
   names share no domain.

   **Limit both kinds of name.** An entry limits only its own kind: with `permitted;DNS:lan`
   alone, the CA is still believed for every address, and with a network alone for every site
   that has a name. Close the kind you do not use: without a network, add
   `excluded;IP:0.0.0.0/0.0.0.0,excluded;IP:::/::`, and without a domain, `permitted;DNS:invalid`.

2. **A key and a request for each Kula**, with the [key](#key-types) made as for a self-signed
   certificate. Made on the Kula host itself, the key never leaves it, and only `kula1.csr`
   travels to the CA:

   ```bash
   openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384 -out privkey.pem
   openssl req -new -key privkey.pem -sha384 -subj "/CN=kula1.lan" -out kula1.csr
   ```

3. **Sign it** with the CA, for 825 days at most. The names and the limits come from the file,
   not from the request, so the CA signs only what you wrote there: every name and address
   that Kula is reached by, not a CA, for a TLS server only. For addresses alone, make the
   request in step 2 with `-subj "/O=Kula"`: some clients (OpenSSL 1.1.1 to 3.5, GnuTLS) take a
   common name for a DNS name when `subjectAltName` has none, and the CA is not believed for it.

   ```bash
   cat > kula1.ext <<'EOF'
   subjectAltName   = DNS:kula1.lan, IP:192.0.2.10
   basicConstraints = critical, CA:FALSE
   keyUsage         = critical, digitalSignature
   extendedKeyUsage = serverAuth
   EOF
   openssl x509 -req -in kula1.csr -CA kula-ca.pem -CAkey kula-ca.key -CAcreateserial \
     -sha384 -days 825 -extfile kula1.ext -out fullchain.pem
   ```

   `-CAcreateserial` keeps the serial numbers in `kula-ca.srl`, beside the CA's certificate.

4. **Check it**: the first command answers `fullchain.pem: OK`, and the pair is checked as a
   [self-signed one](#making-your-own-self-signed-certificate) is, in its step 3.

   ```bash
   openssl verify -CAfile kula-ca.pem fullchain.pem
   ```

5. **Install** `fullchain.pem` and `privkey.pem` on that Kula as in
   [step 4 there](#making-your-own-self-signed-certificate). Repeat steps 2 to 5 for each
   instance, each with a key and names of its own.

6. **Trust the CA** on every device that opens the dashboards. Only `kula-ca.pem` goes there.

   The system's store serves curl, wget and Go programs such as Prometheus and `kula-scan`:

   | System | Command |
   |---|---|
   | Debian, Ubuntu | `sudo install -m 0644 kula-ca.pem /usr/local/share/ca-certificates/kula-ca.crt && sudo update-ca-certificates` |
   | Fedora, RHEL, AlmaLinux, Rocky Linux | `sudo install -m 0644 kula-ca.pem /etc/pki/ca-trust/source/anchors/ && sudo update-ca-trust` |
   | Arch Linux, Manjaro | `sudo trust anchor --store kula-ca.pem` |

   Browsers on Linux keep a list of their own:

   - **Chrome, Chromium and browsers built on it**: Settings → Privacy and security → Security
     → Manage certificates, or from a shell, with `certutil` from the `libnss3-tools`
     (Debian, Ubuntu), `nss-tools` (Fedora) or `nss` (Arch Linux) package, for the user that
     runs the browser:

     ```bash
     certutil -d sql:$HOME/.pki/nssdb -A -t "C,," -n "Kula CA" -i kula-ca.pem
     ```

   - **Firefox**: Settings → Privacy & Security → Certificates → View Certificates →
     Authorities → Import, with "Trust this CA to identify websites" ticked.

   On Windows and macOS, import it as a trusted root in the system's store (the certificate
   manager, Keychain Access), which Chrome, Edge and Safari read; Firefox takes it in its own
   settings there too.

   Restart the browser, and `https://kula1.lan:27960` opens without a warning.
   `curl https://kula1.lan:27960/health` needs no `--cacert`, and a Prometheus that does not
   use the system's store takes the one `kula-ca.pem` as `ca_file` for every instance
   ([Scraping over HTTPS](11-prometheus.md#scraping-over-https)).

Each certificate ends after 825 days: sign the next one from the same request (step 3) before
then and replace `fullchain.pem`, which Kula presents
[without a restart](#renewal-without-a-restart); the devices need nothing. The CA's own
certificate ends after ten years. If its key is lost, make a new CA and trust it instead; if
the key may have been copied, also remove the old `kula-ca.pem` from every store it was added
to.

## A certificate from a certificate authority

A CA that your devices already trust, a commercial one or your organization's own, signs a
certificate for your key without seeing the key (to make such a CA yourself, see
[above](#your-own-certificate-authority)): you send it a certificate signing request
(CSR), which holds the public key and the names, signed with the private key.

With the [script](#a-script-for-the-certificates), steps 1 to 3 are
`kula-cert.sh csr -n kula.example.com`, and `kula-cert.sh check` verifies the pair of step 6.

1. **The key**, with the same choices as [above](#making-your-own-self-signed-certificate)
   (and one the CA signs):

   ```bash
   openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384 -out privkey.pem
   ```

2. **The CSR**, with every name in `subjectAltName`. The common name alone is not enough:
   browsers ignore it and check only `subjectAltName`, and not every CA copies it there.

   ```bash
   openssl req -new -key privkey.pem -sha384 -subj "/CN=kula.example.com" \
     -addext "subjectAltName=DNS:kula.example.com" \
     -out kula.csr
   ```

   Without `-addext`, the file above makes it:
   `openssl req -new -config kula-cert.cnf -key privkey.pem -sha384 -out kula.csr`.

3. **Inspect it**: the signature verifies (`verify OK`), and the subject, the key and the names
   under `Requested Extensions` are the ones you want:

   ```bash
   openssl req -in kula.csr -noout -text -verify
   ```

4. **Send the CSR** (`kula.csr`) to the CA, and nothing else: `privkey.pem` never leaves the
   server.

5. **Build the chain** from what comes back: the server's certificate first, then the
   intermediates in order toward the root, and not the root itself. With the server's
   certificate in `cert.pem` and the intermediates in `intermediate.pem`:

   ```bash
   cat cert.pem intermediate.pem > fullchain.pem
   ```

6. **Verify** that the chain leads to the root (`cert.pem: OK`), and that the key is the one
   the certificate is for (the same hash twice):

   ```bash
   openssl verify -untrusted intermediate.pem cert.pem                    # a public CA
   openssl verify -CAfile root.pem -untrusted intermediate.pem cert.pem   # your CA, its root in root.pem
   openssl x509 -in fullchain.pem -noout -pubkey | openssl sha256
   openssl pkey -in privkey.pem -pubout | openssl sha256
   ```

7. **Install** `fullchain.pem` and `privkey.pem` and set `web.tls` as in
   [step 4 above](#making-your-own-self-signed-certificate), and restart Kula.

At a renewal, replace the two files, each renamed into place as the
[certbot hook](#lets-encrypt-with-certbot) does: Kula presents the new pair within about 10
seconds, without a restart. A renewal CSR may reuse the key, but a new key each time is the
better habit: a key that leaked unnoticed is of no use once it is replaced. An ACME client such
as [certbot](#lets-encrypt-with-certbot) does all of this without a CSR by hand.

## Renewal without a restart

When a client connects, Kula looks at the two files, at most once every 10 seconds, and loads
them again when they changed. When nobody connects, it looks every five minutes. A renewed certificate is presented to new connections within
about 10 seconds; connections already open keep the one they started with. The log says
`TLS certificate reloaded: for …`. A copy of the certificate already in use is loaded without
a log line.

If the files cannot be loaded, most often because the certificate and key were replaced one
after the other and do not match in between, the certificate in use stays. The log says
`Warning: TLS certificate not reloaded, the one loaded before stays in use: …` once, and Kula
tries again at each look until the pair loads.

Under the [Landlock sandbox](../dev/09-sandbox.md#the-https-certificate-webtls), Kula reads
only what it was granted at startup. Most renewals write a new file and rename it over the old
one (certbot's own files, a deploy hook like the one below, a mounted Kubernetes secret), and a
grant on a file does not cover the file that replaces it. So Kula is granted, for reading, the
**directory** holding the certificate and key, and the directory their symlinks lead into, with
everything beneath it. Kula cannot tell whose files a directory holds. It refuses only a fixed
list of directories that several services share (`/etc/ssl`, `/etc/ssl/private`,
`/etc/pki/tls`, `/etc/letsencrypt`, `/etc/letsencrypt/live`, `/etc/letsencrypt/archive`,
`/usr/share`, …), every top-level directory (`/etc`, `/srv`, `/opt`, `/tmp`), a home directory
itself, a user's runtime directory, and a world-writable one. Any other directory is opened,
and every file in it and below it becomes readable to Kula: keep nothing there but the
certificate and its key. In a refused directory only the two files as they are at startup are
readable, and Kula logs a `Warning: sandbox: …` saying so: a file rewritten in place is still
read, one renamed into place only after a restart.

## When the certificate ends

Clients refuse a certificate that has ended, and with [HSTS](#hsts) a browser offers no way past
the error. Kula looks at the date every five minutes and logs a warning when a fifth of the
certificate's lifetime is left, 14 days at most, and another when it has ended:

```
Security Warning: the TLS certificate ends on 2027-06-01. Unless it is renewed, clients will refuse it from then on.
Security Warning: the TLS certificate is not valid now: it expired on 2027-06-01. Clients will refuse it.
```

Each is logged once, and again at a restart. A certificate renewed in time brings neither: if you
see the first line, the renewal did not run, or its files did not reach Kula.

For an alert, [`/metrics`](11-prometheus.md) has the end of the certificate in use as
`kula_tls_certificate_expiry_timestamp_seconds`:

```yaml
- alert: KulaCertificateEnds
  expr: kula_tls_certificate_expiry_timestamp_seconds - time() < 7 * 86400
```

Prometheus cannot scrape Kula over HTTPS once the certificate has ended, so alert before that.

## Let's Encrypt with certbot

The packaged service runs as the `kula` user, which cannot read certbot's files: certbot keeps
`/etc/letsencrypt/live` and `/etc/letsencrypt/archive` readable by root alone. A deploy hook
installs the certificate and key in `/etc/kula/tls` each time certbot issues or renews them:

```bash
sudo tee /usr/local/sbin/kula-tls-deploy >/dev/null <<'EOF'
#!/bin/sh
# certbot deploy hook: install the certificate of $RENEWED_LINEAGE for Kula.
set -eu
dir=/etc/kula/tls
group=kula
install -d -m 0750 -o root -g "$group" "$dir"
for f in fullchain.pem privkey.pem; do
    install -m 0640 -o root -g "$group" "$RENEWED_LINEAGE/$f" "$dir/$f.new"
    mv -f "$dir/$f.new" "$dir/$f"
done
EOF
sudo chmod 0755 /usr/local/sbin/kula-tls-deploy
```

Each file is copied under a temporary name and renamed into place, so Kula never reads one half
written. Then get the certificate with the hook. `--standalone` answers Let's Encrypt's
challenge on port 80, which must be free and reachable from the internet; use `--webroot` or a
DNS plugin where a web server holds it:

```bash
sudo certbot certonly --standalone -d kula.example.com \
  --deploy-hook /usr/local/sbin/kula-tls-deploy
```

certbot runs the hook as soon as it has the certificate and keeps it in that certificate's
renewal configuration, so the hook runs again after each renewal of this certificate only (a
script in `/etc/letsencrypt/renewal-hooks/deploy/` would run for every certificate on the
host). For a certificate certbot already has, add the hook and run it once by hand:

```bash
sudo certbot reconfigure --cert-name kula.example.com --deploy-hook /usr/local/sbin/kula-tls-deploy
sudo RENEWED_LINEAGE=/etc/letsencrypt/live/kula.example.com /usr/local/sbin/kula-tls-deploy
```

`certbot reconfigure` came with certbot 2.3.0. An older certbot runs every executable file in
`/etc/letsencrypt/renewal-hooks/deploy/` after it renews any certificate, with
`RENEWED_LINEAGE` set as for a deploy hook. Put a script there that calls the hook for this
certificate alone, then run the hook once by hand as above:

```bash
sudo tee /etc/letsencrypt/renewal-hooks/deploy/kula >/dev/null <<'EOF'
#!/bin/sh
[ "$RENEWED_LINEAGE" = /etc/letsencrypt/live/kula.example.com ] || exit 0
exec /usr/local/sbin/kula-tls-deploy
EOF
sudo chmod 0755 /etc/letsencrypt/renewal-hooks/deploy/kula
```

**Without a domain.** Let's Encrypt also issues certificates for a public IP address, which every
browser trusts. With certbot 5.3 or later and the same hook:

```bash
sudo certbot certonly --standalone --preferred-profile shortlived --ip-address 203.0.113.10 \
  --deploy-hook /usr/local/sbin/kula-tls-deploy
```

The address must be reachable from the internet on port 80 (`--webroot` needs certbot 5.4, and a DNS
plugin cannot do it), so there is none for a private address such as `192.168.1.10`: use
[your own CA](#your-own-certificate-authority) there. Such a certificate lasts six days, and certbot
renews it after three: its timer has to run every day, as the packaged one does.

Set `web.tls` as [above](#turning-it-on) in `/etc/kula/config.yaml` and run
`sudo systemctl restart kula`. Renewals need nothing more: certbot's timer renews the
certificate, the hook installs it, and Kula presents it within about 10 seconds, without a
restart.

- **The host name.** You now reach Kula by its public name. With auth disabled, Kula answers
  that name only once it is in
  [`web.security.allowed_hosts`](04-configuration.md#websecurity); better,
  [enable auth](07-authentication.md): the dashboard is reachable from wherever the port is.
- **Kula running as root** (a tarball started by hand) can read certbot's files itself: point
  `cert` and `key` at `/etc/letsencrypt/live/kula.example.com/fullchain.pem` and `privkey.pem`.
  The sandbox grants that directory and the `archive` directory its links lead into.

## Port 443

The packaged systemd unit drops every capability, so Kula cannot bind a port below 1024. To
serve on 443, give it that one capability with a drop-in (`sudo systemctl edit kula`):

```ini
[Service]
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
```

and set `web.port: 443`. The sandbox still lets Kula bind its configured port and no other.
Kula does not listen on port 80, so an `http://` address without a port does not reach it: the
[redirect](#plain-http-on-the-https-port) answers plain HTTP on Kula's own port only.

## The key as a systemd credential

The key in `/etc/kula/tls` is readable by the whole `kula` group. As a
[credential](https://systemd.io/CREDENTIALS/) of the service, it is stored encrypted, with a key of
this host or its TPM, and while Kula runs only root and the service's user can read it. This needs
systemd 250 or later. Encrypt the key:

```bash
sudo install -d -m 0700 /etc/credstore.encrypted
sudo systemd-creds encrypt --name=privkey.pem privkey.pem /etc/credstore.encrypted/kula-privkey.pem
```

hand it to the service with a drop-in (`sudo systemctl edit kula`):

```ini
[Service]
LoadCredentialEncrypted=privkey.pem:/etc/credstore.encrypted/kula-privkey.pem
```

name it in `/etc/kula/config.yaml`, with the certificate where it was, and run
`sudo systemctl restart kula`:

```yaml
    cert: "/etc/kula/tls/fullchain.pem"
    key: "/run/credentials/kula.service/privkey.pem"
```

Then delete the key that is not encrypted. systemd reads the credential when the service starts, so
a renewed key needs a restart: have the [deploy hook](#lets-encrypt-with-certbot) encrypt the new
key and run `systemctl restart kula` instead of installing `privkey.pem`. Until then Kula presents
the certificate it has. certbot keeps its own copy of the key, readable by root alone, in
`/etc/letsencrypt`.

## Docker

Mount the **directory** that holds the certificate and key, not the two files: a file mounted
on its own stays the file it was when the container started, so a renewal renamed into place on
the host would never reach Kula. The image runs Kula as uid 100, gid 101, so make the directory
and files readable by group 101 (with the hook above: `dir=/srv/kula/tls` and `group=101`). On
the host, gid 101 is whichever group has that number there, and its members can read the key
too:

```bash
docker run -d --name kula --pid host --network host --cgroupns host \
  --read-only --cap-drop ALL --security-opt no-new-privileges:true \
  -v /proc:/proc:ro -v kula_data:/app/data \
  -v /srv/kula/config.yaml:/app/config.yaml:ro \
  -v /srv/kula/tls:/app/tls:ro \
  c0m4r/kula:latest
```

with, in that `config.yaml` (owned `root:101`, mode `0640`, as in
[Installation](02-installation.md#docker)):

```yaml
web:
  tls:
    enabled: true
    cert: /app/tls/fullchain.pem
    key: /app/tls/privkey.pem
```

For the [self-signed certificate](#self-signed-certificate) instead, mount nothing and leave out
`cert` and `key`: Kula keeps it in the data volume, under `/app/data/tls`, and it lasts as long
as the volume does. A container without a volume makes a new one, with a new fingerprint, at
every start.

A healthcheck written against `http://127.0.0.1:27960/health` stops passing once `web.tls` is
on: the port answers it with a [`307`](#plain-http-on-the-https-port) to `https://`, and the
probe then refuses the certificate, unless a CA it trusts issued it for `127.0.0.1`. Check
over HTTPS without verifying the certificate: the check sends nothing secret and asks only
whether Kula answers. With the image's `wget` (BusyBox), in Compose:

```yaml
    healthcheck:
      test: ["CMD", "wget", "-q", "--spider", "--no-check-certificate", "https://127.0.0.1:27960/health"]
```

or, with `docker run`,
`--health-cmd 'wget -q --spider --no-check-certificate https://127.0.0.1:27960/health'`.
`--spider` writes nothing. With `--network host`, `127.0.0.1` reaches Kula when `web.listen` is
empty, `0.0.0.0` or `127.0.0.1`; put your `web.port` in place of 27960.

## Snap

The snap's daemon runs confined: it reads only what snapd allows it, which is neither
`/etc/kula/tls` nor `/etc/letsencrypt`. Keep the certificate and key in
`/var/snap/kula/common/tls`, which it can read and which a refresh of the snap leaves in place:

```bash
sudo install -d -m 0700 /var/snap/kula/common/tls
sudo install -m 0600 fullchain.pem privkey.pem /var/snap/kula/common/tls/
```

with, in `/var/snap/kula/current/config.yaml`:

```yaml
web:
  tls:
    enabled: true
    cert: /var/snap/kula/common/tls/fullchain.pem
    key: /var/snap/kula/common/tls/privkey.pem
```

and run `sudo snap restart kula.daemon`. The daemon runs as root, so the files need no group:
with the [certbot hook](#lets-encrypt-with-certbot), set `dir=/var/snap/kula/common/tls` and
`group=root`. A renewed pair is presented [without a restart](#renewal-without-a-restart).

The [self-signed certificate](#self-signed-certificate) needs no path: leave out `cert` and
`key`, and Kula keeps it in its storage directory, `/var/snap/kula/common/data/tls`.

## Checking it

- `curl https://kula.example.com:27960/health` answers `kula is healthy`. With `-v`, curl shows
  what was agreed, e.g. `SSL connection using TLSv1.3 / TLS_AES_128_GCM_SHA256 / X25519MLKEM768`
  (the key exchange when its TLS library supports a hybrid).
- `curl -I http://kula.example.com:27960/` answers `307 Temporary Redirect` with
  `Location: https://kula.example.com:27960/`, or `400` with `redirect_http: false`.
- `curl -sI https://kula.example.com:27960/ | grep -i strict-transport` prints the
  [HSTS](#hsts) header with `hsts: true`, and nothing without.
- Prometheus scrapes with `scheme: https` (see
  [Prometheus Exporter](11-prometheus.md#scraping-over-https)).
- [`kula-scan`](16-troubleshooting.md#diagnostics-checklist) checks the result over the wire:
  TLS 1.3 only, the post-quantum key exchange, that nothing is served in the clear on the
  port, and that an `http://` page of the same host is refused as another origin.

Next: [Reverse Proxy](13-reverse-proxy.md).
