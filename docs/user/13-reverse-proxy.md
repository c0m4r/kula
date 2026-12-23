# Reverse Proxy

Kula runs behind a reverse proxy such as nginx, Apache, Caddy or Traefik that terminates TLS,
shares port 443 with other sites, puts Kula under a path, or does the authentication. Without
one, Kula serves [HTTPS itself](17-https.md).

This page covers what matters when proxying Kula: **forwarded headers and the `Secure`
cookie**, the **`Host` name**, **base paths** and **Unix sockets**.

## TLS termination at a proxy

Terminate TLS at the proxy and forward to Kula over plain HTTP (or a Unix socket). To make
Kula's session cookies set the `Secure` flag, give them the
[name browsers protect](07-authentication.md#cookie-name-and-flags) and emit
[HSTS](17-https.md#hsts), tell it the upstream is HTTPS:

```yaml
web:
  listen: "127.0.0.1"  # only the proxy on this host can connect
  trust_proxy: true    # honor X-Forwarded-Proto and X-Forwarded-For from the proxy
```

Then have the proxy send `X-Forwarded-Proto: https` and `X-Forwarded-For` for every path, as
the nginx examples below do. Without `trust_proxy`, Kula ignores both headers (so a client can't spoof
them).

With `trust_proxy` on, a client that reaches Kula's port directly sends its own
`X-Forwarded-For`: a new address on every request gives it a fresh login rate limit and puts the
address it chose in the log. Keep the listener where only the proxy reaches it: `127.0.0.1`
when the proxy runs on the same host (or a [Unix socket](#unix-socket-listener)), otherwise an
address that a firewall opens to the proxy alone.
[`kula-scan`](../../cmd/kula-scan/README.md) `-aggressive -expect untrusted-xff`, run against
the address clients use, fails when a header of their own gets that far.

> **`X-Forwarded-For`:** Kula uses the **rightmost** (most-trusted) address in the chain, of the
> header's last line, for rate limiting and logging; a value that is not an address counts as
> the proxy's own. The proxy must set the header: one that passes the client's own through
> lets clients pick their IP and evade the login limiter.

> **`Host`:** the proxy must forward the `Host` header as the browser sent it, port included.
> With `origin_validation` on (the default), Kula compares it with the `Origin` of a sign-in,
> of every other request that changes something and of the live stream's WebSocket, and
> refuses one that differs: sign-in answers `403 invalid origin`, and the dashboard gets no
> live data (`WebSocket upgrade blocked: Origin (…) does not match Host (…)` in the log).
> Caddy and Traefik forward it to an `http://` upstream by default. nginx sends the upstream's
> address unless told otherwise: set `proxy_set_header Host $http_host`, as the examples here
> do. `$host` leaves the port out, which fits only a proxy on port 443.

### A proxy in front of native HTTPS

Behind a proxy, `web.tls` is usually off. With it on, Kula serves HTTPS only, and the proxy
has three things to do:

- **Connect with `https://` and TLS 1.3, and verify Kula's certificate.** With Kula's
  [self-signed certificate](17-https.md#self-signed-certificate), the proxy trusts a copy of
  `tls/cert.pem` and asks for the name `kula.local`; with a certificate of your own, the root
  of its CA and a name in its `subjectAltName`.
- **Forward the browser's `Host`**, as [above](#tls-termination-at-a-proxy). Caddy does not, to
  an `https://` upstream, unless told to.
- **Serve HTTPS to browsers too.** Over its own HTTPS, Kula marks the session cookie `Secure`
  and takes a page loaded from `http://` for another origin. A dashboard the proxy serves at
  `http://` cannot sign in (`403 invalid origin`) and gets no live data, whatever headers the
  proxy sends. A proxy that serves plain HTTP goes with `web.tls` off.

For nginx:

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
    proxy_set_header Host $http_host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    # WebSocket upgrade
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
}
```

`proxy_ssl_verify` is off unless set: nginx then takes whatever certificate answers at that
address, and the link to Kula is encrypted but not authenticated, so a machine that can step
into it reads the dashboard, session cookies and passwords. nginx releases before 1.23.4 offer
an upstream no TLS 1.3 unless `proxy_ssl_protocols` says so.

For Caddy, with `/etc/caddy/kula.pem` and `kula.local` standing for the same two things:

```caddy
kula.example.com {
    reverse_proxy https://127.0.0.1:27960 {
        header_up Host {hostport}
        transport http {
            tls_trust_pool file /etc/caddy/kula.pem
            tls_server_name kula.local
        }
    }
}
```

Caddy verifies the upstream's certificate unless told not to, and sets `X-Forwarded-For` and
`X-Forwarded-Proto` itself. To an `https://` upstream it sends the upstream's address as `Host`
(Caddy 2.11), and sign-in then answers `403 invalid origin`: `header_up Host {hostport}` sends
the browser's instead. `{host}` leaves the port out, as nginx's `$host` does.

With either proxy, `trust_proxy` still makes Kula read the proxy's `X-Forwarded-For`, as
[above](#tls-termination-at-a-proxy); HSTS then follows `web.tls.hsts`, not `X-Forwarded-Proto`.

**The easy mistake:** a proxy left with `proxy_pass http://…` after `web.tls` is turned on
speaks plain HTTP to the HTTPS port. Kula answers its `GET` with the `307` to `https://` and the
request's own `Host`, which is the proxy's public name: the browser follows it back to the
proxy, which asks Kula in the clear again, a redirect loop. With `redirect_http: false` the
proxy gets the `400` (or a closed connection) of
[plain HTTP on the HTTPS port](17-https.md#plain-http-on-the-https-port) instead. Either way,
change `proxy_pass` to `https://`, and keep serving browsers over HTTPS.

## The `Host` name, with auth disabled

With `auth.enabled: false` and a TCP listener, Kula answers only `Host` names that no public DNS
server can answer for (IP addresses, `localhost`, single-label and `.local`/`.lan`-style names,
the machine's hostname and `global.hostname`), as protection against DNS rebinding. A proxy
that forwards the browser's `Host`, as it [must](#tls-termination-at-a-proxy), passes your
public name through, so list it:

```yaml
web:
  security:
    allowed_hosts:
      - monitoring.example.com
```

Otherwise every request is answered `403 host not allowed`, and Kula logs the refused name. A
proxy that connects over a `unix_socket` needs no entry. See
[`web.security`](04-configuration.md#websecurity).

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
    proxy_set_header Host $http_host;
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
        proxy_set_header Host $http_host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}
```

As installed by the packages, only root and the `kula` group reach `/run/kula`, so the user the
proxy runs as (`www-data` or `nginx`, for example) needs that group.

> **The `kula` group reads Kula's secrets too:** `/etc/kula/config.yaml`, with the password
> hashes, the Prometheus token and the database passwords, and the TLS key in `/etc/kula/tls`,
> if one is there. Whoever takes over the proxy, or another site it runs as the same user, has
> them as well. To keep them from it, leave `unix_socket` out and have the proxy connect to
> [`127.0.0.1`](#tls-termination-at-a-proxy): that needs no group, but every user of the host can
> then connect to Kula's port.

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
