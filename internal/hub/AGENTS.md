# kula-hub — an instance sends data, never a page

`cmd/kula-hub`, `internal/hub`, on `internal/web/site.go`, whose rules are in
`internal/web/AGENTS.md`. The hub shows an instance with Kula's dashboard from its own build, so
whoever controls one instance does not get the hub's session. The design is in
`docs/dev/17-kula-hub.md`, which also lists every place that says the hub is in beta.

This file is not in `static/`, because everything there is embedded and served.

- Pass on a route of an instance only through `proxied` (`proxy.go`), and nothing of its headers
  but what `passOn` picks. Never serve HTML, a script or a redirect of an instance
  (`TestOnlyDataOfAnInstanceReachesTheBrowser`).
- A password goes only to the origin it was entered for, over a verified or pinned certificate. A
  changed origin or fingerprint asks for it again, and no redirect is followed. No setting skips
  the verification; do not add one.
- One WebSocket for each instance, whatever the number of viewers: Kula allows 5 per address.
- The dashboard's modules run against older instances too: a field they read that is new in Kula
  may be missing.
- A preference that concerns one host's devices goes in the list of `storageKey()`
  (`internal/web/static/js/app/prefs.js`).
- A `hub_*` string goes in all 26 files of `internal/hub/locales/`, and one no page shows is
  refused (`TestLocales`).
- The hub's example config is its defaults (`TestHubExampleConfigShowsTheDefaults`).
- By default it never listens beyond loopback without a login (`TestHubIsNotOpenByAccident`).

After a change, run `node --experimental-websocket internal/hub/testdata/hub_test.mjs` (it needs
Chromium). `./addons/test-frontend-regressions.sh` runs it too, `./addons/check.sh` does not.
