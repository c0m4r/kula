/* ============================================================
   trend.js — The line of a card: one percentage over the last hour,
   a value per minute. The scale is always 0 to 100, so that cards
   compare with each other.
   ============================================================ */
'use strict';
import { i18n } from '../js/app/i18n.js';
import { h, setAttr, setText } from './dom.js';

const SVG = 'http://www.w3.org/2000/svg';
const HEIGHT = 40;
const MINUTE_MS = 60000;

function svg(tag, attributes) {
    const el = document.createElementNS(SVG, tag);
    for (const [name, value] of Object.entries(attributes)) el.setAttribute(name, value);
    return el;
}

const y = value => (HEIGHT - 1 - (value / 100) * (HEIGHT - 2)).toFixed(1);

/** The runs of minutes with a reading, as [index, value] pairs. */
function runs(values) {
    const out = [];
    let run = null;
    values.forEach((value, i) => {
        if (value < 0) {
            run = null;
            return;
        }
        if (!run) out.push(run = []);
        run.push([i, value]);
    });
    return out;
}

export class Trend {
    constructor() {
        this.values = [];
        this.end = 0;
        this.area = svg('path', { class: 'hub-trend-area' });
        this.line = svg('path', { class: 'hub-trend-line' });
        this.cursor = svg('line', { class: 'hub-trend-cursor', y1: 0, y2: HEIGHT });
        this.plot = svg('svg', { class: 'hub-trend-plot', preserveAspectRatio: 'none', role: 'img' });
        this.plot.append(this.area, this.line, this.cursor);
        this.label = h('span');
        this.reading = h('span', { className: 'hub-value' });
        this.el = h('figure', { className: 'hub-trend' },
            h('figcaption', {}, this.label, this.reading), this.plot);
        this.hovered = -1;
        this.plot.addEventListener('pointermove', event => {
            const box = this.plot.getBoundingClientRect();
            const at = Math.round((event.clientX - box.left) / box.width * (this.values.length - 1));
            this.hovered = Math.max(0, Math.min(this.values.length - 1, at));
            this.read();
        });
        this.plot.addEventListener('pointerleave', () => {
            this.hovered = -1;
            this.read();
        });
    }

    /** Show values, one per minute up to end (a time in ms). */
    update(values, end) {
        this.end = end;
        const label = `${i18n.t('cpu')} · ${i18n.t('last_1_h')}`;
        setText(this.label, label);
        if (values.join() !== this.values.join()) {
            this.values = values;
            const drawn = runs(values);
            const line = run => `M${run.map(([i, v]) => `${i} ${y(v)}`).join('L')}${run.length === 1 ? 'h0' : ''}`;
            setAttr(this.plot, 'viewBox', `0 0 ${values.length - 1} ${HEIGHT}`);
            setAttr(this.line, 'd', drawn.map(line).join(''));
            setAttr(this.area, 'd', drawn.map(run =>
                `${line(run)}L${run.at(-1)[0]} ${HEIGHT}L${run[0][0]} ${HEIGHT}Z`).join(''));
            const known = values.filter(value => value >= 0);
            setAttr(this.plot, 'aria-label', known.length === 0 ? label :
                `${label}: ${i18n.t('min')} ${Math.min(...known)}%, ${i18n.t('max')} ${Math.max(...known)}%`);
        }
        this.read();
    }

    /** The minute under the pointer, or else the highest of the hour. */
    read() {
        const hovering = this.hovered >= 0;
        this.cursor.classList.toggle('hidden', !hovering);
        if (!hovering) {
            const highest = Math.max(...this.values);
            setText(this.reading, highest < 0 ? '' : `${i18n.t('max')} ${highest}%`);
            return;
        }
        setAttr(this.cursor, 'x1', this.hovered);
        setAttr(this.cursor, 'x2', this.hovered);
        const minute = new Date(this.end - (this.values.length - 1 - this.hovered) * MINUTE_MS)
            .toLocaleTimeString(i18n.currentLang, { hour: '2-digit', minute: '2-digit' });
        const value = this.values[this.hovered];
        setText(this.reading, `${minute} · ${value < 0 ? i18n.t('not_available') : `${value}%`}`);
    }
}
