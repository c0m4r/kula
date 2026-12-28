// Run with: node --experimental-websocket internal/hub/testdata/hub_test.mjs
// Starts the real kula-hub, with a login and below a base path, and two real
// Kula instances: an open one, and one with a login and its self-signed
// certificate. Then does in Chromium what a user does: sign in, add both, look
// at both side by side, lose one and get it back, and sign out.
// KULA_BINARY and KULA_HUB_BINARY reuse built binaries.
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { cspViolation, delay, findChromium, launchChromium, stopProcess, watchCSPViolations } from '../../web/testdata/chromium_test_helper.mjs';

const root = fileURLToPath(new URL('../../../', import.meta.url));
const browserPath = findChromium();
if (!browserPath) throw new Error('Chromium/Chrome not found; set KULA_CHROMIUM');
if (typeof WebSocket !== 'function') throw new Error('Node.js 22+ is required');

const scratch = fs.mkdtempSync(path.join(os.tmpdir(), 'kula-hub-test-'));
const running = [];
const errors = [];
const cspViolations = [];
let browser, browserClosed, socket;

async function freePort() {
    return new Promise((resolve, reject) => {
        const probe = net.createServer();
        probe.once('error', reject);
        probe.listen(0, '127.0.0.1', () => {
            const { port } = probe.address();
            probe.close(() => resolve(port));
        });
    });
}

async function waitFor(predicate, message, timeoutMs = 20000) {
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
        const last = await predicate();
        if (last) return last;
        await delay(100);
    }
    throw new Error(`${message} (timed out after ${timeoutMs / 1000}s)`);
}

function build(name) {
    const given = process.env[name === 'kula' ? 'KULA_BINARY' : 'KULA_HUB_BINARY'];
    if (given) return path.resolve(given);
    const binary = path.join(scratch, `${name}.bin`);
    const result = spawnSync('go', ['build', '-o', binary, `./cmd/${name}`], {
        cwd: root, stdio: 'inherit', env: { ...process.env, CGO_ENABLED: '0' },
    });
    if (result.status !== 0) throw new Error(`go build ./cmd/${name} failed`);
    return binary;
}

/** Start a program with a config in a directory of its own, until it logs ready. */
async function start(name, binary, config, ready) {
    const directory = path.join(scratch, name);
    fs.mkdirSync(directory, { recursive: true });
    const file = path.join(directory, 'config.yaml');
    fs.writeFileSync(file, `storage: {directory: ${JSON.stringify(path.join(directory, 'data'))}}\n${config}`);
    fs.mkdirSync(path.join(directory, 'data'), { recursive: true });
    const child = spawn(binary, ['-config', file], {
        cwd: directory, stdio: ['ignore', 'pipe', 'pipe'], env: { ...process.env, HOME: directory },
    });
    const program = { name, child, output: '', closed: new Promise(resolve => child.once('close', resolve)) };
    const capture = chunk => { program.output = (program.output + chunk).slice(-32768); };
    child.stdout.on('data', capture);
    child.stderr.on('data', capture);
    running.push(program);
    await waitFor(() => {
        if (child.exitCode !== null) throw new Error(`${name} exited early`);
        return program.output.includes(ready);
    }, `${name} did not start`);
    return program;
}

try {
    const kula = build('kula');
    const hub = build('kula-hub');
    const PASSWORD = 'correct horse';
    const hashed = spawnSync(hub, ['hash-password'], { cwd: scratch, input: `${PASSWORD}\n`, encoding: 'utf8' }).stdout;
    const [, hash] = hashed.match(/password_hash: "(\w+)"/);
    const [, salt] = hashed.match(/password_salt: "(\w+)"/);
    const auth = `  auth: {enabled: true, username: admin, password_hash: "${hash}", password_salt: "${salt}"}\n`;

    const ports = { open: await freePort(), closed: await freePort(), hub: await freePort() };
    const openConfig = `global: {hostname: open-host}\nweb: {listen: 127.0.0.1, port: ${ports.open}}\n`;
    let open = await start('open', kula, openConfig, 'Web UI listening');
    const closed = await start('closed', kula, `global: {hostname: closed-host}\nweb:\n  listen: 127.0.0.1\n` +
        `  port: ${ports.closed}\n  tls: {enabled: true}\n${auth}`, 'Web UI listening');
    const [, fingerprint] = closed.output.match(/fingerprint ([0-9A-F:]{95})/);
    await start('hub', hub, `web:\n  port: ${ports.hub}\n  base_path: /hub\n${auth}`, 'Web UI listening');
    const base = `http://127.0.0.1:${ports.hub}/hub/`;

    const userDataDir = path.join(scratch, 'chrome');
    let endpoint;
    ({ browser, browserClosed, endpoint } = await launchChromium(browserPath, [
        '--headless=new', '--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage', '--lang=en-US',
        '--window-size=1400,900', '--remote-debugging-port=0', `--user-data-dir=${userDataDir}`, 'about:blank',
    ], userDataDir));
    const targets = await fetch(`http://127.0.0.1:${new URL(endpoint).port}/json/list`).then(r => r.json());
    socket = new WebSocket(targets.find(target => target.type === 'page').webSocketDebuggerUrl);
    await new Promise((resolve, reject) => { socket.onopen = resolve; socket.onerror = reject; });
    let nextID = 0;
    const pending = new Map();
    socket.onmessage = event => {
        const message = JSON.parse(event.data);
        if (pending.has(message.id)) {
            const { resolve, reject } = pending.get(message.id);
            pending.delete(message.id);
            if (message.error) reject(new Error(message.error.message));
            else resolve(message.result);
            return;
        }
        if (message.method === 'Runtime.exceptionThrown') {
            const { exceptionDetails: details } = message.params;
            errors.push(details.exception?.description || details.text);
        }
        const violation = cspViolation(message);
        if (violation) cspViolations.push(violation);
    };
    const call = (method, params = {}) => new Promise((resolve, reject) => {
        pending.set(++nextID, { resolve, reject });
        socket.send(JSON.stringify({ id: nextID, method, params }));
    });
    const evaluate = async expression => {
        const { result, exceptionDetails } = await call('Runtime.evaluate', { expression, awaitPromise: true, returnByValue: true });
        if (exceptionDetails) throw new Error(exceptionDetails.exception?.description || exceptionDetails.text);
        return result.value;
    };
    const becomes = (expression, message, timeoutMs) => waitFor(() => evaluate(expression).catch(() => false), message, timeoutMs);
    const click = selector => evaluate(`document.querySelector(${JSON.stringify(selector)}).click()`);
    const fill = values => evaluate(`for (const [id, value] of Object.entries(${JSON.stringify(values)})) {
        const el = document.getElementById(id); el.value = value; el.dispatchEvent(new Event('input', { bubbles: true })); }`);
    const shown = id => `!document.getElementById('${id}').classList.contains('hidden')`;
    const card = name => `[...document.querySelectorAll('.hub-card')].find(c => c.querySelector('.hub-card-link').textContent === '${name}')`;
    const frame = i => `document.querySelectorAll('.hub-frame')[${i}]`;

    await call('Runtime.enable');
    await watchCSPViolations(call);
    await call('Page.navigate', { url: base });

    // The login, in the visitor's language already, refuses a wrong password.
    await becomes(shown('login-overlay'), 'no login form');
    await fill({ 'login-user': 'admin', 'login-pass': 'wrong' });
    await click('#login-form button');
    await becomes(shown('login-error'), 'a wrong password is not refused');
    assert.equal(await evaluate("document.getElementById('login-error').textContent"), 'Invalid username or password');
    await fill({ 'login-pass': PASSWORD });
    await click('#login-form button');
    await becomes(shown('hub-empty'), 'no page after signing in');

    // Add both. The second presents a certificate to compare first.
    await click('#hub-add-first');
    await fill({ 'editor-url': `127.0.0.1:${ports.open}`, 'editor-group': 'Lab' });
    await click('#editor-save');
    await becomes(`${card('open-host')}?.dataset.state === 'online'`, 'the open instance is not online');
    await click('#hub-add');
    await fill({ 'editor-url': `https://127.0.0.1:${ports.closed}`, 'editor-user': 'admin', 'editor-pass': PASSWORD });
    await click('#editor-save');
    await becomes(shown('editor-trust'), 'the certificate is not shown');
    assert.equal(await evaluate("document.getElementById('editor-problem-print').textContent"), fingerprint,
        'the fingerprint is not the one Kula logs');
    await click('#editor-trust');
    await becomes(`${card('closed-host')}?.dataset.state === 'online'`, 'the closed instance is not online');
    assert.equal(await evaluate("document.getElementById('editor').open"), false);
    assert.equal(await evaluate("document.getElementById('hub-count').textContent"), '2 of 2 online');
    assert.match(await evaluate(`${card('closed-host')}.querySelector('.hub-meter .hub-value').textContent`), /^[\d.]+%$/);

    // The search.
    await fill({ 'hub-search': 'closed' });
    assert.deepEqual(await evaluate("[...document.querySelectorAll('.hub-card-link')].map(a => a.textContent)"), ['closed-host']);
    await fill({ 'hub-search': '' });

    // The bar at the top stays, but not at 400 % zoom, where it has no room.
    const headerPosition = "getComputedStyle(document.querySelector('.hub-header')).position";
    assert.equal(await evaluate(headerPosition), 'sticky');
    await call('Emulation.setDeviceMetricsOverride', { width: 320, height: 256, deviceScaleFactor: 1, mobile: false });
    await becomes(`${headerPosition} === 'relative'`, 'the header covers a window without room for it');
    await call('Emulation.clearDeviceMetricsOverride');
    await becomes(`${headerPosition} === 'sticky'`, 'the header does not stay again');

    // Two dashboards beside each other, each live with its own host.
    await evaluate(`${card('open-host')}.querySelector('a').click()`);
    const live = (i, host) => `${frame(i)}.contentDocument.getElementById('hostname').textContent === '${host}' &&
        ${frame(i)}.contentDocument.getElementById('connection-status').classList.contains('connected')`;
    await becomes(live(0, 'open-host'), 'the dashboard is not live');
    await evaluate(`${frame(0)}.contentWindow.kept = true`);
    await click('.hub-pane-bar button'); // the first one shown: another beside it
    await becomes(live(1, 'closed-host'), 'the second dashboard is not live');
    assert.equal(await evaluate(`${frame(0)}.contentWindow.kept`), true, 'adding a dashboard reloads the first');

    // What is chosen for one host's devices is not taken for the other's.
    const [first, second] = (await evaluate('location.hash')).replace('#/view/', '').split(',');
    await evaluate(`${frame(0)}.contentDocument.querySelector('#btn-split-network').click()`);
    const stored = await evaluate('Object.keys(localStorage)');
    assert.ok(stored.includes(`kula_split_net@${first}`) && !stored.includes(`kula_split_net@${second}`),
        `splitting the network chart of one host is kept as ${stored}`);
    assert.deepEqual(stored.filter(key => /^kula_(sel_|split_)/.test(key) && !key.includes('@')), []);

    // High contrast is on when the browser asks for more, in the hub and in its
    // dashboards, until the visitor turns it off in one of them.
    const dashboard = `${frame(0)}.contentDocument`;
    const contrast = page => `${page}.documentElement.classList.contains('a11y-contrast')`;
    const box = `${dashboard}.getElementById('set-high-contrast')`;
    assert.equal(await evaluate(`${contrast('document')} || ${contrast(dashboard)}`), false, 'high contrast without a reason');
    await call('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-contrast', value: 'more' }] });
    await becomes(`${contrast('document')} && ${contrast(dashboard)} && ${box}.checked`, 'high contrast does not follow the browser');
    await evaluate(`${box}.click()`);
    await becomes(`!${contrast('document')} && !${contrast(dashboard)}`, 'high contrast stays on against the choice of the visitor');
    await evaluate(`${dashboard}.getElementById('btn-settings-reset').click()`);
    await becomes(`${contrast('document')} && ${contrast(dashboard)}`, 'after a reset, high contrast does not follow the browser');
    await call('Emulation.setEmulatedMedia', { features: [] });
    await becomes(`!${contrast('document')} && !${contrast(dashboard)}`, 'high contrast stays on when the browser no longer asks for it');

    // An instance goes away and comes back, under the same dashboard.
    await stopProcess(open.child, open.closed);
    await becomes("document.querySelector('.hub-pane-notice:not(.hidden)')?.textContent.includes('Not reachable')", 'nothing says that it is gone');
    open = await start('open', kula, openConfig, 'Web UI listening');
    await becomes(`!document.querySelector('.hub-pane-notice:not(.hidden)') && ${live(0, 'open-host')}`, 'the dashboard does not recover', 60000);
    assert.equal(await evaluate(`${frame(0)}.contentWindow.kept`), true, 'the dashboard was loaded anew');

    // Remove one at the second press, then sign out.
    await click('.hub-back');
    await evaluate(`${card('open-host')}.querySelector('button').click()`);
    await click('#editor-remove');
    assert.equal(await evaluate("document.querySelectorAll('.hub-card').length"), 2, 'removed at the first press');
    await click('#editor-remove');
    await becomes("document.querySelectorAll('.hub-card').length === 1", 'not removed');
    await click('#btn-logout');
    await becomes(`${shown('login-overlay')} && document.querySelectorAll('.hub-card').length === 0`, 'signing out leaves the overview');
    assert.equal((await fetch(`${base}api/hub/instances`)).status, 401);

    assert.deepEqual(errors, [], 'the page threw');
    assert.deepEqual(cspViolations, [], 'the page violates its policy');
    console.log('kula-hub browser test passed');
} catch (error) {
    for (const program of running) console.error(`--- ${program.name}:\n${program.output.slice(-3000)}`);
    if (errors.length > 0) console.error('Page errors:', errors);
    console.error(error);
    process.exitCode = 1;
} finally {
    socket?.close();
    await stopProcess(browser, browserClosed);
    for (const program of running) await stopProcess(program.child, program.closed);
    fs.rmSync(scratch, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
}
