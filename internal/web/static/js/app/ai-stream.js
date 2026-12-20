/* ============================================================
   ai-stream.js — the AI chat's request and Server-Sent Events,
   and bounding what showing the answer costs. Import-free, so
   the Node tests load it directly.
   ============================================================ */
'use strict';

/**
 * Longest answer, in UTF-16 code units, the AI panel keeps and shows: far
 * above an ordinary answer, reasoning included. Past it the answer is cut
 * and the stream closed. Painting an answer this long, dense with markdown,
 * takes up to ~150 ms on a desktop.
 */
export const AI_MAX_ANSWER = 32 * 1024;

/**
 * What the server keeps of a chat request (internal/web/ollama.go): the body
 * in bytes (ollamaMaxBody), the prior turns (ollamaMaxMessages), and the
 * characters of the prompt and each user turn (ollamaMaxPrompt), of each
 * assistant turn (ollamaMaxAnswer) and of the context (ollamaMaxContext).
 */
export const AI_REQUEST_LIMITS = Object.freeze({
    body: 32 * 1024,
    messages: 20,
    user: 2000,
    assistant: 8000,
    context: 16000,
});

/** clampChars keeps the first max characters (code points) of s. */
function clampChars(s, max) {
    if (typeof s !== 'string' || s.length <= max) return s; // code units ≥ code points
    let out = '';
    let n = 0;
    for (const ch of s) {
        if (n++ === max) break;
        out += ch;
    }
    return out;
}

/**
 * chatRequestBody encodes a /api/ollama/chat request holding no more than
 * the server keeps: each turn and the context clamped as the server clamps
 * them, and the oldest turns left out while the body is over the server's
 * cap, which refuses the whole request. history is the session's turns,
 * the question being asked last; it is sent as role and content only.
 */
export function chatRequestBody({ prompt, history, context, lang, model }, limits = AI_REQUEST_LIMITS) {
    const turns = history.slice(-limits.messages).map(({ role, content }) => ({
        role,
        content: clampChars(content, role === 'assistant' ? limits.assistant : limits.user),
    }));
    const encode = () => JSON.stringify({
        prompt: clampChars(prompt, limits.user),
        messages: turns,
        context: clampChars(context, limits.context),
        lang,
        model,
    });
    const encoder = new TextEncoder();
    let body = encode();
    while (turns.length > 1 && encoder.encode(body).length > limits.body) {
        turns.shift();
        body = encode();
    }
    return body;
}

/**
 * modelTurns returns what a session's transcript contributes to the next
 * request: each question that got an answer, then that answer. A question
 * whose answer failed, or was stopped or came back before any text, is left
 * out with its answer, so the turns alternate user, assistant.
 */
export function modelTurns(messages) {
    const turns = [];
    for (let i = 0; i < messages.length; i++) {
        const m = messages[i];
        if (m.role !== 'user') continue;
        const next = messages[i + 1];
        if (next?.role === 'assistant' && !next.error && next.content) {
            turns.push({ role: 'user', content: m.content }, { role: 'assistant', content: next.content });
            i++;
        }
    }
    return turns;
}

/**
 * chatErrorKey names the locale string for a failed chat: a network failure,
 * an error event in the stream, whose data is the kind of failure
 * (chatFailure in internal/web/ollama.go), or a refused request with its
 * HTTP status and the server's error code.
 */
export function chatErrorKey({ network = false, stream = false, status = 0, code = '' } = {}) {
    if (network) return 'ai_error_network';
    if (stream) {
        if (code === 'timeout') return 'ai_error_timeout';
        if (code === 'unreachable') return 'ai_error_backend';
        return 'ai_error_backend_failed';
    }
    switch (code) {
    case 'rate_limited': return 'ai_error_rate_limited';
    case 'busy': return 'ai_error_busy';
    case 'disabled': return 'ai_error_disabled';
    default:
    }
    if (status === 401 || status === 403) return 'ai_error_signed_out';
    if (status === 429) return 'ai_error_rate_limited';
    if (status === 502 || status === 503 || status === 504) return 'ai_error_backend';
    return 'ai_request_failed';
}

/**
 * parseToolCall reads a tool_call event's data, the JSON text of
 * { resource, from, to }. Anything else reads as a call with no detail.
 */
export function parseToolCall(data) {
    let call = null;
    try {
        call = typeof data === 'string' && data ? JSON.parse(data) : null;
    } catch {
        call = null;
    }
    const field = (v) => (typeof v === 'string' ? v.slice(0, 64) : '');
    return { resource: field(call?.resource), from: field(call?.from), to: field(call?.to) };
}

/**
 * appendAnswer adds a streamed chunk to the answer so far, keeping at most
 * max code units (a surrogate pair is never split). truncated reports that
 * something was left out.
 */
export function appendAnswer(answer, chunk, max = AI_MAX_ANSWER) {
    if (answer.length + chunk.length <= max) return { answer: answer + chunk, truncated: false };
    let room = Math.max(0, max - answer.length);
    const last = chunk.charCodeAt(room - 1);
    if (room > 0 && last >= 0xd800 && last <= 0xdbff) room--;
    return { answer: answer + chunk.slice(0, room), truncated: true };
}

/**
 * createFrameRenderer coalesces repaints: schedule() asks for render() on an
 * animation frame, once however many chunks arrive before it; flush()
 * renders now, dropping a pending frame; cancel() drops it without rendering.
 * After a render it waits restFactor times as long as that render took
 * before the next, so a long answer's repaints take at most a quarter of
 * the main thread. Re-rendering the whole answer on every chunk made a long
 * answer in small chunks cost minutes of main-thread time.
 */
export function createFrameRenderer(render, {
    requestFrame = callback => globalThis.requestAnimationFrame(callback),
    cancelFrame = handle => globalThis.cancelAnimationFrame(handle),
    now = () => globalThis.performance.now(),
    restFactor = 3,
} = {}) {
    let pending = null;
    let notBefore = -Infinity;
    const paint = () => {
        const start = now();
        render();
        const end = now();
        notBefore = end + (end - start) * restFactor;
    };
    const frame = () => {
        if (now() < notBefore) {
            pending = requestFrame(frame);
            return;
        }
        pending = null;
        paint();
    };
    const cancel = () => {
        if (pending === null) return;
        cancelFrame(pending);
        pending = null;
    };
    return {
        schedule() {
            if (pending === null) pending = requestFrame(frame);
        },
        flush() {
            cancel();
            paint();
        },
        cancel,
    };
}

/**
 * createSSEReader returns a parser for the /api/ollama/chat stream. push()
 * takes decoded text and returns the events it completed, each
 * { event, data }: event is 'message' unless an "event:" field names another,
 * and data is the JSON-decoded payload. The server encodes every payload as a
 * JSON string, so text holding a CR or LF cannot end a line early; an event
 * whose data is not JSON is skipped.
 */
export function createSSEReader() {
    let buffer = '';
    let event = '';
    let data = null;
    return {
        push(text) {
            const end = text.lastIndexOf('\n');
            if (end === -1) {
                buffer += text; // still inside one line: nothing to scan again
                return [];
            }
            const lines = (buffer + text.slice(0, end)).split('\n');
            buffer = text.slice(end + 1); // keep the incomplete last line
            const events = [];
            for (let line of lines) {
                if (line.endsWith('\r')) line = line.slice(0, -1);
                if (line === '') {
                    if (data !== null) {
                        try {
                            events.push({ event: event || 'message', data: JSON.parse(data) });
                        } catch {
                            // Not a payload the server writes.
                        }
                    }
                    event = '';
                    data = null;
                } else if (line.startsWith('event:')) {
                    event = line.slice(6).trim();
                } else if (line.startsWith('data:')) {
                    const value = line.slice(line.startsWith('data: ') ? 6 : 5);
                    data = data === null ? value : `${data}\n${value}`;
                }
            }
            return events;
        },
    };
}
