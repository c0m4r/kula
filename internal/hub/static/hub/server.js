/* ============================================================
   server.js — The hub's API and its live overview.
   ============================================================ */
'use strict';
import { apiUrl, wsUrl } from '../js/app/api.js';

let csrfToken = '';

/** An answer that is not a success, with what it says. */
export class Refusal extends Error {
    constructor(status, answer) {
        super(answer.error || `HTTP ${status}`);
        this.status = status;
        this.code = answer.code || '';
        this.problem = answer.problem || null;
    }
}

/** Send a request and return the JSON answer, or throw a Refusal. */
export async function call(method, path, body) {
    const headers = {};
    if (body !== undefined) headers['Content-Type'] = 'application/json';
    if (csrfToken) headers['X-CSRF-Token'] = csrfToken;
    const response = await fetch(apiUrl(path), { method, headers, body: JSON.stringify(body) });
    const answer = await response.json().catch(() => ({}));
    if (response.ok) return answer;
    if (response.status === 401 && path !== '/api/login') document.dispatchEvent(new Event('hub-signed-out'));
    throw new Refusal(response.status, answer);
}

/** Whether the visitor may see the hub: signed in, or no login is asked for. */
export async function signedIn() {
    const status = await call('GET', '/api/auth/status');
    csrfToken = status.csrf_token || '';
    return !status.auth_required || status.authenticated;
}

export async function signIn(username, password) {
    const answer = await call('POST', '/api/login', { username, password });
    csrfToken = answer.csrf_token || '';
}

const FIRST_WAIT_MS = 1000;
const LONGEST_WAIT_MS = 15000;

let socket = null;
let wait = FIRST_WAIT_MS;
let timer = 0;
let following = false;

/**
 * Follow the overview: onOverview gets the instances whenever they change,
 * and onConnection whether the hub is reachable. Until unfollow().
 */
export function follow(onOverview, onConnection) {
    unfollow();
    following = true;
    const connect = () => {
        const ws = new WebSocket(wsUrl('/ws'));
        socket = ws;
        ws.onmessage = event => {
            wait = FIRST_WAIT_MS;
            onConnection(true);
            onOverview(JSON.parse(event.data).instances);
        };
        ws.onclose = async () => {
            if (socket !== ws) return;
            // The hub closes the stream of a session that ended.
            let allowed = true;
            try {
                allowed = await signedIn();
            } catch (_error) {
                onConnection(false);
            }
            if (!following || socket !== ws) return;
            if (!allowed) {
                document.dispatchEvent(new Event('hub-signed-out'));
                return;
            }
            timer = setTimeout(connect, wait);
            wait = Math.min(wait * 2, LONGEST_WAIT_MS);
        };
    };
    connect();
}

export function unfollow() {
    following = false;
    clearTimeout(timer);
    const old = socket;
    socket = null;
    old?.close();
}
