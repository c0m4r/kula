# Kula Hub

> [!IMPORTANT]
> Kula Hub is in beta. Its settings, files and API may still change in any release. It keeps the
> passwords of your instances, so read [Security](#security) before you rely on it. Kula itself is
> not affected: it works the same with or without a hub.

`kula-hub` shows many Kula instances in one place. It is a program of its own: it runs on one
host, connects to the Kulas you add in its page, and gives you

- an **overview** with a card for each instance: CPU, RAM, the fullest file system, load, network,
  uptime and the CPU of the last hour, live, in groups you name,
- the **full dashboard** of any instance, and up to four side by side,
- a **list you manage in the page**: add, change and remove instances, with the password and the
  certificate of each.

The instances need no change and do not know of each other. The hub signs in to them as a browser
would, and stores no metrics: history stays with each instance.

It works with Kula 0.21 and later. The dashboards are the hub's own copy of Kula's, so keep the
hub at least as new as the newest instance.

## Install

Each release ships the hub as an asset of its own, for `amd64`, `arm64` and `riscv64`:

```bash
wget https://github.com/c0m4r/kula/releases/download/<version>/kula-hub-linux-<version>-amd64.gz
wget https://github.com/c0m4r/kula/releases/download/<version>/CHECKSUMS.sha256.txt
sha256sum -c --ignore-missing CHECKSUMS.sha256.txt
gunzip -c kula-hub-linux-<version>-amd64.gz > kula-hub
chmod +x kula-hub
```

From source, `./addons/build.sh` builds it next to `kula`.

## Try it

```bash
./kula-hub
```

Without a config file the hub listens on this machine only: open <http://localhost:27961>, press
**Add instance** and enter the URL of a Kula, such as `http://192.0.2.10:27960`. To look at a hub on
a server, forward the port: `ssh -L 27961:localhost:27961 server`.

It keeps its data in `/var/lib/kula-hub`, or in `~/.kula-hub` when it may not write there.

## Run it as a service

The hub acts with the passwords of all your instances. Give it a user of its own, and a login of
its own before other hosts reach it:

```bash
sudo install -m 755 kula-hub /usr/local/bin/kula-hub
sudo useradd --system --home-dir /var/lib/kula-hub --shell /usr/sbin/nologin kula-hub
kula-hub hash-password
```

Write `/etc/kula-hub/config.yaml` with the hash and salt that prints:

```yaml
web:
  listen: ""            # all addresses
  tls:
    enabled: true       # self-signed until you set cert and key
  auth:
    enabled: true
    username: admin
    password_hash: "…"
    password_salt: "…"
```

```bash
sudo chown -R root:kula-hub /etc/kula-hub
sudo chmod 750 /etc/kula-hub && sudo chmod 640 /etc/kula-hub/config.yaml
sudo wget -O /etc/systemd/system/kula-hub.service \
  https://raw.githubusercontent.com/c0m4r/kula/<version>/addons/init/systemd/kula-hub.service
sudo systemctl daemon-reload
sudo systemctl enable --now kula-hub
```

Then open `https://<host>:27961`. The log has the fingerprint of the self-signed certificate:
`journalctl -u kula-hub | grep fingerprint`.

Without `web.auth`, the hub refuses to start on any address other hosts reach. Behind something that
asks for a password itself, such as an authenticating reverse proxy, `web.open_access: true` allows
it.

## Add instances

| Field | |
|---|---|
| **URL** | Where a browser on the hub's host would open that Kula, with its port and `web.base_path`. Without a scheme it is `http://`. |
| **Name** | What the card says. Empty: the host name the instance reports. |
| **Group** | Cards of the same group stand together. |
| **Username, Password** | Of the instance's own `web.auth`, if that is on. |

The hub connects before it saves, and says what is wrong:

| It says | What to do |
|---|---|
| **Not reachable** | The detail has the reason, such as a refused connection. The Kula may listen on its own host only (`web.listen`), or a firewall may be in the way. |
| **Sign-in needed** | The instance asks for a username and password, or refuses the ones you gave. |
| **Certificate not trusted** | See [Certificates](#certificates). |
| **Is at another URL** | The instance redirects, usually from `http://` to `https://`. Press the button to use that URL. |
| **Refuses for now** | The instance answers `429`: too many logins or connections from the hub's address. The hub tries again after a minute. |
| **Not a Kula** | Something else answers, or `web.ui` is off there, or the URL lacks its `web.base_path`. |

**Save anyway** keeps an instance that is away for now. The hub goes on trying: every half a minute
at most, and after a refused login every ten minutes, as Kula locks an account that is tried too
often. **Retry** on the card tries at once.

A Kula without a login does not answer to a [public host name](13-reverse-proxy.md#the-host-name-with-auth-disabled)
unless its `web.security.allowed_hosts` has it. When the detail says `host not allowed`, add the
name there, or use the IP address in the URL.

### Certificates

An instance with `https://` must present a certificate the hub trusts. There are three ways:

- **A public CA** issued it, such as Let's Encrypt: nothing to do.
- **Your own CA** issued it, as [`kula-cert.sh`](17-https.md) can: name the CA's certificate in
  `instances.ca_file` and restart the hub.
- **Self-signed**, as Kula makes one by default: the hub shows its SHA-256 fingerprint. Compare it
  with the one in the log of that Kula (`journalctl -u kula | grep fingerprint`), then accept it.
  From then on the hub accepts that one certificate and no other.

There is no switch to accept any certificate: the hub would hand the password to whoever answers.
When an accepted certificate changes, the card says so, and the hub sends nothing until you have
compared and accepted the new one, with the password.

## Look at dashboards

A click on a card opens the dashboard of that instance. The list at the top switches to another
instance, **◫** puts one more beside it (up to four), and **↗** opens the dashboard in a tab of its
own. The address keeps what is shown, so a pair of dashboards can be a bookmark.

Theme, language, time zone, layout and accessibility settings are the same in the overview and in
every dashboard. What concerns the devices of one host (the selected interface or disk, split
charts, graph bounds) is kept for each instance.

Everyone who looks at an instance through the hub shares one connection to it, so an instance
counts one client whatever its `web.max_websocket_conns_per_ip`. The [AI assistant](10-ai-assistant.md)
of an instance works too; its limit on questions per minute is then shared by all users of the hub.

## Configuration

Every setting, with its default, is in
[`cmd/kula-hub/config.example.yaml`](../../cmd/kula-hub/config.example.yaml). `kula-hub -config FILE`
writes that example to `FILE` if it does not exist. Without `-config`, the hub reads
`kula-hub.yaml` in the current directory if there is one.

| Setting | Default | |
|---|---|---|
| `storage.directory` | `/var/lib/kula-hub` | The instances, the sessions and the self-signed certificate. |
| `instances.ca_file` | | PEM file of further CAs for the certificates of instances. |
| `global.default_theme` | `auto` | `auto`, `light` or `dark`. |
| `global.show_version` | `true` | |
| `web.listen`, `web.port` | `127.0.0.1`, `27961` | |
| `web.open_access` | `false` | Listen beyond this machine without `web.auth`. |
| `web.base_path`, `web.unix_socket`, `web.trust_proxy` | | As in [Kula](13-reverse-proxy.md). |
| `web.tls` | off | As in [Kula](17-https.md). |
| `web.auth` | off | As in [Kula](07-authentication.md), `users` included. Every user sees and manages every instance. |
| `web.security.allowed_hosts` | | As in Kula. |
| `web.max_websocket_conns`, `…_per_ip` | `200`, `40` | One for the overview, one for each open dashboard. |
| `web.lang`, `web.logging` | | As in Kula. |

`KULA_HUB_LISTEN`, `KULA_HUB_PORT` and `KULA_HUB_DIRECTORY` override their settings.

The list of instances is not in the config: it is
`<storage.directory>/instances.json`, which the page manages. Back that file up to keep the list, as
the secret it is.

## Security

- **The hub holds passwords.** It needs them to sign in, so `instances.json` has them as they are,
  readable by the hub's user only. They are never sent to a browser, and changing the address of an
  instance needs its password again.
- **An instance cannot reach the others through the hub.** The pages and scripts are the hub's own;
  of what an instance answers, only the data of a fixed list of routes goes on, as data.
- **Whoever may sign in to the hub** sees and manages all instances, and can have the hub connect to
  any address it reaches. Give accounts to those you trust with that.
- Over `http://`, the password of an instance crosses the network unencrypted. The form warns of it.
  Use [HTTPS](17-https.md) or a VPN between the hub and its instances.
- The hub confines itself with Landlock as Kula does, but for its connections: instances are
  on ports it cannot know when it starts.

Next: [Troubleshooting](16-troubleshooting.md).
