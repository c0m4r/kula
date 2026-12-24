/* ============================================================
   dom.js — Building and updating elements. Everything an instance
   says of itself is set as text, never as markup.
   ============================================================ */
'use strict';

/** An element with properties, "on…" listeners, attributes and children. */
export function h(tag, props = {}, ...children) {
    const el = document.createElement(tag);
    for (const [name, value] of Object.entries(props)) {
        if (name.startsWith('on')) el.addEventListener(name.slice(2), value);
        else if (name in el) el[name] = value;
        else el.setAttribute(name, value);
    }
    el.append(...children);
    return el;
}

/** Set an element's text, and leave the page alone when it has it already. */
export function setText(el, text) {
    if (el.textContent !== text) el.textContent = text;
}

/** Set an attribute, or remove it for null, under the same rule. */
export function setAttr(el, name, value) {
    if (value === null) el.removeAttribute(name);
    else if (el.getAttribute(name) !== String(value)) el.setAttribute(name, value);
}

export function show(el, visible) {
    if (el) el.classList.toggle('hidden', !visible);
}

export const byId = id => document.getElementById(id);
