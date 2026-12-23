# Troubleshooting

Common problems and how to resolve them. For anything not covered here, check the project
[wiki](https://github.com/c0m4r/kula/wiki) and [issues](https://github.com/c0m4r/kula/issues).

## Kula won't write data / falls back to `~/.kula`

The default storage directory is `/var/lib/kula`. If Kula can't write there (permissions), it
**falls back to `~/.kula`** and logs it. Either:

- Run as a user who owns `/var/lib/kula` (the distro packages create the `kula` user), or
- Set `storage.directory` (or `KULA_DIRECTORY`) to a writable path.

Check current storage health:

```bash
kula inspect
```

## Landlock sandbox messages at startup

```
Landlock not supported or disabled by kernel (skipping sandbox enforcement): ...
```

The Landlock LSM requires **kernel 5.13+** (and Landlock enabled in the kernel). On older
kernels Kula keeps running **without** the sandbox — it is a hardening layer, not a requirement.
To get full confinement, run on a newer kernel: the `Landlock sandbox enforced (ABI vN confines
…; not confined: …)` line says what the running kernel's ABI confines. See
[Landlock Sandbox](../dev/09-sandbox.md).

```
Warning: sandbox: applications.postgres.host: ... (left out of the sandbox)
```

A path in the config that the sandbox cannot grant, for example a PostgreSQL `host` that is a
file rather than the socket directory, or a `web.unix_socket` whose directory does not exist.
Kula starts under the rest of the sandbox, but what that setting names stays unreachable: fix it
and restart Kula.

```
Warning: Landlock sandbox not enforced, Kula runs unconfined: ...
```

The kernel has Landlock but refused Kula's ruleset, typically because a container or snap
syscall filter denies a Landlock call. Kula keeps running without the sandbox. Allow the
`landlock_*` syscalls in that filter to get the confinement back.

## Dashboard loads but shows no live data

- Check the WebSocket isn't blocked. Behind a reverse proxy, make sure you forward the
  `Upgrade`/`Connection` headers, and the `Host` header as the browser sent it: the log says
  `WebSocket upgrade blocked: Origin (…) does not match Host (…)` when it differs (see
  [Reverse Proxy](13-reverse-proxy.md#tls-termination-at-a-proxy)).
- If you set `web.security.origin_validation: true` (default) and access Kula from a different
  origin, the WebSocket upgrade is rejected (CSWSH protection). Add the origin to
  `allowed_origins`.
- Per-IP WebSocket connections are capped (default 5). Close stale tabs or raise
  `max_websocket_conns_per_ip`.
- `Warning: connections from <address> are refused` in the log: that address has as many
  [connections open](04-configuration.md#open-connections) as one may. When many people reach
  Kula through it (NAT, a proxy without `trust_proxy`, Docker's port forwarding), raise
  `max_websocket_conns_per_ip`, or set `trust_proxy` behind a proxy.
- `Warning: requests from <address> are refused`, and requests that fail in the browser
  (`ERR_HTTP2_PROTOCOL_ERROR` in Chromium, or a `503`): that address has as many requests in
  progress as it may have connections. The same settings raise that limit.

## Can't log in / locked out

- Login is rate-limited over a **5-minute window**: **5 attempts per username *and* IP**,
  and **15 attempts per IP** overall. Wait ~5 minutes after repeated failures. Over IPv6 the
  limits count a whole /64 network, so machines sharing one share them.
- A `kula-scan -aggressive` run spends the whole per-IP limit on purpose: logins from the
  scanning machine's address are refused for about five minutes after it.
- Regenerate the hash with `./kula hash-password` if you're unsure of the password, and make
  sure both `password_hash` **and** `password_salt` are pasted.
- Make sure the `web.auth.argon2` parameters at hash-generation time match those in the
  running config.
- Behind a reverse proxy, a sign-in answered `403 invalid origin` (the browser's network tab
  shows it, and Kula's access log as `[API] … POST /api/login 403`) means the proxy does not
  forward the `Host` header as the browser sent it, port included, or serves the page at
  `http://` in front of `web.tls`: see
  [Reverse Proxy](13-reverse-proxy.md#tls-termination-at-a-proxy).

## Application metrics show zeros or are missing

- **nginx/Apache2:** verify the status URL is reachable from the Kula host
  (`curl http://localhost/status`). The sandbox only allows the configured port.
- **PostgreSQL/MySQL:** confirm the monitoring user has the required grants (see
  [Application Monitoring](08-application-monitoring.md)). Replication metrics need extra
  grants and otherwise degrade silently to zero.
- **Containers:** if you see metrics but no names, Kula is in `cgroups` fallback mode — give
  it access to the Docker/Podman socket (`socket_path`) for name mapping. That access is root on
  the host: see the warning in
  [Application Monitoring](08-application-monitoring.md#containers-docker--podman) first.
  If Kula itself runs in a container and lists every container at zero, or none at all, it
  has a cgroup namespace of its own: start it with `--cgroupns host` (`cgroup: host` in
  Compose). The log names it: `Kula runs in a container with a cgroup namespace of its own`.
- Enable `web.logging.level: debug` to see collector auto-discovery details.

## GPU not detected (especially NVIDIA)

NVIDIA monitoring may require extra setup (Kula reads from an `nvidia.log` CSV file produced by
a helper). See [`scripts/nvidia-exporter.sh`](../../scripts/nvidia-exporter.sh) and the wiki
[GPU monitoring page](https://github.com/c0m4r/kula/wiki/GPU-monitoring). AMD/Intel GPUs are
read directly from sysfs and usually work out of the box.

## High memory usage

Very coarse Tier 1/Tier 2 resolutions force Kula to buffer many samples in memory before each
aggregation flush. Stick close to the default tier resolutions (`1s` / `1m` / `5m`). The tier
validator caps the ratio between adjacent tiers (300:1) for this reason.

## Wrong / merged mount points in containers

Use `collection.mounts_detection` (or `KULA_MOUNTS_DETECTION`):

- `host` — only host mounts (`/proc/1/mounts`).
- `self` — only the container's own mounts (`/proc/self/mounts`).
- `auto` — merge both (default).

## Port already in use

Change `web.port` / `KULA_PORT`, or switch to a Unix socket with `web.unix_socket`.

## HTTPS (`web.tls`)

Setup and background: [HTTPS](17-https.md).

```
Client sent an HTTP request to an HTTPS server.
```

A plain `http://` request reached the port where Kula serves HTTPS, and was not one Kula
redirects: it was not a `GET` or `HEAD`, or it carried an `Authorization` header (a Prometheus
bearer token, a script's password), or `web.tls.redirect_http` is `false`. Use `https://`, and
replace a token or password sent this way: it crossed the network in the clear before the
`400`. A browser that opens an `http://` address gets a `307` redirect to `https://` instead,
and so does a health check or scraper that sends no credentials (the access log shows these as
`[HTTP] … 307`); point those at `https://` too, as their first request still crosses the
network in the clear. See
[Plain HTTP on the HTTPS port](17-https.md#plain-http-on-the-https-port).

**Too many redirects behind a reverse proxy**, or that `400` on every page: the proxy still
connects to Kula with `http://` after `web.tls` was turned on. Point it at `https://`
([A proxy in front of native HTTPS](13-reverse-proxy.md#a-proxy-in-front-of-native-https)).

```
Web server error: web.tls: making a self-signed certificate in /var/lib/kula/tls: …
```

With neither `web.tls.cert` nor `web.tls.key`, Kula makes its own certificate in `tls/` in the
storage directory, created `0700`, and the reason after the colon says why it could not write
there. Kula's user must be able to write `storage.directory` (for the packages,
`/var/lib/kula`, `kula:kula 0750`) and `tls/` in it. A `tls/` made by another user, as when
`sudo kula serve` was run once by hand, stays theirs, and Kula's user cannot write it
(`open /var/lib/kula/tls/cert.pem.new: permission denied`): give it back, then restart Kula.

```bash
sudo chown -R kula:kula /var/lib/kula/tls
```

**You are signed out after turning `web.tls` on** (`Dropped N session(s) issued over plain
HTTP, before web.tls was on: …` in the log): a session signed in over plain HTTP has a cookie
without `Secure`, which browsers also send in the clear, so Kula does not keep it. Sign in once
more. The upgrade to 0.23.0 does the same behind a proxy that serves HTTPS (`trust_proxy`),
without a line in the log: the session cookie has
[another name](07-authentication.md#cookie-name-and-flags) there now.

**The browser warns about the certificate** (`NET::ERR_CERT_AUTHORITY_INVALID`,
`SEC_ERROR_UNKNOWN_ISSUER`, and the like): with neither `cert` nor `key`, Kula presents a
[self-signed certificate](17-https.md#self-signed-certificate), which no browser
trusts. Accept it only when the SHA-256 fingerprint the browser shows is the one Kula logs at
startup (`Security Note: web.tls names no certificate, … the SHA-256 fingerprint …`). To have
no warning at all, give Kula a certificate from a
[CA of your own](17-https.md#your-own-certificate-authority) that the browser trusts. When the
warning comes back for a certificate you accepted, compare again: browsers forget an accepted
certificate after a while, and Kula may have made a new one, which its log shows as
`Made a self-signed TLS certificate: …` at a start, or as `TLS certificate reloaded: …`
followed by `Security Note: Kula made a new self-signed certificate, …` while running. A
fingerprint that is not the latest one in Kula's log is not Kula's certificate: do not accept
it.

**The certificate does not name the address in the browser's address bar**
(`NET::ERR_CERT_COMMON_NAME_INVALID`, `SSL_ERROR_BAD_CERT_DOMAIN`, curl's
`no alternative certificate subject name matches target`): the startup line
`TLS 1.3 only, with the certificate for …` lists what it names. Kula's self-signed certificate
names `kula.local` and `localhost` only, on purpose: it must not tell whoever reaches the port
the machine's name or addresses, and no setting adds one. The warning comes with the one above
and is accepted with it, after the fingerprint check. A client that verifies the certificate
asks for `kula.local` ([how](17-https.md#self-signed-certificate)). For a certificate
that names your host, [make one](17-https.md#making-your-own-self-signed-certificate)
or [get one from a CA](17-https.md#a-certificate-from-a-certificate-authority).

**Another service on the same host name no longer opens over `http://`, or `http://` does not
come back after `web.tls` was turned off**: the browser stored Kula's
[HSTS](17-https.md#hsts) header (`web.tls.hsts: true`, or `Strict-Transport-Security`
from a proxy with `trust_proxy`), and uses HTTPS only for that name, its subdomains and every
port, for a year. Clear the browser's HSTS entry for the name; turning `hsts` off stops new
browsers from storing it, not those that have.

**The live stream does not connect over HTTPS**, and the log says
`WebSocket upgrade blocked: Origin (http://kula.lan:27960) is not https, and the request came
over HTTPS`, or a `POST` gets `403 invalid origin`: the page was loaded from `http://`, which
over HTTPS is another origin ([CSRF protection](07-authentication.md#csrf-protection)). Open
the dashboard at `https://`. A reverse proxy in front of `web.tls` must serve it at `https://`
too ([A proxy in front of native HTTPS](13-reverse-proxy.md#a-proxy-in-front-of-native-https)).

```
Web server error: web.tls.key: open /etc/kula/tls/privkey.pem: permission denied
```

Kula's user cannot read the file, and Kula exits. For the packaged service, make the directory
and both files readable by the `kula` group (in Docker, group `101`):

```bash
sudo chown root:kula /etc/kula/tls /etc/kula/tls/fullchain.pem /etc/kula/tls/privkey.pem
sudo chmod 0750 /etc/kula/tls
sudo chmod 0640 /etc/kula/tls/fullchain.pem /etc/kula/tls/privkey.pem
```

certbot's own `/etc/letsencrypt/live` is readable by root alone: copy the files out with a
[deploy hook](17-https.md#lets-encrypt-with-certbot).

```
Web server error: web.tls.cert … with web.tls.key …: tls: private key does not match public key
```

The key belongs to another certificate, or (`PEM inputs may have been switched`) `cert` and
`key` name each other's file; a `cert` whose first certificate is not the server's (an
intermediate first) fails the same way. A message ending in `2048 bits is the least Kula
presents`, `SHA-256 is the least Kula presents` or `a curve TLS 1.3 does not sign with` means
the certificate, or an intermediate, is too weak for Kula to present
([requirements](17-https.md#certificate-requirements)): get a new one with a new key, for
instance [ECDSA P-384](17-https.md#a-certificate-from-a-certificate-authority).
`web.tls.key: … is not a regular file` names a directory, FIFO or device where the file should
be. `web.tls.key … is protected by a passphrase` is a key Kula cannot read, as it has no way to
ask for the passphrase: write the key without one, readable by Kula alone
(`openssl pkey -in privkey.pem -out privkey-plain.pem`, which asks for it once). A
`Failed to load config: web.tls…` error names a missing, relative or conflicting setting.

```
Security Warning: the TLS certificate is not valid now: it is not valid until 2027-06-01. Clients will refuse it. Kula made it when this host's clock was ahead, or the clock is behind now. If the clock is right, delete /var/lib/kula/tls and restart Kula, which makes a new one.
```

Kula's [self-signed certificate](17-https.md#self-signed-certificate) begins an hour before the
time the host's clock showed when it was made. Kula does not replace it at a start, because it
cannot tell a clock that was ahead then from one that is behind now, as that of a machine
without a clock battery is until it is synchronised. Check the clock (`timedatectl`), then do as
the line says; browsers warn about the new fingerprint once more.

```
Security Warning: the TLS certificate ends on 2027-06-01. Unless it is renewed, clients will refuse it from then on.
```

The certificate in use is [near its end](17-https.md#when-the-certificate-ends) and no renewed one
has reached Kula. Check that the renewal ran (`certbot certificates`) and that it replaced the
files `web.tls` names.

**A renewed certificate is not presented.** Kula looks at the files when a client connects, at
most every 10 seconds, and every five minutes when none does; a browser tab may keep the connection it opened before. Check
the log:

- `TLS certificate reloaded: …` — the new certificate is in use.
- `Warning: TLS certificate not reloaded, the one loaded before stays in use: …` — the new
  files cannot be loaded, for the reason given; Kula tries again at each look.
- That warning ending in `permission denied`, after a startup line
  `Warning: sandbox: web.tls.cert … is in …, a directory other files share` — the sandbox lets
  Kula read only the files that were there at startup, not one renamed into their place. Move
  the certificate and key into a directory of their own, such as `/etc/kula/tls`, and restart
  Kula once.
- No line at all in Docker: mount the directory holding the files, not the files themselves.

**Chrome says `ERR_SSL_VERSION_OR_CIPHER_MISMATCH`**, and so do Edge, Brave and the other
browsers built on it, while curl connects: the certificate has a P-521 or Ed25519 key, which
they do not accept, and Kula's log says so at startup (`Warning: not every browser opens the
dashboard with the TLS certificate: …`). Firefox refuses the Ed25519 one too. Chrome's
`ERR_CERT_INVALID` for a certificate from a CA it trusts is a chain signed with Ed25519, or a
name the CA is not allowed to sign for (its
[name constraints](17-https.md#your-own-certificate-authority)). Firefox alone refusing is a
post-quantum ML-DSA key or signature. Get a certificate with a P-256, P-384 or RSA key, in a
chain signed with ECDSA or RSA ([key types](17-https.md#key-types)).

**Another error about the certificate**, such as `ERR_CERT_AUTHORITY_INVALID` or
`SEC_ERROR_UNKNOWN_ISSUER` for one from a CA the browser knows, `ERR_SSL_KEY_USAGE_INCOMPATIBLE`
in Chrome, or a `MOZILLA_PKIX_ERROR_…` in Firefox: Kula's log names the cause at startup
(`Warning: the TLS certificate …`), most often `cert.pem` in the place of `fullchain.pem`. See
[Certificate requirements](17-https.md#certificate-requirements).

**Kula does not start with an ML-DSA key** (`tls: failed to parse private key: x509: ML-DSA
private keys with both seed and expanded key are not supported`): the key file is in the form
`openssl genpkey` writes by default, which
`openssl pkey -in old.pem -provparam ml-dsa.output_formats=seed-only -out privkey.pem`
converts. See [Post-quantum](17-https.md#post-quantum).

**An old client cannot connect** (curl and other OpenSSL tools say
`tlsv1 alert protocol version`; others a generic handshake failure): Kula speaks TLS 1.3 only,
and no setting changes that. Update the
client, or put a [reverse proxy](13-reverse-proxy.md#tls-termination-at-a-proxy) in front for
it. Failed handshakes are logged only at `web.logging.level: debug`, as
`http: TLS handshake error from <address>: …`.

## Diagnostics checklist

1. `kula --version` — confirm the version.
2. `kula inspect` — confirm storage is healthy and growing.
3. `curl localhost:27960/health` — confirm the server is up (with `web.tls`,
   `curl https://<name>:27960/health`; for Kula's self-signed certificate,
   `curl --cacert kula.pem https://localhost:27960/health` with a copy of
   `<storage.directory>/tls/cert.pem` as `kula.pem`, or from another machine
   [as `kula.local`](17-https.md#self-signed-certificate)).
4. Raise `web.logging.level` to `debug` and watch the logs.
5. Run [`kula-scan`](../../cmd/kula-scan/README.md) against the instance to verify the security
   posture of your deployment. The packages, tarballs and Docker image do not include it: each
   release ships it per architecture as `kula-scan-linux-<version>-<arch>.gz` (`amd64`,
   `arm64`, `riscv64`), listed in the release's `CHECKSUMS.sha256.txt`. Take the release that
   matches `kula --version`:

   ```bash
   wget https://github.com/c0m4r/kula/releases/download/<version>/kula-scan-linux-<version>-amd64.gz
   wget https://github.com/c0m4r/kula/releases/download/<version>/CHECKSUMS.sha256.txt
   sha256sum -c --ignore-missing CHECKSUMS.sha256.txt && gunzip -c kula-scan-linux-<version>-amd64.gz > kula-scan
   chmod +x kula-scan
   ./kula-scan http://localhost:27960
   ```

   Over [HTTPS](17-https.md), name what the deployment must hold with
   `-expect`, and a finding that contradicts it fails the scan:

   ```bash
   ./kula-scan -expect tls,tls13,pq,hsts https://kula.example.com:27960
   ```

   `tls` wants a certificate clients trust (`TLS-004`), `tls13` TLS 1.3 only (`TLS-005`), `pq`
   a post-quantum key exchange agreed (`TLS-006`), and `hsts` the `Strict-Transport-Security`
   header (`HDR-008`), which Kula sends only with `web.tls.hsts: true`. The scan also checks
   that nothing is served in the clear on the HTTPS port (`TLS-007`), that an HTTP/2
   connection bounds its requests (`TLS-008`), and that an `http://` page of the same host is
   refused as another origin (`CSRF-005`, `WS-003`).

   With Kula's self-signed certificate, give the scanner a copy of it to trust in
   `SSL_CERT_FILE`, with `SSL_CERT_DIR` set to an empty directory, so that it trusts that
   certificate and no system root (`SSL_CERT_FILE` alone adds the roots of `/etc/ssl/certs`).
   Name the target as the certificate does: `localhost` on the same machine, `kula.local` from
   another, through a hosts-file entry or `-connect`:

   ```bash
   mkdir -p empty-roots
   export SSL_CERT_FILE=$PWD/kula.pem SSL_CERT_DIR=$PWD/empty-roots
   ./kula-scan -expect tls,tls13,pq https://localhost:27960
   ./kula-scan -expect tls,tls13,pq -connect 192.0.2.10:27960 https://kula.local:27960
   ```

   `-insecure` skips the scanner's verification instead, and `TLS-004` then warns that the
   certificate does not lead to a trusted root. It also gives up what verification protects:
   with `-username` and a password, or `-metrics-token`, the scanner sends those credentials
   over a connection it did not authenticate, to whoever answered at that address.
