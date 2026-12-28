# Web Dashboard

The dashboard is a single-page application embedded directly in the Kula binary. It is built
on Chart.js with custom SVG gauges, connects over WebSocket for live updates, and falls back
to the history REST API for longer time ranges.

Open it at `http://localhost:27960` (or your configured address; `https://` with
[`web.tls`](04-configuration.md#webtls), to which an `http://` address on that port is
redirected). If `web.ui` is `false`, the dashboard is disabled and only `/metrics`, `/health`
and `/status` remain.

## Layout

- **Header** — hostname, chart search, connection status, pause, the **System Info** 📡 page
  button, the alerts 🔔 bell, theme toggle, Focus Mode 🎯 (with an optional TV mode), layout
  toggle, **Customization** ⚙️,
  the language selector, and (when enabled) the AI assistant 🤖 button and the Zombie Processes
  easter-egg button.
- **Gauges** — at-a-glance circular gauges for the headline metrics (CPU, memory, etc.).
  Gauges and chart cards can be put in any order; see [Rearranging cards](#rearranging-cards).
- **Chart cards** — one card per metric group: CPU, Load, Memory, Swap, Network Throughput,
  Packets / sec, Connections & Sockets, Disk I/O, Disk Space, Entropy, Self Monitoring,
  Thermals, GPU (load, VRAM, temperature), Processes, a capacity/power chart per battery or UPS,
  and any enabled Applications / Custom metrics.
- **Footer** — clock sync, entropy, signed-in users and Kula's own CPU/RSS, the Kula version
  (unless `global.show_version` is `false`), and a GitHub link.

## Features

### System Info

Choose **System Info** (📡) in the header to open the dedicated current-inventory page. The
at-a-glance view puts the server identity, uptime, CPU and memory first, followed by the main
storage and primary network connection when host details are enabled. Lower-level identifiers,
counters, and device tables are grouped behind the section tabs and expandable groups so they
remain available without overwhelming the main view. Use **Back to dashboard** or the browser
Back button to return to the charts.

The page refreshes every five seconds while open and visible, including when charts are paused or
viewing a historical range. Leaving it or hiding the browser tab stops requests. **Refresh now**
retries immediately and **Copy summary** copies the visible inventory as Markdown; server
discovery is shared across clients for up to five seconds, and sensors and power supplies are read
no more often than `collection.disk_temp_interval` and `collection.power_supply_interval` (10 s
by default), so their values may lag the refresh. The `#system-info` URL fragment makes
the page navigable with browser Back and Forward.

The page is split into **System**, **Storage**, **Network**, **Connected devices**, and
**Sensors & power** tabs:

- **System**: OS, kernel, architecture, hostname, system/motherboard identity, firmware type
  (UEFI when applicable), uptime, and live CPU usage/load and memory, plus the main storage and
  primary network summaries when host details are enabled.
- **Storage**: physical drives and their partitions, stacked/virtual devices grouped separately,
  capacity, model or device-mapper name, drive class and HDD/SSD medium, associated mountpoints,
  and space usage per mounted filesystem.
- **Network**: every visible interface, including virtual interfaces and loopback, sorted by
  kind; driver, MTU, link state, and link speed. IP and MAC addresses are not collected.
- **Connected devices**: current GPU names and drivers, plus PCI/USB inventory with device IDs
  and available drivers.
- **Sensors & power**: readable temperatures, fans, voltages, current, power, humidity, and
  power-supply/battery attributes (status, capacity, online state).

Everything below the System tab is host detail and stays off until
`global.show_system_details: true` is set. With the default `false`, only the System tab is
offered and the overview reports the host profile, processor, memory and uptime; the Storage,
Network, Connected devices and Sensors tabs, their summaries, and the matching API entries are
absent.

The page reads `/proc` and `/sys` directly without requiring external utilities. Available
details depend on the machine, drivers, permissions, and container namespaces. Missing
readings appear as `—`, and hardware the kernel never exposes is simply absent.

The page reports current inventory plus the latest metric sample, never stored history. Drive and
interface lists carry no live rates of their own — traffic, I/O, and busy values live in the
dashboard charts. Filesystem space comes from the configured collector's latest sample, so
remote/FUSE mounts show usage only when the collector supplies it, and usage is shown per mount.
Shared volumes can appear on multiple backing drives, so their capacities should not be summed.
The displayed inventory and metric collection timestamps make stale readings visible, and request
failures are reported on the page.

Inventory is held in memory and never written to history. Disable both the page and its API
with `global.show_system_info: false`.

### Time range & history

By default the dashboard streams live 1-second data over WebSocket. Selecting a longer time
window switches to the history API, which serves downsampled data from the appropriate
storage tier (1-minute or 5-minute aggregates for older data).

You can pick a **preset window** (1m … 30d) or a **custom range** with explicit from/to
timestamps, up to 31 days. The calendar button opens a single month calendar with From and To
fields below it, in the displayed time zone, starting with the current chart range. Click the
first day and then the last day; both days are included, and hovering previews the range. The
highlighted field shows which end the next click sets. Click the From or To date to jump to that
day and change only that end; a click more than 31 days from the start begins a new range.

A day picked in the calendar starts at 00:00:00 and ends at 23:59:59, except that today ends at
the current time. Adjust either time in its field; a time you type is kept when you pick other
days. Times follow the dashboard language's clock, not the browser's: 24-hour in Polish or
German, 12-hour with AM/PM in English. Type them loosely (`14:30`, `1430`, `930` or `2:30 pm`;
missing minutes and seconds count as zero) and use Up/Down to step the hours, minutes, seconds
or AM/PM at the cursor. While a time field has focus, a clock replaces the calendar: a dial and
hour, minute and second wheels (plus AM/PM on a 12-hour clock), kept in step with the field.
Click or drag the dial's hand to set the hour (it starts on the hour, 24-hour clocks put the
afternoon on the inner ring), then the dial moves on to the minutes. Scroll, drag or click a
wheel, or press its **+** and **−** (hold to repeat), to change only that unit. **Start of
day**, **End of day** and **Now** (which also moves the end to today) fill in common ends. Click
the date or the calendar button to return to the calendar. The month menu and arrows (or Page
Up/Page Down) move between months that contain history. Quick choices fill in the last hour, 6 hours, 24 hours or 7 days, today, or yesterday.
Check the duration and choose **Apply range**; **Cancel** or Escape discards your edits.
Invalid ranges show a message before a request is sent.

The dashboard samples history to the chart width and keeps time-axis labels horizontal.
Resolution, source tier, and partial coverage appear below the controls; tooltips show exact
bucket details.

Chart tooltips show the timestamp and metric values by default and disappear during chart
gestures. Enable **Show detailed chart tooltips** in Customization to add bucket boundaries,
source, contributing records, coverage, and aggregation details.

Long live windows refresh the whole selected interval at display resolution. This preserves
older history as new samples arrive. A short window is streamed point by point only when its
history arrived as raw samples; if the chart is too narrow to show every raw sample (a
5-minute window on a phone, for example), the server returns bucketed history and that window
refreshes like a long one, so Avg/Min/Max stay consistent across the whole range. Each refresh
downloads only the newest few buckets and splices them onto the chart; the whole range is
fetched again every five minutes, or whenever the chart width or the selected cards change.
The range stays at its last successful snapshot during a
refresh; hover the resolution for the refresh interval and last update. Failed refreshes are
reported while the previous chart remains visible. Gauges and status continue to update live.

- **Live** returns to the most recently selected live preset.
- **Back / Forward** moves through the dashboard's viewport history.
- **Zoom out** doubles an exact interval, up to the 31-day limit.

### Shareable URLs

The selected view is reflected in the URL:

- `range=<seconds>` selects a supported preset, such as `?range=86400` for 24 hours.
- `from=<ISO>&to=<ISO>` selects an exact custom interval and takes precedence over `range`.
- `agg=avg|min|max` requests an aggregation when the response advertises it as valid.

### Interactive zoom

Drag-select to zoom, Shift+drag to pan, or Ctrl+wheel to zoom. Touchscreens support horizontal
one-finger pan and two-finger pinch. A focused canvas supports arrow-key pan and +/- zoom.
Enter pins the closest observation; while pinned, Left/Right steps through points, Home/End
jumps to the visible endpoints, and Escape clears the cursor. Double-click or choose Live to
return to the most recent preset.

Zoom-in stops at twelve observations. Its minimum duration follows the source sampling
interval (twelve seconds for one-second samples); missing intervals do not count as points.
If a view already contains fewer than twelve observations, it cannot be zoomed in further.

Exact custom and zoomed intervals, including device selectors and split charts, stay frozen.
Live samples still update gauges, headings, subtitles and alerts. Hovering shares a crosshair
across visible charts; clicking pins its time.
Transient hover positions stay inside the charts and do not alter the history-information row.

Choose Local or UTC in **Customization → Charts** to set the display zone for chart ticks,
tooltips, pinned times, the header clock, and custom date/time inputs. The selected instants do
not change when switching zones. Historical tooltips report bucket bounds, source/output
resolution, contributing source-record counts, coverage and valid aggregation semantics.

The date picker uses whole seconds unless `collection.interval` is below one second.
Days outside every retained tier range are disabled, but times are never restricted: the first
and last retained days can be viewed from midnight, and hours without samples appear empty.
A range is accepted when at least one of its days has retained history. The ranges come from
tier headers: outage days inside a retained range may remain selectable and are shown as gaps
in the charts.
Click anywhere outside the picker, or press Escape, to close it without applying the draft.

### Chart accessibility and data tables

Every time-series canvas has a name, accessible summary and keyboard controls. History
transitions and keyboard point changes are announced; pointer hover remains silent, and so do
a rolling view's background refreshes unless one fails or recovers.

Data controls are off by default. Enable **Show chart data controls** in **Customization →
Charts**, then choose **Data** on a card. The table is created on first use and shows the latest
50 visible timestamps, including representative values and trusted extrema. **Download CSV**
exports all observations represented in that chart's viewport, including rows omitted from the
preview. Text that could be interpreted as a spreadsheet formula is neutralized. Disabling the
preference removes the controls and tables while retaining basic chart accessibility.

### Save a chart as an image

Click 📷 in a chart card's header to download it as a PNG, e.g.
`kula-web-01-cpu-usage-20260929-143005.png` (a trailing `Z` marks a UTC timestamp). The image
shows the chart as currently rendered (zoom, legend selections, Min–Max bands, gap shading
and any pinned crosshair) with its title, header values and selected device. A footer names the
host and the visible time range in the selected Local/UTC zone. It uses the current theme and
the screen's pixel density. The export happens in the browser and does not contact the server.

### Focus mode

Hide everything except the charts you care about. Useful when investigating a specific
subsystem. The selected charts keep your [card order](#rearranging-cards): System Metrics
first, then Thermals, then Applications. While Focus Mode is active, history requests omit unrelated high-cardinality metric
sections and refetch them automatically when the selection changes or Focus Mode is closed.

#### TV mode

TV mode turns a Focus Mode selection into a wall display. Tick **TV mode** in the Focus bar
before clicking **Done**. The selected charts fill the screen in a grid sized for their number
and the screen's shape, and never shorter than readable (a larger text size makes rows taller,
so fewer fit); the last chart widens to fill a partial row. The header keeps only the
hostname, connection status and clock; time controls, chart buttons and the footer are hidden.
The gauges stay unless **Hide gauges** is ticked.

- Resting the cursor on a chart does not pause live updates, and the cursor hides after a few
  seconds without movement.
- The page asks the browser to keep the screen awake. Browsers allow this only over HTTPS (see
  [HTTPS](17-https.md)) or on `localhost`.
- If the connection to Kula drops, the charts turn grey and dim until it returns, so a stale
  display is obvious from a distance.
- If the view is paused, a ▶ button in the header shows it and resumes live updates.
- Moving the pointer or pressing a key shows a small toolbar with **Full screen** and
  **Exit TV mode**. <kbd>Esc</kbd> also leaves TV mode and returns to the Focus Mode selection.
  If the browser is full screen, the first <kbd>Esc</kbd> leaves full screen.

TV mode is stored in the browser with the Focus Mode selection, so a kiosk that reloads or
restarts the browser comes back in TV mode. Browsers only allow a user click to start full
screen, so after a reload use the toolbar button or the browser's kiosk mode.

### Y-axis bounds

Charts can auto-scale to data peaks, or you can impose fixed maxima. For CPU temperature, disk
temperature, and network, the bound mode (`off` / `on` / `auto`) is set in
[configuration](04-configuration.md#web) under `web.graphs`. In `auto` mode Kula tries to
detect a hardware limit (CPU TjMax, disk thermal max, NIC link speed).

### Per-device selectors & split view

Network, Disk I/O, Disk space, Disk temperature, and GPU charts can show all devices on one
chart or be **split** into one chart per device/interface. Toggle this per-chart with the
split (⊟) button, or set defaults under `web.graphs.split`.

Disk selectors follow the drive's persistent ID from sysfs, so history stays attached to the
same physical drive when kernel names change. A drive without a persistent ID is labelled
`name (unstable)` and its name-only history is kept separate from identified drives. See
[Persistent disk identities](04-configuration.md#persistent-disk-identities).

### Layout toggle

Switch between a **grid** layout and a **stacked list** layout. Existing charts, history and
legend selections are preserved; switching does not refetch history.

### Rearranging cards

Choose **Rearrange cards** in the ⚙️ **Customization** menu to change the order of the gauges,
and of the chart cards within each section (System Metrics, Thermals, Applications). A bar at
the top of the page explains the controls, and every card shows a grip (⠿).

- **Mouse:** drag a card from anywhere on it to its new place. Near the top or bottom of the
  window, the page scrolls. <kbd>Esc</kbd> while dragging puts the card back.
- **Touch screen:** drag a card by its grip.
- **Keyboard:** Tab to a card's grip. The arrow keys move the card one place, and
  <kbd>Home</kbd> or <kbd>End</kbd> move it first or last in its section. Screen readers
  announce the new position.
- **Done** keeps the new order, **Cancel** returns to the order you started with, and
  **Reset order** restores the default order.

Cards stay within their section. While you rearrange, charts don't respond to the pointer and
Focus Mode is unavailable. Expanded charts collapse and the chart search is cleared.

The order is stored in the browser and applies everywhere, Focus Mode and TV mode included.
Cards that appear later join cards of the same kind, or else the end of their section. These
include a newly split device, a second battery, or an application that starts reporting. A
card that disappears keeps its place for when it returns. **Reset to defaults** in the
Customization menu does not change the card order.

### Aggregation selector

The dashboard shows aggregation choices when the response supports them for at least some
series. New or recomputed policy-reducer buckets offer Avg, Min, and Max. Existing binary
history also offers Min/Max for CPU usage (total, user, system, I/O wait and steal), load
averages, used memory and used swap. Other legacy fields, including connections, applications,
devices and temperatures, lack reliable extrema. Selecting Min/Max leaves those series or
intervals blank and displays an explanation. Avg restores their stored representative values;
old averages retain their historical semantics. No repair or tier-file rewrite is needed.
Unbucketed raw points have no extrema, and a native-resolution response keeps that property
even when its right edge had to be clipped to the requested range. A view containing both old
and new history retains the available operations for each bucket; new extrema are not hidden by
legacy intervals.
Min and Max are per-series extrema within each bucket, so values across different lines need not have
occurred at the same instant. Avg is duration-weighted for sampled gauges and rates; monotonic
counters and fixed capacity/metadata values retain their latest observation. Existing
`web.default_aggregation` settings remain the preferred operation whenever the response
supports it; fresh installs default to Avg. A view that offers no Min/Max (such as raw
history) shows Avg without discarding your choice: Min or Max returns as soon as a later view
supports it again.
Unavailable readings, such as unknown MySQL replication lag, remain gaps in every aggregation.
Filesystem tooltip percentages and byte counts use the same selected aggregation.

For validated aggregate history, the principal series has a restrained Min–Max band. Enable
**Show Min–Max bands for all series** in Customization for additional bands. Every series keeps
its extrema for Min/Max selection and Data/CSV, regardless of band visibility.
Bands and Data/CSV use the same field restrictions as Min/Max selection. Where availability
varies, exports include a Min/Max source column (`legacy`, `mixed`, `current`, or `unavailable`);
unavailable numeric values remain blank. Legacy and mixed buckets are identified in detailed
tooltips and chart notes. Selected single-device and split charts pair extrema by stable
device identity; an all-device derived
sum stays line-only because component extrema may have occurred at different times.

### Gap handling

By default, gaps between measurements (e.g. after a restart) break the plotted lines and shade
the missing interval with a neutral grey band. The band has no label or annotation. Set
`web.join_metrics: true` to connect lines across gaps; the shaded interval remains visible.

### Alerts

The dashboard raises in-UI alerts for:

- **Clock not synchronized** — system time isn't synced to an NTP source.
- **Low entropy** — the kernel entropy pool is depleted.
- **Load exceeds core count** — the 1-minute load average is above the CPU core count.
- **High CPU / memory / swap usage** — the corresponding metric is above 95%.

### Customization

The ⚙️ button in the header opens the **Customization** menu:

- **Appearance** — sticky top bar, gauge row visibility, and
  [Rearrange cards](#rearranging-cards). The top bar stays in place only while it takes at most a
  third of the window's height, so it does not cover the page at a high zoom or text size.
- **Accessibility** — high contrast, text size (− / reset / +), reduce motion, and a strong focus
  outline. High contrast is on by default when your browser or system asks for more contrast.
- **Charts** — chart data controls, detailed chart tooltips, Min–Max bands for all series, and
  the display time zone (Local or UTC).
- **Reset to defaults** restores the built-in values.

Changes are stored in the browser, so they apply only to that browser. Operators can set the
defaults for Appearance and Accessibility under `web.appearance` / `web.accessibility`
(see [Configuration](04-configuration.md#web)); a browser only records the settings a visitor
actually changed. Chart keyboard and accessibility behavior works whether or not the optional
data controls are enabled.

### Theme & language

- Light / dark / auto theme (set the default with `global.default_theme`).
- 27 UI languages; selector can be hidden/forced via
  `web.lang`.
- Some new history/navigation labels currently fall back to English while translations catch up.

### AI assistant

When Ollama is enabled, a 🤖 button opens a local AI analysis panel. See
[AI Assistant](10-ai-assistant.md).

### Zombie Processes

With `global.easter_egg` enabled, the header's game button opens Zombie Processes, an arcade
shooter. Move with <kbd>←</kbd>/<kbd>→</kbd> (or <kbd>A</kbd>/<kbd>D</kbd>), shoot with
<kbd>Space</kbd>, and pause with <kbd>Esc</kbd>. The pause menu offers **Resume**, **Restart** and **Graphics**. <kbd>R</kbd>
restarts from the pause menu or the game over screen. A restarted run still counts toward the high
score, but it is not sent to `game_score_url`.

The ⚙️ button in the game's HUD (or <kbd>G</kbd>) opens the graphics settings. Opening them pauses
a running game, and changes show on the canvas behind the panel as you make them:

| Setting | Options |
|---|---|
| Preset | Low, Medium, High (sets every option below except the FPS counter) |
| Resolution | Retro (800×600, upscaled) or Sharp (rendered at the display's pixel density) |
| Neon glow | Off / On |
| Particles | Off / Low / High (explosion debris) |
| Starfield | Off / Low / High (background star density) |
| CRT scanlines | Off / On |
| FPS counter | Off / On (frames per second, and the longest frame of the last second) |

Touch devices start on the Low preset and other devices on Medium. The choice is saved per
browser. The game runs at the same speed at any frame rate: on a slow machine lower settings make
motion smoother, not faster.

## REST API & WebSocket

The dashboard is driven by a small JSON API. If you want to build your own client or scripts,
the endpoints are documented for developers in [Web Server & API](../dev/07-web-server-api.md).
The headline endpoints:

| Endpoint | Purpose |
|----------|---------|
| `GET /api/current` | The latest sample |
| `GET /api/system-info` | Current system/hardware inventory and utilization |
| `GET /api/history?from=&to=&points=&sections=` | Time-range history (downsampled; optional section selection) |
| `GET /api/config` | UI configuration (theme, langs, graph bounds, custom metrics) |
| `GET /ws` | WebSocket live stream |
| `GET /metrics` | Prometheus exposition (if enabled) |
| `GET /health`, `GET /status` | Liveness |

Kula answers at most two history requests at a time, one per client address, and holds the rest
for up to 10 seconds. Behind a proxy, everybody has the proxy's address unless
[`trust_proxy`](13-reverse-proxy.md) is on. A script that sends many at once may get `503` with a `Retry-After` header: wait that many seconds
and try again.

Next: [Terminal UI](06-tui.md).
