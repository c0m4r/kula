/* ============================================================
   looks.js — Theme and accessibility settings. They are those of
   the dashboards, which share this page's storage, so a change made
   in either shows in both.
   ============================================================ */
'use strict';
import { readPref, readJsonPref, writePref } from '../js/app/prefs.js';

let serverTheme = document.body.dataset.defaultTheme || 'auto';
const prefersLight = matchMedia('(prefers-color-scheme: light)');
const prefersContrast = matchMedia('(prefers-contrast: more)');

function isLight() {
    const theme = readPref('kula_theme') || serverTheme;
    return theme === 'auto' ? prefersLight.matches : theme === 'light';
}

// The classes settings.js gives a dashboard for these.
const CLASSES = {
    high_contrast: 'a11y-contrast',
    reduce_motion: 'a11y-reduce-motion',
    focus_outline: 'a11y-focus-outline',
};
const BASE_FONT_PX = 14; // html { font-size } in style.css

export function applyLooks() {
    document.body.classList.toggle('light-mode', isLight());
    // High contrast is on when the browser asks for it and the visitor has not chosen.
    const settings = { high_contrast: prefersContrast.matches, ...readJsonPref('kula_ui_settings', {}) };
    for (const [key, name] of Object.entries(CLASSES)) {
        document.documentElement.classList.toggle(name, settings[key] === true);
    }
    const size = Math.min(300, Math.max(50, Number(settings.text_size) || 100));
    document.documentElement.style.fontSize = size === 100 ? '' : `${BASE_FONT_PX * size / 100}px`;
}

export function toggleTheme() {
    writePref('kula_theme', isLight() ? 'dark' : 'light');
    applyLooks();
}

prefersLight.addEventListener('change', applyLooks);
prefersContrast.addEventListener('change', applyLooks);
