/* ============================================================
   topbar.js — Keeps the bar at the top of the window only while
   there is room for it. Import-free: the hub uses it too.
   ============================================================ */
'use strict';

// Measured rather than a media query: the bar also grows with the text size,
// the language, wrapping and Rearrange mode, up to several windows high.
const MAX_WINDOW_SHARE = 1 / 3;

let bar = null;

/** Let the bar scroll away with the page (`topbar-too-tall`) when it is too tall to stay. */
export function fitTopbar() {
    if (!bar) return;
    const root = document.documentElement;
    const height = bar.offsetHeight;
    // clientHeight, not innerHeight, which changes as the address bar of a phone hides.
    root.classList.toggle('topbar-too-tall', height > root.clientHeight * MAX_WINDOW_SHARE);
    root.style.setProperty('--topbar-height', `${height}px`);
}

export function initTopbar(selector) {
    bar = document.querySelector(selector);
    if (!bar) return;
    new ResizeObserver(fitTopbar).observe(bar);
    window.addEventListener('resize', fitTopbar);
    fitTopbar();
}
