package api

import (
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// events streams the session's events as SSE: everything after Last-Event-ID
// from the log, then new events as notifications arrive. Each event is read
// from the log by seq, so a resumed stream has no gaps and no duplicates.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	var after int64
	if h := r.Header.Get("Last-Event-ID"); h != "" {
		n, err := strconv.ParseInt(h, 10, 64)
		if err != nil || n < 0 {
			fail(w, 400, "invalid_request_error", "Last-Event-ID must be a non-negative integer")
			return
		}
		after = n
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, "api_error", "streaming unsupported")
		return
	}
	ctx := r.Context()
	notes, err := s.Log.Subscribe(ctx) // before the replay, so nothing slips between
	if err != nil {
		s.internal(w, "subscribe", err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	send := func() bool {
		evs, err := s.Log.Events(ctx, sess.ID, after)
		if err != nil {
			return false
		}
		for _, e := range evs {
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Type, e.Payload); err != nil {
				return false
			}
			after = e.Seq
		}
		flusher.Flush()
		return true
	}
	if !send() {
		return
	}
	ping := s.Ping
	if ping == 0 {
		ping = 15 * time.Second
	}
	tick := time.NewTicker(ping)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case n, ok := <-notes:
			if !ok {
				return
			}
			if n.SessionID == sess.ID && n.Seq > after && !send() {
				return
			}
		case <-tick.C:
			if !send() { // also catches up if a notification was dropped
				return
			}
			if _, err := fmt.Fprint(w, "event: ping\ndata: {}\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
