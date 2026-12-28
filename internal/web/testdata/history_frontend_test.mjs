import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';


async function importSource(relativePath) {
    const source = await readFile(new URL(relativePath, import.meta.url), 'utf8');
    const encoded = Buffer.from(source).toString('base64');
    return import(`data:text/javascript;base64,${encoded}`);
}

const {
    HISTORY_RETRY_LIMIT,
    HistoryRequestController,
    ROLLING_TAIL_BUCKETS,
    alignedBucketCount,
    historyRetryDelay,
    historyViewAcceptsLiveSamples,
    liveHistoryRefreshInterval,
    rollingBudgetHolds,
    rollingTailRequest,
    rollingTailSource,
    updateLiveSampleInterval,
} = await importSource('../static/js/app/history-request.js');
const { diskKey, diskMember, diskLabel, diskTitle, diskDOMKey, migrateDiskSelection, setDiskIdentityTranslator } =
    await importSource('../static/js/app/disk-identity.js');

test('disk identity text is translated once a translator is set, English until then', () => {
    assert.equal(diskLabel({ name: 'sda' }), 'sda (unstable)');
    assert.equal(diskLabel({ id: 'wwid:A', name: 'sda' }), 'sda');
    // i18n.t returns the key itself for a missing translation: English then.
    setDiskIdentityTranslator(key => key === 'disk_unstable_name' ? '{name} (instabil)' : key);
    try {
        assert.equal(diskLabel({ name: 'sd$&a' }), 'sd$&a (instabil)', 'a "$" in a name stays literal');
        assert.match(diskTitle({ name: 'sda' }), /^No persistent identity/);
        assert.equal(diskTitle({ id: 'wwid:A' }), 'wwid:A');
    } finally {
        setDiskIdentityTranslator(null);
    }
});

test('disk selection and envelopes follow identity through kernel renames', () => {
    const old = [{ id: 'wwid:A', name: 'sda', read_bps: 10 }, { id: 'wwid:B', name: 'sdb', read_bps: 100 }];
    const renamed = [{ id: 'wwid:B', name: 'sda', read_bps: 200 }, { id: 'wwid:A', name: 'sdb', read_bps: 20 }];
    const key = migrateDiskSelection('sda', old);
    assert.equal(key, 'wwid:A');
    assert.equal(diskMember(renamed, key).read_bps, 20);
    assert.equal(diskMember(old, diskKey(renamed[1])).read_bps, 10);
    assert.equal(diskMember([{ name: 'sda', read_bps: 999 }], key), undefined);
    assert.equal(migrateDiskSelection(key, renamed), key);
    assert.equal(migrateDiskSelection(key, [{ id: 'wwid:C', name: 'sda' }]), key);
    assert.equal(migrateDiskSelection(key, []), key);
    assert.equal(diskKey({ name: 'sda' }), 'kernel:sda');
    assert.equal(migrateDiskSelection('kernel:sda', old), 'kernel:sda');
    assert.match(diskLabel({ name: 'sda' }), /unstable/);
    assert.notEqual(diskDOMKey('serial:a|b'), diskDOMKey('serial:a_b'));
});
const {
    insertHistoryGaps,
    annotateHistoryItems,
    historyItemContext,
    historyItemExtrema,
    historySectionsForFocus,
    historyViewSignature,
    mergeHistoryTail,
    mergedTailCoverage,
    normalizeHistoryItem,
    normalizeValidAggregations,
    historyItemSample,
    historyItemTimestamp,
    resolveAggregation,
} = await importSource('../static/js/app/history-data.js');
const {
    clockFace,
    existingDateTimeInput,
    formatChartTick,
    formatDateTimeInput,
    formatFullTimestamp,
    chartTimeUnit,
    formatMetricNumber,
    formatTimeOfDay,
    historyTooltipLines,
    normalizeTimeZone,
    parseDateTimeInput,
    parseTimeOfDay,
    stepTimeOfDay,
    timeOfDayParts,
} = await importSource('../static/js/app/format.js');
const {
    ChartUpdateController,
    chartUpdates,
    setSharedCrosshair,
} = await importSource('../static/js/app/chart-controller.js');
const { noteServerTime, resetServerClock, serverClockOffset, serverNow } =
    await importSource('../static/js/app/server-clock.js');
const { attachCrosshairEvents, CrosshairState, panTimeRange, zoomTimeRange } =
    await importSource('../static/js/app/chart-interactions.js');
const {
    ViewportHistory,
    clampHistoryInterval,
    isAggregation,
    MIN_ZOOM_POINTS,
    minimumZoomSpan,
    fitZoomToObservations,
    zoomOutInterval,
} = await importSource('../static/js/app/history-navigation.js');
const {
    appendEnvelopeGap,
    appendEnvelopePoint,
    clearEnvelopeData,
    dropDatasets,
    ensureSensorDatasets,
    envelopePlugin,
    envelopeRuns,
    hasEnvelopeData,
    measurementGapRects,
    nullAlignedData,
    trimEnvelopeData,
} = await importSource('../static/js/app/chart-envelope.js');
const {
    aggregationNoticeKey,
    chartCSV,
    chartCursorText,
    chartDataSummary,
    chartSummaryText,
    chartTableModel,
    chartTimestamps,
    keyboardCursorTimestamp,
} = await importSource('../static/js/app/chart-accessibility.js');

test('legacy extrema are selected per field and retain provenance through export and trimming', () => {
    const legacy = { ts: new Date(1000).toISOString(), extrema_profile: 'legacy',
        data: { cpu: { total: { usage: 5 } }, net: { tcp: { curr_estab: 3 } } },
        min: { cpu: { total: { usage: 1 } }, net: { tcp: { curr_estab: 2 } } },
        max: { cpu: { total: { usage: 9 } }, net: { tcp: { curr_estab: 2 } } } };
    const current = structuredClone(legacy);
    current.ts = new Date(2000).toISOString();
    current.extrema_profile = 'current';
    current.max.net.tcp.curr_estab = 4;
    const response = { valid_aggregations: ['data'], available_aggregations: ['data', 'min', 'max'],
        extrema_profiles: { legacy: ['cpu.total.usage'], current: ['*'], none: [] } };
    const items = annotateHistoryItems([legacy, current], response);
    const cpu = { label: 'CPU', data: [] }, connections = { label: 'Connections', data: [] };
    for (const item of items) {
        const { minimum, maximum, profile } = historyItemExtrema(item, ['data', 'min', 'max']);
        appendEnvelopePoint(cpu, Date.parse(item.ts), item.data.cpu.total.usage,
            minimum?.cpu?.total?.usage, maximum?.cpu?.total?.usage, null, 'max', profile);
        appendEnvelopePoint(connections, Date.parse(item.ts), item.data.net.tcp.curr_estab,
            minimum?.net?.tcp?.curr_estab, maximum?.net?.tcp?.curr_estab, null, 'max', profile);
    }
    assert.deepEqual(cpu.data.map(point => point.y), [9, 9]);
    assert.deepEqual(connections.data.map(point => point.y), [null, 4]);
    assert.equal(connections.data[0].extremaUnavailable, true);
    assert.equal(connections.data[0].extremaSource, 'unavailable');
    assert.equal(cpu.data[0].extremaSource, 'legacy');
    assert.deepEqual(connections.$kulaEnvelope, [null, null, 2, 4]);
    assert.equal(legacy.max.net.tcp.curr_estab, 2, 'projection must not modify retained observations');
    const chart = { data: { datasets: [cpu, connections] } };
    const csv = chartCSV(chart);
    assert.match(csv, /CPU — extrema source/);
    assert.match(csv, /legacy/);
    assert.match(csv, /unavailable/);
    const lines = historyTooltipLines(historyItemContext(items[0]), {
        aggregation: 'max', extremaSources: ['legacy', 'unavailable'],
    });
    assert(lines.includes('history_legacy_extrema'));
    assert(lines.includes('history_extrema_unavailable'));
    trimEnvelopeData(cpu, 1);
    trimEnvelopeData(connections, 1);
    assert.equal(connections.data[0].extremaSource, 'current');
    assert.deepEqual(connections.$kulaEnvelope, [2, 4]);
    assert.doesNotMatch(chartCSV(chart), /legacy|unavailable/);
});

test('the aggregation notice reflects only visible points in view, unavailable first', () => {
    const point = (x, extra = {}) => ({ x, y: 1, ...extra });
    const chart = (datasets, min, max) => ({ data: { datasets }, scales: { x: { min, max } } });
    const legacy = { data: [point(1), point(2, { extremaSource: 'legacy' }), point(3)] };
    const unavailable = { data: [point(5, { extremaUnavailable: true, extremaSource: 'unavailable' })] };
    assert.equal(aggregationNoticeKey(chart([legacy, unavailable])), 'history_extrema_unavailable');
    assert.equal(aggregationNoticeKey(chart([unavailable, legacy])), 'history_extrema_unavailable');
    assert.equal(aggregationNoticeKey(chart([legacy, unavailable], 0, 4)), 'history_legacy_extrema', 'out of view');
    assert.equal(aggregationNoticeKey(chart([legacy, { ...unavailable, hidden: true }])), 'history_legacy_extrema', 'hidden');
    assert.equal(aggregationNoticeKey(chart([legacy], 2.5, 10)), null, 'legacy point scrolled away');
    assert.equal(aggregationNoticeKey(chart([{ data: [point(1, { extremaSource: 'mixed' })] }])), 'history_legacy_extrema');
    assert.equal(aggregationNoticeKey(chart([{ data: [point(undefined, { extremaUnavailable: true })] }], 0, 9)), null,
        'a point without a time is never in a bounded view');
    assert.equal(aggregationNoticeKey(chart([])), null);
});

test('raw windows do not report unavailable Min/Max that they never offered', () => {
    const raw = { ts: new Date(1000).toISOString(), extrema_profile: 'none', data: { cpu: { total: { usage: 5 } } } };
    const [item] = annotateHistoryItems([raw], {
        valid_aggregations: ['data'], available_aggregations: ['data'], extrema_profiles: { none: [] },
    });
    const lines = historyTooltipLines(historyItemContext(item), {
        aggregation: 'max', extremaSources: ['unavailable'],
    });
    assert(!lines.includes('history_extrema_unavailable'));
    assert(lines.includes('representative: raw_or_stored_value'));
});

test('unknown and missing compatibility profiles cannot fall back to copied extrema', () => {
    const sample = { ts: new Date(1000).toISOString(), data: { value: 3 }, min: { value: 2 }, max: { value: 2 } };
    for (const profile of ['none', 'unknown', undefined]) {
        const [item] = annotateHistoryItems([{ ...sample, extrema_profile: profile }], {
            valid_aggregations: ['data'], available_aggregations: ['data', 'min', 'max'],
            extrema_profiles: { none: [] },
        });
        assert.equal(historyItemExtrema(item, ['data', 'min', 'max']).maximum, null);
    }
    assert.equal(historyItemExtrema(sample, ['data']).maximum, null);
    assert.equal(historyItemExtrema(sample, ['data', 'min', 'max']).maximum, sample.max);
    const [malicious] = annotateHistoryItems([{ ...sample, extrema_profile: 'legacy' }], {
        extrema_profiles: { legacy: ['__proto__.polluted', 'constructor.prototype.polluted'] },
    });
    assert.deepEqual(Object.keys(historyItemExtrema(malicious).maximum), []);
    assert.equal({}.polluted, undefined);
});

test('partial extrema profiles copy only own scalar fields into dictionaries without prototypes', () => {
    const block = Object.assign(Object.create({ inherited: 99 }), {
        cpu: { total: Object.assign(Object.create({ steal: 99 }), { usage: 5, user: 2, system: 3 }) },
        mem: { used: 100 },
        net: { connections: 10 },
        ...JSON.parse('{"__proto__":{"polluted":1},"constructor":{"prototype":{"polluted":1}}}'),
    });
    const [item] = annotateHistoryItems([{ ts: new Date(1000).toISOString(), extrema_profile: 'legacy',
        data: {}, min: block, max: block }], { extrema_profiles: { legacy: [
        'cpu.total.usage', 'cpu.total.user', 'cpu.total.steal', 'inherited',
        'mem', 'net.*', '__proto__.polluted', 'constructor.prototype.polluted',
    ] } });
    const { minimum, maximum } = historyItemExtrema(item);
    for (const projected of [minimum, maximum]) {
        assert.deepEqual(JSON.parse(JSON.stringify(projected)), { cpu: { total: { usage: 5, user: 2 } } });
        for (const object of [projected, projected.cpu, projected.cpu.total]) {
            assert.equal(Object.getPrototypeOf(object), null);
        }
    }
    assert.notEqual(minimum.cpu.total, maximum.cpu.total);
    assert.equal(block.cpu.total.system, 3, 'projection leaves the source intact');
    assert.equal({}.polluted, undefined);
});

function deferred() {
    let resolve;
    const promise = new Promise(res => { resolve = res; });
    return { promise, resolve };
}

test('only the three historical operations count as an aggregation choice', () => {
    // A stored preference or web.default_aggregation goes into a CSS selector;
    // anything else must fall back instead of making querySelector throw.
    for (const value of ['avg', 'min', 'max']) assert.equal(isAggregation(value), true);
    for (const value of [null, undefined, '', 'data', 'AVG', 'avg"]', 'x"] , *']) {
        assert.equal(isAggregation(value), false, String(value));
    }
});

test('zoom stops at twelve source intervals independently of output density', () => {
    assert.equal(MIN_ZOOM_POINTS, 12);
    for (const [resolution, interval, expected] of [
        ['1s', 1000, 12000], ['5s', 5000, 60000],
        ['1m', 1000, 720000], ['5m', 1000, 3600000],
        ['500ms', 500, 6000], ['invalid', 5000, 60000],
    ]) {
        const minimum = minimumZoomSpan(resolution, interval);
        assert.equal(minimum, expected);
        const bounded = clampHistoryInterval(999000, 1000000, 1000000, undefined, minimum);
        assert.equal(bounded.max - bounded.min, expected);
        assert.ok(bounded.max <= 1000000, 'minimum zoom must not extend into the future');
        const wider = clampHistoryInterval(0, 9000000, 10000000, undefined, minimum);
        assert.equal(wider.max - wider.min, 9000000, 'zoom out remains available');
    }
});

test('zoom counts observations rather than outages or duplicate timestamps', () => {
    const timestamps = [0, 1000, 2000, 3000, 4000, 5000, 60000, 61000, 62000, 63000, 64000, 65000];
    const range = fitZoomToObservations({ min: 60000, max: 65000 }, timestamps);
    assert.deepEqual(range, { min: 0, max: 65000 });
    assert.equal(fitZoomToObservations({ min: 0, max: 65000 }, timestamps.slice(1)), null);
    assert.equal(fitZoomToObservations({ min: 0, max: 65000 }, [NaN, ...Array(12).fill(1000)]), null);
    const dense = Array.from({ length: 100 }, (_, i) => i * 1000);
    const expanded = fitZoomToObservations({ min: 45000, max: 46000 }, dense);
    assert.equal(dense.filter(ts => ts >= expanded.min && ts <= expanded.max).length, 12);
});

function jsonResponse(payload, { ok = true, status = 200, headers = {} } = {}) {
    return { ok, status, headers: new Headers(headers), json: async () => payload };
}

const busy = (retryAfter = '0') =>
    jsonResponse({ error: 'too many history requests in progress' }, { ok: false, status: 503, headers: { 'Retry-After': retryAfter } });

test('only the latest history response is applied even when abort is ignored', async () => {
    const pending = [];
    const fetchImpl = (url, options) => {
        const request = deferred();
        pending.push({ url, options, ...request });
        return request.promise;
    };
    const controller = new HistoryRequestController(fetchImpl);
    const applied = [];
    const finished = [];

    const oldRequest = controller.fetchJSON('/old', {
        onApply: payload => applied.push(payload.id),
        onFinish: generation => finished.push(generation),
    });
    const newRequest = controller.fetchJSON('/new', {
        onApply: payload => applied.push(payload.id),
        onFinish: generation => finished.push(generation),
    });

    assert.equal(pending[0].options.signal.aborted, true);
    assert.equal(pending[1].options.signal.aborted, false);

    pending[1].resolve(jsonResponse({ id: 'new' }));
    assert.deepEqual(await newRequest, { status: 'applied', generation: 2 });

    // Resolve the old request after the current one. This fake transport does
    // not reject on abort, which exercises the generation guard itself.
    pending[0].resolve(jsonResponse({ id: 'old' }));
    assert.deepEqual(await oldRequest, { status: 'superseded', generation: 1 });
    assert.deepEqual(applied, ['new']);
    assert.deepEqual(finished, [2]);
});

test('HTTP failures never apply a history payload', async () => {
    let sent = 0;
    const controller = new HistoryRequestController(async () => {
        sent++;
        return jsonResponse({ samples: [{ ts: 'ignored' }] }, { ok: false, status: 503 });
    });
    let applied = false;
    let failure = null;
    let finished = false;

    const result = await controller.fetchJSON('/failure', {
        onApply: () => { applied = true; },
        onFailure: error => { failure = error; },
        onFinish: () => { finished = true; },
    });

    assert.equal(result.status, 'failed');
    assert.equal(applied, false);
    assert.match(failure.message, /503/);
    assert.equal(finished, true);
    assert.equal(sent, 1, 'a 503 without Retry-After is not sent again');
});

test('a history request the server was too busy for is sent again after Retry-After', async () => {
    const answers = [busy(), busy(), jsonResponse({ id: 'loaded' })];
    const urls = [];
    const controller = new HistoryRequestController(async url => {
        urls.push(url);
        return answers.shift();
    });
    const events = [];

    const result = await controller.fetchJSON('/busy', {
        onStart: () => events.push('start'),
        onApply: payload => events.push(payload.id),
        onFailure: () => events.push('failure'),
        onFinish: () => events.push('finish'),
    });

    assert.deepEqual(result, { status: 'applied', generation: 1 });
    assert.deepEqual(urls, ['/busy', '/busy', '/busy']);
    assert.deepEqual(events, ['start', 'loaded', 'finish']);
});

test('a history request still refused after its retries is reported failed', async () => {
    let sent = 0;
    const controller = new HistoryRequestController(async () => {
        sent++;
        return busy();
    });
    let failure = null;

    const result = await controller.fetchJSON('/busy', { onFailure: error => { failure = error; } });

    assert.equal(result.status, 'failed');
    assert.equal(sent, HISTORY_RETRY_LIMIT + 1);
    assert.match(failure.message, /503/);
});

test('a superseded history request is not sent again', async () => {
    let sent = 0;
    const controller = new HistoryRequestController(async () => {
        sent++;
        return busy('30');
    });
    const failures = [];
    const finished = [];

    const pending = controller.fetchJSON('/busy', {
        onFailure: error => failures.push(error),
        onFinish: generation => finished.push(generation),
    });
    await new Promise(resolve => setTimeout(resolve, 0));
    const started = Date.now();
    controller.supersede();

    assert.deepEqual(await pending, { status: 'superseded', generation: 1 });
    assert.ok(Date.now() - started < 5000, 'the wait for the retry outlived the request');
    assert.equal(sent, 1);
    assert.deepEqual(failures, []);
    assert.deepEqual(finished, []);
});

test('only a 503 naming a delay in seconds is retried, and the delay is bounded', () => {
    assert.equal(historyRetryDelay(busy('2')), 2000);
    assert.equal(historyRetryDelay(busy('0')), 0);
    assert.equal(historyRetryDelay(busy('3600')), 30000);
    for (const value of ['', '-1', '1.5', 'Wed, 21 Oct 2026 07:28:00 GMT', '9999999']) {
        assert.equal(historyRetryDelay(busy(value)), null, `Retry-After: ${value}`);
    }
    assert.equal(historyRetryDelay(jsonResponse({}, { ok: false, status: 503 })), null);
    assert.equal(historyRetryDelay(jsonResponse({}, { ok: false, status: 500, headers: { 'Retry-After': '1' } })), null);
    assert.equal(historyRetryDelay(jsonResponse({}, { ok: false, status: 429, headers: { 'Retry-After': '1' } })), null);
    assert.equal(historyRetryDelay({ status: 503 }), null, 'a response without headers');
});

test('a locally served viewport advances the generation and aborts pending work', async () => {
    const request = deferred();
    let signal;
    const controller = new HistoryRequestController((url, options) => {
        signal = options.signal;
        return request.promise;
    });
    let applied = false;

    const pending = controller.fetchJSON('/remote', {
        onApply: () => { applied = true; },
    });
    assert.equal(controller.supersede(), 2);
    assert.equal(signal.aborted, true);

    request.resolve(jsonResponse({ id: 'stale' }));
    assert.equal((await pending).status, 'superseded');
    assert.equal(applied, false);
});

test('canonical history items preserve envelopes through buffering and redraw access', () => {
    const raw = { ts: '2026-09-02T10:00:00Z', cpu: { total: { usage: 40 } } };
    const wrappedRaw = normalizeHistoryItem(raw);
    assert.equal(wrappedRaw.data, raw);
    assert.equal(historyItemSample(wrappedRaw), raw);
    assert.equal(historyItemTimestamp(wrappedRaw), raw.ts);

    const envelope = {
        ts: '2026-09-02T10:01:00Z',
        dur: 60_000_000_000,
        data: { ts: '2026-09-02T10:01:00Z', value: 40 },
        min: { ts: '2026-09-02T10:01:00Z', value: 10 },
        max: { ts: '2026-09-02T10:01:00Z', value: 90 },
        sample_count: 60,
        source_tier: 1,
    };
    const buffered = [normalizeHistoryItem(envelope)];
    assert.equal(buffered[0], envelope);
    assert.equal(buffered[0].min.value, 10);
    assert.equal(buffered[0].max.value, 90);
    assert.equal(historyItemSample(buffered[0]).value, 40);

    const missingOuterTimestamp = normalizeHistoryItem({
        data: raw,
        min: { value: 1 },
        max: { value: 99 },
    });
    assert.equal(missingOuterTimestamp.ts, raw.ts);
    assert.equal(missingOuterTimestamp.min.value, 1);
    assert.equal(missingOuterTimestamp.max.value, 99);

    const gap = { _gap: true, ts: '2026-09-02T10:00:30Z' };
    assert.equal(normalizeHistoryItem(gap), gap);
    assert.equal(historyItemSample(gap), null);
});

test('history items retain compact per-response bucket provenance across redraws', () => {
    const items = annotateHistoryItems([
        {
            ts: '2026-09-02T10:01:00Z',
            dur: 60_000_000_000,
            bucket_start: '2026-09-02T10:00:00Z',
            bucket_end: '2026-09-02T10:01:00Z',
            sample_count: 60,
            coverage: 0.95,
            data: { value: 40 },
        },
        {
            ts: '2026-09-02T10:02:00Z',
            dur: 60_000_000_000,
            data: { value: 41 },
        },
    ], {
        tier: 1,
        resolution: '1m',
        source_resolution: '1s',
        complete: false,
        exact_complete: false,
        downsampled: true,
        valid_aggregations: ['data', 'min', 'max'],
    });

    const first = historyItemContext(items[0]);
    const second = historyItemContext(items[1]);
    assert.equal(first.bucketStart, Date.parse('2026-09-02T10:00:00Z'));
    assert.equal(first.bucketEnd, Date.parse('2026-09-02T10:01:00Z'));
    assert.equal(first.sampleCount, 60);
    assert.equal(first.coverage, 0.95);
    assert.equal(first.source, second.source, 'one source object is shared by the response');
    assert.equal(first.source.tier, 1);
    assert.equal(first.source.sourceResolution, '1s');
    assert.equal(first.source.complete, false);
    assert.equal(first.source.retentionComplete, false);
    assert.equal(first.source.downsampled, true);
    assert.equal(second.bucketStart, Date.parse('2026-09-02T10:01:00Z'),
        'legacy responses derive observed bounds from ts/dur');
    assert.equal(JSON.stringify(items[0]).includes('kulaHistoryContext'), false,
        'client-only context must not change canonical JSON');
});

test('picker times follow the UI language clock and read typed text back', () => {
    assert.equal(formatTimeOfDay('16:57:33', 'pl'), '16:57:33');
    assert.match(formatTimeOfDay('16:57:33', 'en'), /^04:57:33\sPM$/u);
    assert.equal(formatTimeOfDay('16:57:33', 'id'), '16.57.33');
    // Every locale's own text, digits and day periods parse back exactly.
    for (const lang of ['ar', 'bn', 'de', 'en', 'hi', 'id', 'ja', 'ko', 'ms', 'pl', 'ur', 'zh-Hans', 'zh-Hant']) {
        for (const time of ['00:00:00', '00:05:09', '12:00:00', '16:57:33', '23:59:59.999']) {
            assert.equal(parseTimeOfDay(formatTimeOfDay(time, lang), lang), time, `${lang} ${time}`);
        }
    }
    for (const [text, lang, want] of [
        ['14:30', 'pl', '14:30:00'], ['1430', 'pl', '14:30:00'], ['930', 'en', '09:30:00'],
        ['143005', 'pl', '14:30:05'], ['9', 'pl', '09:00:00'], ['2:30 pm', 'en', '14:30:00'],
        ['2:30 p.m.', 'pl', '14:30:00'], ['12 am', 'en', '00:00:00'], ['12:15 PM', 'en', '12:15:00'],
        ['16.57', 'id', '16:57:00'], ['16:57:33,5', 'pl', '16:57:33.500'], [' 07:05 ', 'de', '07:05:00'],
    ]) {
        assert.equal(parseTimeOfDay(text, lang), want, `${lang} ${JSON.stringify(text)}`);
    }
    for (const text of ['', 'abc', '24:00', '12:60', '12:00:60', '13 pm', '1234567', '1:2:3:4567', '10 xm']) {
        assert.equal(parseTimeOfDay(text, 'en'), null, JSON.stringify(text));
    }
    // Up/Down change the part at the caret and wrap within the day.
    assert.deepEqual(stepTimeOfDay('23:59:59', 7, 1, 'pl'), { value: '00:00:00', text: '00:00:00', start: 6, end: 8 });
    assert.deepEqual(stepTimeOfDay('10:00:00', 4, -1, 'pl'), { value: '09:59:00', text: '09:59:00', start: 3, end: 5 });
    assert.equal(stepTimeOfDay('10:00:00', 0, 1, 'en').value, '11:00:00');
    const period = formatTimeOfDay('10:00:00', 'en').length;
    assert.equal(stepTimeOfDay('10:00:00', period, 1, 'en').value, '22:00:00');
    assert.equal(stepTimeOfDay('', 0, 1, 'en'), null);
});

test('the picker clock labels its dial and wheels on the UI language clock', () => {
    const english = clockFace('en');
    assert.deepEqual(english.periods, ['AM', 'PM']);
    assert.equal(english.periodFirst, false);
    assert.deepEqual([english.hours[0], english.hours[12], english.hours[13], english.sixty[5]], ['12', '12', '1', '05']);
    assert.match(english.name(14 * 3600000 + 300000), /^2:05\sPM$/u);
    const polish = clockFace('pl');
    assert.equal(polish.periods, null);
    assert.deepEqual([polish.hours[0], polish.hours[13], polish.separator, polish.name(14 * 3600000 + 300000)],
        ['00', '13', ':', '14:05']);
    assert.equal(clockFace('id').separator, '.');
    // Korean names the day period before the hour.
    assert.equal(clockFace('ko').periodFirst, true);
    // Day-period words and digits vary with the runtime's locale data, so the
    // labels are compared with the time field's own text, not fixed strings.
    for (const lang of ['ar', 'bn', 'de', 'en', 'hi', 'id', 'ja', 'ko', 'ms', 'pl', 'ur', 'zh-Hans', 'zh-Hant']) {
        const face = clockFace(lang);
        const parts = time => timeOfDayParts(time, lang);
        const text = (time, type) => parts(time).find(part => part.type === type)?.value;
        const types = parts('16:05:09').map(part => part.type);
        const twelve = types.includes('dayPeriod');
        assert.deepEqual(face.periods, twelve ? [text('04:00:00', 'dayPeriod'), text('16:00:00', 'dayPeriod')] : null, lang);
        assert.equal(face.periodFirst, twelve && types.indexOf('dayPeriod') < types.indexOf('hour'), lang);
        assert.equal(face.separator, parts('16:05:09')[types.indexOf('minute') - 1].value, lang);
        assert.equal(face.sixty[59], text('00:59:00', 'minute'), lang);
        assert.equal(face.hours.length, 24, lang);
        assert.equal(new Set(face.hours).size, twelve ? 12 : 24, lang);
        assert.equal(new Set(face.sixty).size, 60, lang);
        assert.ok(!twelve || (face.periods.every(Boolean) && face.periods[0] !== face.periods[1]), lang);
    }
});

test('a local time skipped by daylight saving time reads as the time it loads', () => {
    const zone = process.env.TZ;
    try {
        process.env.TZ = 'Europe/Warsaw';
        assert.equal(existingDateTimeInput('2026-03-29T02:30:00'), '2026-03-29T03:30:00');
        assert.equal(existingDateTimeInput('2026-03-29T01:59:59'), '2026-03-29T01:59:59');
        assert.equal(existingDateTimeInput('2026-10-25T02:30:00'), '2026-10-25T02:30:00',
            'a repeated autumn hour exists');
        assert.equal(existingDateTimeInput('2026-03-29T02:30:00', 'utc'), '2026-03-29T02:30:00');
        process.env.TZ = 'America/Santiago';
        assert.equal(existingDateTimeInput('2024-09-08T00:00:00'), '2024-09-08T01:00:00',
            'midnight itself can be skipped');
        assert.equal(existingDateTimeInput('not a date'), null);
    } finally {
        if (zone === undefined) delete process.env.TZ;
        else process.env.TZ = zone;
    }
});

test('a time axis is ticked in the unit of its window, whatever fits the card', () => {
    const minute = 60 * 1000, hour = 60 * minute, day = 24 * hour;
    // The ranges the dashboard offers.
    for (const [span, unit] of [[minute, 'second'], [5 * minute, 'second'], [15 * minute, 'minute'], [30 * minute, 'minute'],
        [hour, 'minute'], [3 * hour, 'minute'], [6 * hour, 'minute'], [12 * hour, 'hour'], [24 * hour, 'hour'],
        [3 * day, 'day'], [7 * day, 'day'], [30 * day, 'day']]) {
        assert.equal(chartTimeUnit(span), unit, `${span / 1000} s`);
    }
    // Zoomed and custom windows, at each boundary.
    assert.equal(chartTimeUnit(1000), 'second');
    assert.equal(chartTimeUnit(6 * minute), 'second');
    assert.equal(chartTimeUnit(6 * minute + 1), 'minute');
    assert.equal(chartTimeUnit(6 * hour + 1), 'hour');
    assert.equal(chartTimeUnit(3 * day - 1), 'hour');
    assert.equal(chartTimeUnit(180 * day), 'day');
    assert.equal(chartTimeUnit(180 * day + 1), 'month');
    assert.equal(chartTimeUnit(6 * 365 * day), 'month');
    assert.equal(chartTimeUnit(6 * 365 * day + 1), 'year');
    // No window: Chart.js picks.
    for (const none of [0, -1, NaN, Infinity, undefined, null, 'x']) assert.equal(chartTimeUnit(none), undefined);
});

test('timezone helpers keep UTC inputs exact and produce explicit history context', () => {
    const fractional = new Date('2026-09-02T10:04:05.123Z');
    assert.equal(formatDateTimeInput(fractional, 'utc', true), '2026-09-02T10:04:05');
    assert.equal(formatDateTimeInput(fractional, 'utc', true, true), '2026-09-02T10:04:05.123');
    const instant = new Date('2026-09-02T10:04:05Z');
    assert.equal(normalizeTimeZone('utc'), 'utc');
    assert.equal(normalizeTimeZone('Europe/Warsaw'), 'local');
    assert.equal(formatDateTimeInput(instant, 'utc'), '2026-09-02T10:04');
    assert.equal(parseDateTimeInput('2026-09-02T10:04', 'utc').toISOString(),
        '2026-09-02T10:04:00.000Z');
    assert.match(formatFullTimestamp(instant, 'utc', 'en-GB'), /2026/);
    assert.match(formatFullTimestamp(instant, 'utc', 'en-GB'), /UTC/);
    assert.match(formatChartTick(instant, 'utc', 'second', 'en-GB'), /10:04:05/);

    const lines = historyTooltipLines({
        bucketStart: Date.parse('2026-09-02T10:03:00Z'),
        bucketEnd: instant.getTime(),
        sampleCount: 42,
        coverage: 0.875,
        source: {
            tier: 1,
            resolution: '1m',
            sourceResolution: '1s',
            complete: false,
            validAggregations: ['data', 'min', 'max'],
        },
    }, { mode: 'utc', locale: 'en-GB', aggregation: 'avg' });
    assert.ok(lines.some(line => line.startsWith('bucket_start:') && line.includes('UTC')));
    assert.ok(lines.some(line => line.startsWith('bucket_end:') && line.includes('UTC')));
    assert.ok(lines.includes('source: tier 1 · 1s'));
    assert.ok(lines.includes('output_resolution: 1m'));
    assert.ok(lines.includes('contributors: 42 source_records'));
    assert.ok(lines.includes('coverage: 87.5% · partial_range'));
    assert.ok(lines.includes('representative: policy_center'));
    assert.ok(lines.includes('range_band: bucket_minimum–bucket_maximum'));
});

test('metric numbers are rounded without exponent notation', () => {
    assert.equal(formatMetricNumber(1.4199999570846558), '1.42');
    assert.equal(formatMetricNumber(29261729792), '29261729792');
    assert.equal(formatMetricNumber(12.3456), '12.35');
    assert.equal(formatMetricNumber(0.00123456), '0.00123');
    assert.equal(formatMetricNumber(0.0000001), '0.0000001');
    assert.equal(formatMetricNumber(1e21), '1000000000000000000000');
    assert.equal(formatMetricNumber(Number.NaN), '—');
});

test('chart envelope storage stays aligned through raw points, gaps, trimming, and clearing', () => {
    const dataset = { data: [] };
    appendEnvelopePoint(dataset, new Date(1000), 5, null, null);
    assert.deepEqual(dataset.data, [{ x: 1000, y: 5 }], 'chart timestamps use numeric milliseconds');
    assert.equal(dataset.$kulaEnvelope, undefined, 'raw points do not allocate extrema storage');

    appendEnvelopePoint(dataset, new Date(2000), 6, 3, 9);
    assert.deepEqual(dataset.$kulaEnvelope, [null, null, 3, 9]);
    appendEnvelopeGap(dataset, new Date(3000));
    appendEnvelopePoint(dataset, new Date(4000), 7, 10, 4);
    appendEnvelopePoint(dataset, new Date(5000), 8, 5, 11, { detail: 'kept' });
    assert.deepEqual(dataset.$kulaEnvelope, [
        null, null,
        3, 9,
        null, null,
        4, 10,
        5, 11,
    ]);
    assert.equal(dataset.data[4].detail, 'kept');
    assert.deepEqual(envelopeRuns(dataset), [[3, 4]], 'a null gap splits drawable bands');

    trimEnvelopeData(dataset, 2);
    assert.equal(dataset.data.length, 3);
    assert.deepEqual(dataset.$kulaEnvelope, [null, null, 4, 10, 5, 11]);
    clearEnvelopeData(dataset);
    assert.deepEqual(dataset.data, []);
    assert.equal(dataset.$kulaEnvelope, undefined);
});

test('unparsed chart points preserve zero and normalize missing or nonfinite readings to null', () => {
    const dataset = { data: [] };
    [0, undefined, null, NaN, Infinity, -Infinity].forEach((value, index) => {
        appendEnvelopePoint(dataset, new Date(index * 1000), value, null, null);
    });
    assert.deepEqual(dataset.data, [
        { x: 0, y: 0 }, { x: 1000, y: null }, { x: 2000, y: null },
        { x: 3000, y: null }, { x: 4000, y: null }, { x: 5000, y: null },
    ]);
    appendEnvelopePoint(dataset, new Date(NaN), 99, 98, 100);
    assert.equal(dataset.data.length, 6, 'invalid timestamps never reach an unparsed scale');
    assert.equal(dataset.$kulaValueCount, 1);
});

test('unavailable readings cannot be restored from extrema in charts, bands, or CSV', () => {
    for (const aggregation of ['avg', 'min', 'max']) {
        const dataset = { label: 'Seconds Behind', data: [] };
        appendEnvelopePoint(dataset, 1000, 0, 0, 0, null, aggregation, 'current');
        appendEnvelopePoint(dataset, 2000, null, -1, -1, null, aggregation, 'current');
        appendEnvelopePoint(dataset, 3000, 5, 2, 8, null, aggregation, 'current');
        assert.equal(dataset.data[0].y, 0, 'zero lag remains an observation');
        assert.equal(dataset.data[1].y, null, 'the unavailable lag remains a gap');
        assert.deepEqual(dataset.$kulaEnvelope, [0, 0, null, null, 2, 8]);
        assert.equal(dataset.$kulaValueCount, 2);
        const csv = chartCSV({ data: { datasets: [dataset] } });
        assert(csv.split('\r\n').includes('"1970-01-01T00:00:02.000Z","","",""'), 'CSV leaves the unavailable reading and extrema blank');
    }
});

test('new dynamic series are null-aligned to retained peer timestamps', () => {
    const first = { data: [{ x: 1000, y: 10 }, { x: 2000, y: 20 }] };
    assert.deepEqual(nullAlignedData([first], 3000), [
        { x: 1000, y: null },
        { x: 2000, y: null },
    ]);
    assert.deepEqual(nullAlignedData([], 3000), []);
});

test('sensor identities and retained values survive reorder, gaps, and trimming', () => {
    const chart = { data: { datasets: [] } };
    const palette = [['blue', 'lightblue'], ['red', 'pink']];
    const [original] = ensureSensorDatasets(chart, ['Package'], palette, 1000);
    appendEnvelopePoint(original, 1000, 0, 0, 1);
    assert.equal(hasEnvelopeData(original), true, 'zero is a real observation');
    ensureSensorDatasets(chart, ['Core', 'Package'], palette, 2000);
    assert.equal(chart.data.datasets[0], original);
    const added = chart.data.datasets[1];
    assert.deepEqual(added.data, [{ x: 1000, y: null }]);
    appendEnvelopeGap(original, 2000);
    appendEnvelopePoint(added, 2000, 42, 40, 44);
    ensureSensorDatasets(chart, [], palette, 3000);
    assert.equal(chart.data.datasets.length, 2, 'absent sensors retain their history');
    trimEnvelopeData(original, 1);
    assert.equal(hasEnvelopeData(original), false);
    ensureSensorDatasets(chart, [], palette, 3000);
    assert.deepEqual(chart.data.datasets, [added], 'fully expired sensors are pruned');
    clearEnvelopeData(added);
    assert.equal(hasEnvelopeData(added), false);
});

test('envelope plugin expands automatic axes and paints bands without extra datasets', () => {
    const dataset = { borderColor: '#3b82f6', data: [] };
    appendEnvelopePoint(dataset, 1000, 4, 1, 7);
    appendEnvelopePoint(dataset, 2000, 6, 2, 9);
    const calls = [];
    const ctx = {
        save() { calls.push('save'); },
        restore() { calls.push('restore'); },
        beginPath() { calls.push('begin'); },
        rect() { calls.push('rect'); },
        clip() { calls.push('clip'); },
        moveTo() { calls.push('move'); },
        lineTo() { calls.push('line'); },
        closePath() { calls.push('close'); },
        fill() { calls.push('fill'); },
        set fillStyle(value) { calls.push(`color:${value}`); },
    };
    const chart = {
        ctx,
        chartArea: { left: 0, right: 100, top: 0, bottom: 50 },
        data: { datasets: [dataset] },
        scales: {
            x: { getPixelForValue: value => value / 100 },
            y: { getPixelForValue: value => 50 - value },
        },
        isDatasetVisible: () => true,
    };

    const scale = { axis: 'y', id: 'y', options: {}, min: 4, max: 6 };
    envelopePlugin.afterDataLimits(chart, { scale });
    assert.deepEqual({ min: scale.min, max: scale.max }, { min: 1, max: 9 });
    envelopePlugin.beforeDatasetsDraw(chart, {}, {});
    assert.equal(calls.filter(call => call === 'fill').length, 1);
    assert.equal(chart.data.datasets.length, 1, 'bands do not triple the Chart.js dataset count');

    const fixedScale = { axis: 'y', id: 'y', options: { min: 0, max: 8 }, min: 0, max: 8 };
    envelopePlugin.afterDataLimits(chart, { scale: fixedScale });
    assert.deepEqual({ min: fixedScale.min, max: fixedScale.max }, { min: 0, max: 8 });
});



test('chart accessibility exposes bounded tables and complete formula-safe CSV', () => {
    const first = {
        label: '=CPU',
        yAxisID: 'y',
        data: [
            { x: 1000, y: 1.4199999570846558 },
            { x: 2000, y: 20 },
            { x: 3000, y: 30 },
        ],
        $kulaEnvelope: [5, 15, 10, 25, 20, 40],
    };
    const second = {
        label: 'System',
        data: [{ x: 1000, y: 2 }, { x: 3000, y: 4 }],
    };
    const chart = {
        data: { datasets: [first, second] },
        scales: {
            x: { min: 1000, max: 3000 },
            y: { options: { ticks: { callback: value => `${value}%` } } },
        },
        isDatasetVisible: () => true,
        $kulaHistoryStatus: 'partial',
        $kulaAccessibility: { title: { textContent: 'CPU Usage' } },
    };
    const options = {
        translate: key => key,
        formatTimestamp: value => `t${value}`,
        formatNumber: formatMetricNumber,
    };

    assert.deepEqual(chartTimestamps(chart), [1000, 2000, 3000]);
    assert.deepEqual(chartDataSummary(chart), {
        series: 2,
        points: 3,
        first: 1000,
        last: 3000,
        empty: false,
    });
    assert.match(chartSummaryText(chart, options), /history partial/);

    const preview = chartTableModel(chart, { ...options, limit: 2 });
    assert.equal(preview.totalRows, 3);
    assert.equal(preview.rows.length, 2);
    assert.equal(preview.omittedRows, 1);
    assert.equal(preview.columns.length, 4, 'value, min, max, and second series');

    const csv = chartCSV(chart, options);
    assert.equal(csv.split('\r\n').filter(Boolean).length, 4, 'CSV contains every timestamp');
    assert.match(csv, /"'=CPU"/, 'spreadsheet formulas are neutralized');
    assert.match(csv, /"1\.42"/, 'CSV rounds binary floating-point noise');
    assert.doesNotMatch(csv, /\d[eE][+-]\d/, 'CSV avoids exponent notation');
    assert.match(chartCursorText(chart, 1000, options), /=CPU: 1\.42%/,
        'table/cursor value formatting rounds before applying axis units');
});

test('keyboard chart exploration snaps to plotted observations and announces values', () => {
    const chart = {
        data: {
            datasets: [{
                label: 'Usage',
                data: [
                    { x: 1000, y: 1 },
                    { x: 2000, y: 2 },
                    { x: 4000, y: 4 },
                ],
            }],
        },
        scales: {
            x: { min: 1000, max: 4000 },
            y: { options: { ticks: { callback: value => `${value}%` } } },
        },
        isDatasetVisible: () => true,
        $kulaAccessibility: { title: { textContent: 'CPU Usage' } },
    };

    assert.equal(keyboardCursorTimestamp(chart, 'Enter'), 2000);
    assert.equal(keyboardCursorTimestamp(chart, 'ArrowLeft', 2000), 1000);
    assert.equal(keyboardCursorTimestamp(chart, 'ArrowRight', 2000), 4000);
    assert.equal(keyboardCursorTimestamp(chart, 'Home', 4000), 1000);
    assert.equal(keyboardCursorTimestamp(chart, 'End', 1000), 4000);
    const announcement = chartCursorText(chart, 2000, {
        translate: key => key,
        formatTimestamp: value => `t${value}`,
    });
    assert.match(announcement, /CPU Usage\. t2000/);
    assert.match(announcement, /Usage: 2%/);
});

test('history gaps retain exact bounds for neutral shaded regions', () => {
    const base = Date.parse('2026-09-03T10:00:00Z');
    const items = [0, 1, 2, 6].map(seconds => ({
        ts: new Date(base + seconds * 1000).toISOString(),
        data: { ts: new Date(base + seconds * 1000).toISOString() },
    }));
    const withGaps = insertHistoryGaps(items, '1s');
    assert.equal(withGaps.length, 5);
    assert.equal(withGaps[3]._gap, true);
    assert.equal(Date.parse(withGaps[3].gap_start), base + 3000);
    assert.equal(Date.parse(withGaps[3].gap_end), base + 6000);
    assert.deepEqual(measurementGapRects([
        { start: 5, end: 25 },
        { start: -10, end: 5 },
        { start: 8, end: 8 },
    ], { getPixelForValue: value => value * 2 }, { left: 0, right: 40 }), [
        { left: 10, right: 40 },
        { left: 0, right: 10 },
    ]);
});



test('unsupported aggregation operations fall back to representative data', () => {
    assert.deepEqual(normalizeValidAggregations(undefined), ['data']);
    assert.deepEqual(normalizeValidAggregations(['max']), ['data']);
    assert.deepEqual(normalizeValidAggregations(['data', 'min', 'min', 'bogus']), ['data', 'min']);

    assert.deepEqual(resolveAggregation('max', ['data']), {
        selection: 'avg',
        field: 'data',
        valid: ['data'],
    });
    assert.deepEqual(resolveAggregation('max', ['data', 'max']), {
        selection: 'max',
        field: 'max',
        valid: ['data', 'max'],
    });
});

test('chart updates are animation-frame batched and off-screen work is deferred', () => {
    const frames = [];
    let observeCallback;
    const controller = new ChartUpdateController({
        scheduleFrame: callback => { frames.push(callback); return frames.length; },
        cancelFrame: () => {},
        observerFactory: callback => {
            observeCallback = callback;
            return { observe() {}, unobserve() {} };
        },
    });

    globalThis.window = { innerWidth: 1000, innerHeight: 800 };
    const target = top => ({
        classList: { contains: () => false },
        getBoundingClientRect: () => ({ top, bottom: top + 300, left: 0, right: 600, width: 600, height: 300 }),
    });
    const visibleTarget = target(10);
    let hiddenTop = 1200;
    const hiddenTarget = {
        classList: { contains: () => false },
        getBoundingClientRect: () => ({ top: hiddenTop, bottom: hiddenTop + 300, left: 0, right: 600, width: 600, height: 300 }),
    };
    const makeChart = element => ({
        canvas: { closest: () => element },
        updates: 0,
        update() { this.updates++; },
        destroy() {},
    });
    const visible = makeChart(visibleTarget);
    const hidden = makeChart(hiddenTarget);
    controller.register(visible);
    controller.register(hidden);

    controller.markAll();
    controller.markAll();
    assert.equal(frames.length, 1, 'multiple invalidations share one frame');
    frames.shift()();
    assert.equal(visible.updates, 1);
    assert.equal(hidden.updates, 0);

    hiddenTop = 100;
    observeCallback([{ target: hiddenTarget, isIntersecting: true }]);
    assert.equal(frames.length, 1);
    frames.shift()();
    assert.equal(hidden.updates, 1, 'dirty chart catches up when it enters the viewport');
    delete globalThis.window;
});

test("the server clock follows a skewed browser clock and ignores delivery delay", () => {
    resetServerClock();
    const received = 1_800_000_000_000;
    // Synced clocks: samples arrive a little after their time.
    for (let i = 0; i < 5; i++) assert.equal(noteServerTime(received + i * 1000 - 300, received + i * 1000), false);
    assert.equal(serverClockOffset(), 0);

    // The browser runs two minutes behind: the offset is the largest
    // sample-minus-arrival of the recent ones, the least delayed delivery.
    resetServerClock();
    assert.equal(noteServerTime(received + 120_000 - 400, received), true);
    assert.equal(noteServerTime(received + 121_000 - 100, received + 1000), false, 'a refinement within the dead zone is no change');
    assert.equal(serverClockOffset(), 119_600);
    assert.ok(Math.abs(serverNow() - (Date.now() + 119_600)) < 50);

    // Drift within the dead zone does not move it; a server clock step does,
    // once the window holds no sample from before the step.
    assert.equal(noteServerTime(received + 2000 + 119_000, received + 2000), false);
    let moved = false;
    for (let i = 3; i < 15; i++) moved = noteServerTime(received + i * 1000 - 300, received + i * 1000) || moved;
    assert.equal(moved, true);
    assert.equal(serverClockOffset(), 0, 'back within the dead zone after the step');
    resetServerClock();
});

test('a background tab drains chart mutation records on a timer and draws on its return', () => {
    const frames = [];
    const timers = [];
    let hidden = false;
    const visibility = new EventTarget();
    const controller = new ChartUpdateController({
        scheduleFrame: callback => { frames.push(callback); return frames.length; },
        cancelFrame: () => { frames.length = 0; },
        scheduleTimer: callback => { timers.push(callback); return timers.length; },
        cancelTimer: () => { timers.length = 0; },
        pageHidden: () => hidden,
        visibilityEvents: visibility,
        observerFactory: () => ({ observe() {}, unobserve() {} }),
    });
    const chart = {
        canvas: null,
        updates: 0,
        drains: 0,
        update() { this.updates++; },
        _updateHiddenIndices() { this.drains++; },
        destroy() {},
    };
    controller.register(chart);

    // An animation frame requested just before the tab hides never runs.
    controller.mark(chart);
    assert.equal(frames.length, 1);
    hidden = true;
    visibility.dispatchEvent(new Event('visibilitychange'));
    assert.equal(frames.length, 0, 'the pending frame is replaced');
    assert.equal(timers.length, 1, 'by a timer');
    timers.shift()();
    assert.equal(chart.drains, 1, 'hidden flushes drain mutation records');
    assert.equal(chart.updates, 0, 'and do not draw');

    controller.mark(chart); // the next live sample
    assert.equal(frames.length, 0);
    timers.shift()();
    assert.equal(chart.drains, 2);

    hidden = false;
    visibility.dispatchEvent(new Event('visibilitychange'));
    assert.equal(frames.length, 1, 'the return schedules a frame for the charts left dirty');
    frames.shift()();
    assert.equal(chart.updates, 1);
    controller.clear();
});

test('chart visibility observer uses the same strict viewport boundary as rendering', () => {
    let options;
    globalThis.IntersectionObserver = class {
        constructor(_callback, observerOptions) { options = observerOptions; }
        observe() {}
        unobserve() {}
    };
    const controller = new ChartUpdateController();
    assert.equal(options.rootMargin, '0px');
    controller.clear();
    delete globalThis.IntersectionObserver;
});

test('render-only chart work stays cheap and visibility reads precede canvas writes', () => {
    const frames = [];
    const events = [];
    globalThis.window = { innerWidth: 1000, innerHeight: 800 };
    const makeChart = name => {
        const target = {
            classList: { contains: () => false },
            getBoundingClientRect() {
                events.push(`read:${name}`);
                return { top: 0, bottom: 300, left: 0, right: 600, width: 600, height: 300 };
            },
        };
        return {
            canvas: { closest: () => target },
            updates: 0,
            renders: 0,
            update() { events.push(`update:${name}`); this.updates++; },
            render() { events.push(`render:${name}`); this.renders++; },
            destroy() {},
        };
    };
    const controller = new ChartUpdateController({
        scheduleFrame: callback => { frames.push(callback); return frames.length; },
    });
    const first = makeChart('first');
    const second = makeChart('second');
    controller.register(first);
    controller.register(second);
    events.length = 0;

    controller.mark(first, 'render');
    controller.mark(second, 'render');
    controller.mark(first, 'update'); // data work must subsume cursor-only work
    frames.shift()();

    assert.deepEqual(events.slice(0, 2), ['read:first', 'read:second']);
    assert.equal(first.updates, 1);
    assert.equal(first.renders, 0);
    assert.equal(second.updates, 0);
    assert.equal(second.renders, 1);
    controller.clear();
    delete globalThis.window;
});

test('pan and pinch range math preserves direction, anchor, and duration', () => {
    assert.deepEqual(panTimeRange(0, 1000, 100, 500), { min: -200, max: 800 });
    assert.deepEqual(zoomTimeRange(0, 1000, 0.5, 0.5), { min: 250, max: 750 });
    assert.deepEqual(zoomTimeRange(0, 1000, 0.5, 0), { min: 0, max: 500 });
});

test('viewport history has deterministic back/forward and truncates forward branches', () => {
    const history = new ViewportHistory({ kind: 'preset', range: 300 });
    history.push({ kind: 'custom', from: new Date(1000), to: new Date(2000) });
    history.push({ kind: 'custom', from: new Date(1200), to: new Date(1800) });

    assert.equal(history.back().from.getTime(), 1000);
    assert.equal(history.back().range, 300);
    assert.equal(history.canBack(), false);
    assert.equal(history.forward().from.getTime(), 1000);

    history.push({ kind: 'preset', range: 900 });
    assert.equal(history.canForward(), false);
    assert.equal(history.current().range, 900);
});

test('zoom-out doubles an exact interval without extending beyond now', () => {
    const expanded = zoomOutInterval(new Date(8000), new Date(10000), 2, new Date(10000));
    assert.equal(expanded.from.getTime(), 6000);
    assert.equal(expanded.to.getTime(), 10000);
});

test('all gesture ranges are clamped to the server history contract', () => {
    const day = 86400000;
    assert.deepEqual(clampHistoryInterval(0, 40 * day, 50 * day), {
        min: 4.5 * day,
        max: 35.5 * day,
    });
    assert.deepEqual(clampHistoryInterval(45 * day, 55 * day, 50 * day), {
        min: 40 * day,
        max: 50 * day,
    });
});

test('live interval estimation learns slow collectors without one jitter becoming permanent', () => {
    let observed = { intervals: [], estimate: null };
    for (const delta of [5000, 5100, 4900, 1000, 5000]) {
        observed = updateLiveSampleInterval(observed.intervals, delta);
    }
    assert.equal(observed.estimate, 5000);
    assert.equal(liveHistoryRefreshInterval(3600, 1000, observed.estimate), 0);
    assert.equal(liveHistoryRefreshInterval(3600, 1000, 1000), 3604);
});

test('aligned bucket counts match the server with an exclusive end', () => {
    assert.equal(alignedBucketCount(0, 0, 2000), 1);
    assert.equal(alignedBucketCount(0, 2000, 2000), 1);
    assert.equal(alignedBucketCount(0, 2001, 2000), 2);
    assert.equal(alignedBucketCount(1500, 2500, 2000), 2);
    assert.equal(alignedBucketCount(700377, 1000377, 2000), 151);
    assert.equal(alignedBucketCount(10, 5, 2000), 0);
});

test('a rolling view keeps refreshing its tail when its plot width moves by a few pixels', () => {
    // Tick labels changing width move a 563 px plot area by a few pixels; a
    // resize moves it much further and reloads the view.
    for (const points of [563, 560, 548, 590, 600]) assert.ok(rollingBudgetHolds(563, points), `563 → ${points}`);
    for (const points of [380, 500, 630, 1800]) assert.ok(!rollingBudgetHolds(563, points), `563 → ${points}`);
    assert.ok(!rollingBudgetHolds(undefined, 563) && !rollingBudgetHolds(0, 0) && !rollingBudgetHolds(563, NaN));
});

test('a rolling tail request starts on a bucket boundary and asks one point per bucket', () => {
    const view = { rangeMs: 1800000, points: 1000, stepMs: 2000 };
    // The last buffered bucket [1000s, 1002s) holds the previous view end.
    const plan = rollingTailRequest({ ...view, toMs: 1003500, lastBucketStart: 1000000 });
    assert.deepEqual(plan, { fromMs: 996000, points: 4 });
    assert.equal(plan.fromMs % view.stepMs, 0);
    assert.equal(alignedBucketCount(plan.fromMs, 1003500, view.stepMs), plan.points);

    // A view end exactly on a boundary still refetches three buckets.
    const edge = rollingTailRequest({ ...view, toMs: 1000000, lastBucketStart: 1000000 });
    assert.equal(edge.points, ROLLING_TAIL_BUCKETS);
    assert.equal(edge.fromMs, 994000);

    // Whole refreshes: unaligned or missing state, a tail reaching the window
    // start, or a window that a full refresh would answer at a coarser step.
    assert.equal(rollingTailRequest({ ...view, toMs: 1003500, lastBucketStart: 1000500 }), null);
    assert.equal(rollingTailRequest({ ...view, toMs: 1003500, lastBucketStart: undefined }), null);
    assert.equal(rollingTailRequest({ ...view, rangeMs: 6000, toMs: 1003500, lastBucketStart: 1000000 }), null);
    assert.equal(rollingTailRequest({ ...view, points: 900, toMs: 1003500, lastBucketStart: 1000000 }), null);
    assert.equal(rollingTailRequest({ ...view, toMs: 999000, lastBucketStart: 1000000 }), null);
});

test('a rolling tail names its tier and starts where its buckets do', () => {
    const plan = { fromMs: 600000, points: 4 };
    // A reduced raw view: buckets clip every source record at the start.
    assert.deepEqual(rollingTailSource(plan, { tier: 0, downsampled: true }), { tier: 0, requestFromMs: 600000 });
    // A native raw view streams instead; its observations sit off the grid.
    assert.equal(rollingTailSource(plan, { tier: 0, downsampled: false }), null);
    // A coarse view names its tier. Native rollups end on the grid, so the
    // request starts just past the boundary to leave out the record ending
    // there, which the splice keeps.
    assert.deepEqual(rollingTailSource(plan, { tier: 1, downsampled: false }), { tier: 1, requestFromMs: 600001 });
    assert.deepEqual(rollingTailSource(plan, { tier: 2, downsampled: true }), { tier: 2, requestFromMs: 600000 });
    assert.equal(rollingTailSource(plan, { tier: null, downsampled: true }), null);
    assert.equal(rollingTailSource(null, { tier: 1, downsampled: false }), null);
});

test('a merged tail replaces trailing buckets and re-derives gaps across the join', () => {
    const response = {
        tier: 0, resolution: '2s', source_resolution: '1s', downsampled: true,
        valid_aggregations: ['data', 'min', 'max'], available_aggregations: ['data', 'min', 'max'],
        extrema_profiles: { current: ['*'] },
    };
    const bucket = (startSeconds, cpu) => ({
        ts: new Date((startSeconds + 2) * 1000).toISOString(),
        bucket_start: new Date(startSeconds * 1000).toISOString(),
        bucket_end: new Date((startSeconds + 2) * 1000).toISOString(),
        sample_count: 2, coverage: 1, extrema_profile: 'current',
        data: { cpu: { total: { usage: cpu } } },
    });
    const buffer = insertHistoryGaps(annotateHistoryItems(
        [bucket(990, 1), bucket(992, 2), bucket(994, 3), bucket(996, 4), bucket(998, 5)], response), '2s');
    const merged = mergeHistoryTail(buffer, [bucket(996, 40), bucket(998, 50), bucket(1006, 9)], response, 996000, '2s');
    const real = merged.filter(item => !item._gap);
    assert.deepEqual(real.map(item => item.data.cpu.total.usage), [1, 2, 3, 40, 50, 9]);
    assert.equal(merged.filter(item => item._gap).length, 1, 'the missing tail buckets become one gap');
    assert.equal(historyItemContext(real[3]).source.resolution, '2s');

    // A tail bucket before the replaced range, or buffer items without bucket
    // bounds, cannot be merged.
    assert.equal(mergeHistoryTail(buffer, [bucket(994, 30)], response, 996000, '2s'), null);
    assert.equal(mergeHistoryTail(buffer, [], response, 996000, '2s'), null);
    assert.equal(mergeHistoryTail([{ ts: '1970-01-01T00:16:40Z', data: {} }], [bucket(996, 4)], response, 996000, '2s'), null);
});

test('a merged tail recovers completeness as soon as the tail is complete again', () => {
    const iso = ms => new Date(ms).toISOString();
    const tail = (complete, actualTo) => ({ resolution: '2s', source_resolution: '1s', complete, actual_to: iso(actualTo) });
    // The full view was incomplete only at its right edge: the collector
    // lagged. Its data reached the left edge, so a complete tail restores it.
    const lagged = { actualFrom: iso(1000000), retentionComplete: false };
    const recovered = mergedTailCoverage(lagged, tail(true, 1004000), 1002000, 1004000);
    assert.equal(recovered.complete, true);
    assert.equal(recovered.exact_complete, true);
    assert.equal(recovered.actual_from, iso(1002000));
    // A lagging tail marks the view partial, and the next complete tail
    // clears it again instead of the verdict sticking until a full refresh.
    const stalled = mergedTailCoverage({ actualFrom: iso(1002000), retentionComplete: true }, tail(false, 1003000), 1004000, 1006000);
    assert.equal(stalled.complete, false);
    const after = mergedTailCoverage({ actualFrom: stalled.actual_from, retentionComplete: stalled.complete }, tail(true, 1008000), 1006000, 1008000);
    assert.equal(after.complete, true);

    // Data that starts inside the window (a recent first start) leaves the
    // left edge unretained until the window slides past that start.
    const young = { actualFrom: iso(1010000), retentionComplete: false };
    assert.equal(mergedTailCoverage(young, tail(true, 1020000), 1005000, 1020000).complete, false);
    assert.equal(mergedTailCoverage(young, tail(true, 1026000), 1010500, 1026000).complete, true);
    assert.equal(mergedTailCoverage(null, tail(true, 1026000), 1010500, 1026000).complete, false);
});

test('history view signatures change with anything that shapes the buckets', () => {
    const response = {
        tier: 0, resolution: '2s', source_resolution: '1s', downsampled: true,
        valid_aggregations: ['data', 'min', 'max'], available_aggregations: ['max', 'min', 'data'],
        extrema_profiles: { current: ['*'] },
    };
    const same = { ...response, available_aggregations: ['data', 'min', 'max'], samples: [{}] };
    assert.equal(historyViewSignature(response), historyViewSignature(same));
    for (const change of [
        { tier: 1 }, { resolution: '5s' }, { source_resolution: '1m' }, { downsampled: false },
        { available_aggregations: ['data'] }, { valid_aggregations: ['data'] },
        { extrema_profiles: { current: ['*'], legacy: ['cpu.total.usage'] } },
    ]) {
        assert.notEqual(historyViewSignature({ ...response, ...change }), historyViewSignature(response),
            JSON.stringify(change));
    }
    assert.equal(historyViewSignature([]), null);
});

test('shared crosshair hover clears while a pinned timestamp persists', () => {
    const crosshair = new CrosshairState();
    assert.deepEqual(crosshair.apply('hover', 100), { timestamp: 100, pinned: false });
    assert.deepEqual(crosshair.apply('pin', 100), { timestamp: 100, pinned: true });
    assert.deepEqual(crosshair.apply('clear'), { timestamp: 100, pinned: true });
    assert.deepEqual(crosshair.apply('move', 200), { timestamp: 200, pinned: true });
    assert.deepEqual(crosshair.apply('unpin'), { timestamp: null, pinned: false });
});

test('a drag gesture does not become a crosshair pin click', () => {
    const listeners = new Map();
    const canvas = {
        addEventListener(name, listener) { listeners.set(name, listener); },
        removeEventListener(name) { listeners.delete(name); },
        getBoundingClientRect() { return { left: 0 }; },
    };
    const chart = {
        canvas,
        chartArea: { left: 0, right: 100 },
        scales: { x: { getValueForPixel: value => value } },
    };
    const events = [];
    const previousDocument = globalThis.document;
    globalThis.document = { dispatchEvent: event => events.push(event.detail) };
    const cleanup = attachCrosshairEvents(chart);
    try {
        listeners.get('pointerdown')({ button: 0, isPrimary: true, pointerId: 1, clientX: 10, clientY: 10 });
        listeners.get('pointermove')({ pointerId: 1, clientX: 30, clientY: 10 });
        listeners.get('pointerup')({ pointerId: 1 });
        listeners.get('click')({ clientX: 30 });
        assert.equal(events.some(event => event.action === 'pin'), false);

        listeners.get('click')({ clientX: 40 });
        assert.equal(events.at(-1).action, 'pin');
        assert.equal(events.at(-1).timestamp, 40);
    } finally {
        cleanup();
        if (previousDocument === undefined) delete globalThis.document;
        else globalThis.document = previousDocument;
    }
});

test('shared crosshair invalidation renders without updating chart scales', () => {
    const chart = {
        canvas: { closest: () => null },
        renders: 0,
        updates: 0,
        render() { this.renders++; },
        update() { this.updates++; },
        destroy() {},
    };
    chartUpdates.register(chart);
    setSharedCrosshair(1234);
    chartUpdates.flush();
    assert.equal(chart.$kulaCrosshairTimestamp, 1234);
    assert.equal(chart.renders, 1);
    assert.equal(chart.updates, 0);
    chartUpdates.clear();
});

test('history sections stay complete normally and narrow in Focus Mode', () => {
    assert.equal(historySectionsForFocus(false, ['card-cpu']), null);
    assert.deepEqual(historySectionsForFocus(true, ['card-disk-io', 'card-pg-tps']), [
        'apps', 'cpu', 'disk', 'lavg', 'mem', 'net', 'swap', 'sys',
    ]);

    for (const cardId of [
        'card-pg-connections',
        'card-mysql-connections',
        'card-nginx-connections',
        'card-containers-disk-r',
        'card-containers-disk-w',
    ]) {
        const sections = historySectionsForFocus(true, [cardId]);
        assert.ok(sections.includes('apps'), `${cardId} must request apps history`);
        if (cardId.includes('containers-disk')) {
            assert.equal(sections.includes('disk'), false, `${cardId} is not a host disk card`);
        }
    }
});







test('rolling history refreshes at display resolution while short views stream', () => {
    assert.equal(liveHistoryRefreshInterval(300, 500, 1000), 0);
    assert.ok(liveHistoryRefreshInterval(86400, 720, 1000) >= 120000);
    assert.ok(liveHistoryRefreshInterval(2592000, 5000, 1000) > 500000);
    assert.equal(liveHistoryRefreshInterval(300, 500, 100), 1000);
});

test('only native raw views accept live samples, whatever the point budget predicts', () => {
    const raw = { tier: 0, resolution: '1s', sourceResolution: '1s', availableAggregations: ['data'] };
    assert.equal(historyViewAcceptsLiveSamples(raw), true);
    assert.equal(liveHistoryRefreshInterval(300, 534, 1000, raw), 0);

    // 300 points look like 1.003s per point, but an unaligned five-minute
    // window spans 301 one-second buckets, so the server answers in 2s.
    const bucketed = { tier: 0, resolution: '2s', sourceResolution: '1s',
        availableAggregations: ['data', 'min', 'max'] };
    assert.equal(historyViewAcceptsLiveSamples(bucketed), false);
    assert.equal(liveHistoryRefreshInterval(300, 300, 1000, bucketed), 2000);

    // A native-step density reduction still carries extrema that live
    // samples cannot supply.
    const dense = { ...raw, availableAggregations: ['data', 'min', 'max'] };
    assert.equal(liveHistoryRefreshInterval(300, 301, 1000, dense), 1000);

    const coarse = { tier: 1, resolution: '1m', sourceResolution: '1m', availableAggregations: ['data'] };
    assert.equal(liveHistoryRefreshInterval(300, 534, 1000, coarse), 60000);

    // A slow collector's native view keeps streaming; long windows keep their
    // display-step cadence.
    const slow = { tier: 0, resolution: '5s', sourceResolution: '5s', availableAggregations: ['data'] };
    assert.equal(liveHistoryRefreshInterval(300, 534, 5000, slow), 0);
    assert.equal(liveHistoryRefreshInterval(86400, 720, 1000, bucketed),
        liveHistoryRefreshInterval(86400, 720, 1000));
});

test('chart labels reuse bounded formatters across every chart', () => {
    const NativeFormatter = Intl.DateTimeFormat;
    let constructions = 0;
    Intl.DateTimeFormat = new Proxy(NativeFormatter, {
        construct(target, args) { constructions++; return new target(...args); },
    });
    try {
        for (let i = 0; i < 30000; i++) {
            formatChartTick(1720000000000 + i * 1000, 'utc', 'second', 'en-GB');
        }
        assert.ok(constructions <= 1, `constructed ${constructions} formatters`);
        formatChartTick(1720000000000, 'local', 'second', 'en-GB');
        assert.ok(constructions <= 2, 'timezone has its own formatter');
    } finally { Intl.DateTimeFormat = NativeFormatter; }
});

const { chartImageFilename, chartImageSlug, fitText, paintChartImage } =
    await importSource('../static/js/app/chart-image.js');

function recordingCanvas() {
    const calls = [];
    const ctx = {
        calls,
        setTransform: (...args) => calls.push({ op: 'setTransform', args }),
        fillRect: (...args) => calls.push({ op: 'fillRect', args, fill: ctx.fillStyle }),
        fillText: (text, x, y) => calls.push({ op: 'fillText', text, x, y, align: ctx.textAlign, font: ctx.font, fill: ctx.fillStyle }),
        drawImage: (...args) => calls.push({ op: 'drawImage', args }),
        // Seven pixels per character keeps truncation arithmetic predictable.
        measureText: text => ({ width: Array.from(text).length * 7 }),
    };
    return { width: 0, height: 0, getContext: () => ctx, ctx };
}

const imageFonts = {
    title: { font: '600 13.6px Inter', size: 13.6, color: '#f1f5f9' },
    detail: { font: '400 12px monospace', size: 12, color: '#94a3b8' },
    footer: { font: '400 12px monospace', size: 12, color: '#94a3b8' },
};

test('chart image filenames are safe, readable and time-zone explicit', () => {
    const utcDate = new Date(Date.UTC(2026, 8, 29, 14, 30, 5));
    assert.equal(chartImageFilename({ title: 'CPU Usage', hostname: 'web-01.example', date: utcDate, utc: true }),
        'kula-web-01-example-cpu-usage-20260929-143005Z.png');
    assert.equal(chartImageFilename({ title: 'Disk I/O', date: new Date(2026, 0, 2, 3, 4, 5) }),
        'kula-disk-i-o-20260102-030405.png');
    assert.equal(chartImageFilename({ title: '', hostname: '../../', date: utcDate, utc: true }),
        'kula-chart-20260929-143005Z.png');
    assert.equal(chartImageSlug('Использование ЦП'), 'использование-цп');
    assert.equal(chartImageSlug('ＣＰＵ　温度'), 'cpu-温度');
    assert.equal(chartImageSlug(`${'a'.repeat(79)} tail`).length, 79, 'trailing separator is trimmed after truncation');
    assert.doesNotMatch(chartImageFilename({ title: 'a/b\\c:d*e?"f<g>h|i', hostname: 'x' }), /[\\/:*?"<>|]/);
});

test('chart image text truncates without splitting code points', () => {
    const { ctx } = recordingCanvas();
    assert.equal(fitText(ctx, 'short', 100), 'short');
    assert.equal(fitText(ctx, 'abcdefghij', 35), 'abcd…');
    assert.equal(fitText(ctx, '😀😀😀😀😀', 21), '😀😀…');
    assert.equal(fitText(ctx, 'abcdef', 5), '');
    assert.equal(fitText(ctx, '', 100), '');
});

test('chart image composites the canvas 1:1 on an opaque themed background', () => {
    const target = recordingCanvas();
    const source = { width: 800, height: 440 };
    paintChartImage(target, {
        source, ratio: 2, title: 'CPU Usage', details: '12.5% · 4 cores',
        footerStart: 'web-01', footerEnd: '29 Sept 2026, 14:00:00 UTC – 29 Sept 2026, 14:05:00 UTC',
        background: ['#0a0e17', 'rgba(17, 24, 39, 0.85)'], border: 'rgba(55, 65, 81, 0.5)', fonts: imageFonts,
    });
    const { calls } = target.ctx;
    assert.deepEqual(calls[0], { op: 'setTransform', args: [2, 0, 0, 2, 0, 0] });
    assert.equal(target.width, (400 + 32) * 2, 'image keeps the source device-pixel density');
    const fills = calls.filter(call => call.op === 'fillRect');
    assert.deepEqual(fills.slice(0, 2).map(call => call.fill), ['#0a0e17', 'rgba(17, 24, 39, 0.85)']);
    fills.slice(0, 2).forEach(call => assert.deepEqual(call.args, [0, 0, 432, target.height / 2]));

    const draw = calls.find(call => call.op === 'drawImage');
    assert.equal(draw.args[0], source);
    assert.deepEqual(draw.args.slice(3), [400, 220], 'chart is drawn at its CSS size');
    const [, chartX, chartY] = draw.args;
    assert.equal(chartX, 16);

    const texts = calls.filter(call => call.op === 'fillText');
    const title = texts.find(call => call.text === 'CPU Usage');
    assert.equal(title.align, 'left');
    assert.ok(title.y < chartY, 'title is above the chart');
    const details = texts.find(call => call.text === '12.5% · 4 cores');
    assert.ok(details.x > title.x + 9 * 7, 'details follow the title');
    // Host and range do not fit side by side in 400px, so both are kept on
    // separate rows instead of dropping the hostname.
    const footer = texts.filter(call => call.y > chartY + 220);
    assert.deepEqual(footer.map(call => [call.text, call.align]), [
        ['web-01', 'left'],
        ['29 Sept 2026, 14:00:00 UTC – 29 Sept 2026, 14:05:00 UTC', 'left'],
    ]);
    assert.ok(footer[1].y > footer[0].y);
    footer.forEach(call => assert.ok(Array.from(call.text).length * 7 <= 400, `${call.text} overflows`));
    assert.ok(target.height / 2 >= footer[1].y + 16, 'footer keeps bottom padding');

    const wide = recordingCanvas();
    paintChartImage(wide, {
        source: { width: 1600, height: 440 }, ratio: 2, title: 'CPU Usage', details: '',
        footerStart: 'web-01', footerEnd: '29 Sept 2026, 14:00:00 UTC – 29 Sept 2026, 14:05:00 UTC',
        background: ['#fff'], border: '#ccc', fonts: imageFonts,
    });
    const wideFooter = wide.ctx.calls.filter(call => call.op === 'fillText' && call.text !== 'CPU Usage');
    assert.deepEqual(wideFooter.map(call => call.align), ['left', 'right'], 'wide footer shares one row');
    assert.equal(wideFooter[0].y, wideFooter[1].y);
    assert.equal(wideFooter[1].x, 800 + 16, 'range is aligned to the right padding edge');
    assert.ok(wide.height < target.height, 'one footer row is shorter than two');
});

test('chart image mirrors for RTL and omits an empty footer', () => {
    const target = recordingCanvas();
    paintChartImage(target, {
        source: { width: 300, height: 200 }, ratio: 1, rtl: true, title: 'استخدام المعالج',
        details: '', footerStart: '', footerEnd: '',
        background: ['#fff'], border: '#ccc', fonts: imageFonts,
    });
    const texts = target.ctx.calls.filter(call => call.op === 'fillText');
    assert.equal(texts.length, 1);
    assert.equal(texts[0].align, 'right');
    assert.equal(texts[0].x, 332 - 16, 'RTL title starts at the right padding edge');
    const draw = target.ctx.calls.find(call => call.op === 'drawImage');
    assert.equal(target.height, draw.args[2] + 200 + 16, 'no footer row is reserved');
});

const { tvGridShape } = await importSource('../static/js/app/tv-mode.js');

test('TV mode grid keeps time axes wide and fits every card on screen', () => {
    const shape = (count, width, height) => {
        const { columns, rows } = tvGridShape(count, width, height, 14);
        return `${columns}x${rows}`;
    };
    // 1080p minus the slim header and grid padding.
    assert.deepEqual([1, 2, 3, 4, 6, 9, 12, 17].map(count => shape(count, 1878, 980)),
        ['1x1', '1x2', '2x2', '2x2', '2x3', '3x3', '3x4', '4x5']);
    assert.equal(shape(4, 1040, 1800), '1x4', 'a portrait display stacks full-width charts');
    assert.equal(shape(8, 1040, 1800), '2x4');

    for (const [width, height] of [[1878, 980], [1040, 1800], [320, 480]]) {
        for (let count = 1; count <= 40; count++) {
            const { columns, rows } = tvGridShape(count, width, height, 14);
            assert.ok(columns * rows >= count, `${count} cards fit ${columns}x${rows}`);
            assert.ok(columns * (rows - 1) < count, `${columns}x${rows} leaves no empty row for ${count}`);
        }
    }

    // Rows cannot shrink below the stylesheet's 10rem floor, so a short
    // display takes fewer, wider rows instead of running off the screen.
    assert.deepEqual(tvGridShape(16, 1920, 400, 12, 160), { columns: 8, rows: 2 });
    for (const [width, height, floor] of [[1878, 980, 160], [1878, 980, 280], [1920, 400, 160], [320, 480, 160]]) {
        for (let count = 1; count <= 40; count++) {
            const { columns, rows } = tvGridShape(count, width, height, 14, floor);
            assert.ok(columns * rows >= count, `${count} cards fit ${columns}x${rows}`);
            assert.ok(rows === 1 || rows * floor + 14 * (rows - 1) <= height,
                `${columns}x${rows} rows of ${floor}px fit ${height}px`);
        }
    }
    assert.equal(tvGridShape(12, 1878, 980, 14, 160).rows, tvGridShape(12, 1878, 980, 14).rows,
        'a floor that is not reached changes nothing');

    assert.deepEqual(tvGridShape(0, 1000, 500), { columns: 1, rows: 1 });
    assert.deepEqual(tvGridShape(5, 0, 0), { columns: 1, rows: 5 }, 'an unlaid-out grid stacks');
    assert.deepEqual(tvGridShape(3, Number.NaN, 400), { columns: 1, rows: 3 });
});

const prefs = await importSource('../static/js/app/prefs.js');

test('preferences survive blocked or full browser storage', () => {
    const original = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
    const values = new Map();
    let mode = 'ok';
    const storage = {
        getItem: key => (values.has(key) ? values.get(key) : null),
        setItem: (key, value) => {
            if (mode === 'full') throw new DOMException('Quota exceeded', 'QuotaExceededError');
            values.set(key, String(value));
        },
        removeItem: key => { values.delete(key); },
    };
    Object.defineProperty(globalThis, 'localStorage', {
        configurable: true,
        get() {
            if (mode === 'blocked') throw new DOMException('The operation is insecure.', 'SecurityError');
            return storage;
        },
    });
    try {
        prefs.writePref('kula_layout', 'list');
        assert.equal(values.get('kula_layout'), 'list');
        values.set('kula_split_net', '{not json');
        assert.equal(prefs.readJsonPref('kula_split_net', false), false, 'corrupt JSON falls back');
        assert.equal(prefs.readJsonPref('kula_missing', null), null);
        prefs.writeJsonPref('kula_focus_visible', ['card-cpu']);
        assert.deepEqual(prefs.readJsonPref('kula_focus_visible', null), ['card-cpu']);

        // A full quota refuses writes; this page still sees the new value.
        mode = 'full';
        prefs.writePref('kula_layout', 'grid');
        assert.equal(values.get('kula_layout'), 'list');
        assert.equal(prefs.readPref('kula_layout'), 'grid');
        prefs.removePref('kula_layout');
        assert.equal(prefs.readPref('kula_layout'), null);

        // Blocked site data throws on every access.
        mode = 'blocked';
        assert.equal(prefs.readPref('kula_theme'), null);
        assert.equal(prefs.readJsonPref('kula_split_net', false), false);
        prefs.writePref('kula_theme', 'light');
        assert.equal(prefs.readPref('kula_theme'), 'light');
        prefs.removePref('kula_theme');
        assert.equal(prefs.readPref('kula_theme'), null);

        // Once a write succeeds again, storage is the source again.
        mode = 'ok';
        prefs.writePref('kula_theme', 'dark');
        values.set('kula_theme', 'light');
        assert.equal(prefs.readPref('kula_theme'), 'light');
    } finally {
        if (original) Object.defineProperty(globalThis, 'localStorage', original);
        else delete globalThis.localStorage;
    }
});

const cardOrder = await importSource('../static/js/app/card-order.js');
const {
    CARD_FAMILY_ORDER, defaultCardOrder, dropIndex, mergeSavedOrder, resolveCardOrder, sanitizeCardOrder,
} = cardOrder;

const staticCards = ids => ids.map((id, rank) => ({ id, family: 'static', rank }));
const splitCards = (type, anchor, ids) => ids.map((id, rank) => ({ id, family: `split:${type}`, anchor, rank }));
const appCards = (group, ids) => ids.map((id, rank) => ({ id, family: `app:${group}`, rank }));
const SYSTEM_CARDS = staticCards(['card-cpu', 'card-loadavg', 'card-memory', 'card-swap', 'card-network',
    'card-pps', 'card-connections', 'card-disk-io', 'card-disk-space', 'card-gpu-load', 'card-vram',
    'card-processes', 'card-entropy', 'card-self']);
const NETWORK_SPLIT = splitCards('network', 'card-pps',
    ['card-split-net-eth0', 'card-split-pps-eth0', 'card-split-net-wlan0', 'card-split-pps-wlan0']);
const POSTGRES = appCards('postgres', ['card-pg-connections', 'card-pg-tps', 'card-pg-locks', 'card-pg-tuples',
    'card-pg-io', 'card-pg-cache-hit', 'card-pg-table-health', 'card-pg-bgwriter', 'card-pg-replication']);
const MYSQL = appCards('mysql', ['card-mysql-connections', 'card-mysql-queries', 'card-mysql-slow']);
const metaOf = cards => Object.fromEntries(cards.map(card => [card.id, card]));
const resolve = (cards, stored) => resolveCardOrder(defaultCardOrder(cards, CARD_FAMILY_ORDER), stored, metaOf(cards));
const moved = (order, id, before) => {
    const out = order.filter(other => other !== id);
    out.splice(before === null ? out.length : out.indexOf(before), 0, id);
    return out;
};
const shuffled = (list, seed) => {
    const out = list.slice();
    let state = seed;
    for (let i = out.length - 1; i > 0; i--) {
        state = (state * 1103515245 + 12345) % 2147483648;
        const j = state % (i + 1);
        [out[i], out[j]] = [out[j], out[i]];
    }
    return out;
};

test('card default order keeps split chains after their card and application groups apart', () => {
    const psu = [{ id: 'card-psu_BAT1', family: 'psu' }, { id: 'card-psu_BAT0', family: 'psu' }];
    const system = defaultCardOrder([...psu, ...NETWORK_SPLIT, ...SYSTEM_CARDS], CARD_FAMILY_ORDER);
    assert.deepEqual(system.slice(5, 11), ['card-pps', 'card-split-net-eth0', 'card-split-pps-eth0',
        'card-split-net-wlan0', 'card-split-pps-wlan0', 'card-connections'], 'interface pairs follow Packets/sec');
    assert.deepEqual(system.slice(-3), ['card-self', 'card-psu_BAT0', 'card-psu_BAT1'],
        'batteries follow the system cards by name');

    // The CSS ranks used to overlap: Postgres replication (30 + 8) tied with
    // MySQL connections (38) and could land inside the MySQL group.
    const nginx = appCards('nginx', ['card-nginx-connections', 'card-nginx-requests']);
    const apps = defaultCardOrder([...MYSQL, ...POSTGRES, ...nginx], CARD_FAMILY_ORDER);
    assert.deepEqual(apps.slice(0, 2), ['card-nginx-connections', 'card-nginx-requests']);
    assert.equal(apps.indexOf('card-pg-replication'), apps.indexOf('card-pg-bgwriter') + 1);
    assert.equal(apps.indexOf('card-mysql-connections'), apps.indexOf('card-pg-replication') + 1);

    const custom = defaultCardOrder(appCards('custom', ['card-custom-b', 'card-custom-a']).map(card => ({ ...card, rank: 0 })),
        CARD_FAMILY_ORDER);
    assert.deepEqual(custom, ['card-custom-a', 'card-custom-b'], 'custom groups sort by name, not arrival');
});

test('card order resolution places unarranged cards with their family', () => {
    const system = [...SYSTEM_CARDS, ...NETWORK_SPLIT.slice(0, 2)];
    const base = defaultCardOrder(system, CARD_FAMILY_ORDER);
    assert.deepEqual(resolve(system, null), base);
    assert.deepEqual(resolve(system, []), base);
    assert.deepEqual(resolve(system, ['card-gone']), base, 'only absent ids restore the default');

    // Processes moved to the top, the issue #51 case.
    const stored = moved(base, 'card-processes', 'card-cpu');
    assert.deepEqual(resolve(system, stored), stored);
    assert.deepEqual(resolve(system, resolve(system, stored)), resolve(system, stored), 'resolution is idempotent');

    // A first battery joins the end, not the moved Self card.
    const selfFirst = moved(base, 'card-self', 'card-cpu');
    const withBattery = [...system, { id: 'card-psu_BAT0', family: 'psu' }];
    assert.equal(resolve(withBattery, selfFirst).at(-1), 'card-psu_BAT0');
    // A second battery joins the first one wherever it was put.
    const batteryFirst = moved(resolve(withBattery, selfFirst), 'card-psu_BAT0', 'card-cpu');
    const twoBatteries = [...withBattery, { id: 'card-psu_BAT1', family: 'psu' }];
    assert.deepEqual(resolve(twoBatteries, batteryFirst).slice(0, 3), ['card-self', 'card-psu_BAT0', 'card-psu_BAT1']);

    // A new interface follows its siblings even when its default successor moved.
    const connectionsFirst = moved(base, 'card-connections', 'card-cpu');
    const twoInterfaces = [...SYSTEM_CARDS, ...NETWORK_SPLIT];
    const resolved = resolve(twoInterfaces, connectionsFirst);
    assert.equal(resolved[0], 'card-connections');
    assert.deepEqual(resolved.slice(resolved.indexOf('card-split-pps-eth0') + 1, resolved.indexOf('card-split-pps-eth0') + 3),
        ['card-split-net-wlan0', 'card-split-pps-wlan0']);
    // Split cards nobody arranged follow their card when it moved.
    const ppsFirst = moved(defaultCardOrder(SYSTEM_CARDS, CARD_FAMILY_ORDER), 'card-pps', 'card-cpu');
    assert.deepEqual(resolve(twoInterfaces, ppsFirst).slice(0, 5), ['card-pps', ...NETWORK_SPLIT.map(card => card.id)]);
});

test('card order resolution keeps application groups together', () => {
    const withoutReplication = POSTGRES.slice(0, -1);
    const bgwriterFirst = moved(defaultCardOrder([...withoutReplication, ...MYSQL], CARD_FAMILY_ORDER),
        'card-pg-bgwriter', 'card-pg-connections');
    const resolved = resolve([...POSTGRES, ...MYSQL], bgwriterFirst);
    assert.deepEqual(resolved.slice(0, 2), ['card-pg-bgwriter', 'card-pg-replication'],
        'replication arriving later follows its group');
    // A group never arranged joins the end of the section.
    const nginx = appCards('nginx', ['card-nginx-connections']);
    assert.equal(resolve([...POSTGRES, ...MYSQL, ...nginx], resolved).at(-1), 'card-nginx-connections');
    // Custom group "a" arriving after "b" goes before it.
    const custom = name => ({ id: `card-custom-${name}`, family: 'app:custom', rank: 0 });
    assert.deepEqual(resolve([custom('b'), custom('a')], ['card-custom-b']), ['card-custom-a', 'card-custom-b']);
});

test('card order does not depend on the order cards arrived in', () => {
    const cards = [...SYSTEM_CARDS, ...NETWORK_SPLIT, { id: 'card-psu_BAT0', family: 'psu' },
        { id: 'card-psu_AC', family: 'psu' }];
    const base = defaultCardOrder(cards, CARD_FAMILY_ORDER);
    const stored = moved(moved(base.filter(id => id !== 'card-split-net-wlan0' && id !== 'card-psu_AC'),
        'card-processes', 'card-cpu'), 'card-psu_BAT0', 'card-memory');
    const expected = resolve(cards, stored);
    for (let seed = 1; seed <= 200; seed++) {
        const arrival = shuffled(cards, seed);
        assert.deepEqual(defaultCardOrder(arrival, CARD_FAMILY_ORDER), base, `default order, seed ${seed}`);
        assert.deepEqual(resolveCardOrder(defaultCardOrder(arrival, CARD_FAMILY_ORDER), stored, metaOf(arrival)),
            expected, `resolved order, seed ${seed}`);
    }
});

test('saved card order keeps absent cards in place and is bounded', () => {
    assert.deepEqual(mergeSavedOrder(['b', 'a'], ['a', 'x', 'b']), ['b', 'a', 'x'], 'x stays after a');
    assert.deepEqual(mergeSavedOrder(['b', 'a'], ['x', 'a', 'b']), ['x', 'b', 'a'], 'a leading absent id stays first');
    assert.deepEqual(mergeSavedOrder(['a', 'a', 'b'], ['b', 'b']), ['a', 'b'], 'duplicates are dropped');
    assert.deepEqual(mergeSavedOrder(['a', 'b'], null), ['a', 'b']);
    const absent = Array.from({ length: 10 }, (_, i) => `old-${i}`);
    assert.deepEqual(mergeSavedOrder(['a', 'b', 'c'], ['a', ...absent, 'b', 'c'], 5), ['a', 'old-0', 'old-1', 'b', 'c'],
        'absent ids go first, from the end');
    assert.deepEqual(mergeSavedOrder(['a', 'b', 'c'], absent, 2), ['a', 'b', 'c'], 'present ids are never dropped');
});

test('stored card order accepts only card ids for the known sections', () => {
    for (const raw of [null, 'x', 7, [], ['system']]) assert.equal(sanitizeCardOrder(raw), null);
    const polluted = JSON.parse('{"__proto__": {"system": ["evil"]}, "constructor": ["x"], "gauges": ["gauge-ram", "gauge-cpu"]}');
    const clean = sanitizeCardOrder(polluted);
    assert.deepEqual(clean, { gauges: ['gauge-ram', 'gauge-cpu'] });
    assert.equal(Object.getPrototypeOf(clean), Object.prototype);
    assert.deepEqual(sanitizeCardOrder({
        system: ['a', 'a', '', 3, null, 'x'.repeat(201), 'b'],
        thermals: 'card-cpu-temp',
        unknown: ['c'],
    }), { system: ['a', 'b'] });
    const many = Array.from({ length: 400 }, (_, i) => `card-${i}`);
    assert.equal(sanitizeCardOrder({ applications: many }).applications.length, 300);
});

test('drop index follows reading order and is stable across the move it causes', () => {
    const layout = (count, columns, rtl = false) => Array.from({ length: count }, (_, slot) => {
        const column = slot % columns;
        const visual = rtl ? columns - 1 - column : column;
        const left = visual * 110;
        const top = Math.floor(slot / columns) * 90;
        return { left, right: left + 100, top, bottom: top + 80 };
    });
    // Pointer on the leading half of the second card in row 2 of a 3-column grid.
    const grid = layout(8, 3);
    assert.equal(dropIndex(grid, 120, 100), 4);
    assert.equal(dropIndex(grid, 190, 100), 5, 'past the centre counts the card as before');
    assert.equal(dropIndex(grid, 0, 85), 3, 'the gap below a row');
    assert.equal(dropIndex(grid, 500, 500), 8, 'beyond the last card');
    assert.equal(dropIndex(grid, -50, -50), 0, 'before the first card');
    assert.equal(dropIndex(layout(8, 3, true), 310, 100, true), 3, 'rtl mirrors the row');
    assert.equal(dropIndex(layout(4, 1), 50, 200), 2, 'single column');

    for (const [columns, rtl] of [[3, false], [3, true], [2, false], [1, false]]) {
        const count = 7;
        const slots = layout(count, columns, rtl);
        for (let dragged = 0; dragged < count; dragged++) {
            for (let x = -20; x <= columns * 110 + 20; x += 15) {
                for (let y = -20; y <= Math.ceil(count / columns) * 90 + 20; y += 15) {
                    const othersBefore = slots.filter((_, slot) => slot !== dragged);
                    const target = dropIndex(othersBefore, x, y, rtl);
                    const othersAfter = othersBefore.map((_, index) => slots[index < target ? index : index + 1]);
                    assert.equal(dropIndex(othersAfter, x, y, rtl), target,
                        `columns ${columns}, rtl ${rtl}, dragged ${dragged}, pointer ${x},${y}`);
                }
            }
        }
    }
});

// Enough of CanvasRenderingContext2D for Chart.js to lay out and draw.
function stubCanvas(width, height) {
    const canvas = { width, height, style: {} };
    const values = { canvas };
    canvas.getContext = () => new Proxy(values, {
        get: (target, key) => (key in target ? target[key]
            : key === 'measureText' ? text => ({ width: String(text).length * 6 }) : () => {}),
        set: (target, key, value) => { target[key] = value; return true; },
    });
    return canvas;
}

// Chart.js as the page loads it: the script tags of index.html, in order.
async function loadChartJs() {
    const page = await readFile(new URL('../static/index.html', import.meta.url), 'utf8');
    const scripts = [...page.matchAll(/<script[^>]*\ssrc="(js\/chartjs\/[^"]+)"/g)].map(match => match[1]);
    assert.ok(scripts.length > 0, 'index.html loads no Chart.js script');
    for (const src of scripts) {
        vm.runInThisContext(await readFile(new URL(`../static/${src}`, import.meta.url), 'utf8'), { filename: src });
    }
    return globalThis.Chart;
}

// Last in this file: it puts the real Chart.js into the global scope.
test('a chart that loses a dataset while its update is deferred keeps accepting points', async () => {
    const previous = { window: globalThis.window, document: globalThis.document };
    // Without a DOM, Chart.js takes the canvas as it is.
    delete globalThis.window;
    delete globalThis.document;
    const Chart = await loadChartJs();
    const build = datasets => {
        const chart = new Chart(stubCanvas(800, 300), {
            type: 'line',
            data: { datasets },
            options: { responsive: false, animation: false, parsing: false, scales: { x: { type: 'time' } } },
        });
        chart.updates = 0;
        const update = chart.update.bind(chart);
        chart.update = mode => { chart.updates++; return update(mode); };
        return chart;
    };
    try {
        // An off-screen chart: chart-controller.js runs no update() between
        // samples, so nothing else rebinds the controllers after a removal.
        const containers = build(['stopped', 'kept', 'last'].map(label => ({ label, data: [{ x: 1000, y: 1 }] })));
        const [, kept, last] = containers.data.datasets;
        dropDatasets(containers, dataset => dataset.label !== 'stopped');
        assert.deepEqual(containers.data.datasets, [kept, last]);
        appendEnvelopePoint(kept, 2000, 2);
        appendEnvelopePoint(last, 2000, 3);
        containers._updateHiddenIndices();
        assert.equal(containers.getDatasetMeta(1).data.length, 2, 'the last dataset lost its controller');
        dropDatasets(containers, () => true);
        assert.equal(containers.updates, 1, 'a chart updates once when it loses a dataset, and not otherwise');
        containers.destroy();

        const sensors = build([]);
        const palette = [['blue', 'lightblue'], ['red', 'pink']];
        const [expired, reporting] = ensureSensorDatasets(sensors, ['Expired', 'Reporting'], palette, 1000);
        appendEnvelopeGap(expired, 1000);
        appendEnvelopePoint(reporting, 1000, 40);
        sensors.update('none');
        sensors.updates = 0;
        assert.deepEqual(ensureSensorDatasets(sensors, ['Reporting'], palette, 2000), [reporting]);
        appendEnvelopePoint(reporting, 2000, 41);
        sensors._updateHiddenIndices();
        assert.equal(sensors.getDatasetMeta(0).data.length, 2, 'the remaining sensor lost its controller');
        assert.equal(sensors.updates, 1, 'a chart updates once when a sensor expires');
        sensors.destroy();
    } finally {
        for (const [name, value] of Object.entries(previous)) {
            if (value === undefined) delete globalThis[name];
            else globalThis[name] = value;
        }
    }
});
