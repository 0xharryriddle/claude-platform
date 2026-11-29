package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
)

const maxBody = 1 << 20

// copied are the upstream response headers the browser may see.
var copied = []string{"content-type", "request-id", "retry-after", "x-l7", "x-backend"}

func newHandler(targets []*target, ui fs.FS) http.Handler {
	byName := map[string]*target{}
	for _, t := range targets {
		byName[t.Name] = t
	}
	mux := http.NewServeMux()
	mux.Handle("GET /api/targets", serveTargets(targets))
	mux.HandleFunc("POST /api/messages", func(w http.ResponseWriter, r *http.Request) {
		proxy(w, r, byName[r.URL.Query().Get("target")])
	})
	mux.Handle("GET /", spa(ui))
	return mux
}

func proxy(w http.ResponseWriter, r *http.Request, t *target) {
	if t == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "unknown or missing target")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body over 1 MiB")
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	case !json.Valid(body):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request body is not JSON")
		return
	}
	ctx, tm := withTimings(r.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base.JoinPath("v1/messages").String(), bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", err.Error())
		return
	}
	id := "req_" + randHex(12)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("request-id", id)
	trace := "00-" + randHex(16) + "-" + randHex(8) + "-01"
	req.Header.Set("traceparent", trace)
	if t.key != "" {
		req.Header.Set("x-api-key", t.key)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream: "+err.Error())
		return
	}
	defer resp.Body.Close()
	h := w.Header()
	for _, k := range copied {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	h.Set("Server-Timing", tm.header())
	h.Set("traceparent", trace) // the trace this request started, for the inspector
	if h.Get("request-id") == "" {
		h.Set("request-id", id)
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(flushWriter{w}, resp.Body); err != nil && r.Context().Err() == nil {
		slog.Warn("stream copy", "request_id", id, "err", err)
	}
}

// flushWriter pushes every chunk to the client so SSE events are not held in a buffer.
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// spa serves the built UI, with index.html for unknown paths.
func spa(ui fs.FS) http.Handler {
	files := http.FileServerFS(ui)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index, err := fs.ReadFile(ui, "index.html")
		if err != nil {
			http.Error(w, "UI not built: run pnpm --dir web/ui build", http.StatusServiceUnavailable)
			return
		}
		name := r.URL.Path[1:]
		if name != "" {
			if st, err := fs.Stat(ui, name); err == nil && !st.IsDir() {
				files.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.Write(index)
	})
}

func writeError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
