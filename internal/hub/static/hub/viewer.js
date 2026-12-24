/* ============================================================
   viewer.js — The dashboards of one to four instances, side by
   side. Each is a page of its own in a frame: the hub's copy of
   Kula's dashboard, with that instance's data.
   ============================================================ */
'use strict';
import { apiUrl } from '../js/app/api.js';
import { i18n } from '../js/app/i18n.js';
import { h, setAttr, setText, show } from './dom.js';
import { isOnline, nameOf, stateText } from './overview.js';

export const MAX_PANES = 4;

class Pane {
    constructor(viewer) {
        this.viewer = viewer;
        this.id = '';
        this.frame = null;
        this.online = false;
        this.back = h('a', { className: 'hub-button hub-back', href: '#/' }, h('span', { 'aria-hidden': 'true' }, '←'), h('span'));
        this.dot = h('span', { className: 'status-dot', role: 'img' });
        this.choice = h('select', { className: 'hub-select', onchange: () => viewer.replace(this, this.choice.value) });
        this.beside = h('button', { type: 'button', className: 'btn-icon', onclick: () => viewer.add() }, '◫');
        this.tab = h('a', { className: 'btn-icon hub-tab', target: '_blank', rel: 'noopener' }, '↗');
        this.remove = h('button', { type: 'button', className: 'btn-icon', onclick: () => viewer.close(this) }, '✕');
        this.notice = h('p', { className: 'hub-pane-notice', role: 'status' });
        this.body = h('div', { className: 'hub-pane-body' }, this.notice);
        this.el = h('section', { className: 'hub-pane' },
            h('div', { className: 'hub-pane-bar' }, this.back, this.dot, this.choice, h('span', { className: 'hub-spacer' }),
                this.beside, this.tab, this.remove),
            this.body);
    }

    /** Whether the frame shows the dashboard, not a page it was sent to. */
    loaded() {
        try {
            return this.frame.contentWindow.KULA_PREF_SCOPE === this.id;
        } catch (_error) {
            return false; // an error page of the browser
        }
    }

    drop() {
        this.frame?.remove();
        this.frame = null;
    }

    update(instance, position, count) {
        const id = this.id;
        const online = Boolean(instance) && isOnline(instance);
        const came = online && !this.online;
        this.online = online;
        // The hub sends a page away that asks for an instance while it is not
        // connected, so the frame waits, and is made anew if it came too early.
        if (this.frame && came && this.frame.dataset.ready && !this.loaded()) this.drop();
        if (online && !this.frame) {
            this.frame = h('iframe', { className: 'hub-frame', src: apiUrl(`/i/${id}/`), allow: 'fullscreen; clipboard-write' });
            this.frame.addEventListener('load', event => { event.target.dataset.ready = '1'; });
            this.body.append(this.frame);
        }

        const name = instance ? nameOf(instance) : id;
        if (this.frame) setAttr(this.frame, 'title', name);
        const state = instance ? stateText(instance.state) : '';
        setAttr(this.dot, 'class', `status-dot ${online ? 'connected' : 'disconnected'}`);
        setAttr(this.dot, 'aria-label', state);
        setAttr(this.dot, 'title', state);
        show(this.notice, !online);
        this.notice.classList.toggle('hub-pane-notice-over', Boolean(this.frame));
        setText(this.notice, !instance ? i18n.t('hub_gone') :
            [name, state, instance.problem?.detail].filter(Boolean).join(' · '));

        const titles = [[this.back, 'hub_overview'], [this.choice, 'hub_choose'], [this.beside, 'hub_beside'],
            [this.tab, 'hub_tab'], [this.remove, 'hub_close_pane']];
        for (const [el, key] of titles) {
            setAttr(el, 'title', i18n.t(key));
            setAttr(el, 'aria-label', i18n.t(key));
        }
        setText(this.back.lastChild, i18n.t('hub_overview'));
        setAttr(this.tab, 'href', apiUrl(`/i/${id}/`));
        show(this.back, position === 0);
        show(this.beside, position === count - 1 && count < MAX_PANES && this.viewer.unseen().length > 0);
        show(this.tab, online);
        show(this.remove, count > 1);
    }

    /** Fill the list of instances, unless it is as it was. */
    offer(instances, seen) {
        const signature = JSON.stringify([this.id, i18n.currentLang, instances.map(i => [i.id, nameOf(i), i.group, isOnline(i)]), seen]);
        if (signature === this.signature) return;
        this.signature = signature;
        const groups = new Map();
        for (const instance of instances) {
            const option = h('option', { value: instance.id }, nameOf(instance) + (isOnline(instance) ? '' : ` (${stateText(instance.state)})`));
            option.disabled = instance.id !== this.id && seen.includes(instance.id);
            if (!groups.has(instance.group)) groups.set(instance.group, []);
            groups.get(instance.group).push(option);
        }
        const names = [...groups.keys()].sort((a, b) => !a - !b || a.localeCompare(b));
        this.choice.replaceChildren(...names.flatMap(name =>
            name ? [h('optgroup', { label: name }, ...groups.get(name))] : groups.get(name)));
        this.choice.value = this.id;
    }
}

export class Viewer {
    /** navigate(ids) goes to the dashboards of ids. */
    constructor(el, navigate) {
        this.el = el;
        this.navigate = navigate;
        this.panes = [];
        this.instances = [];
    }

    get ids() {
        return this.panes.map(pane => pane.id);
    }

    unseen() {
        return this.instances.filter(instance => !this.ids.includes(instance.id));
    }

    add() {
        const free = this.unseen();
        const next = free.find(isOnline) || free[0];
        if (next) this.navigate([...this.ids, next.id]);
    }

    replace(pane, id) {
        this.navigate(this.panes.map(p => (p === pane ? id : p.id)));
    }

    /** Leave a pane out. The others keep their frames, and what they show. */
    close(pane) {
        this.panes = this.panes.filter(p => p !== pane);
        pane.el.remove();
        this.navigate(this.ids);
    }

    show(ids) {
        while (this.panes.length > ids.length) this.panes.pop().el.remove();
        while (this.panes.length < ids.length) {
            const pane = new Pane(this);
            this.panes.push(pane);
            this.el.append(pane.el);
        }
        this.panes.forEach((pane, i) => {
            if (pane.id === ids[i]) return;
            pane.drop();
            pane.id = ids[i];
            pane.online = false;
        });
        setAttr(this.el, 'data-count', ids.length);
        this.render();
    }

    update(instances) {
        const collator = new Intl.Collator(i18n.currentLang, { numeric: true, sensitivity: 'base' });
        this.instances = [...instances].sort((a, b) => collator.compare(nameOf(a), nameOf(b)));
        this.render();
    }

    render() {
        const known = new Map(this.instances.map(instance => [instance.id, instance]));
        this.panes.forEach((pane, i) => {
            pane.update(known.get(pane.id), i, this.panes.length);
            pane.offer(this.instances, this.ids);
        });
    }

    /** Load every dashboard anew, as after signing in again. */
    reload() {
        this.panes.forEach(pane => pane.drop());
        this.render();
    }

    /** Have dashboards that still show another theme or language follow. */
    followLooks() {
        for (const pane of this.panes) {
            if (!pane.frame?.dataset.ready || !pane.loaded()) continue;
            const page = pane.frame.contentDocument;
            if (page.documentElement.lang !== document.documentElement.lang ||
                page.body.classList.contains('light-mode') !== document.body.classList.contains('light-mode')) {
                pane.frame.contentWindow.location.reload();
            }
        }
    }
}
