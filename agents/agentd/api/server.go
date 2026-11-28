// Package api serves the agentd REST/SSE API (spec §4).
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"platform/agents/agentd/eventlog"
	"platform/agents/agentd/sandbox"
	"platform/agents/agentd/tools"
	"platform/agents/agentd/worker"
	"platform/agents/shared/session"
)

const maxBody = 256 << 10

var (
	uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

type Server struct {
	Log        eventlog.Log
	Sandbox    sandbox.Sandbox
	Verifier   Verifier
	VaultURL   string
	VaultToken string
	HTTP       *http.Client  // to vault; default http.DefaultClient
	Ping       time.Duration // SSE keep-alive; default 15 s
}

type orgKey struct{}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/sessions", s.createSession)
	mux.HandleFunc("GET /v1/sessions/{id}", s.getSession)
	mux.HandleFunc("POST /v1/sessions/{id}/messages", s.postMessage)
	mux.HandleFunc("GET /v1/sessions/{id}/events", s.events)
	mux.HandleFunc("POST /v1/sessions/{id}/cancel", s.cancel)
	mux.HandleFunc("PUT /v1/integrations/{name}", s.putIntegration)
	return s.auth(mux)
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := apiKey(r)
		if key == "" {
			fail(w, 401, "authentication_error", "missing API key (x-api-key or Authorization: Bearer)")
			return
		}
		org, err := s.Verifier.Verify(r.Context(), key)
		if errors.Is(err, ErrInvalidKey) {
			fail(w, 401, "authentication_error", "invalid API key")
			return
		}
		if err != nil {
			slog.Error("verify key", "err", err)
			fail(w, 503, "api_error", "authentication is unavailable")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), orgKey{}, org)))
	})
}

func fail(w http.ResponseWriter, status int, typ, msg string) {
	reply(w, status, map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": msg}})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v); err != nil {
		fail(w, 400, "invalid_request_error", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func validConfig(c session.Config) error {
	for _, t := range c.Tools {
		if len(tools.Definitions([]string{t})) == 0 {
			return fmt.Errorf("unknown tool %q", t)
		}
	}
	for _, i := range c.Integrations {
		if !nameRe.MatchString(i) {
			return fmt.Errorf("invalid integration name %q", i)
		}
	}
	for _, a := range c.Allow {
		m, rest, ok := strings.Cut(a, " ")
		if !ok || m == "" || rest == "" || strings.ContainsAny(rest, " \t\n") {
			return fmt.Errorf(`allow pattern %q: want "METHOD host/path"`, a)
		}
	}
	return nil
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var cfg session.Config
	if !decode(w, r, &cfg) {
		return
	}
	if err := validConfig(cfg); err != nil {
		fail(w, 400, "invalid_request_error", err.Error())
		return
	}
	sess := eventlog.Session{ID: newID(), OrgID: r.Context().Value(orgKey{}).(string), Config: cfg, Status: eventlog.StatusIdle}
	if err := s.Log.CreateSession(r.Context(), sess); err != nil {
		s.internal(w, "create session", err)
		return
	}
	reply(w, 201, map[string]string{"id": sess.ID, "status": sess.Status})
}

// session loads the caller's session; any other org's session is a 404.
func (s *Server) session(w http.ResponseWriter, r *http.Request) (eventlog.Session, bool) {
	id := r.PathValue("id")
	if uuidRe.MatchString(id) {
		sess, err := s.Log.Session(r.Context(), id)
		if err == nil && sess.OrgID == r.Context().Value(orgKey{}).(string) {
			return sess, true
		}
		if err != nil && !errors.Is(err, eventlog.ErrNotFound) {
			s.internal(w, "load session", err)
			return sess, false
		}
	}
	fail(w, 404, "not_found_error", "session not found")
	return eventlog.Session{}, false
}

func (s *Server) lastEvent(ctx context.Context, id string) (eventlog.Event, error) {
	evs, err := s.Log.Events(ctx, id, 0) // ponytail: reads the whole log; add a LastSeq query if sessions grow long
	if err != nil || len(evs) == 0 {
		return eventlog.Event{}, err
	}
	return evs[len(evs)-1], nil
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	last, err := s.lastEvent(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, "read events", err)
		return
	}
	reply(w, 200, map[string]any{"id": sess.ID, "status": sess.Status, "last_seq": last.Seq})
}

func (s *Server) postMessage(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	var body struct{ Content string }
	if !decode(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.Content) == "" {
		fail(w, 400, "invalid_request_error", "content must be a non-empty string")
		return
	}
	if sess.Status == eventlog.StatusFailed || sess.Status == eventlog.StatusCancelled {
		fail(w, 409, "invalid_request_error", "session is "+sess.Status+"; create a new session")
		return
	}
	last, err := s.lastEvent(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, "read events", err)
		return
	}
	busy := last.Seq > 0 && !eventlog.Finished(last.Type)
	if !busy {
		err = s.Log.Append(r.Context(), sess.ID, last.Seq+1, 0, eventlog.TypeUserMessage, map[string]string{"content": body.Content})
		busy = errors.Is(err, eventlog.ErrConflict)
	}
	if busy {
		fail(w, 409, "invalid_request_error", "a turn is already running in this session")
		return
	}
	if err != nil {
		s.internal(w, "append message", err)
		return
	}
	if err := s.Log.SetStatus(r.Context(), sess.ID, eventlog.StatusRunning); err != nil {
		slog.Warn("set status", "session", sess.ID, "err", err)
	}
	reply(w, 202, map[string]any{"id": sess.ID, "status": eventlog.StatusRunning, "seq": last.Seq + 1})
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	if err := worker.Cancel(r.Context(), s.Log, s.Sandbox, sess.ID); err != nil {
		s.internal(w, "cancel", err)
		return
	}
	sess, err := s.Log.Session(r.Context(), sess.ID)
	if err != nil {
		s.internal(w, "load session", err)
		return
	}
	reply(w, 200, map[string]string{"id": sess.ID, "status": sess.Status})
}

func (s *Server) putIntegration(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !nameRe.MatchString(name) {
		fail(w, 400, "invalid_request_error", "invalid integration name")
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Token == "" {
		fail(w, 400, "invalid_request_error", `body must be {"token": "..."}`)
		return
	}
	org := r.Context().Value(orgKey{}).(string)
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPut,
		s.VaultURL+"/secrets/"+url.PathEscape(org)+"/"+name, bytes.NewReader(payload))
	if err != nil {
		s.internal(w, "vault request", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.VaultToken)
	req.Header.Set("Content-Type", "application/json")
	client := s.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		s.internal(w, "vault", err)
		return
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode != http.StatusNoContent {
		slog.Error("vault rejected put", "status", res.StatusCode, "org", org, "integration", name)
		fail(w, 502, "api_error", "secret store rejected the credential")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) internal(w http.ResponseWriter, what string, err error) {
	slog.Error(what, "err", err)
	fail(w, 503, "api_error", "temporarily unavailable")
}
