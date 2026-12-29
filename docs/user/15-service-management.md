# Service Management

Kula ships ready-made service files for systemd, OpenRC, SysVinit, runit, s6, dinit and GNU
Shepherd under [`addons/init/`](../../addons/init/). The `.deb` and `.rpm` packages install the
systemd unit automatically; the steps below are for manual setup or non-systemd systems.

All of them run Kula as a dedicated unprivileged `kula:kula` user, with config at
`/etc/kula/config.yaml`, data at `/var/lib/kula`, and an optional Unix-socket runtime dir at
`/run/kula`. The config holds the password hash, the Prometheus token and database passwords,
so root owns it: `/etc/kula` is `root:kula 0750` and `config.yaml` `root:kula 0640`. The
service reads it through its group and cannot rewrite it; `/var/lib/kula` is `kula:kula 0750`.

## systemd

```bash
sudo cp addons/init/systemd/kula.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now kula
```

Follow the logs:

```bash
journalctl -f -t kula
# or
journalctl -u kula -f
```

The provided unit is hardened as **defense in depth on top of Kula's built-in Landlock
sandbox**:

- `Type=simple`, `Restart=on-failure` (5 s backoff).
- Runs as `User=kula`, `WorkingDirectory=/var/lib/kula`.
- `ProtectSystem=strict` with `ReadWritePaths=/var/lib/kula` and `ReadOnlyPaths=/etc/kula`.
  For [`web.tls`](04-configuration.md#webtls), keep the certificate and key in `/etc/kula/tls`
  (see [HTTPS](17-https.md#lets-encrypt-with-certbot)); without them,
  Kula keeps the self-signed certificate it makes in `/var/lib/kula/tls`.
- Drops all capabilities (`CapabilityBoundingSet=` / `AmbientCapabilities=`),
  `NoNewPrivileges=true`, `PrivateTmp`, `PrivateDevices`, `ProtectKernel*`, `RestrictNamespaces`,
  `LockPersonality`, `RemoveIPC`, `UMask=0077`. Without capabilities Kula cannot bind a port
  below 1024; to serve on 443, see [Port 443](17-https.md#port-443).
- Address families limited to `AF_UNIX AF_INET AF_INET6 AF_NETLINK`.
- `RuntimeDirectory=kula` creates/cleans `/run/kula` for the optional Unix socket.
- `LimitNOFILE=8192`, a backstop behind
  [Kula's own limit on connections](04-configuration.md#open-connections).
- `MemoryMax=1G` and `GOMEMLIMIT=512MiB` (see [Memory limit](#memory-limit)).

> Note: `/proc`-hiding (`ProtectProc`/`ProcSubset`) and syscall filtering are intentionally
> **omitted** — a monitoring daemon must read system-wide `/proc`, `/sys/fs/cgroup`, and
> runtime sockets, so over-restricting them would break collection. `ProtectClock` is omitted
> as well: its seccomp filter also denies the read-only `adjtimex()` call Kula uses to detect
> clock synchronization, which would report every clock as unsynchronized. Clock writes remain
> impossible because `CAP_SYS_TIME` is dropped.

### Memory limit

`MemoryMax=1G` is a backstop, not a budget: should Kula's memory ever run away, the kernel
kills Kula, and `Restart=on-failure` starts it again, instead of picking another process on
the host. Kula answers at most two history requests at a time, so its memory no longer grows
with the number of requests: with three days of history, a flood of requests for all of it at
full width peaked at about 340 MB (10 at once) and 470 MB (30 at once) on a host with a few
containers. Samples grow with every container, disk and interface, and the same flood peaked
at about 1 GB with 40 containers.

`Environment=GOMEMLIMIT=512MiB` is a soft target for Go's garbage collector, set well below
`MemoryMax`: once Kula's memory passes it, the collector runs more often to stay near it, trading
some CPU during a burst of requests for headroom under the hard limit. It never makes Kula fail
an allocation, and the collector's share of CPU is capped, so a host whose working set is larger
simply runs above it.

On a host with dozens of containers, disks or interfaces, raise both with a drop-in rather than by
editing the unit, so a package upgrade keeps them:

```bash
sudo systemctl edit kula
```

```ini
[Service]
MemoryMax=2G
Environment=GOMEMLIMIT=1GiB
```

`MemoryMax=infinity` removes the limit. `systemctl status kula` shows Kula's memory use
against it on the `Memory:` line.

## OpenRC

```bash
sudo cp addons/init/openrc/kula /etc/init.d/
sudo rc-update add kula default
sudo rc-service kula start
```

The script declares `need net` / `after firewall`, runs backgrounded as `kula:kula`, and
ensures `/var/lib/kula` and `/run/kula` exist with the right ownership via `start_pre`.

Unlike the systemd unit, the OpenRC script adds no confinement beyond the `kula` user: no
read-only system, private `/tmp`, dropped capability bounding set or memory limit. Kula's own
Landlock sandbox still applies, on a kernel that has Landlock enabled; without it, the user's
permissions are all that bound Kula.

## runit

```bash
sudo cp -r addons/init/runit/kula /etc/sv/
sudo ln -s /etc/sv/kula /var/service/
```

The `run` script creates `/run/kula`, fixes ownership, and execs Kula as `kula:kula` with
`chpst`. A logging service is provided under `addons/init/runit/kula/log/`; it writes to
`/var/log/kula`, which it creates.

Like OpenRC, runit adds no confinement beyond the `kula` user; only Kula's Landlock sandbox,
where the kernel has it, goes further.

## SysVinit

For Debian, Devuan and distributions based on them: the script uses `start-stop-daemon` from
dpkg (1.20.6 or newer) and the LSB functions in `/lib/lsb/init-functions`.

```bash
sudo cp addons/init/sysvinit/kula /etc/init.d/
sudo update-rc.d kula defaults
sudo service kula start
```

Kula logs to `/var/log/kula.log`, which only root can read
(see [Log rotation](#log-rotation)). SysVinit does not supervise services: should Kula exit,
nothing starts it again.

## s6

The service is in the source format of [s6-rc](https://skarnet.org/software/s6-rc/): `kula-srv`
runs Kula, `kula-log` its logger, and the bundle `kula` is both. On Artix Linux:

```bash
sudo cp -r addons/init/s6/kula-srv addons/init/s6/kula-log /etc/s6/adminsv/
sudo touch /etc/s6/adminsv/default/contents.d/kula
sudo s6-db-reload
sudo s6-rc -u change kula
```

Elsewhere, copy both directories to the source directory of your service database, compile it
with `s6-rc-compile` and switch to it with `s6-rc-update`. Without s6-rc, they work as a plain
s6 service directory too: `kula-srv` as `kula`, and `kula-log` as `kula/log`.

The logger writes to `/var/log/kula`, which it creates, and rotates the log itself.

## dinit

Needs dinit 0.19 or newer.

```bash
sudo cp addons/init/dinit/kula addons/init/dinit/kula-prepare /etc/dinit.d/
sudo dinitctl enable kula
```

`kula-prepare` creates `/run/kula` before Kula starts. Kula waits for `local.target` and
`network.target`, where the system has them, as Artix and Chimera Linux do. If yours mounts
`/var` in a service of another name, add an `after:` line for it to both files. dinit restarts
Kula 5 s after a failure. Kula logs to `/var/log/kula.log`, which only root can read
(see [Log rotation](#log-rotation)).

## GNU Shepherd

Needs Shepherd 1.0 or newer.

```bash
sudo install -D -m 0644 addons/init/shepherd/kula.scm /etc/shepherd/kula.scm
echo '(load "/etc/shepherd/kula.scm")' | sudo tee -a /etc/shepherd.scm
sudo herd load root /etc/shepherd/kula.scm
```

The last command starts Kula without a reboot. Shepherd starts it again 5 s after it exits. Kula
logs to `/var/log/kula.log`, which Shepherd's own `log-rotation` service rotates if you have it;
`herd status kula` shows the last lines.

Guix System generates Shepherd's configuration and has no `/usr/bin/kula`: declare a
`shepherd-service` in the system configuration there, with `kula.scm` as the model.

## Confinement outside systemd

Like OpenRC and runit, SysVinit, s6, dinit and Shepherd add no confinement beyond the `kula`
user, and no memory limit; only Kula's Landlock sandbox, where the kernel has it, goes further.

## Log rotation

Under SysVinit and dinit nothing rotates `/var/log/kula.log`, and Kula logs every request by
default (`web.logging`). With logrotate, put this in `/etc/logrotate.d/kula`:

```
/var/log/kula.log {
    weekly
    rotate 4
    compress
    missingok
    notifempty
    copytruncate
}
```

`copytruncate` is needed, as Kula does not reopen its log.

## Prerequisites (manual setup)

Before enabling any of these, ensure:

1. The binary is at `/usr/bin/kula`.
2. A `kula` system user/group exists:
   ```bash
   sudo useradd --system --home-dir /var/lib/kula --shell /usr/sbin/nologin kula
   ```
3. Config exists at `/etc/kula/config.yaml`, readable by the `kula` group only:
   ```bash
   sudo install -d -m 0750 -o root -g kula /etc/kula
   sudo install -m 0640 -o root -g kula config.example.yaml /etc/kula/config.yaml
   ```
4. Data dir exists: `sudo install -d -m 0750 -o kula -g kula /var/lib/kula`.

The distro packages handle all of this for you.

## Running in a container

For Docker/Podman, you don't need an init script — see the
[Docker section of Installation](02-installation.md#docker). Use `--pid host --network host
--cgroupns host -v /proc:/proc:ro` so Kula can see the host and its containers; that section
also drops its capabilities and mounts the host's utmp or logind sessions so it can count
logged-in users.

Next: [Troubleshooting](16-troubleshooting.md).
