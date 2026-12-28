# Kula

**Real-time, self-contained Linux® monitoring tool.**

One binary, nothing else to install. No account, no cloud, no telemetry.<br>
Kula never phones home: your metrics stay on your machine, under your control.

🌏 [Website](https://kula.ovh) · 👀 [Demo](https://demo.kula.ovh/) · 💻 [Source](https://github.com/c0m4r/kula) · 📚 [Documentation](https://github.com/c0m4r/kula/blob/main/docs/README.md) · 📝 [Changelog](https://github.com/c0m4r/kula/blob/main/CHANGELOG.md)

## Preview

![Kula dashboard](https://kula.ovh/dark.png)

## What it does

Kula reads system metrics every second directly from `/proc` and `/sys`, stores them in a built-in ring-buffer storage engine of a fixed size, and serves them through a web dashboard, a terminal UI and a Prometheus endpoint.

- **System:** CPU, GPU, load, memory, swap, network, disks, filesystems, processes, temperatures, battery
- **Applications:** Docker and Podman containers, nginx, Apache2, PostgreSQL, MySQL / MariaDB, your own custom metrics
- **Dashboard:** live charts, zoom and pan through history, 26 languages
- **Private:** no cloud, no telemetry, no registration; works in air-gapped networks

## Quick start

```bash
docker run -d --name kula --restart unless-stopped \
  --pid host --network host --cgroupns host \
  --read-only --cap-drop ALL --security-opt no-new-privileges:true \
  -v /proc:/proc:ro -v kula_data:/app/data \
  c0m4r/kula:latest
```

Open [http://localhost:27960](http://localhost:27960), or port 27960 on the server's IP address.

**The dashboard has no password by default, and the image listens on all interfaces.** On a server that others can reach, turn on authentication (see below), or add `-e KULA_LISTEN=127.0.0.1` to the command to keep Kula local.

To only try it, with nothing kept afterwards:

```bash
docker run --rm -it --name kula \
  --pid host --network host --cgroupns host \
  --cap-drop ALL --security-opt no-new-privileges:true \
  -v /proc:/proc:ro \
  c0m4r/kula:latest
```

### What the options are for

| Option | Why |
|--------|-----|
| `--pid host` | See the host's processes |
| `--network host` | See the host's network interfaces |
| `--cgroupns host` | Read the usage of other containers; without it they are missing or read zero |
| `-v /proc:/proc:ro` | Read the host's metrics |
| `-v kula_data:/app/data` | Keep the history; the only place Kula writes to |
| `--read-only`, `--cap-drop ALL`, `no-new-privileges` | Kula needs no privileges, and runs as an unprivileged user |

## Docker Compose

```yaml
services:
  kula:
    image: c0m4r/kula:latest
    container_name: kula
    restart: unless-stopped

    # Needed to monitor the host and its containers
    pid: host
    network_mode: host
    cgroup: host

    # Kula needs no privileges
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]

    environment:
      KULA_DIRECTORY: /app/data
      # KULA_LISTEN: 127.0.0.1
      # KULA_PORT: 27960

    volumes:
      - /proc:/proc:ro
      - kula_data:/app/data
      # Your own configuration (create the file first):
      # - ./config.yaml:/app/config.yaml:ro

volumes:
  kula_data:
```

## Tags

| Tag | Image |
|-----|-------|
| `latest` | The newest release |
| `X.Y.Z` | That release, for example `0.22.0` |

Architectures: `linux/amd64`, `linux/arm64`, `linux/riscv64`.

A tag can be moved to another image, a digest cannot. To run exactly the image you checked, add its digest, shown under *Tag summary* on this page, and change both to upgrade:

```text
c0m4r/kula:<version>@sha256:<digest>
```

More about [image digests](https://docs.docker.com/dhi/explore/security-concepts/digests/).

## Configuration

### Environment variables

| Variable | Overrides |
|----------|-----------|
| `KULA_LISTEN` | `web.listen`, the address to listen on |
| `KULA_PORT` | `web.port`, 27960 by default |
| `KULA_BASE_PATH` | `web.base_path`, a URL prefix such as `/kula` |
| `KULA_UNIX_SOCKET` | `web.unix_socket`, a socket to listen on instead of TCP |
| `KULA_LOGLEVEL` | `web.logging.level`: `access`, `perf` or `debug` |
| `KULA_DIRECTORY` | `storage.directory`, where the history is stored |
| `KULA_MOUNTS_DETECTION` | `collection.mounts_detection`: `auto`, `host` or `self` |
| `KULA_POSTGRES_PASSWORD` | `applications.postgres.password` |
| `KULA_MYSQL_PASSWORD` | `applications.mysql.password` |

### Configuration file

Everything else is set in `config.yaml`. Copy the one from the image, and let only root and the container's group (101) read it, as it may hold secrets:

```bash
docker run --rm --entrypoint cat c0m4r/kula:latest \
  /app/config.yaml > config.yaml
sudo chown root:101 config.yaml
sudo chmod 0640 config.yaml
```

Edit it, then mount it by adding this to `docker run`, or by uncommenting the line in the Compose file:

```text
-v "$PWD/config.yaml:/app/config.yaml:ro"
```

Every setting is explained in the [configuration reference](https://github.com/c0m4r/kula/blob/main/docs/user/04-configuration.md).

### Authentication

Generate a password hash:

```bash
docker run --rm -it c0m4r/kula:latest hash-password
```

Put the result in the `web.auth` section of `config.yaml` and restart Kula:

```yaml
web:
  auth:
    enabled: true
    username: admin
    password_hash: "<hash>"
    password_salt: "<salt>"
```

If you leave authentication off and get `403 host not allowed`, add the name you reach Kula by to `web.security.allowed_hosts`. More in [Authentication](https://github.com/c0m4r/kula/blob/main/docs/user/07-authentication.md).

### HTTPS

Put a [reverse proxy](https://github.com/c0m4r/kula/blob/main/docs/user/13-reverse-proxy.md) in front of Kula, or, from version 0.23.0, let Kula serve [HTTPS itself](https://github.com/c0m4r/kula/blob/main/docs/user/17-https.md#docker) with your certificate or a self-signed one. Older versions do not start with `web.tls` in `config.yaml`.

## Optional extras

### Container names and network traffic

Kula shows the CPU, memory and disk usage of other containers as it is. For their names and network traffic it also needs the Docker socket:

```text
-v /var/run/docker.sock:/var/run/docker.sock
--group-add "$(stat -c %g /var/run/docker.sock)"
```

**Access to the Docker socket equals root on the host**, so add it only if you accept that. More in [Containers](https://github.com/c0m4r/kula/blob/main/docs/user/08-application-monitoring.md#containers-docker--podman).

### Logged-in users

To count them, add whichever of these the host has:

```text
--mount type=bind,src=/run/utmp,dst=/run/utmp,readonly
--mount type=bind,src=/run/systemd/sessions,dst=/run/systemd/sessions,readonly
```

### Terminal UI

```bash
docker exec -it kula /app/kula tui
```

## Upgrading

Read the upgrade notes in the [changelog](https://github.com/c0m4r/kula/blob/main/CHANGELOG.md) first. The history stays in the `kula_data` volume.

With Compose:

```bash
docker compose pull
docker compose up -d
```

With `docker run`, remove the old container, then run the same command again:

```bash
docker pull c0m4r/kula:latest
docker stop kula
docker rm kula
```

**Are all your containers missing or at zero?** Earlier versions of this page left out `--cgroupns host` (`cgroup: host` in Compose). Add it and create the container again.

## Help

- [Installation with Docker](https://github.com/c0m4r/kula/blob/main/docs/user/02-installation.md#docker)
- [Troubleshooting](https://github.com/c0m4r/kula/blob/main/docs/user/16-troubleshooting.md)
- [Report an issue](https://github.com/c0m4r/kula/issues)

## License

Kula is licensed under the [GNU Affero General Public License v3.0](https://github.com/c0m4r/kula/blob/main/LICENSE).

- [Linux®](https://github.com/torvalds/linux) is the registered trademark of Linus Torvalds in the U.S. and other countries.
- [Chart.js](https://www.chartjs.org/) library licensed under [MIT](https://github.com/chartjs/Chart.js/blob/master/LICENSE.md)
- [Inter](https://github.com/rsms/inter) font by Rasmus Andersson licensed under [OFL-1.1](https://openfontlicense.org/)
- [Press Start 2P](https://fonts.google.com/specimen/Press+Start+2P) font by CodeMan38 licensed under [OFL-1.1](https://openfontlicense.org/)
