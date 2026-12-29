# Project Layout

```
kula/
├── cmd/
│   ├── kula/               # Main binary entrypoint
│   │   ├── main.go         # Subcommand dispatch, serve/tui loops, password prompt
│   │   ├── disks.go        # `kula disks` listing of disks/partitions + persistent IDs
│   │   └── system_info.go  # OS name + kernel version readers
│   ├── kula-hub/           # Many instances in one place (separate binary, beta)
│   ├── kula-scan/          # Black-box security scanner (separate binary)
│   └── gen-mock-data/      # Mock timeseries generator for storage tests
│
├── internal/
│   ├── cli/                # Password prompt and config seeding, for kula and kula-hub
│   ├── collector/          # Metrics collection engine
│   ├── config/             # YAML config parser + validator
│   ├── hub/                # kula-hub: instances, their connections, its page and locales
│   ├── i18n/               # Embedded locale JSON + lookup
│   │   └── locales/        # 27 locale files (ar, de, en, es, fr, ...)
│   ├── sandbox/            # Landlock LSM enforcement
│   ├── storage/            # Tiered ring-buffer storage engine
│   │   └── testdata/       # Fuzz corpus
│   ├── sysinfo/            # Live hardware inventory for /api/system-info
│   ├── tui/                # Bubble Tea terminal UI
│   ├── backup/             # Cron-scheduled tier-file backups
│   └── web/                # HTTP(S) server, API, WS, auth, Ollama, Prometheus
│       └── static/         # Embedded SPA (HTML/CSS/JS), fonts, icons
│
├── addons/                 # Build / test / packaging / ops scripts
│   ├── build.sh            # Build + cross-compile
│   ├── check.sh            # govulncheck + gofmt + vet + race tests + golangci-lint
│   ├── benchmark.sh        # Storage benchmark suite
│   ├── fuzz.sh             # Run the fuzz targets
│   ├── test-frontend-regressions.sh # Browser frontend regression tests
│   ├── install.sh          # Original installer, kept as published
│   ├── install_v2.sh       # Second guided installer, kept as published
│   ├── install_v3.sh       # Current guided installer
│   ├── build_deb.sh        # Debian/Ubuntu package builder
│   ├── build_rpm.sh        # RHEL/Fedora package builder
│   ├── build_aur.sh        # Arch AUR package builder
│   ├── build_snap.sh       # Snap builder
│   ├── build_appimage.sh   # AppImage builder
│   ├── release.sh          # Release orchestration
│   ├── inspect_tier.py     # Standalone Python tier-file decoder
│   ├── reverse_proxy.py    # Test proxy for the Unix-socket listener
│   ├── go_modules_updates.py / update.py / chartjs-updates.py
│   ├── tools/              # golangci-lint, govulncheck, Semgrep and zizmor, pinned by hash
│   ├── build-chartjs.sh    # Rebuilds the vendored Chart.js bundle from chartjs/
│   ├── chartjs/            # Chart.js bundle inputs: pinned packages, entry, Date adapter
│   ├── ansible/            # Ansible deployment role
│   ├── bash-completion/    # Bash completion script
│   ├── build_snap/         # Snapcraft image for build_snap.sh's Docker builds
│   ├── docker/             # Dockerfile + compose + push scripts; showcase/ runs every feature
│   ├── init/               # Service files: systemd, OpenRC, SysVinit, runit, s6, dinit, Shepherd
│   ├── man/                # man page (kula.1)
│   └── packaging/          # Packaging helpers (font/game removal)
│
├── scripts/                # Operator helpers (kula-cert.sh, nvidia-exporter.sh, custom_example.py)
├── landing/                # kula.ovh landing page
├── reviews/                # Historical review documents per version
├── dist/                   # Build output (packages)
│
├── config.example.yaml     # Fully-commented config template
├── config.yaml             # Local working config (gitignored content)
├── go.mod / go.sum         # Go module definition
├── version.go              # //go:embed VERSION → kula.Version
├── VERSION                 # Current version string
├── CHANGELOG.md            # Detailed changelog
├── README.md               # Project README
├── AGENTS.md               # Instructions for AI agents; internal/{storage,web,hub} and cmd/kula-scan have their own
├── SECURITY.md             # Security policy
├── LICENSE                 # GNU AGPLv3
├── .dockerignore           # Keeps history and local files out of the Docker build context
└── .github/                # CI workflows, issue/PR templates, governance
```

## The `internal/` packages

Everything substantive lives under `internal/`, so it can't be imported by external modules.
Each package is documented in its own page:

| Package | Page |
|---------|------|
| `collector` | [Collector Subsystem](04-collector.md) |
| `config` | [Configuration reference](../user/04-configuration.md) (user) |
| `storage` | [Storage Engine](05-storage-engine.md) + [Codec](06-storage-codec.md) |
| `web` | [Web Server & API](07-web-server-api.md) + [Security](08-security.md) |
| `sandbox` | [Landlock Sandbox](09-sandbox.md) |
| `tui` | [Frontend](10-frontend.md) |
| `i18n` | [Internationalization](11-i18n.md) |
| `backup` | [Backups](../user/12-backups.md) (user) |
| `sysinfo` | [Web Dashboard](../user/05-web-dashboard.md) (user) |

## Version embedding

[version.go](../../version.go) uses `//go:embed VERSION` to bake the version string into
`kula.Version`, which `cmd/kula/main.go` reads as `var version = kula.Version`. Bump the
[`VERSION`](../../VERSION) file to release a new version; the build script reads it for package
names too.

## The binaries

The module produces four binaries and ships three:

- **`./cmd/kula`** — the released binary (and Docker image).
- **`./cmd/kula-hub`** — shows the dashboards of many instances in one place. Each release ships it
  as an asset of its own, `kula-hub-linux-<version>-<arch>.gz`; the packages, tarballs and Docker
  image leave it out. See [Kula Hub](17-kula-hub.md).
- **`./cmd/kula-scan`** — the black-box safeguard scanner for a running instance, which imports
  nothing from `internal/`. Each release ships it as an asset of its own,
  `kula-scan-linux-<version>-<arch>.gz`; the packages, tarballs and Docker image leave it out. See
  [kula-scan](13-kula-scan.md).
- **`./cmd/gen-mock-data`** — the mock-history fixture generator used by storage testing; not
  in releases, but covered by the same gate. See [Testing](12-testing.md#realistic-mock-history).

Next: [Building & Toolchain](03-building.md).
