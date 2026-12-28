# Kula Hub

`kula-hub` ([`cmd/kula-hub`](../../cmd/kula-hub)) shows the dashboards of many Kula instances from
one place. This page is about how it is built; the [user guide](../user/18-kula-hub.md) is about
running it.

> [!IMPORTANT]
> Kula Hub is in beta, and says so in its page, in `--help`, `-version` and the log
> ([`main.go`](../../cmd/kula-hub/main.go)), in its example config, and in the README, the changelog
> and the docs. Change them together once it is not.

## The idea

The hub serves **Kula's own dashboard, from its own build**, once for each instance, below
`/i/<id>/`, and passes on only the **data** the dashboard asks for.

```
browser ── /            the hub's page: overview, editor, frames
        ── /i/<id>/     Kula's index.html and js/app/, from the hub's binary
        ── /i/<id>/api/… , /i/<id>/ws
                 │
              kula-hub ── one signed-in connection for each instance ── kula, kula, kula
```

It would be less code to proxy the instance whole, page and scripts too. Then every instance could
run script in the hub's origin, where the session that manages all the others is. So nothing an
instance sends is ever served as a page or a script.

What follows from it: a dashboard is as new as the hub, not as its instance, so the dashboard's
modules have to go on taking the answers of older Kulas.

## Files

| File | |
|---|---|
| [`internal/web/site.go`](../../internal/web/site.go) | What of Kula's web server the hub uses: `Site`, `SiteRoutes`, `Dashboard`, `Stream` |
| [`internal/hub/hub.go`](../../internal/hub/hub.go) | `Hub`: its routes, the list's API, the overview's stream |
| [`internal/hub/instances.go`](../../internal/hub/instances.go) | `Instance`, what is accepted of one, and the file that keeps them |
| [`internal/hub/upstream.go`](../../internal/hub/upstream.go) | The HTTP client of one instance: sign-in, certificate, and what each failure is called |
| [`internal/hub/conn.go`](../../internal/hub/conn.go) | The supervisor that keeps one instance connected |
| [`internal/hub/summary.go`](../../internal/hub/summary.go) | What the overview takes from a sample, and the CPU of the last hour |
| [`internal/hub/proxy.go`](../../internal/hub/proxy.go) | The routes a dashboard may ask an instance for |
| [`internal/hub/static/`](../../internal/hub/static), [`locales/`](../../internal/hub/locales) | The hub's page, and the strings it adds to Kula's |
| [`internal/config/hub.go`](../../internal/config/hub.go) | `HubConfig`: its settings, defaults and refusals |

## The server

`web.NewSite` returns the `Server` that `kula serve` has, with other routes. Listeners, TLS,
connection and request limits, sessions, CSRF, the `Host` check, security headers, compression and
the access log are the same code, so a safeguard added to Kula is the hub's as well. A site gives
its files, its locales and a function that registers its routes:

| Method of `SiteRoutes` | For |
|---|---|
| `API` | A route that needs the session, and the CSRF token for a method that changes something |
| `PublicAPI` | One that does not |
| `Web` | A page or a file |
| `Dashboard(prefix, page)` | Kula's dashboard, with its files, session and translation routes |

The session cookie is `kula_hub_session`: cookies do not tell ports apart, so a hub and a Kula on one
host would otherwise sign each other out.

A dashboard's page has `frame-ancestors 'self'` where every other has `'none'`: the hub's own page
shows it in a frame.

## One connection for each instance

`conn.run` signs in, reads `/api/config`, opens `/ws` and stays on it. Every sample goes to the
dashboards open on that instance through a `web.Stream`, unread; once in `summaryInterval` one is
decoded for the overview. Kula allows 5 WebSockets for each address by default, so the browsers
behind a hub cannot each have one.

A connection that ends or fails has a **state**, which the page translates (`hub_state_*`):
`connecting`, `online`, `unreachable`, `untrusted`, `signin`, `limited`, `redirected`, `not_kula`.
It decides the wait before the next try too. A refused login waits ten minutes, since Kula locks an
account after five.

While an instance is not online, nothing is sent to it for a dashboard: its routes answer `503` with
`Retry-After`, and `/ws` is refused. The dashboard then does what it does when its own Kula is away,
and recovers alone.

## What an instance may send

An instance may be broken, or somebody else's. So:

- Only the routes in `proxied` are passed on, and `/api/config` field by field.
- `passOn` sets the `Content-Type` itself, and takes only `Retry-After` and the gzip encoding from the
  answer. A `Set-Cookie`, a `Location` or a policy of the instance never reaches the browser. A `401`
  becomes a `503`: it is the hub's session that ended there, not the visitor's.
- Redirects are not followed, or the password would go wherever one points.
- Every answer and every message is bounded, after decompression.
- Its texts (host name, version, error details) reach the page as text only: `dom.js` has no way to
  set HTML.

`TestOnlyDataOfAnInstanceReachesTheBrowser` has an instance that tries.

A certificate is verified against the system's CAs and `instances.ca_file`, or it is exactly the one
whose SHA-256 fingerprint was accepted. The fingerprint is checked in `VerifyConnection`, which runs
on resumed connections too. An instance's password leaves the hub only to the origin it was given
for: a changed origin or fingerprint needs it again (`password_again`).

## API

All of it needs the session when `web.auth` is on, except `/api/config`, which the login form reads.

| Route | |
|---|---|
| `GET /api/config` | Theme, language, and the version once signed in |
| `GET /api/hub/instances` | `{"instances": […]}`, each with its state and summary, never its password |
| `POST /api/hub/instances` | Adds one: `url`, `name`, `group`, `username`, `password`, `fingerprint`, `force` |
| `PUT`, `DELETE /api/hub/instances/{id}` | Changes or removes one |
| `POST /api/hub/instances/{id}/retry` | Tries to connect now |
| `GET /ws` | The same list, whenever it changed |
| `/i/{id}/…` | A dashboard and its data |

Adding and changing connect first. A failure is a `422` with the state, the detail and, for a
certificate, its fingerprint; `force` saves regardless.

## The page

[`hub.html`](../../internal/hub/static/hub.html) loads Kula's `style.css`, `i18n.js`, `prefs.js` and
`topbar.js`, and the modules under `static/hub/`. `overview.js` draws the cards, `viewer.js` the
frames, `editor.js` the form, and `main.js` routes between them by the address: `#/` and
`#/view/<id>[,<id>…]`.

A frame is kept as long as its instance is shown, whatever changes beside it. Theme and language are
plain preferences of the origin, so the page and every frame follow each other through `storage`
events.

`prefs.js` keeps what concerns one host's devices under `key@<id>` when the page sets
`window.KULA_PREF_SCOPE`: a selected network interface means nothing on another host. A new
preference of that kind goes in its list.

A string of the hub's is `hub_*`, in all 27 files of
[`internal/hub/locales`](../../internal/hub/locales). `TestLocales` requires every language, the same placeholders,
and no string the page does not show. Where Kula has the string already, use that one.

## Sandbox

`sandbox.EnforceHub` is `kula serve`'s confinement without the collectors: the config, the storage
directory, the certificate, the CA file and the listener. TCP connections and DNS are not confined,
since instances are added while the hub runs and Landlock takes no more grants then. The log line says
so.

## Tests

- [`hub_test.go`](../../internal/hub/hub_test.go) runs a hub against a real Kula server, and against a fake one that
  misbehaves: wrong logins, changed certificates, redirects, oversized and hostile answers, outages.
- [`page_test.go`](../../internal/hub/page_test.go) requires the integrity of every script of both pages, as served,
  and the locales.
- [`cmd/kula-hub/main_test.go`](../../cmd/kula-hub/main_test.go) runs the command line, and the hub under its sandbox.
- [`hub_test.mjs`](../../internal/hub/testdata/hub_test.mjs) drives the real hub and two real Kulas in Chromium
  ([Testing](12-testing.md#real-browser-fixtures)).

Next: back to the [documentation index](../README.md).
