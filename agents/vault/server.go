package main

import (
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
)

type vaultServer struct {
	store       Store
	key         []byte
	agentdToken string
	egressToken string
}

// NewServer: PUT is for agentd (write-only), GET for egress (read-only).
func NewServer(store Store, key []byte, agentdToken, egressToken string) http.Handler {
	s := &vaultServer{store: store, key: key, agentdToken: agentdToken, egressToken: egressToken}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /secrets/{org}/{integration}", s.put)
	mux.HandleFunc("GET /secrets/{org}/{integration}", s.get)
	return mux
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// caller returns "agentd", "egress" or "" from the bearer token.
func (s *vaultServer) caller(r *http.Request) string {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case !ok || tok == "":
		return ""
	case same(tok, s.agentdToken):
		return "agentd"
	case same(tok, s.egressToken):
		return "egress"
	}
	return ""
}

func (s *vaultServer) authorize(w http.ResponseWriter, r *http.Request, want string) bool {
	switch c := s.caller(r); c {
	case want:
		return true
	case "":
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	default:
		http.Error(w, "forbidden", http.StatusForbidden)
	}
	return false
}

func (s *vaultServer) put(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r, "agentd") {
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.Token == "" {
		http.Error(w, `body must be {"token": "..."}`, http.StatusBadRequest)
		return
	}
	org, integ := r.PathValue("org"), r.PathValue("integration")
	nonce, ct, err := Seal(s.key, org, integ, []byte(body.Token))
	if err == nil {
		err = s.store.Put(r.Context(), org, integ, Sealed{KeyID: KeyID, Nonce: nonce, Ciphertext: ct})
	}
	if err != nil {
		slog.Error("vault: put failed", "org", org, "integration", integ, "err", err)
		http.Error(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *vaultServer) get(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r, "egress") {
		return
	}
	org, integ := r.PathValue("org"), r.PathValue("integration")
	sealed, found, err := s.store.Get(r.Context(), org, integ)
	if err != nil {
		slog.Error("vault: get failed", "org", org, "integration", integ, "err", err)
		http.Error(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	if !found {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	pt, err := Open(s.key, org, integ, sealed.Nonce, sealed.Ciphertext)
	if err != nil {
		slog.Error("vault: secret failed authentication", "org", org, "integration", integ)
		http.Error(w, "secret unreadable", http.StatusInternalServerError)
		return
	}
	if err := s.store.RecordRead(r.Context(), org, integ); err != nil {
		// an unaudited read is not allowed
		slog.Error("vault: audit failed", "err", err)
		http.Error(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"token": string(pt)})
}
