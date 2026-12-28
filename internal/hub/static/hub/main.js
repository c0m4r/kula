/* ============================================================
   main.js — Kula Hub: the overview, the dashboards and the login.
   The address after # says what is shown: #/ is the overview, and
   #/view/<id>,<id> the dashboards of those instances.
   ============================================================ */
'use strict';
import { i18n } from '../js/app/i18n.js';
import { initTopbar } from '../js/app/topbar.js';
import { byId, setText, show } from './dom.js';
import { Editor } from './editor.js';
import { applyLooks, toggleTheme } from './looks.js';
import { nameOf, Overview } from './overview.js';
import { follow, call, Refusal, signedIn, signIn, unfollow } from './server.js';
import { MAX_PANES, Viewer } from './viewer.js';

let instances = [];
const editor = new Editor();
const overview = new Overview({ edit: instance => editor.open(instance, instances) });
const viewer = new Viewer(byId('viewer'), ids => {
    location.hash = ids.length > 0 ? `#/view/${ids.join(',')}` : '#/';
});

/** Show what the address names. */
function route() {
    const [, view, list] = location.hash.split('/');
    const ids = view === 'view' && list ? [...new Set(list.split(',').filter(Boolean))].slice(0, MAX_PANES) : [];
    const viewing = ids.length > 0;
    show(byId('overview'), !viewing);
    show(byId('viewer'), viewing);
    viewer.show(ids);
    name();
}

function name() {
    const titles = viewer.ids.map(id => instances.find(i => i.id === id)).filter(Boolean).map(nameOf);
    document.title = [...titles, 'Kula Hub'].join(' · ');
}

function start() {
    follow(received => {
        instances = received;
        overview.update(instances);
        viewer.update(instances);
        name();
    }, reachable => show(byId('hub-lost'), !reachable));
}

async function loadConfig() {
    const config = await call('GET', '/api/config').catch(() => ({}));
    setText(byId('hub-version'), config.version ? `Kula Hub v${config.version}` : 'Kula Hub');
}

function requireLogin() {
    unfollow();
    show(byId('hub-lost'), false);
    if (editor.dialog.open) editor.dialog.close(); // a dialog is above everything
    show(byId('login-overlay'), true);
    byId('login-user')?.focus();
}

const LOGIN_ERRORS = { 401: 'login_invalid_credentials', 429: 'login_rate_limited', 503: 'login_busy' };

byId('login-form')?.addEventListener('submit', async event => {
    event.preventDefault();
    const failure = byId('login-error');
    show(failure, false);
    try {
        await signIn(byId('login-user').value, byId('login-pass').value);
    } catch (error) {
        setText(failure, i18n.t((error instanceof Refusal && LOGIN_ERRORS[error.status]) || 'login_failed'));
        show(failure, true);
        return;
    }
    byId('login-form').reset(); // the overlay only hides
    show(byId('login-overlay'), false);
    loadConfig();
    start();
    viewer.reload();
});

byId('btn-logout')?.addEventListener('click', async () => {
    await call('POST', '/api/logout').catch(() => {});
    location.reload(); // nothing of what was shown stays in the page
});

byId('btn-theme').addEventListener('click', toggleTheme);
byId('hub-add').addEventListener('click', () => editor.open(null, instances));
byId('hub-add-first').addEventListener('click', () => editor.open(null, instances));
document.addEventListener('hub-signed-out', requireLogin);
document.addEventListener('kula-i18n-changed', () => {
    overview.render();
    viewer.render();
});
window.addEventListener('hashchange', route);

// What a dashboard changes of the looks reaches the other pages of this origin
// as storage events.
window.addEventListener('storage', async event => {
    if (event.key === 'kula_lang' && event.newValue && event.newValue !== i18n.currentLang) {
        await i18n.refreshAfterAuth();
    }
    if (event.key !== null && !['kula_lang', 'kula_theme', 'kula_ui_settings'].includes(event.key)) return;
    applyLooks();
    viewer.followLooks();
});

applyLooks();
initTopbar('.hub-header');
await i18n.init();
route();
loadConfig();
// Not reachable is not signed out: following tells the two apart, and retries.
if (await signedIn().catch(() => true)) start();
else requireLogin();
