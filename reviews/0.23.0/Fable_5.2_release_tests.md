# Kula 0.23.0 — Pre-release review

| | |
|---|---|
| **Commit tested** | `de8e410` (`main`, equal to `origin/main`) |
| **Compared with** | tag `0.22.0` (115 commits, 201 files back) |
| **Date** | 2026-12-19 |
| **Tester** | Claude Fable 5.2 (gates, a read of the HTTPS listener and the container fix, and the verification of every finding marked *Confirmed*), six parallel testers (Claude Opus 5.5) for the hands-on tracks |
| **Status** | Fixed after the test, except §3.3, which is open |
| **Update** | 2026-12-22, Claude Opus 5.6: §3.14 (issue #53) and the container items of §3.13 |

*Confirmed*: reproduced or read in the code by the lead tester. *Reported*: a tester's result that
was not re-checked.

## 1. Verdict

Every scripted gate is green, on Go 1.27.5 locally and on Go 1.26.12, the version `go.mod` and CI
used then, and so is GitHub's CI for `de8e410`.

Native HTTPS, the headline feature, held up: it failed closed in every failure tried, certificate
reload worked under Landlock, and the dashboard, login, WebSocket stream and Prometheus scraping
work over it. Stored data, the API and the Prometheus families carry over from 0.22.0 unchanged.

Nothing found would corrupt data or open a hole. Of the five things worth doing before the tag (§3.1
to §3.5), only the CHANGELOG is left.

### Fix status

| Finding | Status |
|---|---|
| §3.1 kula-scan ignores arguments after the URL | ✅ **Fixed** |
| §3.2 `./showcase.sh test` exits 1 | ✅ **Fixed** |
| §3.3 CHANGELOG | **Open**, left to the maintainer |
| §3.4 P-521 and Ed25519 certificates | ✅ **Fixed**: served with a warning |
| §3.5 Docs: a proxy in front of `web.tls` | ✅ **Fixed** |
| §3.6 Toolchain of the release binaries | ✅ **Decided**: Go 1.27.5 for every artifact |
| §3.7 kula-scan fails a correct Kula in three cases | ✅ **Fixed** |
| §3.8 Kula in Docker reports every container at zero | ✅ **Fixed** |
| §3.9 AI: no answer after five rounds of tool calls | ✅ **Fixed** |
| §3.10 Low: native HTTPS | ✅ **Fixed**; the 60 s `WriteTimeout` stays, on purpose |
| §3.11 Low: kula-scan | ✅ **Fixed**; the Docker showcase was not run again |
| §3.12 Low: dashboard and AI panel | ✅ **Fixed** |
| §3.13 Low: collectors, packaging, tests | ✅ **Fixed**; package removal still leaves `/var/lib/kula`, on purpose |
| §3.14 Container listing every second (issue #53) | ✅ **Fixed**; a longer run on real Docker hosts is still to do |

## 2. Gates

| Gate | Result |
|---|---|
| `./addons/check.sh`, uncached, Go 1.27.5 | pass, 13 packages, no skipped test, 0 lint issues |
| `go test -count=1 -race ./...` and `go vet`, Go 1.26.12 | pass |
| `go test -count=1 -shuffle=on ./...`; the same with `HOME=/nonexistent` | pass |
| `go vet` and test compilation for `arm64` and `riscv64` | pass |
| `go mod verify`, `go mod tidy -diff`, `verify-lock.test.js`, ci-local unit tests, `check_helpers.sh` | pass |
| `./addons/test-frontend-regressions.sh` (5 browser fixtures) | pass |
| `./addons/ci-local.sh run-all`, Go 1.26.12 | `ci`, `chartjs-bundle`, `semgrep` and `zizmor` pass; `browser` failed twice on one fixture under load (§3.13) |
| `./addons/fuzz.sh 30s` | pass, 18 targets |
| GitHub Actions on `de8e410` | CI, Frontend, Semgrep, CodeQL: success |

govulncheck reports nothing the code calls; one module-level note (GO-2026-5932,
`golang.org/x/crypto` 0.58.0, not reached).

## 3. Findings

### 3.1 kula-scan ignores everything after the target URL. *Confirmed.* New.

`kula-scan URL -expect auth,tls` dropped the flags without a word and exited 0, so a CI gate written
with the URL first always passed.

✅ **Fixed.** Anything after the target, and a target beside `-target`, is a usage error (exit 2)
before any request is sent. The message never shows the flag's value, which may be a password.

### 3.2 `./showcase.sh test` exits 1 on HEAD. *Confirmed in the files; reproduced by the tester.* New.

Caddy's `tls internal` accepts TLS 1.2, which the new check TLS-005 warns of.

✅ **Fixed:** the showcase's Caddy speaks TLS 1.3 only. `up --build`, `test` and `down`: 31 pass, 1
skip (AI), exit 0.

### 3.3 CHANGELOG. *Confirmed.* Open.

- `CHANGELOG.md:11` reads `## [0.23.0] - Unreleased`, and `release.sh` copies the file into every
  package.
- No entry for kula-scan, which ships as a release asset for the first time. Its exit codes, `-only`
  and `-skip` arguments and `-v` output changed for anyone who built it from 0.22.0.
- No entry for a change that applies without `web.tls`: behind a trusted proxy that sends
  `X-Forwarded-Proto: https`, an `http://` `Origin` or `Referer` of the same host is now refused
  (*Reported*). Nobody with a working setup is affected.
- No entry for the Docker image's `/var/lib/kula` → `/app/data` link, or for the showcase.

A plain upgrade needs no Upgrade notes. For a downgrade, 0.22.0 refuses a config that has a
`web.tls` block, even with `enabled: false`; one line in `docs/user/12-backups.md` would cover it.

### 3.4 P-521 and Ed25519 certificates are accepted, and Chromium cannot connect. *Confirmed.* New.

Kula started without a warning, and the docs named P-521 as fine.

✅ **Fixed**, with a warning and not a refusal, as curl and Prometheus connect. Kula logs it at
startup and at a reload, and `TLS-003` gives a low WARN. In Chromium 159 and Firefox 162, with a
trusted test CA:

| The certificate | Chromium | Firefox |
|---|---|---|
| P-256, P-384 or RSA key | opens | opens |
| P-521 key | refused | opens |
| Ed25519 key | refused | refused |
| signed by a CA with a P-521 key | opens | opens |
| signed with Ed25519 | refused | refused |
| ML-DSA-44, -65 or -87 key | opens | refused |
| P-256 key, signed by an ML-DSA-65 CA | opens | refused |

### 3.5 Docs: a proxy in front of `web.tls`. *Doc text confirmed; behaviour reported.* New.

- **Caddy** sends the upstream's address as `Host` to an `https://` upstream, so login and `/ws`
  answer 403. The docs said the opposite.
- **A proxy that serves plain HTTP to browsers and HTTPS to Kula** cannot work, and nothing said so.
- **nginx:** `proxy_set_header Host $host` drops the port, which breaks login on any port but 443.
  Already so in 0.22.0.

✅ **Fixed**, each reproduced first. The proxy page states the `Host` rule once, gives a Caddy recipe
(`header_up Host {hostport}`), says that the proxy must serve HTTPS to browsers, and uses
`$http_host` for nginx. Native HTTPS has its own page, `docs/user/17-https.md`.

### 3.6 Release binaries are built with the release machine's Go. *Confirmed.*

They were built with Go 1.27.5, the Docker image and the snap with 1.26.12, and the two behave
differently in `web.tls`.

**Decided (2026-12-20):** `go.mod` names `go 1.27.5`, and the release binaries, CI, the Docker image
and the snap all use it. The release machine's Go is the distribution's build, so its binaries are
not byte-identical to the Docker image's.

### 3.7 kula-scan fails a correct Kula in three `-fuzz` / `-aggressive` cases. New.

✅ **Fixed**, each reproduced first:

- **FUZZ-LIVENESS** blamed the fuzzing for any outage. It is now a CRITICAL FAIL only when the
  target answered before the first fuzz probe and was sent a fuzz request since; otherwise an ERROR
  (exit 3).
- **FUZZ-PATH through nginx** counted nginx's 502 for an oversized redirect header as Kula's. A
  gateway's own 502 or 504 is now a LOW WARN that says to scan Kula directly. A stock nginx still
  warns in about a third of `-fuzz` runs.
- **BYPASS-XFF on the backend port** failed a Kula with `trust_proxy` and advised to turn it off. It
  is now a HIGH WARN, and a FAIL with the new key `-expect untrusted-xff`.

### 3.8 Kula in Docker reports every container at zero. *Mechanism confirmed; reproduced by the tester.* Already in 0.22.0.

On cgroup v2 Docker gives Kula a cgroup namespace of its own, where it cannot see other containers'
cgroups. CPU, memory, network and disk all read 0, and nothing was logged.

✅ **Fixed.** The Compose files set `cgroup: host`, every documented `docker run` carries `--cgroupns
host`, and Kula logs the cause once, with the flag to add. The showcase test requires a memory
reading for each container. A deployment made from the 0.22.0 commands needs the flag added.

### 3.9 AI: a model that calls tools in all five rounds gets no answer. *Confirmed in code.* The loop is the same in 0.22.0.

✅ **Fixed:** the fifth round offers no tools, so the model answers with what it fetched. Tried with
`gemma4:e4b` on Ollama 0.40.22.

### 3.10 Low — native HTTPS

✅ **Fixed**, except the last point. Each was reproduced first, and each fix has a test that fails
without it.

- **HEAD over HTTP/2** logged an error line for each larger JSON response. A response the client did
  not take is no longer logged.
- **A passphrase-protected key** was refused with an ASN.1 dump. The message now says so and gives
  the `openssl pkey` command that removes the passphrase.
- **A directory as `cert` or `key`** failed with `permission denied` under the sandbox; now `is not
  a regular file`.
- **A self-signed certificate that is not valid yet** was kept without a word. A start still keeps
  it, as the clock may be what is wrong, and warns; a running Kula whose clock is set back makes a
  new one.
- **A TLS failure at startup** came after "started" and skipped closing the storage. `kula serve`
  now does all that can fail before it collects.
- **`http2: server: error reading preface`** is logged at `level: debug` only.
- **Dashboards left open over `http://`** when `web.tls` is turned on retried forever. They now
  reload over `https://`.
- **`config.example.yaml`:** two comments corrected. `hsts: true` with `security.headers: false`
  logs a warning.
- **`Dropped N`** no longer counts sessions of removed users as issued over plain HTTP.
- **The access log** has a line for requests that CORS, the origin check or auth refuses.
- **`web.listen: "::1"`** works with or without brackets.
- **The 60 s `WriteTimeout`** still cuts a slow reader of a large `/api/history`, on purpose: it
  frees one of the two query slots.

### 3.11 Low — kula-scan. *Reported unless marked.*

✅ **Fixed:**

- **Reports** record `-insecure`, `-timeout`, `-dos-wait` and `-fuzz-iter`, and say `null` for what
  the run did not learn. The text report prints an ERROR's `fix:` and ends with the `-expect` keys
  not met.
- **`-insecure`** warns on stderr what is sent to the unverified address.
- **`-timeout`, `-dos-wait`, `-fuzz-iter`** that cannot work are a usage error, exit 2.
- **An `-expect` key that nothing judged** is an ERROR. **This changes exit 0 into exit 3** for a
  gate that names a key its target has nothing to show for.
- **AUTH-005** quotes Kula's reason for a refused login, and **AUTH-008** names `SameSite=Strict`.
- **`release.sh`** gzips with `-n`, so the same binary gives the same `.gz`.
- **Three fuzz targets** added, 21 now.
- **`docs/user/16-troubleshooting.md`** sets `SSL_CERT_DIR` to an empty directory too.

### 3.12 Low — dashboard and AI panel. *Reported unless marked.*

✅ **Fixed:**

- **Time axes:** since Chart.js 4.6.1, cards in one view could use different units. The unit now
  follows the window alone, at every width from 390 to 1600 px.
- **AI failures** are named: time limit reached, backend error, or no connection. `ollama.timeout`
  still bounds one round to the last byte, and the docs say so.
- **Example prompts and Retry** are disabled while the backend is down or has no model.
- **"Data used"** lists each fetch that gave data, once.
- **Sign-out** stops every answer and drops every conversation.
- **Layout:** the Copy button and resize grip no longer overlap other content, reasoning follows the
  text's direction, and character references are shown as characters.

### 3.13 Low — collectors, packaging, tests. *Reported unless marked.*

✅ **Fixed:**

- **Container rates** repeated or missed readings. The sampling loop now reads the counters itself
  (§3.14). The nginx, Apache, PostgreSQL, MySQL and custom-metric pollers keep a ticker of their
  own: **not changed here.**
- **A container listing that fails** no longer empties the sample.
- **`--network container:<other>`** is followed to a container on the host's network, under rootless
  Docker too, so that the host's traffic is not reported as the container's.
- **The MySQL driver** logs through Kula's log.
- **Docs:** the README's Docker note with the pinned image, an HTTPS section in the man page, the
  snap (read from its files, not run), a Docker healthcheck over HTTPS, uninstalling, and the
  release checklist.
- **The Ansible `config.yaml.j2`** follows `config.example.yaml`, kept so by a test.
- **Package removal** still leaves `/var/lib/kula`, on purpose; the docs say how to delete it.
- **The browser fixture** that failed under load waits up to 20 s for a history request.
- **`showcase_test.py`** passes `black --check`.

### 3.14 Containers listed every second — issue #53. *Confirmed.*

Reported against 0.21.0: listing the containers every second keeps dockerd and containerd busy on an
idle host, and lifts `load1` for some minutes every 83 minutes. Both hold on `de8e410`. With
Docker's containerd image store, the default of new installations since Docker 29, a listing costs
47 ms of CPU for ten containers, and the kernel's load sampler at times counts the threads each
listing wakes.

✅ **Fixed:**

- **Containers are listed when they change:** at the start, after an event on the runtime's
  `/events` stream, when a known container's process is gone, and once a minute. Without the stream
  Kula lists at every tick, as before.
- **The counters are read at every tick**, apart from the listing, so a slow or failing runtime
  moves no rate.
- **Inspect backs off** to once a minute for a container that cannot be resolved.
- **The host's memory** is read once a tick, not once a container.

Measured in a VM with Docker 29.10.2 and the containerd image store:

| | `de8e410` | Now |
|---|---|---|
| Highest `load1` in 4 minutes, ten idle containers | 2.22 | 0.13 |
| CPU of dockerd and containerd, 300 containers | 1.6 cores | 0.0006 cores |
| A sample is out, after its tick, 300 containers | 25 ms | 61 ms |
| Median time until a change shows | 1.53 s | 0.56 s |
| Error in the total of bursty traffic, slow API | −15.9 % | 0.0 % |
| Inspects in 30 s without the host's cgroup namespace, 14 containers | 420 | 42 |

Changes show no later than before on Docker 20.10 and 24, rootless Docker and Podman either. Kula
follows a restart of the Docker daemon, and 224 short-lived containers in 50 s disturbed no other.

**Left as it is:** one listing a minute, and Kula's own tick still meets the load sampler, as any
one-second collector does.

## 4. Release checklist

Before the release build:

- `CHANGELOG.md:11` → the date; the entries of §3.3.

At or after the release:

- `README.md:142-143`, `:202-203`, `:210-211` → the 0.23.0 URLs and their checksums from
  `CHECKSUMS.sha256.txt`; `:156-161` → the version in the pinned Docker image example.
- `docs/README.md:74` → `0.23.0`.
- `addons/man/kula.1:1` → the month of the release.
- `./addons/build_aur.sh` once the release is published, then upload the AUR tarball and the updated
  `CHECKSUMS.sha256.txt`.
- The Docker pushes.

The installers need no change: they are byte-identical to tag `0.22.0`, and every pinned checksum
matches.

## 5. What the testers exercised and found sound

- **HTTPS, server side.** Over 20 failure cases, each exit 1 with nothing in the clear. Reload under
  Landlock for renames, rewrites, certbot, Kubernetes and Docker mounts; a broken pair leaves the
  old one in use. TLS 1.0 to 1.2 refused, X25519MLKEM768 negotiated. The self-signed certificate is
  remade only when it must be. No open redirect. 600 idle connections dropped on time.
- **HTTPS, client side.** Every command in the new docs run as written. Login, stream, SRI and CSP
  in Chromium over HTTP/2; cookie flags, sessions across `web.tls` changes, the Origin and CSRF
  matrix, HSTS, nginx re-encrypting to Kula, Prometheus 3.15, an 85 s AI stream.
- **kula-scan.** About 20 postures, default and `-aggressive -fuzz`: no false FAIL apart from §3.7.
  Exit codes, usage errors and all report formats agree. No password, token, cookie or `-H` value in
  any output, and nothing sent to a certificate for the wrong name.
- **Dashboard and AI panel.** Hostile model output, whole and streamed, with 20,000 random inputs:
  no script run, no off-origin request, no CSP violation. 390 to 3840 px, light and dark, RTL, all
  26 locales. The charts behave as in 0.22.0.
- **Release artifacts.** 18 artifacts, all verify, byte-identical on a second build. Fresh install
  and upgrade from 0.22.0 on Debian 12 and 13, Ubuntu 24.04 and 26.04, AlmaLinux 9 and 10 and
  Fedora 43. The Docker image for three architectures, read-only with `web.tls`.
- **Collectors and upgrade.** The host-network fix on rootful Docker and rootless Podman; MySQL 8.4
  and MariaDB 11.8 with the new driver. History is byte-identical between versions, also after a
  SIGKILL, and 0.22.0 reads what 0.23.0 wrote. `/metrics` has the same 87 families. RSS 26 to 29 MB,
  against 28 to 32.

## 6. Not covered

- Firefox and Safari; a real certbot run and a real kubelet (both simulated); Traefik and Cloudflare
  Tunnel.
- The AI assistant against a real model and an OpenAI-compatible backend; the showcase with `--ai`.
- A multi-arch image push; the AppImage and AUR builds; the snap at runtime; SELinux.
- Kula as root, but for the container collector (§3.14); kernels before 6.12, with an older Landlock
  ABI or none.
- The new container discovery for longer than some minutes, on a production Docker host, or behind a
  real socket proxy; the 83-minute beat of issue #53 at `HZ=1000` over its whole length.
- Benchmarks against 0.22.0.
