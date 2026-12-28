/* ============================================================
   state.js — Shared application state, color palette, and
   Chart.js global configuration.
   Must be loaded FIRST before all other modules.
   ============================================================ */
'use strict';
import { readJsonPref, readPref } from './prefs.js';
import { isAggregation } from './history-navigation.js';

/** The stored aggregation choice, or null when none is stored or it is not one. */
export function storedAggregation() {
    const stored = readPref('kula_aggregation');
    return isAggregation(stored) ? stored : null;
}

/**
 * The stored Focus mode selection, or null when none is stored or it is not a
 * list of card ids: a string would start Focus mode with every card hidden,
 * and an object would make it throw.
 */
export function storedFocusVisible() {
    const stored = readJsonPref('kula_focus_visible', null);
    return Array.isArray(stored) && stored.every(id => typeof id === 'string') ? stored : null;
}

// ---- State ----
export const state = {
    ws: null,
    paused: false,
    pausedManual: false,
    pausedHover: false,
    pausedZoom: false,
    connected: false,
    charts: {},
    timeRange: 300, // seconds, null when custom range
    lastPresetRange: 300,
    customFrom: null,
    customTo: null,
    dataBuffer: [],
    // Missing collection intervals are shared by every chart and rendered as
    // neutral background bands. Keeping one array avoids per-chart copies.
    historyGaps: [],
    // The API caps observations at 5,000. Each adjacent pair can also need
    // one gap marker; those markers must never evict observations.
    maxBufferSize: 10000,
    historyPointLimit: 5000,
    historyViewEnd: null, // last successful rolling snapshot, when refreshed in buckets
    rollingRefreshNote: null, // { interval, at } of a rolling view, shown in the sampling tooltip
    historyRefreshAttempt: 0,
    // The last full rolling snapshot a tail refresh may extend (charts-data.js).
    rollingTail: null,
    liveSampleIntervalMs: null,
    collectionIntervalMs: 1000,
    retainedRanges: null,
    liveSampleIntervals: [],
    lastLiveSampleTs: null,
    reconnectDelay: 1000,
    reconnectTimer: null,
    historyLoaded: false,
    loadingHistory: false,
    queueLiveDuringHistory: false,
    historyStatus: 'idle', // idle, loading, failed, empty, partial, complete
    historyError: null,
    historyCoverage: null,
    historyRequestGeneration: 0,
    alerts: [],
    alertDropdownOpen: false,
    timeDropdownOpen: false,
    aggDropdownOpen: false,
    layoutMode: readPref('kula_layout') || 'grid',
    lastSample: null,
    joinMetrics: false, // fetched from server config
    focusMode: false,
    focusSelecting: false,
    // Rearrange mode (rearrange.js) owns the card layout while it is on.
    rearranging: false,
    focusVisible: storedFocusVisible(),
    currentResolution: '1s', // resolution of data currently loaded in charts
    currentSourceResolution: '1s',
    currentDownsampled: false,
    currentTier: 0,           // tier index of data currently loaded in charts
    liveQueue: [],        // samples buffered while a foreground history load replaces the view
    // The server's default_theme is in the page already (index.html), so the
    // first applyTheme() agrees with the pre-paint script instead of waiting
    // for /api/config.
    theme: readPref('kula_theme') || document.body?.dataset.defaultTheme || 'auto',
    diskSpaceMountNames: [], // Not used as datasets anymore, but kept for compatibility
    cpuTempSensorNames: [],
    diskTempSensorNames: [],
    currentAggregation: storedAggregation() || 'avg',
    // A choice the loaded view cannot serve; restored when a later response can.
    suspendedAggregation: null,
    validAggregations: ['data'], // available choices; bucket profiles restrict individual fields
    timeZone: readPref('kula_time_zone') === 'utc' ? 'utc' : 'local',
    // One compact provenance record per timestamp. Tooltips look up this map
    // instead of copying bucket metadata onto every series in every chart.
    historyPointContexts: new Map(),
    aggFromUrl: false, // true when aggregation was set from the URL (takes precedence over server config)
    defaultAggregation: null, // server's web.default_aggregation, from /api/config; null until loaded
    netOptions: [],
    diskIoOptions: [],
    diskTempOptions: [],
    diskDevices: new Map(),
    diskSelectorSignatures: {},
    diskSpaceOptions: [],
    gpuLoadOptions: [],
    selectedNet: readPref('kula_sel_net') || null,
    selectedDiskIo: readPref('kula_sel_diskio') || null,
    selectedDiskTemp: readPref('kula_sel_disktemp') || null,
    selectedDiskSpace: readPref('kula_sel_diskspace') || null,
    selectedGpuLoad: readPref('kula_sel_gpuload') || null,
    configMax: {}, // loaded from server /api/config
    lastHistoricalTs: null,
    splitNet: readJsonPref('kula_split_net', false),
    splitDiskIo: readJsonPref('kula_split_diskio', false),
    splitDiskSpace: readJsonPref('kula_split_diskspace', false),
    splitDiskTemp: readJsonPref('kula_split_disktemp', false),
    splitGpu: readJsonPref('kula_split_gpu', false),
    splitCharts: {}, // { type: { chartKey: chartInstance } }
    // One Chart.js instance per metric type, each with one series per container.
    containerCharts: {}, // { cpu|mem|net_rx|net_tx|disk_r|disk_w: chartInstance }
    // Metadata for discovered containers: { key: { key, label, color, colorIndex } }
    containerApps: {},
    // Explicitly deselected container keys (empty Set = all selected).
    // New containers are selected by default (not listed here).
    containerExcluded: null,
    customCharts: {}, // { group_name: chartInstance }
    psuCharts: {}, // { psu_<name>: chartInstance }
    customMetricsConfig: {}, // { group_name: [{name, unit, max}, ...] } from /api/config
};

// ---- Color Palette ----
const SERIES_COLORS = {
    blue: '#3b82f6',
    cyan: '#06b6d4',
    green: '#10b981',
    yellow: '#f59e0b',
    orange: '#f97316',
    red: '#ef4444',
    purple: '#8b5cf6',
    pink: '#ec4899',
    teal: '#14b8a6',
    lime: '#84cc16',
};

// High contrast in the light theme, where the ones above have 2:1 to 4:1. These
// have at least 4.5:1 on white, and series are about as easy to tell apart as
// with the ones above, also for color-blind people. With a plain darker shade of
// each they are not.
const DARK_SERIES_COLORS = {
    blue: '#2549ab',
    cyan: '#0981a1',
    green: '#046b55',
    yellow: '#a16200',
    orange: '#a33600',
    red: '#830006',
    purple: '#6f40f6',
    pink: '#88005e',
    teal: '#007874',
    lime: '#268900',
};

export function hexToRgba(hex, alpha) {
    const [r, g, b] = [1, 3, 5].map(i => parseInt(hex.slice(i, i + 2), 16));
    return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}

/**
 * The series colors in use, each with its translucent fill (`blueAlpha`). They
 * change with the theme and high contrast: read them where they are used, and
 * keep no copy but in a dataset, which applyTheme() recolors.
 */
export const colors = {};

/** Take the dark or the standard series colors; returns the replaced ones, or null. */
export function useSeriesColors(dark) {
    const next = dark ? DARK_SERIES_COLORS : SERIES_COLORS;
    if (colors.blue === next.blue) return null;
    const replaced = new Map();
    for (const [name, hex] of Object.entries(next)) {
        replaced.set(colors[name], hex);
        colors[name] = hex;
        colors[name + 'Alpha'] = hexToRgba(hex, 0.15);
    }
    return replaced;
}
useSeriesColors(false);

// ---- Chart.js Global Config ----
Chart.defaults.color = '#94a3b8';
Chart.defaults.borderColor = 'rgba(55, 65, 81, 0.3)';
Chart.defaults.font.family = "'Inter', sans-serif";
Chart.defaults.font.size = 11;
Chart.defaults.animation = false; // disable all animations for performance
Chart.defaults.plugins.legend.labels.usePointStyle = true;
Chart.defaults.plugins.legend.labels.pointStyleWidth = 8;
Chart.defaults.plugins.legend.labels.boxHeight = 6;

// ---- Custom Tooltip Position: keep tooltip away from cursor ----
Chart.registry.plugins.get('tooltip'); // ensure plugin is ready
Chart.Tooltip.positioners.awayFromCursor = function (elements, eventPosition) {
    const chart = this.chart;
    const tooltipWidth = this.width || 180;
    const tooltipHeight = this.height || 80;
    const offset = 18; // gap between tooltip and cursor

    // Mouse position relative to canvas
    const mx = eventPosition.x;
    const my = eventPosition.y;

    // Try right of cursor first, fallback to left
    let x = mx + offset;
    if (x + tooltipWidth > chart.chartArea.right + 10) {
        x = mx - tooltipWidth - offset;
    }
    // Clamp horizontally within canvas
    x = Math.max(0, Math.min(x, chart.width - tooltipWidth));

    // Vertically: prefer above cursor, fallback to below
    let y = my - tooltipHeight - offset;
    if (y < 0) {
        y = my + offset;
    }
    // Clamp vertically within canvas
    y = Math.max(0, Math.min(y, chart.height - tooltipHeight));

    return { x, y };
};

// ---- Shared Helpers ----
export const escapeHTML = (str) => String(str).replace(/[&<>"']/g, m => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[m]));

// Stored Y-axis bounds per chart: { [graphId]: { mode, value, auto } }.
export function graphMaxPrefs() {
    const prefs = readJsonPref('kula_graphs_max', {});
    return prefs && typeof prefs === 'object' && !Array.isArray(prefs) ? prefs : {};
}

export function getChartMaxBound(id) {
    let pref = graphMaxPrefs()[id];
    if (!pref && state.configMax) pref = state.configMax[id];
    if (!pref || !pref.mode || pref.mode === 'off') return undefined;
    if (pref.mode === 'on') return pref.value;
    if (pref.mode === 'auto') {
        if (typeof pref.auto === 'number' && pref.auto > 0) return pref.auto; // TjMax or Link Speed
        return pref.value; // Fallback bound
    }
    return undefined;
}
