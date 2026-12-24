package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"kula/internal/web"
)

// proxiedRoute is a route of an instance's API that the hub passes on.
type proxiedRoute struct {
	method string // GET stands for HEAD too
	stream bool   // the answer is a stream of events, written as it comes
}

// proxied names what a dashboard may ask an instance for, by path below
// /i/<id>. The hub answers the rest itself: the login state, the translations,
// the live stream, which all dashboards share, and /api/config, in part.
var proxied = map[string]proxiedRoute{
	"/api/current":        {method: http.MethodGet},
	"/api/history":        {method: http.MethodGet},
	"/api/system-info":    {method: http.MethodGet},
	"/api/ollama/models":  {method: http.MethodGet},
	"/api/ollama/context": {method: http.MethodGet},
	"/api/ollama/chat":    {method: http.MethodPost, stream: true},
}

const (
	// maxChat bounds a question to the AI assistant, as Kula does.
	maxChat = 32 << 10

	// How long an answer may take in all: one of data, and one of the
	// assistant, whose model Kula stops itself after ollama.timeout.
	dataTimeout = time.Minute
	chatTimeout = time.Hour
)

// online returns the connection of the instance r names, or nil after it has
// answered. While an instance is not connected nothing is sent to it: the
// connection alone signs in, and knows when to wait.
func (h *Hub) online(w http.ResponseWriter, r *http.Request) *conn {
	c := h.conn(r.PathValue("id"))
	if c == nil {
		web.JSONError(w, "no such instance", http.StatusNotFound)
		return nil
	}
	if c.live() == nil {
		unavailable(w)
		return nil
	}
	return c
}

// unavailable answers for an instance that is away for now. The dashboard asks
// again.
func unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "2")
	web.JSONError(w, "the instance is not connected", http.StatusServiceUnavailable)
}

// proxy returns the handler of one proxied route. Nothing of the instance's
// answer goes on but its status, when it is one an API answers, and its body,
// as the type the route has: a header it sets could be a cookie or a policy of
// the hub's.
func (h *Hub) proxy(path string, route proxiedRoute) http.HandlerFunc {
	handler := func(w http.ResponseWriter, r *http.Request) {
		c := h.online(w, r)
		if c == nil {
			return
		}
		header := http.Header{}
		// Compressed already, an answer goes on as it is.
		if !route.stream && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			header.Set("Accept-Encoding", "gzip")
		}
		var body io.Reader
		if route.method == http.MethodPost {
			header.Set("Content-Type", "application/json")
			body = http.MaxBytesReader(w, r.Body, maxChat)
		}
		target := path
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		timeout := dataTimeout
		if route.stream {
			timeout = chatTimeout
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		resp, err := c.up.do(ctx, r.Method, target, body, header)
		if err != nil {
			if r.Context().Err() == nil {
				unavailable(w)
			}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		h.passOn(w, resp, route.stream)
	}
	if route.method == http.MethodGet {
		return web.ReadOnly(handler)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != route.method {
			web.MethodNotAllowed(w, route.method)
			return
		}
		handler(w, r)
	}
}

func (h *Hub) passOn(w http.ResponseWriter, resp *http.Response, stream bool) {
	switch status := resp.StatusCode; {
	case status == http.StatusUnauthorized:
		// The session at the instance ended. Its live stream ends for the
		// same reason, and the connection signs in again; a 401 would have
		// the dashboard ask for the hub's password.
		unavailable(w)
		return
	case status < 200 || (status >= 300 && status < 400):
		web.JSONError(w, "the instance does not answer as Kula does", http.StatusBadGateway)
		return
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	if stream && resp.StatusCode == http.StatusOK {
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		header.Set("X-Accel-Buffering", "no")
	}
	header.Set("X-Content-Type-Options", "nosniff")
	if after := resp.Header.Get("Retry-After"); after != "" {
		header.Set("Retry-After", after)
	}
	switch resp.Header.Get("Content-Encoding") {
	case "":
	case "gzip":
		header.Set("Content-Encoding", "gzip")
	default:
		web.JSONError(w, "the instance does not answer as Kula does", http.StatusBadGateway)
		return
	}
	w.WriteHeader(resp.StatusCode)
	if !stream {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	// An answer of the assistant lasts as long as the model writes.
	control := http.NewResponseController(w)
	_ = control.SetWriteDeadline(time.Time{})
	buf := make([]byte, 16<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			// An event stream or JSON, with nosniff (not text/html); the XSS rule doesn't apply.
			// nosemgrep: no-direct-write-to-responsewriter
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			_ = control.Flush()
		}
		if err != nil {
			return
		}
	}
}

// handleInstanceConfig answers an instance's /api/config, with the looks of
// the hub: moving between dashboards must not change the theme or language.
func (h *Hub) handleInstanceConfig(w http.ResponseWriter, r *http.Request) {
	c := h.online(w, r)
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), answerTimeout)
	defer cancel()
	var settings map[string]json.RawMessage
	if _, err := c.up.call(ctx, http.MethodGet, "/api/config", nil, &settings); err != nil {
		var p *problem
		if errors.As(err, &p) && p.State == stateNotKula {
			web.JSONError(w, "the instance does not answer as Kula does", http.StatusBadGateway)
			return
		}
		unavailable(w)
		return
	}
	merged := make(map[string]any, len(settings))
	for key, value := range settings {
		merged[key] = value
	}
	maps.Copy(merged, h.looks())
	web.WriteJSON(w, merged)
}

// handleInstanceStream connects a dashboard to the live stream of its
// instance. When that ends, so does the dashboard's, which then connects
// again and asks for the samples in between.
func (h *Hub) handleInstanceStream(w http.ResponseWriter, r *http.Request) {
	c := h.conn(r.PathValue("id"))
	if c == nil {
		web.JSONError(w, "no such instance", http.StatusNotFound)
		return
	}
	stream := c.live()
	if stream == nil {
		unavailable(w)
		return
	}
	h.server.ServeStream(w, r, stream)
}
