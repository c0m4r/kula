# Kula

Real-time, lightweight and  self-contained Linux® monitoring tool. A single CGO-free Go binary samples
`/proc` and `/sys` every second, stores samples in a tiered ring-buffer storage engine, and
serves a web dashboard, a terminal UI, and a Prometheus endpoint. No external database and no
runtime dependency.

## Commands

| Task | Command |
|---|---|
| Build (current arch) | `./addons/build.sh` |
| Cross-compile amd64 / arm64 / riscv64 | `./addons/build.sh cross` |
| Full gate — required before a change is done | `./addons/check.sh [-v]` |
| Browser frontend regressions (needs Node.js 22+, Chromium and Go) | `./addons/test-frontend-regressions.sh` |
| GitHub Actions workflows locally, in Docker | `./addons/ci-local.sh [run WORKFLOW [JOB]]` |
| Every feature against real services, in Docker | `addons/docker/showcase/showcase.sh up [--build] [--ai]`, then `test`, `down` |
| Native fuzzing over every `Fuzz*` target | `./addons/fuzz.sh [duration] [filter]` |
| Storage engine benchmarks | `./addons/benchmark.sh` |
| Rebuild the vendored Chart.js bundle (needs node + npm) | `./addons/build-chartjs.sh [--update]` |
| Readable diff of the Chart.js bundle between two revisions | `addons/chartjs/diff-bundle.sh [OLD [NEW]]` |
| Packaging helpers still leave a tree that vets and passes the web tests | `./addons/packaging/check_helpers.sh` |

`./addons/check.sh` runs, in order: `govulncheck` → `gofmt -l .` → `go vet ./...` →
`go test -race ./...` → `golangci-lint`. All of it must be clean. Run `gofmt -w .` before the
gate. A plain `go test ./...` pass is not the gate: it lacks `-race`. `-v` lists every test,
the skipped ones too.

The gate and CI run govulncheck and golangci-lint from `addons/tools/`, pinned by version and
hash, never an installed one. Change a pin only with
`./addons/go_modules_updates.py --pin-tool PACKAGE@vX.Y.Z`, never with `go install`.

## Before and after a change

Each area below has an `AGENTS.md` of its own with the rules that hold there. **Read it before
you edit anything in the area**: your tool may not load it by itself. The last column is what the
gate does not run.

| You change | Read first | Run besides `./addons/check.sh` |
|---|---|---|
| `internal/storage/`, `addons/inspect_tier.py` | `internal/storage/AGENTS.md` | `./addons/fuzz.sh 1m storage` for the codec or a reader |
| `internal/web/`, `scripts/kula-cert.sh` | `internal/web/AGENTS.md` | `./addons/packaging/check_helpers.sh` |
| `internal/web/static/`, `addons/chartjs/` | `internal/web/AGENTS.md` | the same, and `./addons/test-frontend-regressions.sh` |
| `internal/hub/`, `cmd/kula-hub/`, `internal/web/site.go` | `internal/hub/AGENTS.md` | `node --experimental-websocket internal/hub/testdata/hub_test.mjs` |
| `cmd/kula-scan/` | `cmd/kula-scan/AGENTS.md` | `KULA_SCAN_SLOW=1 go test -run TestScanJudgesTheRealKula ./cmd/kula-scan` for a DoS probe |
| A parser of input from outside | the area's file | `./addons/fuzz.sh 1m <target>`; a new parser gets a target |
| A Python helper | | `black`, `pylint` and `mypy --strict` on it; nothing else runs them |
| The `go` line of `go.mod` | | Move the `golang:` pin (version and digest) in `addons/docker/Dockerfile` and `addons/docker/showcase/scan/Dockerfile`, and the version in `docs/dev/15-packaging.md`; build both images. Nothing checks this |
| A workflow in `.github/workflows/` | | `./addons/ci-local.sh run WORKFLOW` |

## Rules for the whole repository

A rule that names a test fails that test when it is broken. Expect nothing to catch the others.

### Build and dependencies

- **CGO-free** (`CGO_ENABLED=0`). Do not introduce cgo dependencies.
- Keep dependencies minimal: self-containment is the product.
- `goimports` uses `local-prefixes: kula`, so project imports form their own group. Do not enable
  `gofumpt`: it takes the dotless module path `kula` for stdlib and fights goimports.
- `internal/web/static/`, `internal/hub/static/`, both `locales/`, `VERSION` and
  `config.example.yaml` are `//go:embed`ed. Rebuild for an edit to take effect, and put nothing
  in a `static/` that must not be served.

### Collectors and metrics

- **Return `nil` on failure.** Never break the whole sample because one subsystem is missing.
- Guard the delta of a cumulative counter against a reset on restart, or it produces an absurd
  rate (see `internal/collector/nginx.go`, `apache2.go`).
- A new outbound connection needs a Landlock grant in `internal/sandbox/sandbox.go`
  (`addURL`/`addTCPConnect` for TCP, `addHostName` for DNS, `addUnixSocket` for a Unix socket),
  or the sandbox blocks it at runtime (`TestServeUnderTheSandbox` in cmd/kula).
- Give **every numeric field** of a collector type an `agg` struct tag: `mean` (duration-weighted),
  `mean_nonnegative` (excludes negative unavailable sentinels) or `last` (monotonic counters,
  identities, fixed capacities). Mark the stable key of the elements of a dynamic slice with
  `identity`, and with `identity_fallback` only when the primary key can be empty
  (`TestAggregationPoliciesCoverSampleSchema`). Do not hand-write deep-copy or per-application
  reducer branches.
- A new field also needs a place in the codec: read `internal/storage/AGENTS.md` and follow
  `docs/dev/14-adding-metrics.md`.

### Configuration, security and startup

- Security defaults stay strict (headers, CSRF, rate limits, sandbox). A relaxation is opt-in
  through config, never the new default.
- A change to `config.example.yaml` goes into the Ansible role's `config.yaml.j2` too
  (`TestAnsibleTemplateFollowsExampleConfig`).
- Once the store is open, `runServe` returns a failure and never calls `log.Fatalf`, which skips
  the deferred `store.Close()`. What can keep the web server from starting goes in
  `Server.Listen`, which runs before Kula collects or says that it started
  (`TestServeThatCannotServeHTTPSClosesItsStore`).

### Tests

- Tests never use the real `~/.kula`, which a config without a storage directory falls back to.
  A test that loads one sets `KULA_DIRECTORY` (`ownStorage` in `internal/config`).
  `HOME=/nonexistent go test ./...` must pass.

### Translations

- Adding, renaming or removing a UI string means editing **all 27** files of
  `internal/i18n/locales/`: each has every key of `en.json`, non-empty, and no other
  (`TestCurrentUITranslationsCoverEveryLocale`).

### Installers and landing page

- A published installer (`addons/install.sh`, `install_v2.sh`, …) never changes: copies of the
  instructions pin its sha256. A change goes into a new `install_vN.sh`, and the URL and checksum
  in `README.md`, `docs/user/02-installation.md` and `landing/` move to it.
- Run `landing/gen_sri.sh` after every change to `landing/landing.js`, or browsers refuse the
  script (`TestLandingPagePinsItsScript`).

### Commits and changelog

- Commit messages are brief.
- A `CHANGELOG.md` entry is one line.

## Where things live

| You want to change… | Edit |
|---|---|
| A metric or its source parsing | `internal/collector/` (plus the codec, via the guide above) |
| Record format, tiers, aggregation | `internal/storage/` |
| HTTP routes, API, middleware | `internal/web/server.go` |
| Auth, sessions, CSRF | `internal/web/auth.go` |
| HTTPS listener, TLS policy, certificate reload | `internal/web/tls.go` |
| Self-signed certificate, plain-HTTP redirect on the HTTPS port | `internal/web/selfsigned.go`, `internal/web/redirect.go` |
| Limits on open connections and requests in progress | `internal/web/connlimit.go` |
| AI proxy / Prometheus endpoint | `internal/web/ollama.go`, `internal/web/prometheus.go` |
| Dashboard SPA | `internal/web/static/js/app/` |
| Chart.js bundle contents, time-scale date adapter | `addons/chartjs/`, then `./addons/build-chartjs.sh` |
| Terminal UI | `internal/tui/` |
| Config schema and defaults | `internal/config/config.go` + `config.example.yaml` |
| Filesystem / network confinement | `internal/sandbox/sandbox.go` |
| Translations | `internal/i18n/locales/` |
| Tier-file inspector (Python) | `addons/inspect_tier.py` |
| Black-box security scanner binary | `cmd/kula-scan/` |
| Many instances in one place | `internal/hub/`, `cmd/kula-hub/`, `internal/web/site.go` |

Three binaries beyond `cmd/kula/`: `cmd/kula-hub/` (many instances in one place),
`cmd/kula-scan/` (scanner, imports nothing from `internal/`) and `cmd/gen-mock-data/` (multi-day
fixture generator).

## Documentation

The `docs/` tree is the deep reference: read the relevant page before re-deriving behavior from
code, and trust the code when the two disagree.

| Topic | Page |
|---|---|
| Architecture, project layout | `docs/dev/01-architecture.md`, `docs/dev/02-project-layout.md` |
| Build, test, fuzz, benchmarks | `docs/dev/03-building.md`, `docs/dev/12-testing.md` |
| Collector subsystem | `docs/dev/04-collector.md` |
| Storage engine, binary codec | `docs/dev/05-storage-engine.md`, `docs/dev/06-storage-codec.md` |
| Web server & API, security, sandbox | `docs/dev/07-web-server-api.md`, `docs/dev/08-security.md`, `docs/dev/09-sandbox.md` |
| Frontend, i18n | `docs/dev/10-frontend.md`, `docs/dev/11-i18n.md` |
| kula-scan | `cmd/kula-scan/README.md` (reference), `docs/dev/13-kula-scan.md` (internals) |
| Adding a metric type | `docs/dev/14-adding-metrics.md` |
| kula-hub | `docs/user/18-kula-hub.md`, `docs/dev/17-kula-hub.md` |
| Packaging, release, contributing | `docs/dev/15-packaging.md`, `docs/dev/16-contributing.md` |
| User-facing behavior and config reference | `docs/user/` |

When behavior changes, update the page that documents it, and `config.example.yaml` plus
`README.md` when the change is user-facing.

## Adding a rule to an AGENTS.md

- Add one only if breaking it fails silently, or if learning it from a failing test comes too late
  because the design is already wrong.
- When a test catches it, write one line that ends with the test's name. The reasons go in
  `docs/dev/`, not here.
- Put it in the file of the area it holds for. This one is loaded in every session: it takes only
  what holds across areas, and stays under 200 lines.
