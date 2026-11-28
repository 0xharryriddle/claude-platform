package main

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
)

// Issue as stored. AuthToken records which credential created it, so tests
// and the demo can prove the egress proxy injected the vault's token.
type Issue struct {
	Number    int    `json:"number"`
	Repo      string `json:"repo"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	AuthToken string `json:"auth_token"`
}

type reply struct {
	status int
	body   []byte
}

// Server is a tiny GitHub-like API standing in for an external service.
type Server struct {
	tokens []string
	mu     sync.Mutex
	issues []Issue
	seen   map[string]reply // Idempotency-Key → first response
	mux    *http.ServeMux
}

func NewServer(tokens []string) *Server {
	s := &Server{tokens: tokens, seen: map[string]reply{}, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /repos/{repo}/issues", s.authed(s.create))
	s.mux.HandleFunc("GET /repos/{repo}/issues", s.authed(s.list))
	s.mux.HandleFunc("GET /_issues", s.dump) // test/demo inspection, no auth
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) authed(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		for _, t := range s.tokens {
			if tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(t)) == 1 {
				next(w, r, tok)
				return
			}
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
	}
}

func (s *Server) create(w http.ResponseWriter, r *http.Request, tok string) {
	var in struct{ Title, Body string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil || in.Title == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "title is required"})
		return
	}
	key := r.Header.Get("Idempotency-Key")
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.seen[key]; ok && key != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(prev.status)
		_, _ = w.Write(prev.body)
		return
	}
	is := Issue{Number: len(s.issues) + 1, Repo: r.PathValue("repo"), Title: in.Title, Body: in.Body, AuthToken: tok}
	s.issues = append(s.issues, is)
	body, _ := json.Marshal(map[string]any{"number": is.Number, "title": is.Title})
	if key != "" {
		s.seen[key] = reply{http.StatusCreated, body}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(body)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, _ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	for _, is := range s.issues {
		if is.Repo == r.PathValue("repo") {
			out = append(out, map[string]any{"number": is.Number, "title": is.Title, "body": is.Body})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) dump(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, append([]Issue{}, s.issues...))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
