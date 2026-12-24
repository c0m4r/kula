/* ============================================================
   prefs.js — Dashboard preferences in browser storage.
   localStorage can be missing or throw on every access (blocked site data,
   some private modes, sandboxed frames) or refuse a write (a full quota).
   Preferences then last for this page only instead of stopping the
   dashboard. Every module reads and writes preferences through here.
   ============================================================ */
'use strict';

// Values whose write failed, so this page still sees what it last stored.
const unsaved = new Map();

// kula-hub shows the dashboards of many hosts under one origin, and so in one
// storage, and names the host in window.KULA_PREF_SCOPE. What a preference
// says of one host's devices is kept apart by it: the selected interfaces and
// disks, the split charts and the graph bounds. The rest (theme, language,
// layout, card order) is the visitor's everywhere.
const SCOPE = (typeof window !== 'undefined' && window.KULA_PREF_SCOPE) || '';
const PER_HOST = /^kula_(?:sel_|split_|graphs_max$)/;

function storageKey(key) {
    return SCOPE && PER_HOST.test(key) ? `${key}@${SCOPE}` : key;
}

/** The stored string for key, or null when there is none or storage is blocked. */
export function readPref(key) {
    if (unsaved.has(key)) return unsaved.get(key);
    try {
        return localStorage.getItem(storageKey(key));
    } catch (_error) {
        return null;
    }
}

/** The stored JSON value for key, or fallback when it is missing or not JSON. */
export function readJsonPref(key, fallback) {
    const text = readPref(key);
    if (text === null || text === '') return fallback;
    try {
        return JSON.parse(text);
    } catch (_error) {
        return fallback;
    }
}

export function writePref(key, value) {
    const text = String(value);
    try {
        localStorage.setItem(storageKey(key), text);
        unsaved.delete(key);
    } catch (_error) {
        unsaved.set(key, text);
    }
}

export function writeJsonPref(key, value) {
    writePref(key, JSON.stringify(value));
}

export function removePref(key) {
    unsaved.delete(key);
    try {
        localStorage.removeItem(storageKey(key));
    } catch (_error) { /* storage blocked: nothing was stored */ }
}
