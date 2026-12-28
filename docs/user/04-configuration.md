# Configuration

All settings live in `config.yaml`. Kula looks for it via the `-config` flag (default
`config.yaml` in the working directory). A fully-commented template is shipped as
[`config.example.yaml`](../../config.example.yaml); copy it and edit.

Every section is optional — omitted settings fall back to built-in defaults. A setting Kula
does not know, such as a misspelled key, stops it from starting, with an error naming the line
(`line 5: unknown setting "enable"`): ignored, `web.auth.enable: true` would have left
authentication off without a word.

If you start Kula with an explicit `-config <path>` that doesn't exist yet, Kula seeds that
path from the packaged example config (the same `config.example.yaml`, embedded in the binary
at build time) and logs a warning, rather than refusing to start. The file is written with
`0600` permissions; edit it and restart to apply your settings. If the file cannot be created
there (its directory does not exist, or is not writable) or cannot be read, Kula refuses to
start with an error naming the path: an explicit `-config` never falls back to built-in
defaults, which would serve without authentication.

## The settings without the comments

Most lines of the example are comments. To read only what it sets, or to keep a short file,
drop the lines that hold nothing but a comment, and the blank ones:

```bash
grep -vE '^[[:space:]]*(#|$)' config.example.yaml
```

A setting that has a comment after it keeps the comment. To remove those too:

```bash
sed -E '/^[[:space:]]*#/d; s/[[:space:]]+#.*$//; /^[[:space:]]*$/d' config.example.yaml
```

Both print the result: redirect it to another file (`> config.yaml`), never onto the file
being read, which would empty it. They work on your own config as well, such as
`/etc/kula/config.yaml`, which root and the `kula` group can read; the packages keep the
example beside it, as `/etc/kula/config.example.yaml`.

- Do not drop every line that has a `#` in it, as `grep -v '#'` does. Some settings carry a
  comment on their own line (`session_max_lifetime: 168h # …`), and the setting would go with
  it: Kula then runs with the default for it, without a word.
- The `sed` command takes a `#` after a space for the start of a comment, as YAML does, but
  it does not know quotes: of `password: "top #secret"` it keeps `password: "top`, and Kula
  refuses to start on that line. If a value of yours holds a space and a `#`, use the `grep`
  command.

## Environment variable overrides

A handful of settings can be overridden by environment variables, which take precedence over
the file. These are handy for containers and quick tweaks:

| Variable | Overrides | Notes |
|----------|-----------|-------|
| `KULA_DIRECTORY` | `storage.directory` | Where tier files are written |
| `KULA_LOGLEVEL` | `web.logging.level` | `access`, `perf`, `debug`; empty disables logging |
| `KULA_LISTEN` | `web.listen` | Bind address |
| `KULA_PORT` | `web.port` | Bind port |
| `KULA_UNIX_SOCKET` | `web.unix_socket` | Listen on a Unix socket instead of TCP |
| `KULA_MOUNTS_DETECTION` | `collection.mounts_detection` | `auto`, `host`, or `self` |
| `KULA_BASE_PATH` | `web.base_path` | URL sub-path prefix |
| `KULA_POSTGRES_PASSWORD` | `applications.postgres.password` | Injected safely (escaped) |
| `KULA_MYSQL_PASSWORD` | `applications.mysql.password` | MySQL password override |

---

## `global`

```yaml
global:
  hostname: ""                 # Override reported hostname (default: system hostname)
  show_system_info: true       # Show OS/kernel/architecture and current hardware inventory
  show_system_details: false   # Also show storage, network, devices and sensors
  show_version: true           # Show Kula version in UI
  default_theme: auto          # Web UI theme: light, dark, or auto
  easter_egg: true             # Show the Zombie Processes button in the UI
  game_score_url: ""           # Optional http(s) URL that receives the game's final score
```

When `show_system_info` is `false`, OS/Kernel/Arch are reported as "Hidden", the System Info
button is hidden, and `/api/system-info` returns 404. When enabled, the inventory includes
readable hardware identifiers (such as serial numbers) and mount details. The endpoint uses the
same authentication setting as the rest of the dashboard.

`show_system_details` is **off** by default and narrows that inventory. While it is disabled the
System Info page reports only the host profile, processor, memory and uptime, and the Storage,
Network, Connected devices and Sensors tabs, their overview summaries, the GPU and warmest-sensor
readings, and the matching `/api/system-info` entries are omitted. IP and MAC addresses are never
collected, regardless of this option.

When `game_score_url` is set, the Zombie Processes easter egg POSTs the final score as
`{"score": <n>}` to that URL when a game ends (a run abandoned with Restart is not sent), and its
origin is added to the `connect-src` CSP directive of the game page only. The URL must use http
or https and must not carry credentials or a fragment.

---

## `collection`

```yaml
collection:
  interval: 1s            # 1s, 2s, 5s, 10s, 15s, or 30s
  mounts_detection: auto  # auto | host | self
  # disk_temp_interval: 10s     # how often disk temperatures are read
  # power_supply_interval: 10s  # how often batteries and other power supplies are read
  # process_interval: 5s        # how often processes are counted
  # devices: ["wwid:eui.0011223344556677"]  # override auto-detected disks; prefer the
  #                                   # persistent IDs printed by `kula disks`
  #                                   # (legacy kernel names still work; a partition is
  #                                   # "<disk-id>:part:<number>")
  # mountpoints: ["/", "/mnt/data"]  # override auto-detected filesystems
  # interfaces: ["eth0", "wlan0"]    # override auto-detected NICs
```

- **`interval`** must be one of the allowed values and **must match Tier 0's resolution**.
- **`mounts_detection`** controls how mount points are discovered:
  - `auto` — merges host and container mounts (detects namespaces).
  - `host` — reads only `/proc/1/mounts` (host-level visibility).
  - `self` — reads only `/proc/self/mounts` (container-level visibility).
- **`disk_temp_interval`** and **`power_supply_interval`** set how often disk temperatures
  and power supplies (batteries, UPS) are read. Both default to `10s`, or to `interval` when
  that is longer, and must be a multiple of `interval`. The samples in between repeat the last
  reading, so these charts move in steps. Reading an NVMe drive's temperature sends it a SMART
  command, which can keep the drive out of its deeper idle states, and reading a laptop battery
  takes tens of milliseconds in its embedded controller. Set either to `interval` to read on
  every sample. A drive or battery that stops answering cannot delay the other metrics: it
  keeps its last reading for three of its intervals, then drops out of the sample until it
  answers again, with a log line each way. The System Info page reads its sensors and power
  supplies no more often than these intervals, and not at all while `show_system_details` is off.
- **`process_interval`** sets how often processes and threads are counted, in the TUI too. It
  defaults to `5s`, rounded down to a multiple of `interval` (`4s` at `2s`), or to `interval`
  when that is longer, and must be a multiple of `interval`. The samples in between repeat the
  last count. Counting opens a file for every process, which is most of what a sample costs, so
  a longer interval saves the most CPU on hosts with many processes. Set it to `interval` to
  count on every sample and catch processes that run or block only briefly.
- The `devices`/`mountpoints`/`interfaces` lists let you pin exactly what is monitored,
  bypassing auto-discovery. Write a mount point as its real path (`"/mnt/my disk"`), not in
  the escaped form `/proc/mounts` shows (`/mnt/my\040disk`).
- Network filesystems (NFS, CIFS) are monitored too. If one stops answering (its server is
  gone), it cannot delay the other metrics: it keeps its last reading for three intervals (at
  least 3 s), then drops out of the sample until it answers again, with a log line each way.
- **`devices`** entries may be persistent disk IDs (as printed by `kula disks` or exposed as
  `disk.devices[].id` in `/api/current`) or legacy kernel names. Kula tracks disks by hardware
  identity, so a persistent ID follows the drive across reboots and renames, while a kernel name
  selects whatever drive currently carries that name. Disks with no usable identifier, or with a
  duplicate identifier, stay visible as unstable with a warning and kernel-name history. See
  [Persistent disk identities](#persistent-disk-identities).

### Persistent disk identities

Kula tracks disk I/O and temperatures by hardware identity, so a drive's history follows it when
Linux changes names such as `sda` or `nvme0n1`. Discovery reads sysfs directly, preferring the
WWID, then the NVMe namespace UUID/NGUID/EUI, then vendor/model/serial; the NVMe serial fallback
includes the namespace number. No external tools or raw block-device access are required.

- **No configuration needed.** Automatic discovery uses these IDs. To monitor particular drives,
  copy IDs from `kula disks` (or `disk.devices[].id` in `/api/current`) into
  `collection.devices`. Legacy kernel names still work as filters but may select a different
  drive after a reboot.
- **Partitions** are the parent disk's ID followed by `:part:<number>`. This tracks a numbered
  partition on that drive, not a filesystem across repartitioning. Filesystem capacity history
  continues to follow mount points.
- **API and dashboard.** The JSON API keeps `name` as the kernel name and adds `id`; device
  selectors show the name, with the ID in their tooltip.
- **Unstable disks.** Disks without usable identifiers, or with duplicate identifiers, remain
  visible as **unstable** with a warning and kernel-name history. Their API `id` is absent, and
  cross-reboot physical identity cannot be guaranteed. Duplicate paths to the same storage are
  treated as ambiguous, not combined as multipath I/O.
- **Containers** must expose the corresponding host sysfs metadata to obtain stable IDs.

Prometheus disk series use the same IDs as their `device` label — see
[Prometheus Exporter](11-prometheus.md#exposed-metrics).

**Upgrading from before 0.20.0.** Existing tier files remain readable. Old records have no
physical identity and stay in separate name-based series: Kula cannot safely assign their history
to today's drives, so physical-disk series begin at the upgrade. Older binaries cannot read the
extended records, so keep a pre-upgrade backup if you may downgrade.

---

## `storage`

```yaml
storage:
  directory: /var/lib/kula   # falls back to ~/.kula on permission failure
  tiers:
    - resolution: 1s         # Tier 0 (raw) — must equal collection.interval
      max_size: 250MB
    - resolution: 1m         # Tier 1 — 1-minute aggregation
      max_size: 150MB
    - resolution: 5m         # Tier 2 — 5-minute aggregation
      max_size: 50MB
```

Tier rules enforced at startup:

- Resolutions must be **strictly ascending** (Tier 0 < Tier 1 < Tier 2).
- Each higher tier's resolution must be **divisible** by the lower one.
- The ratio between adjacent tiers is capped (max 300:1) to bound memory used by aggregation
  buffers.

Changing `max_size` on a tier that already has data:

- **Raising it** is applied on the next start. The ring is grown in place, keeping the history
  already on disk, and the extra room fills as new samples arrive.
- **Lowering it** is not applied. Records already written live throughout the existing ring, so
  shrinking it in place would strand them. The tier keeps running at the size it was created
  with and logs a line saying so at startup. To actually shrink a tier, stop Kula and move its
  file (`<storage.directory>/tier_N.dat`, with its `tier_N.idx`) aside — that discards the
  tier's history.

Next to each tier file Kula keeps a small seek index, `tier_N.idx` (tens of KB), saved on a
clean shutdown. It lets history queries jump to their time range instead of reading the whole
tier file, and lets a restart read only the end of each tier. It is only a cache: Kula uses it
only when it matches the tier file exactly, and otherwise rebuilds it from the tier with one
read of the file (after a crash, a restore or a `max_size` change). Deleting it is always safe,
and the one of a tier you remove from `tiers` is left for you to delete.

Tier files must be regular files: Kula refuses to open one that is a symbolic link or a FIFO,
and rebuilds a seek index that is one, so restore a tier by copying it into place, not by
linking to it. The storage directory itself may be a link.

With [custom metrics](09-custom-metrics.md) configured, Kula listens on
`<storage.directory>/kula.sock`. A Unix socket path holds at most 107 bytes, so keep the
storage directory's path to 97 bytes or fewer; with a longer one, custom metrics do not start,
and the log says why.

Every record carries a checksum. A power loss or kernel crash can leave the last records
before it only partly written; such a record fails its checksum and is skipped instead of
showing, or being rolled up, with wrong values. Records written before 0.22.0 have no checksum
and are read as before. Versions before 0.22.0 cannot read checksummed records, so keep a
pre-upgrade backup if you may downgrade.

Changing the default resolutions can cause unexpected behavior, and very coarse Tier 1/2
resolutions raise memory use and risk losing buffered samples on shutdown. See
[Storage Engine](../dev/05-storage-engine.md) for internals.

---

## `backup`

Scheduled snapshots of the tier files. See [Backups](12-backups.md).

```yaml
backup:
  enabled: false       # master switch
  cron: "0 0 * * *"    # 5-field crontab expression (default: midnight)
  maxtier: 3           # how many tiers to back up (1 = raw only, 3 = all)
  retention: 1d        # keep backups this long; supports s/m/h/d; empty = no pruning
  compress: true       # gzip each backed-up tier file
```

Backups are written under `<storage.directory>/backup/<timestamp>/`.

---

## `web`

The largest section. Controls the HTTP server, dashboard, and security.

```yaml
web:
  enabled: true           # master switch for the web server
  ui: true                # serve dashboard + API (false = only /metrics + /health)
  listen: ""              # IPv6 with or without [], e.g. "[::1]"
  port: 27960
  base_path: ""           # mount under a URL prefix, e.g. "/kula"
  # unix_socket: /run/kula/kula.sock   # listen on a Unix socket (no TCP listener)
  # unix_socket_mode: "0660"
  # tls: ...              # serve HTTPS by Kula itself, see web.tls below
  enable_compression: true
  minify_assets: true     # serve the dashboard's CSS/JS minified
  max_websocket_conns: 100
  max_websocket_conns_per_ip: 5
  trust_proxy: false      # trust X-Forwarded-Proto and X-Forwarded-For from a reverse proxy
```

Key points:

- **`enabled: false`** does not open any network listener at all.
- **`ui: false`** keeps Prometheus metrics and health endpoints but disables the dashboard
  and its JSON API.
- **`base_path`** serves *every* route (UI, API, WebSocket, `/metrics`, `/health`) under a
  prefix — for reverse proxies that forward the prefix intact. See
  [Reverse Proxy](13-reverse-proxy.md#base-path-sub-path-hosting).
- **`unix_socket`** replaces the TCP listener — ideal behind a local nginx. If the socket's
  permissions cannot be set to `unix_socket_mode`, Kula removes it and does not start. Its path
  can be at most 107 bytes long.
- **`max_websocket_conns`** and **`max_websocket_conns_per_ip`** cap live dashboard
  connections; each must be at least 1 while the web server is enabled. They also raise the
  limit on [open connections](#open-connections).
- **`trust_proxy`** believes two headers from a reverse proxy: `X-Forwarded-Proto: https`
  (sets the `Secure` cookie flag, [the cookie's name](07-authentication.md#cookie-name-and-flags)
  and, without `web.tls`, [HSTS](17-https.md#hsts)) and the rightmost `X-Forwarded-For` address (of the
  header's last line), which becomes the client IP for the login, WebSocket and AI-chat limits
  and the access log; a value that is not an address counts as the proxy's own. Enable it only
  when every request reaches Kula through that proxy, and have the proxy set the header (nginx:
  `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`), or a client could choose its
  own IP. Behind a `unix_socket` it is what tells clients apart: without it they all share one
  login limit.
- **`minify_assets`** strips comments and whitespace from the dashboard's stylesheets and
  scripts once at startup, cutting their transfer size by about a third (a quarter on top of
  `enable_compression`). Set it to `false` to serve the readable sources, e.g. to debug the
  dashboard in browser developer tools.

### Open connections

Kula limits how many connections it holds open, whatever they carry, so that a client that only
opens them cannot exhaust its memory:

| | Limit | By default |
|---|---|---|
| From one address | `max_websocket_conns_per_ip` + 128 | 133 |
| In all | `max_websocket_conns` + 1024 | 1124 |

A connection past either limit is closed at once, and the log says so, at most once a minute.
An IPv6 client is counted by its /64 network. With `trust_proxy` or a `unix_socket` only the
limit in all applies, since every connection is then the proxy's: limit its clients there
(nginx: `limit_conn`).

The same two limits apply to the requests in progress. They matter over HTTP/2, which
[`web.tls`](17-https.md) speaks: there one connection carries up to 16 requests at once, and a
client that reads no answers would have them all wait. A request past either limit fails at
once, over HTTP/2 without an answer and over HTTP/1.1 with a `503`, and the log says so the same
way.

A request may have 32 KB of headers, cookies included; one with more is answered `431`.

### `web.tls`

Serve HTTPS on `web.listen`/`web.port`, by Kula itself. Off by default: in
`config.example.yaml`, set `enabled: true` in the `tls:` block. Setup with certbot, a
self-signed certificate, a CA's certificate or Docker:
[HTTPS](17-https.md).

```yaml
  tls:
    enabled: false        # serve HTTPS, and nothing of Kula's in the clear, on the TCP listener
    cert: ""              # absolute path of the PEM certificate chain, the server's certificate first
    key: ""               # absolute path of its PEM private key (neither: a self-signed certificate)
    redirect_http: true   # redirect a plain http:// GET or HEAD to https://, on the same port
    hsts: false           # send Strict-Transport-Security
```

- **Every TCP listener speaks HTTPS**, both of them when `listen` is empty; no second port is
  opened. A plain HTTP request to the port, with **`redirect_http`** on (the default), is
  redirected (`307`) to the same URL over `https://`, same host and port, when it is a `GET` or
  `HEAD` without an `Authorization` header. Any other plain request gets `400`
  (`Client sent an HTTP request to an HTTPS server.`), so that a client that sends credentials
  to `http://` fails instead of being sent on and sending them in the clear at every request.
  With `redirect_http: false`, a plain request gets that `400` or a closed connection. Nothing
  of Kula's is answered in the clear either way
  ([details](17-https.md#plain-http-on-the-https-port)).
- **`hsts`** sends `Strict-Transport-Security: max-age=31536000; includeSubDomains` (with
  `security.headers`; with that off it is not sent, and the log warns at startup). A browser that trusts the certificate then uses HTTPS only for the host
  name, on every port and for its subdomains, for a year, also after `web.tls` is turned off;
  other plain-HTTP services under the name stop opening in it. Hence off by default
  ([details](17-https.md#hsts)).
- **Without `cert` and `key`**, Kula makes a self-signed certificate and keeps it in
  `<storage.directory>/tls/`. It names `kula.local` and `localhost` and nothing of the host, as
  anyone who reaches the port can read it. Browsers warn about it: accept it only when they show
  the SHA-256 fingerprint Kula logs at every start. Kula replaces it only when it is missing or
  cannot be loaded, 30 days before it ends (without a restart), or when it names more than
  those two names ([details](17-https.md#self-signed-certificate)).
- **Refused at load:** a `cert` without a `key` or a `key` without a `cert`, a relative path,
  or `web.tls` together with `unix_socket` (or `KULA_UNIX_SOCKET`): a Unix socket is local.
  While `enabled` is false the paths are not checked.
- **Kula does not start**, and never falls back to plain HTTP, when the certificate or key is
  missing, unreadable, not a regular file or larger than 1 MiB, when they do not match, when
  the key is passphrase-protected, or when the chain is weak
  ([requirements](17-https.md#certificate-requirements)); nor when it cannot write its
  self-signed certificate. A certificate outside its validity dates is presented, with a
  `Security Warning` in the log.
- **The protocol is fixed:** TLS 1.3 only, with a post-quantum key exchange (the hybrids
  X25519MLKEM768, SecP256r1MLKEM768 and SecP384r1MLKEM1024, or ML-KEM-1024 alone) for every
  client that supports one, and HTTP/2. No setting enables TLS 1.2, a cipher suite or a key
  exchange; a client that needs one is refused (see
  [Protocol and clients](17-https.md#protocol-and-clients)).
- **Renewal without a restart:** at a handshake, at most once every 10 seconds, and every five
  minutes without one, Kula looks at both files and loads them again when they changed. A pair it
  cannot load leaves the certificate in use and is logged, and so is a certificate
  [near its end](17-https.md#when-the-certificate-ends). Keep both files, and nothing else, in a directory of their
  own, readable by Kula's user: the sandbox opens that directory for reading, which lets Kula
  read a file renamed into it ([why](17-https.md#renewal-without-a-restart)).
- **The session cookie's `Secure` flag and [name](07-authentication.md#cookie-name-and-flags)**
  follow by themselves; `trust_proxy` is only for a proxy in front. The restart that turns
  `web.tls` on drops the sessions signed in over plain HTTP, whose cookies lack the flag: their
  users sign in again.
- **Failed handshakes**, which anyone who reaches the port can cause, are logged only at
  `web.logging.level: debug`.

### `web.security`

```yaml
  security:
    headers: true            # emit CSP, X-Content-Type-Options, HSTS, etc.
    frame_protection: true   # X-Frame-Options: DENY + CSP frame-ancestors 'none'
    origin_validation: true  # reject cross-origin state-changing requests / WS upgrades
    # allowed_origins:
    #   - https://app.example.com
    # allowed_hosts:         # Host names answered while auth is disabled
    #   - kula.example.com
```

Defaults preserve strict behavior. Relax these to embed Kula in an `<iframe>` or to allow
cross-origin browser access. When `allowed_origins` is non-empty, CORS headers are sent for
matching origins, those origins pass `origin_validation`, and session cookies switch to
`SameSite=None; Secure` (requires HTTPS: [`web.tls`](#webtls), or `trust_proxy` +
`X-Forwarded-Proto: https`). Each entry is an origin as a browser sends it,
`scheme://host[:port]`: an `http`/`https` page, or an app webview or browser extension with its
own scheme (`tauri://localhost`,
`chrome-extension://<id>`). Case, a trailing slash and a default port are normalized at
startup, and an entry with a path, a wildcard, no scheme or a port outside 1–65535 stops it
with an error. Keep `origin_validation` on alongside `allowed_origins`: with it off, those
cross-site cookies reach a WebSocket that accepts any origin, so any page a signed-in user
visits can read the live stream (Kula warns about this at startup). See
[Security Model](../dev/08-security.md).

`allowed_hosts` guards against DNS rebinding while auth is disabled: a web page can point its
own domain at your server's address, and the browser then lets its script read the dashboard
and API as if they were that page's own. With auth disabled and a TCP listener, Kula therefore
answers only `Host` names that no public DNS server can answer for:

- IP addresses (`192.0.2.10`, shorthand such as `127.1`, `[::1]`), `localhost` and `*.localhost`;
- single-label names (`myserver`);
- names ending in `.local`, `.lan`, `.home`, `.corp`, `.localdomain`, `.internal`, `.test` or
  `.home.arpa`;
- this machine's hostname and [`global.hostname`](#global), the hosts of `http`/`https`
  `allowed_origins`, and the names in `allowed_hosts`.

Local and single-label names are answered by your local resolver, so on a network whose DNS
you do not trust (a public Wi-Fi), they are no protection: enable auth there.

Any other name gets `403 {"error": "host not allowed: …"}`, logged once per name; `/health`
and `/status` stay open to probes, and so does `/metrics` when it has a bearer token. **Add the
name you reach Kula by** if it is a regular DNS name, such as `kula.example.com` from internal
DNS, a certificate's public name with [`web.tls`](#webtls), or a reverse proxy that forwards
`Host` (see [Reverse Proxy](13-reverse-proxy.md#the-host-name-with-auth-disabled)). Entries
are host names or IP addresses, an IPv6 address with or without brackets; case, a port and a
trailing dot are ignored. An entry no `Host` can match stops startup: one with a scheme, path,
wildcard, whitespace, an empty label (`.example.com`, `a..b`) or a port that is not a number
from 1 to 65535. `"*"` answers any `Host` and turns the protection off (Kula warns at
startup when auth is disabled). With `auth.enabled: true` a rebinding page has no session to
send, so the check applies only to a `/metrics` without a bearer token, which auth does not
cover; a Prometheus server that scrapes it by a regular DNS name needs that name listed, or a
token (see [Prometheus Exporter](11-prometheus.md#authentication-optional)). It never applies
on a `unix_socket`.

### `web` display options

```yaml
  join_metrics: false        # connect across gaps in graphs (false = show gaps)
  default_aggregation: avg   # preferred historical operation: avg | min | max
  lang:
    default: en              # ISO code; available: ar bn cs de en es fr he hi id it
                             # ja ko ms nl pl pt ro ru sv th tr uk ur vi
                             # zh-Hans (Simplified) zh-Hant (Traditional)
    force: false             # hide the language selector
  graphs:
    cpu_temp:  { max_mode: "off", max_value: 100 }   # Celsius
    disk_temp: { max_mode: "off", max_value: 100 }
    gpu_temp:  { max_mode: "off", max_value: 100 }   # "auto" uses max_value
    network:   { max_mode: "off", max_value: 1000 }  # Mbps
    split:
      network: false      # one chart per interface
      disk_io: false      # one chart per disk
      disk_space: false   # one chart per mount point
      disk_temp: false    # one chart per disk (thermals)
      gpu: false          # one chart per GPU
```

`default_aggregation` is retained for configuration compatibility, but the dashboard uses it
only when `/api/history` reports that operation as valid. New or recomputed buckets support
Avg/Min/Max. Unbucketed raw points and rollups written by versions without exhaustive reducer
provenance advertise representative `data` only, so the selector stays hidden for those
responses. The default is `avg`, which supplies the representative center line while validated
Min/Max values remain visible in the surrounding history band. Existing explicit `max` or
`min` settings continue to work.

`max_mode` per graph:

- `"off"` — Chart.js auto-scales the Y-axis to the data peaks.
- `"on"` — imposes a hard Y-axis maximum equal to `max_value`.
- `"auto"` — tries to detect a hardware limit (CPU TjMax, network link speed); falls back to
  `max_value` if detection fails.

`split` toggles can also be flipped per-chart from the dashboard using the split (⊟) button.

### `web.appearance`

```yaml
  appearance:
    sticky_topbar: true   # keep the header and time/aggregation controls pinned while scrolling
    gauges: true          # show the CPU/RAM/SWAP/load/network gauge row above the charts
```

### `web.accessibility`

```yaml
  accessibility:
    high_contrast: false  # raise text, border and chart contrast in both themes
    reduce_motion: false  # disable transitions, animations and smooth scrolling
    text_size: 100        # root font size as a percentage of the default (50-300)
    focus_outline: false  # thick outline around the focused element for keyboard navigation
```

Both sections are server-side defaults only: each visitor can override them for their own
browser from the customization menu in the dashboard header, and the override is remembered in
that browser. Changing a value here moves everyone who never opted out. The top bar stays pinned
only while it takes at most a third of the window's height: at a high zoom or text size, or in a
small window, it scrolls away with the page. `high_contrast` is also on, regardless of this
setting, when the browser reports `prefers-contrast: more` and the visitor has not turned it off in
the menu. `reduce_motion` is also applied whenever the browser reports `prefers-reduced-motion`,
regardless of this setting. A `text_size` outside 50-300 is rejected at config load time; the
customization menu steps by 10. `underline_links`, removed in 0.24.0, is still accepted and does
nothing.

### `web.logging`

```yaml
  logging:
    enabled: true
    level: "perf"   # access | perf | debug
```

- `access` — request lines (`[API]` / `[WEB]` tags, client IP, method, escaped path, status),
  also for a request that auth, the origin check or CORS refuses (`401`, `403`);
  with [`web.tls`](#webtls), `[HTTP]` for a plain HTTP request to the HTTPS port.
- `perf` — adds storage fetch performance for `/api/history`.
- `debug` — adds collector auto-discovery logging, WebSocket write errors (a dashboard that
  disconnected or stopped reading) and, with [`web.tls`](#webtls), failed TLS handshakes
  (`http: TLS handshake error from …`) and connections that agreed on HTTP/2 and did not begin
  it (`http2: server: error reading preface from client …`).

### `web.prometheus_metrics`

```yaml
  prometheus_metrics:
    enabled: false
    token: ""   # optional bearer token; scrapers send Authorization: Bearer <token>
```

See [Prometheus Exporter](11-prometheus.md).

### `web.auth`

See [Authentication](07-authentication.md).

```yaml
  auth:
    enabled: false
    username: admin
    password_hash: ""   # from: ./kula hash-password
    password_salt: ""
    session_timeout: 24h        # idle timeout; must be positive with auth enabled
    session_max_lifetime: 168h  # absolute cap from login; 0 disables
    argon2:
      time: 3           # at least 1
      memory: 32768     # KiB (double the OWASP minimum)
      threads: 4        # at least 1
    # users:            # additional users, same argon2 params
    #   - username: user1
    #     password_hash: ""
    #     password_salt: ""
```

---

## `applications`

Per-application monitoring modules, each independently toggled. Full setup details are in
[Application Monitoring](08-application-monitoring.md) and [Custom Metrics](09-custom-metrics.md).

```yaml
applications:
  nginx:
    enabled: false
    status_url: "http://localhost/status"
  apache2:
    enabled: false
    status_url: "http://localhost/server-status?auto"
  containers:
    enabled: true
    # socket_path: "/var/run/docker.sock"
    # containers: ["my-app", "postgres-db"]  # filter by name/ID prefix
  custom:
    # cpu_fans:
    #   - { name: fan1, unit: RPM, max: 5000 }
  # custom_stale_after: 10s   # drop a custom chart group this long after its producer
  #                           # stops pushing (default: derived from collection.interval)
  postgres:
    enabled: false
    host: "localhost"
    port: 5432
    user: "kula_monitor"
    password: ""
    dbname: "postgres"
    sslmode: "disable"
  mysql:
    enabled: false
    host: "127.0.0.1"
    port: 3306
    user: "kula_monitor"
    password: ""
    dbname: ""
    sslmode: "disable"           # require | verify-ca | verify-full: TLS over TCP
    # sslrootcert: "/etc/kula/mysql-ca.pem"   # CA of the server certificate
```

---

## `tui`

```yaml
tui:
  refresh_rate: 1s
```

Refresh interval for the terminal UI (independent of the collection interval).

---

## `ollama`

Local AI assistant. See [AI Assistant](10-ai-assistant.md).

```yaml
ollama:
  enabled: false
  url: "http://localhost:11434"   # MUST be loopback (SSRF protection)
  model: "gemma4:e4b"
  timeout: "300s"
```

The Ollama URL is validated to loopback addresses only (`localhost`, `127.0.0.1`, `::1`) at
config load time to prevent server-side request forgery, and each connection is refused unless
it goes to a loopback address, whatever `localhost` resolves to.

---

Next: [Web Dashboard](05-web-dashboard.md).
