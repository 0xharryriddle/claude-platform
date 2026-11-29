// Package backend is a stand-in for the Messages API behind the L7 gateway:
// it answers POST /v1/messages in the same shapes (JSON or SSE) with tunable
// latency, token pacing and error rate.
package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Server answers like the Messages API. The zero value works (no latency, no
// token delay, no errors); Name is sent back in x-backend.
type Server struct {
	Name string

	mu         sync.Mutex
	latency    time.Duration
	tokenDelay time.Duration
	errorRate  float64
	errStatus  int
}

// SetErrorStatus sets the status of injected failures (default 500); 429 is
// answered as rate_limit_error with retry-after: 1.
func (s *Server) SetErrorStatus(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errStatus = code
}

func (s *Server) errorStatus() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.errStatus == 0 {
		return http.StatusInternalServerError
	}
	return s.errStatus
}

// SetBehaviour sets the delay before the first byte, between tokens, and the
// fraction of requests answered 500.
func (s *Server) SetBehaviour(latency, tokenDelay time.Duration, errorRate float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latency, s.tokenDelay, s.errorRate = latency, tokenDelay, errorRate
}

func (s *Server) behaviour() (time.Duration, time.Duration, float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latency, s.tokenDelay, s.errorRate
}

// NewHTTPServer serves h over HTTP/1.1 and unencrypted HTTP/2 (h2c).
func NewHTTPServer(h http.Handler) *http.Server {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	return &http.Server{Handler: h, Protocols: &p, ReadHeaderTimeout: 10 * time.Second}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("x-backend", s.Name)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
		s.messages(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		writeJSON(w, 200, map[string]any{"data": []map[string]string{{"id": "fake-model", "type": "model"}}})
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && r.URL.Path == "/_admin":
		s.admin(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found_error", "unknown route")
	}
}

func (s *Server) admin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		LatencyMS    *int     `json:"latency_ms"`
		TokenDelayMS *int     `json:"token_delay_ms"`
		ErrorRate    *float64 `json:"error_rate"`
		ErrorStatus  *int     `json:"error_status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	lat, td, er := s.behaviour()
	if in.LatencyMS != nil {
		lat = time.Duration(*in.LatencyMS) * time.Millisecond
	}
	if in.TokenDelayMS != nil {
		td = time.Duration(*in.TokenDelayMS) * time.Millisecond
	}
	if in.ErrorRate != nil {
		er = *in.ErrorRate
	}
	s.SetBehaviour(lat, td, er)
	if in.ErrorStatus != nil {
		s.SetErrorStatus(*in.ErrorStatus)
	}
	w.WriteHeader(http.StatusNoContent)
}

type request struct {
	Model     string            `json:"model"`
	MaxTokens int               `json:"max_tokens"`
	Stream    bool              `json:"stream"`
	Messages  []json.RawMessage `json:"messages"`
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	latency, tokenDelay, errorRate := s.behaviour()
	if !sleep(r.Context(), latency) {
		return
	}
	if rand.Float64() < errorRate {
		if code := s.errorStatus(); code == http.StatusTooManyRequests {
			w.Header().Set("retry-after", "1")
			writeError(w, code, "rate_limit_error", "injected rate limit")
		} else {
			writeError(w, code, "api_error", "injected failure")
		}
		return
	}
	n := max(req.MaxTokens, 0)
	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "msg_fake", "type": "message", "role": "assistant", "model": req.Model,
			"content":     []map[string]string{{"type": "text", "text": strings.Repeat("word ", n)}},
			"stop_reason": "max_tokens",
			"usage":       map[string]int{"input_tokens": len(req.Messages), "output_tokens": n},
		})
		return
	}
	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	f, _ := w.(http.Flusher)
	send := func(event string, data map[string]any) {
		data["type"] = event
		b, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if f != nil {
			f.Flush()
		}
	}
	send("message_start", map[string]any{"message": map[string]any{
		"id": "msg_fake", "type": "message", "role": "assistant", "model": req.Model, "content": []any{},
		"stop_reason": nil, "usage": map[string]int{"input_tokens": len(req.Messages), "output_tokens": 0}}})
	send("content_block_start", map[string]any{"index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
	for i := range n {
		if i > 0 && !sleep(r.Context(), tokenDelay) {
			return
		}
		send("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "text_delta", "text": "word "}})
	}
	send("content_block_stop", map[string]any{"index": 0})
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "max_tokens"}, "usage": map[string]int{"output_tokens": n}})
	send("message_stop", map[string]any{})
}

// sleep waits d or until ctx ends; it reports whether the wait completed.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
}
