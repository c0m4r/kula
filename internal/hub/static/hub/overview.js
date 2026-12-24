/* ============================================================
   overview.js — A card for every instance, in groups.
   ============================================================ */
'use strict';
import { i18n } from '../js/app/i18n.js';
import { formatBytesShort, formatMbps } from '../js/app/format.js';
import { readPref, writePref } from '../js/app/prefs.js';
import { byId, h, setAttr, setText, show } from './dom.js';
import { call } from './server.js';
import { Trend } from './trend.js';

export const nameOf = instance => instance.name || instance.hostname || instance.url.replace(/^https?:\/\//, '');
export const isOnline = instance => instance.state === 'online';

/** What is wrong with an instance, or that it is still connecting. */
export function stateText(state) {
    if (state === 'online') return i18n.t('si_online');
    return i18n.t(`hub_state_${state}`);
}

// Above these a meter says so, in color and in words. Kula's own alerts begin
// at the second.
const WARNING_PCT = 80;
const CRITICAL_PCT = 95;

class Meter {
    constructor(label, warning) {
        this.labelKey = label;
        this.warningKey = warning;
        this.label = h('span', { className: 'hub-meter-label' });
        this.fill = h('span', { className: 'hub-meter-fill' });
        this.track = h('span', { className: 'hub-meter-track', role: 'meter', 'aria-valuemin': 0, 'aria-valuemax': 100 }, this.fill);
        this.icon = h('span', { className: 'hub-meter-icon', role: 'img' }, '▲');
        this.value = h('span', { className: 'hub-value' });
        this.el = h('div', { className: 'hub-meter' }, this.label, this.track,
            h('span', { className: 'hub-meter-value' }, this.icon, this.value));
    }

    update(pct, details) {
        const label = i18n.t(this.labelKey);
        const level = pct >= CRITICAL_PCT ? 'critical' : pct >= WARNING_PCT ? 'warning' : '';
        const warning = level ? i18n.t(this.warningKey) : '';
        setText(this.label, label);
        setText(this.value, `${pct.toFixed(pct < 10 ? 1 : 0)}%`);
        const width = `${Math.min(100, Math.max(0, pct))}%`;
        if (this.fill.style.width !== width) this.fill.style.width = width;
        setAttr(this.el, 'data-level', level || null);
        setAttr(this.el, 'title', [warning, details].filter(Boolean).join(' · '));
        setAttr(this.track, 'aria-label', label);
        setAttr(this.track, 'aria-valuenow', Math.round(pct));
        show(this.icon, Boolean(level));
        setAttr(this.icon, 'aria-label', warning);
    }
}

function uptime(seconds) {
    const minutes = Math.floor(seconds / 60);
    const days = Math.floor(minutes / 1440), hours = Math.floor(minutes / 60) % 24;
    if (days > 0) return `${days}d ${hours}h`;
    return hours > 0 ? `${hours}h ${minutes % 60}m` : `${minutes}m`;
}

class Card {
    constructor(actions) {
        this.dot = h('span', { className: 'status-dot', role: 'img' });
        this.link = h('a', { className: 'hub-card-link' });
        this.edit = h('button', { type: 'button', className: 'btn-icon', onclick: () => actions.edit(this.instance) }, '✎');
        this.about = h('p', { className: 'hub-card-about' });

        this.cpu = new Meter('cpu', 'alert_cpu_high');
        this.memory = new Meter('ram', 'alert_memory_high');
        this.disk = new Meter('hub_disk', 'hub_disk_high');
        this.trend = new Trend();
        this.facts = ['load_avg', 'download', 'upload', 'uptime'].map(key => ({ key, label: h('dt'), value: h('dd', { className: 'hub-value' }) }));
        this.metrics = h('div', { className: 'hub-card-metrics' },
            h('div', { className: 'hub-meters' }, this.cpu.el, this.memory.el, this.disk.el), this.trend.el,
            h('dl', { className: 'hub-facts' }, ...this.facts.map(f => h('div', {}, f.label, f.value))));

        this.problemTitle = h('strong');
        this.problemDetail = h('span', { className: 'hub-problem-detail' });
        this.problemSince = h('span', { className: 'hub-hint' });
        this.retry = h('button', { type: 'button', className: 'hub-button', onclick: () => this.tryAgain() });
        this.fix = h('button', { type: 'button', className: 'hub-button', onclick: () => actions.edit(this.instance) });
        this.problem = h('div', { className: 'hub-card-problem' },
            this.problemTitle, this.problemDetail, this.problemSince,
            h('div', { className: 'hub-problem-actions' }, this.retry, this.fix));

        this.el = h('article', { className: 'hub-card' },
            h('div', { className: 'hub-card-head' }, this.dot, h('h3', {}, this.link), this.edit),
            this.about, this.metrics, this.problem);
    }

    async tryAgain() {
        this.retry.disabled = true;
        try {
            await call('POST', `/api/hub/instances/${this.instance.id}/retry`);
        } catch (_error) {
            // The card goes on saying what is wrong.
        }
        setTimeout(() => { this.retry.disabled = false; }, 1000);
    }

    update(instance) {
        this.instance = instance;
        const online = isOnline(instance);
        const name = nameOf(instance);
        const s = instance.summary;

        setAttr(this.el, 'data-state', instance.state);
        setAttr(this.dot, 'class', `status-dot ${online ? 'connected' : instance.state === 'connecting' ? 'hub-dot-waiting' : 'disconnected'}`);
        setAttr(this.dot, 'aria-label', stateText(instance.state));
        setText(this.link, name);
        setAttr(this.link, 'href', `#/view/${instance.id}`);
        const edit = i18n.t('hub_edit');
        setAttr(this.edit, 'title', edit);
        setAttr(this.edit, 'aria-label', `${edit}: ${name}`);
        setText(this.about, [
            instance.hostname !== name && instance.hostname,
            instance.os,
            instance.version && `v${instance.version}`,
        ].filter(Boolean).join(' · ') || instance.url);
        setAttr(this.about, 'title', instance.url);

        const measured = online && Boolean(s);
        show(this.metrics, measured);
        show(this.problem, !measured);
        if (measured) {
            this.cpu.update(s.cpu, `${s.cores} ${i18n.t('cores')}${s.temp ? ` · ${s.temp.toFixed(0)} °C` : ''}`);
            this.memory.update(s.mem, `${formatBytesShort(s.mem_used)} / ${formatBytesShort(s.mem_total)}` +
                (s.has_swap ? ` · ${i18n.t('swap')} ${s.swap.toFixed(0)}%` : ''));
            show(this.disk.el, Boolean(s.mount));
            if (s.mount) this.disk.update(s.disk, i18n.format('hub_disk_fullest', { mount: s.mount }));
            this.trend.update(instance.trend || [], Date.parse(s.ts));
            const values = [s.load.toFixed(2), formatMbps(s.rx), formatMbps(s.tx), uptime(s.uptime)];
            this.facts.forEach((fact, i) => {
                setText(fact.label, i18n.t(fact.key));
                setText(fact.value, values[i]);
            });
            return;
        }
        const connecting = online || instance.state === 'connecting';
        setText(this.problemTitle, connecting ? i18n.t('hub_state_connecting') : stateText(instance.state));
        setText(this.problemDetail, instance.problem?.detail || '');
        show(this.problemSince, !connecting);
        setText(this.problemSince, i18n.format('hub_since', {
            time: new Date(instance.since).toLocaleString(i18n.currentLang, { dateStyle: 'medium', timeStyle: 'short' }),
        }));
        show(this.retry, !connecting);
        show(this.fix, !connecting);
        setText(this.retry, i18n.t('ai_retry'));
        setText(this.fix, edit);
    }
}

// The order of the cards. Those with something wrong have no metrics, and come
// last where a metric decides.
const metric = read => (a, b) => (isOnline(b) && b.summary ? read(b.summary) : -1) - (isOnline(a) && a.summary ? read(a.summary) : -1);
const ORDERS = {
    name: () => 0,
    state: (a, b) => isOnline(a) - isOnline(b),
    cpu: metric(s => s.cpu),
    mem: metric(s => s.mem),
    disk: metric(s => s.disk),
};
// How long the cards keep their places while the metric they are sorted by
// changes: a card must not leave from under the pointer.
const SORT_MS = 10000;

export class Overview {
    constructor(actions) {
        this.actions = actions;
        this.cards = new Map();
        this.groups = new Map();
        this.instances = null; // until the hub has sent them
        this.order = [];
        this.sortedAt = 0;
        this.sort = byId('hub-sort');
        this.search = byId('hub-search');
        const stored = readPref('kula_hub_sort');
        if (Object.hasOwn(ORDERS, stored || '')) this.sort.value = stored;
        this.sort.addEventListener('change', () => {
            writePref('kula_hub_sort', this.sort.value);
            this.sortedAt = 0;
            this.render();
        });
        this.search.addEventListener('input', () => {
            this.sortedAt = 0;
            this.render();
        });
    }

    update(instances) {
        this.instances = instances;
        this.render();
    }

    matches(instance, words) {
        const text = [instance.name, instance.hostname, instance.group, instance.url, instance.os, stateText(instance.state)]
            .join('\n').toLowerCase();
        return words.every(word => text.includes(word));
    }

    /** The ids to show, in order. */
    arrange() {
        const words = this.search.value.toLowerCase().split(/\s+/).filter(Boolean);
        const shown = this.instances.filter(instance => this.matches(instance, words));
        const now = Date.now();
        const settled = this.sort.value !== 'name' && this.sort.value !== 'state' && now - this.sortedAt < SORT_MS;
        if (settled && shown.length === this.order.length && shown.every(i => this.order.includes(i.id))) return this.order;
        this.sortedAt = now;
        const collator = new Intl.Collator(i18n.currentLang, { numeric: true, sensitivity: 'base' });
        const byOrder = ORDERS[this.sort.value] || ORDERS.name;
        this.order = shown.sort((a, b) => byOrder(a, b) || collator.compare(nameOf(a), nameOf(b))).map(i => i.id);
        return this.order;
    }

    render() {
        if (!this.instances) return;
        const known = new Map(this.instances.map(instance => [instance.id, instance]));
        const order = this.arrange();
        show(byId('hub-empty'), known.size === 0);
        show(byId('hub-nothing'), known.size > 0 && order.length === 0);
        show(byId('hub-count'), known.size > 0);
        setText(byId('hub-count'), i18n.format('hub_count', { online: this.instances.filter(isOnline).length, total: known.size }));

        for (const [id, card] of this.cards) {
            if (!known.has(id)) {
                card.el.remove();
                this.cards.delete(id);
            }
        }

        // The groups by name, and the instances without one after them; sorted
        // by anything else, in the order of their first instances.
        const members = new Map();
        for (const id of order) {
            const group = known.get(id).group;
            if (!members.has(group)) members.set(group, []);
            members.get(group).push(id);
        }
        const names = [...members.keys()];
        if (this.sort.value === 'name') {
            names.sort((a, b) => !a - !b || a.localeCompare(b, i18n.currentLang, { numeric: true }));
        }
        for (const [name, group] of this.groups) {
            if (!members.has(name)) {
                group.el.remove();
                this.groups.delete(name);
            }
        }
        names.forEach((name, position) => {
            let group = this.groups.get(name);
            if (!group) {
                group = { title: h('h2', { className: 'hub-group-title' }), grid: h('div', { className: 'hub-grid' }) };
                group.el = h('section', {}, group.title, group.grid);
                this.groups.set(name, group);
            }
            show(group.title, name !== '' || names.length > 1);
            setText(group.title, name || i18n.t('hub_ungrouped'));
            const list = byId('hub-groups');
            if (list.children[position] !== group.el) list.insertBefore(group.el, list.children[position] || null);

            const cards = members.get(name).map(id => {
                if (!this.cards.has(id)) this.cards.set(id, new Card(this.actions));
                const card = this.cards.get(id);
                card.update(known.get(id));
                return card.el;
            });
            if (cards.length !== group.grid.children.length || cards.some((el, i) => group.grid.children[i] !== el)) {
                const focused = document.activeElement;
                group.grid.replaceChildren(...cards);
                if (group.grid.contains(focused)) focused.focus({ preventScroll: true });
            }
        });
    }
}
