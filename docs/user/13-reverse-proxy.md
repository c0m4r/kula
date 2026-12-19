# HTTPS & Reverse Proxy

Kula serves HTTPS itself, with a certificate you give it or a self-signed one it makes
([native HTTPS](#native-https)), or plain HTTP behind a reverse proxy such as nginx, Apache,
Caddy, or Traefik that terminates TLS. Native HTTPS needs nothing else running. A proxy is the
choice when Kula has to share port 443 with other sites, live under a path, leave
authentication to the proxy, have its certificate obtained by the proxy itself (Caddy,
Traefik), or serve clients that cannot speak TLS 1.3.

The first half of this page covers native HTTPS; the rest covers the three things that matter
when proxying Kula: **base paths**, **Unix sockets**, and **the `Secure` cookie / forwarded
headers**.

## Native HTTPS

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

Over HTTPS, Kula sets the session cookie's `Secure` flag, without `trust_proxy`, which stays for
a proxy in front. A session signed in before, over plain HTTP, has a cookie without it, which
browsers send to `http://` too, in the clear. The restart that turns `web.tls` on drops those
sessions, and their users sign in once more:

```
Dropped 1 session(s) issued over plain HTTP, before web.tls was on: their cookies are sent in the clear, so their users sign in again
```

`Strict-Transport-Security` is not sent unless you ask for it: see [HSTS](#hsts).

### HSTS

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
`X-Forwarded-Proto: https` whatever `hsts` says ([below](#tls-termination-at-a-proxy)), with the
same consequences.

### Plain HTTP on the HTTPS port

Kula tells a TLS handshake from a plain HTTP request by the first byte the client sends, so the
one port takes both. With `redirect_http: true` (the default), a plain request is answered:

- **`307 Temporary Redirect`**, to the same URL over `https://`, for a `GET` or `HEAD` without an
  `Authorization` header: the same host and port, as the request named them, the same path and
  query, and an empty body. A browser that follows an old `http://` link or bookmark lands on
  the dashboard. One that still sends the session cookie it had before `web.tls` was on is
  redirected too, and signs in again: that session was dropped ([above](#native-https)).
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

### Protocol and clients

The protocol is fixed; no setting changes it:

- **TLS 1.3 only.** TLS 1.2 and older are refused. TLS 1.3 has no CBC, RC4 or 3DES suites, no
  static RSA key exchange, no renegotiation and no compression, and Go's server accepts no
  0-RTT early data, so there is nothing legacy to switch off.
- **Cipher suites:** the three of TLS 1.3, AES-128-GCM, AES-256-GCM and ChaCha20-Poly1305. Go
  picks among them.
- **Key exchange:** the hybrid post-quantum X25519MLKEM768, SecP256r1MLKEM768 and
  SecP384r1MLKEM1024 for every client that supports one, even when that costs a round trip (a
  client that sent its first key share for a classic curve is asked for the hybrid);
  X25519, P-256 and P-384 for a client without one. A client that offers none of these is
  refused. The set is Kula's own, not Go's default one. A Kula built with Go 1.27 or later
  keeps it whatever `GODEBUG` says. One built with Go 1.26, the version `go.mod` names and CI
  and the Docker image build with, still applies `GODEBUG` to it: `GODEBUG=tlsmlkem=0` in
  Kula's environment takes out all three hybrids, and a client that offers only a hybrid is
  then refused.
- **HTTP/2**, with at most 100 concurrent streams per connection, and HTTP/1.1, which the
  dashboard's WebSocket uses. No HTTP/3.

TLS 1.3 only means a client must speak TLS 1.3. Browsers have since 2018 and 2019 (Chrome 70,
Firefox 63, Safari 12.1), and so have tools built on OpenSSL 1.1.1 or later (curl, wget,
Python), Go programs such as Prometheus, and Java 11 or later. Internet Explorer cannot connect,
nor can a tool that uses Windows' own TLS before Windows 11 and Windows Server 2022, such as
PowerShell on Windows 10: Kula answers their handshake with a `protocol version` alert. For
such clients, put a [reverse proxy](#tls-termination-at-a-proxy) in front.

### Self-signed certificate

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
- 30 days before it ends, also while Kula keeps running: at the first connection after that
  point, without a restart;
- when the one kept names more than `kula.local` and `localhost`: one made by an earlier
  version of Kula, which named the host.

Nothing about the host or the configuration counts: a new host name, address or `allowed_hosts`
entry leaves the certificate as it is. A start that makes one logs why (`Made a self-signed TLS
certificate: the one kept names more than kula.local and localhost`); a renewal while Kula runs
logs `TLS certificate reloaded: …` and a `Security Note` with the new fingerprint. To have a new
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
its DNS challenge needs no port open to the internet), or a CA of your own that your devices
trust ([with a CSR](#a-certificate-from-a-certificate-authority)). Set it as `cert` and `key`,
and Kula presents it instead, leaving the files in `tls/` as they are.

### Certificate requirements

- `cert` is a PEM chain with the server's certificate first, then its intermediates in order
  toward the root (certbot's `fullchain.pem`). A self-signed root sent along is not judged:
  clients use their own copy.
- `key` is its PEM private key (PKCS #1, PKCS #8 or SEC 1), not protected by a passphrase.
- Kula refuses a weak chain: an RSA key under 2048 bits, an ECDSA key on a curve other than
  P-256, P-384 or P-521, or an MD2, MD5 or SHA-1 signature, on the server's certificate or on
  any intermediate.
- Each is a regular file of at most 1 MiB.

Keep the two files in a directory of their own that Kula's user can read: for the packaged
service, `/etc/kula/tls`, owned by root with group `kula`, the directory `0750` and the files
`0640`. A directory of their own is what lets Kula read a renewed file under its sandbox
([below](#renewal-without-a-restart)).

### Making your own self-signed certificate

Kula's own certificate names no host. One you make names the host as you reach it, so the
browser's second warning goes; the first stays, as for any self-signed certificate, until a
device is told to trust it.

1. **The key.** ECDSA P-384 is the curve current U.S. government guidance (CNSA) asks for where
   post-quantum signatures are not yet available. P-256, and RSA of 2048 bits or more, are
   accepted too (`-pkeyopt ec_paramgen_curve:P-256`, or
   `-algorithm RSA -pkeyopt rsa_keygen_bits:3072`):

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

   In `web.tls` ([above](#native-https)), set `enabled: true`,
   `cert: /etc/kula/tls/fullchain.pem` and `key: /etc/kula/tls/privkey.pem`, and restart Kula.

5. **Its fingerprint**, to compare with the one each browser shows in its warning:

   ```bash
   openssl x509 -in fullchain.pem -noout -fingerprint -sha256
   ```

Kula does not renew a certificate you made: make the next one before this one ends, and replace
the files; Kula presents it [without a restart](#renewal-without-a-restart).

### A certificate from a certificate authority

A CA that your devices already trust, a commercial one or your organization's own, signs a
certificate for your key without seeing the key: you send it a certificate signing request
(CSR), which holds the public key and the names, signed with the private key.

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

### Renewal without a restart

When a client connects, Kula looks at the two files, at most once every 10 seconds, and loads
them again when they changed. A renewed certificate is presented to new connections within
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

### Let's Encrypt with certbot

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

Set `web.tls` as [above](#native-https) in `/etc/kula/config.yaml` and run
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

### Port 443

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

### Docker

Mount the **directory** that holds the certificate and key, not the two files: a file mounted
on its own stays the file it was when the container started, so a renewal renamed into place on
the host would never reach Kula. The image runs Kula as uid 100, gid 101, so make the directory
and files readable by group 101 (with the hook above: `dir=/srv/kula/tls` and `group=101`). On
the host, gid 101 is whichever group has that number there, and its members can read the key
too:

```bash
docker run -d --name kula --pid host --network host \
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

### Checking it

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

## TLS termination at a proxy

Terminate TLS at the proxy and forward to Kula over plain HTTP (or a Unix socket). To make
Kula's session cookies set the `Secure` flag and emit [HSTS](#hsts), tell it the upstream is
HTTPS:

```yaml
web:
  listen: "127.0.0.1"  # only the proxy on this host can connect
  trust_proxy: true    # honor X-Forwarded-Proto and X-Forwarded-For from the proxy
```

Then have the proxy send `X-Forwarded-Proto: https` and `X-Forwarded-For`, as the nginx
examples below do. Without `trust_proxy`, Kula ignores both headers (so a client can't spoof
them).

With `trust_proxy` on, a client that reaches Kula's port directly sends its own
`X-Forwarded-For`: a new address on every request gives it a fresh login rate limit and puts the
address it chose in the log. Keep the listener where only the proxy reaches it: `127.0.0.1`
when the proxy runs on the same host (or a [Unix socket](#unix-socket-listener)), otherwise an
address that a firewall opens to the proxy alone.

> **`X-Forwarded-For`:** Kula uses the **rightmost** (most-trusted) address in the chain, of the
> header's last line, for rate limiting and logging; a value that is not an address counts as
> the proxy's own. The proxy must set the header: one that passes the client's own through
> lets clients pick their IP and evade the login limiter.

### A proxy in front of native HTTPS

Behind a proxy, `web.tls` is usually off. With it on, Kula serves HTTPS only, so the proxy
connects with `https://` and TLS 1.3, and should verify Kula's certificate. For nginx:

```nginx
location / {
    proxy_pass https://127.0.0.1:27960;
    proxy_http_version 1.1;
    proxy_ssl_protocols TLSv1.3;
    proxy_ssl_verify on;
    proxy_ssl_trusted_certificate /etc/nginx/kula.pem;  # Kula's certificate, or its CA's root
    proxy_ssl_verify_depth 2;
    proxy_ssl_name kula.local;                          # a name the certificate carries
    proxy_ssl_server_name on;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    # WebSocket upgrade
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
}
```

With Kula's [self-signed certificate](#self-signed-certificate), `kula.pem` is a copy of
`tls/cert.pem` and the name `kula.local`; with a certificate of your own, the root of its CA and
a name in its `subjectAltName`. `proxy_ssl_verify` is off unless set: nginx then takes whatever
certificate answers at that address, and the link to Kula is encrypted but not authenticated,
so a machine that can step into it reads the dashboard, session cookies and passwords. nginx
releases before 1.23.4 offer an upstream no TLS 1.3 unless `proxy_ssl_protocols` says so.
`trust_proxy` still makes Kula read the proxy's `X-Forwarded-For`, as above; HSTS then follows
`web.tls.hsts`, not `X-Forwarded-Proto`.

**The easy mistake:** a proxy left with `proxy_pass http://…` after `web.tls` is turned on
speaks plain HTTP to the HTTPS port. Kula answers its `GET` with the `307` to `https://` and the
request's own `Host`, which with `Host $host` is the proxy's public name: the browser follows
it back to the proxy, which asks Kula in the clear again, a redirect loop. With
`redirect_http: false` the proxy gets the `400` (or a closed connection) of
[plain HTTP on the HTTPS port](#plain-http-on-the-https-port) instead. Either way, change
`proxy_pass` to `https://`.

## The `Host` name, with auth disabled

With `auth.enabled: false` and a TCP listener, Kula answers only `Host` names that no public DNS
server can answer for (IP addresses, `localhost`, single-label and `.local`/`.lan`-style names,
the machine's hostname and `global.hostname`), as protection against DNS rebinding. A proxy
that forwards the browser's `Host` passes your public name through, so list it. Caddy, Traefik
and Cloudflare Tunnel do so by default; nginx does with `proxy_set_header Host $host`, as below:

```yaml
web:
  security:
    allowed_hosts:
      - monitoring.example.com
```

Otherwise every request is answered `403 host not allowed`, and Kula logs the refused name. A
proxy that sends the upstream address (nginx's default `Host $proxy_host`) or connects over a
`unix_socket` needs nothing. See [`web.security`](04-configuration.md#websecurity).

## Base path (sub-path hosting)

To serve Kula under a URL prefix like `https://example.com/kula/`, set:

```yaml
web:
  base_path: "/kula"
```

(or the `KULA_BASE_PATH` environment variable). Every route — UI, API, WebSocket, `/metrics`,
`/health` — is then served under that prefix. Configure your proxy to **forward the prefix
intact** (do *not* strip it). Example nginx:

```nginx
location /kula/ {
    proxy_pass http://127.0.0.1:27960;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    # WebSocket upgrade
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
}
```

## Unix socket listener

Instead of a TCP port, Kula can listen on a Unix domain socket — ideal when the proxy runs on
the same host:

```yaml
web:
  unix_socket: /run/kula/kula.sock
  unix_socket_mode: "0660"   # octal permissions on the socket file
  trust_proxy: true          # a socket peer has no address: tell clients apart by X-Forwarded-For
```

When `unix_socket` is set, the TCP listener is **not** opened. If `unix_socket_mode` cannot be
applied to the socket, Kula removes it and refuses to start rather than serve a socket with
other permissions. Without `trust_proxy` every
client shares one login rate limit, so a few wrong passwords from anyone lock everyone out
(Kula warns about this at startup). Point nginx at the socket:

```nginx
upstream kula { server unix:/run/kula/kula.sock; }
server {
    location / {
        proxy_pass http://kula;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}
```

A tiny stdlib-only test proxy is provided at
[`addons/reverse_proxy.py`](../../addons/reverse_proxy.py) for verifying the Unix socket
listener end-to-end (including WebSocket upgrades) without nginx:

```bash
./addons/reverse_proxy.py --listen 127.0.0.1:8080 --socket /run/kula/kula.sock
```

## Cross-origin / iframe embedding

By default Kula refuses to be framed and rejects cross-origin requests. To embed it elsewhere,
relax the security toggles:

```yaml
web:
  security:
    frame_protection: false      # allow <iframe> embedding
    allowed_origins:
      - https://dashboard.example.com
```

With `allowed_origins` set, CORS headers are sent to matching origins, those origins pass
origin validation, and session cookies switch to `SameSite=None; Secure` (which requires
HTTPS, i.e. TLS or `trust_proxy` + `X-Forwarded-Proto: https`). See the
[Security Model](../dev/08-security.md) for the full behavior.

## Health checks

Point your proxy/load-balancer health checks at:

```
/health
/status
```

Both return `200 OK` with body `kula is healthy`. They remain available even when `web.ui` is
disabled.

Next: [CLI Reference](14-cli-reference.md).
