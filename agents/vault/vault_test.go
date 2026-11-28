package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"platform/agents/shared/db"
	"platform/agents/shared/testenv"
)

var key = bytes.Repeat([]byte{7}, 32)

func TestSealOpenRoundTrip(t *testing.T) {
	nonce, ct, err := Seal(key, "acme", "fakeapi", []byte("s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	pt, err := Open(key, "acme", "fakeapi", nonce, ct)
	if err != nil || string(pt) != "s3cret" {
		t.Fatalf("Open = %q, %v", pt, err)
	}
}

func TestOpenDetectsTamper(t *testing.T) {
	nonce, ct, _ := Seal(key, "acme", "fakeapi", []byte("s3cret"))
	ct[0] ^= 1
	if _, err := Open(key, "acme", "fakeapi", nonce, ct); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
}

func TestOpenRejectsOtherOrg(t *testing.T) {
	nonce, ct, _ := Seal(key, "acme", "fakeapi", []byte("s3cret"))
	if _, err := Open(key, "globex", "fakeapi", nonce, ct); err == nil {
		t.Fatal("ciphertext moved to another org opened")
	}
}

type memStore struct {
	mu    sync.Mutex
	rows  map[string]Sealed
	reads []string
}

func (m *memStore) Put(_ context.Context, org, integ string, s Sealed) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows == nil {
		m.rows = map[string]Sealed{}
	}
	m.rows[org+"|"+integ] = s
	return nil
}

func (m *memStore) Get(_ context.Context, org, integ string) (Sealed, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.rows[org+"|"+integ]
	return s, ok, nil
}

func (m *memStore) RecordRead(_ context.Context, org, integ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads = append(m.reads, org+"|"+integ)
	return nil
}

func server(st Store) http.Handler { return NewServer(st, key, "agentd-tok", "egress-tok") }

func do(t *testing.T, h http.Handler, method, path, tok, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPutThenGetWithEgressToken(t *testing.T) {
	st := &memStore{}
	h := server(st)
	if rec := do(t, h, "PUT", "/secrets/acme/fakeapi", "agentd-tok", `{"token":"tok-123"}`); rec.Code != 204 {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(string(st.rows["acme|fakeapi"].Ciphertext), "tok-123") {
		t.Fatal("stored in plaintext")
	}
	rec := do(t, h, "GET", "/secrets/acme/fakeapi", "egress-tok", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"token":"tok-123"`) {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/secrets/acme/other", "egress-tok", ""); rec.Code != 404 {
		t.Fatalf("missing = %d", rec.Code)
	}
}

func TestGetWithAgentdTokenForbidden(t *testing.T) {
	h := server(&memStore{})
	do(t, h, "PUT", "/secrets/acme/fakeapi", "agentd-tok", `{"token":"x"}`)
	if rec := do(t, h, "GET", "/secrets/acme/fakeapi", "agentd-tok", ""); rec.Code != 403 {
		t.Fatalf("agentd reading a secret = %d, want 403", rec.Code)
	}
	if rec := do(t, h, "PUT", "/secrets/acme/fakeapi", "egress-tok", `{"token":"x"}`); rec.Code != 403 {
		t.Fatalf("egress writing a secret = %d, want 403", rec.Code)
	}
}

func TestMissingTokenUnauthorized(t *testing.T) {
	h := server(&memStore{})
	for _, tok := range []string{"", "wrong"} {
		if rec := do(t, h, "GET", "/secrets/acme/fakeapi", tok, ""); rec.Code != 401 {
			t.Fatalf("token %q = %d, want 401", tok, rec.Code)
		}
	}
}

func TestGetIsAudited(t *testing.T) {
	st := &memStore{}
	h := server(st)
	do(t, h, "PUT", "/secrets/acme/fakeapi", "agentd-tok", `{"token":"x"}`)
	do(t, h, "GET", "/secrets/acme/fakeapi", "egress-tok", "")
	if len(st.reads) != 1 || st.reads[0] != "acme|fakeapi" {
		t.Fatalf("reads = %v", st.reads)
	}
}

func TestStartRejectsShortKey(t *testing.T) {
	if _, err := LoadKey(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Fatal("short master key accepted")
	}
	if _, err := LoadKey(base64.StdEncoding.EncodeToString(key)); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStore(t *testing.T) {
	url := testenv.DatabaseURL(t)
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	st := NewPostgresStore(pool, testenv.FreshSchema("t_vault"))
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	h := server(st)
	do(t, h, "PUT", "/secrets/acme/fakeapi", "agentd-tok", `{"token":"v1"}`)
	do(t, h, "PUT", "/secrets/acme/fakeapi", "agentd-tok", `{"token":"v2"}`)
	rec := do(t, h, "GET", "/secrets/acme/fakeapi", "egress-tok", "")
	if !strings.Contains(rec.Body.String(), `"v2"`) {
		t.Fatalf("GET = %s, want the latest value", rec.Body)
	}
}
