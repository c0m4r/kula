/* ============================================================
   editor.js — The dialog that adds an instance, changes one and
   removes it. The hub connects before it saves, so the dialog can
   say what is wrong while it is still open.
   ============================================================ */
'use strict';
import { i18n } from '../js/app/i18n.js';
import { byId, h, setText, show } from './dom.js';
import { nameOf, stateText } from './overview.js';
import { call, Refusal } from './server.js';

// The mistakes that have a text of their own; the hub names the others.
const MISTAKES = { bad_url: 'hub_error_url', password_again: 'hub_password_again' };

const LOOPBACK = /^(localhost|127(\.\d+){3}|\[::1\])$/i;

export class Editor {
    constructor() {
        this.dialog = byId('editor');
        this.instance = null;
        this.instances = [];
        this.fingerprint = '';
        this.presented = '';
        this.location = '';
        this.removing = false;

        byId('editor-form').addEventListener('submit', event => {
            event.preventDefault();
            this.save(false);
        });
        byId('editor-cancel').addEventListener('click', () => this.dialog.close());
        byId('editor-force').addEventListener('click', () => this.save(true));
        byId('editor-trust').addEventListener('click', () => {
            this.fingerprint = this.presented;
            this.showPinned();
            this.save(false);
        });
        byId('editor-follow').addEventListener('click', () => {
            byId('editor-url').value = this.location;
            this.warnClear();
            this.save(false);
        });
        byId('editor-forget').addEventListener('click', () => {
            this.fingerprint = '';
            this.showPinned();
        });
        byId('editor-remove').addEventListener('click', () => this.remove());
        for (const id of ['editor-url', 'editor-user']) byId(id).addEventListener('input', () => this.warnClear());
    }

    /** Open the dialog for an instance, or for a new one. */
    open(instance, instances) {
        this.instance = instance;
        this.fingerprint = instance?.fingerprint || '';
        this.removing = false;
        setText(byId('editor-title'), i18n.t(instance ? 'hub_edit' : 'hub_add'));
        byId('editor-url').value = instance?.url || '';
        byId('editor-name').value = instance?.name || '';
        byId('editor-group').value = instance?.group || '';
        byId('editor-user').value = instance?.username || '';
        byId('editor-pass').value = '';
        byId('editor-pass').placeholder = instance?.has_password ? i18n.t('hub_password_kept') : '';
        const groups = [...new Set(instances.map(i => i.group).filter(Boolean))].sort();
        byId('editor-groups').replaceChildren(...groups.map(group => h('option', { value: group })));
        show(byId('editor-remove'), Boolean(instance));
        setText(byId('editor-remove'), i18n.t('hub_remove'));
        this.showPinned();
        this.warnClear();
        this.explain(null);
        // What a user opens the dialog for, when the card says it.
        if (instance?.problem && instance.state !== 'unreachable') this.explain(instance.problem);
        this.dialog.showModal();
        byId(instance?.state === 'signin' ? 'editor-user' : 'editor-url').focus();
    }

    showPinned() {
        show(byId('editor-pinned'), Boolean(this.fingerprint));
        setText(byId('editor-pinned-print'), this.fingerprint);
    }

    /** Warn of a password that would cross a network in the clear. */
    warnClear() {
        let clear = false;
        const url = byId('editor-url').value.trim();
        try {
            const parsed = new URL(url.includes('://') ? url : `http://${url}`);
            clear = parsed.protocol === 'http:' && !LOOPBACK.test(parsed.hostname);
        } catch (_error) {
            // Not a URL yet.
        }
        show(byId('editor-clear'), clear && byId('editor-user').value !== '');
    }

    /** Show what is wrong, with what can be done about it; nothing for null. */
    explain(problem, text = '') {
        show(byId('editor-problem'), Boolean(problem || text));
        const untrusted = problem?.state === 'untrusted';
        this.presented = problem?.presented || '';
        this.location = problem?.location || '';
        const replaced = untrusted && this.fingerprint !== '';
        setText(byId('editor-problem-title'), problem ? stateText(problem.state) : text);
        setText(byId('editor-problem-detail'), !problem ? '' : !untrusted ? problem.detail || '' :
            `${i18n.t(replaced ? 'hub_cert_changed' : 'hub_cert_compare')} ${i18n.t('hub_cert_check')}`);
        setText(byId('editor-problem-print'), this.presented);
        show(byId('editor-problem-print'), this.presented !== '');
        show(byId('editor-trust'), untrusted && this.presented !== '');
        show(byId('editor-follow'), this.location !== '');
        setText(byId('editor-follow'), i18n.format('hub_use_url', { url: this.location }));
        show(byId('editor-force'), Boolean(problem));
    }

    busy(busy) {
        for (const button of this.dialog.querySelectorAll('button')) button.disabled = busy;
        setText(byId('editor-save'), i18n.t(busy ? 'hub_state_connecting' : 'hub_save'));
    }

    async save(force) {
        const username = byId('editor-user').value.trim();
        const password = byId('editor-pass').value;
        // null has the hub go on with the password it keeps.
        const kept = Boolean(this.instance?.has_password) && username !== '' && password === '';
        const body = {
            url: byId('editor-url').value,
            name: byId('editor-name').value,
            group: byId('editor-group').value,
            username,
            password: kept ? null : password,
            fingerprint: this.fingerprint,
            force,
        };
        this.explain(null);
        this.busy(true);
        try {
            if (this.instance) await call('PUT', `/api/hub/instances/${this.instance.id}`, body);
            else await call('POST', '/api/hub/instances', body);
            byId('editor-pass').value = '';
            this.dialog.close();
        } catch (error) {
            this.fail(error);
        } finally {
            this.busy(false);
        }
    }

    fail(error) {
        if (error instanceof Refusal && error.status === 401) {
            this.dialog.close(); // the login form is in front now
            return;
        }
        if (!(error instanceof Refusal)) {
            this.explain(null, i18n.t('hub_lost'));
        } else if (error.problem) {
            this.explain(error.problem);
        } else {
            this.explain(null, MISTAKES[error.code] ? i18n.t(MISTAKES[error.code]) : error.message);
        }
        if (error.code === 'password_again') byId('editor-pass').focus();
        else if (error.code === 'bad_url') byId('editor-url').focus();
        byId('editor-problem').scrollIntoView({ block: 'nearest' });
    }

    /** Remove the instance at the second press, which names it. */
    async remove() {
        if (!this.removing) {
            this.removing = true;
            setText(byId('editor-remove'), i18n.format('hub_remove_confirm', { name: nameOf(this.instance) }));
            return;
        }
        this.busy(true);
        try {
            await call('DELETE', `/api/hub/instances/${this.instance.id}`);
            this.dialog.close();
        } catch (error) {
            this.fail(error);
        } finally {
            this.busy(false);
        }
    }
}
