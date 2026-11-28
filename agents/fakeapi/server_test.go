package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func post(h http.Handler, tok, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/repos/demo/issues", strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func issues(t *testing.T, h http.Handler) []Issue {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/_issues", nil))
	var out []Issue
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestIssueRequiresToken(t *testing.T) {
	h := NewServer([]string{"good"})
	for _, tok := range []string{"", "bad"} {
		if rec := post(h, tok, "", `{"title":"x"}`); rec.Code != 401 {
			t.Fatalf("token %q = %d, want 401", tok, rec.Code)
		}
	}
	rec := post(h, "good", "", `{"title":"Report","body":"ok"}`)
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), `"number":1`) {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	got := issues(t, h)
	if len(got) != 1 || got[0].Title != "Report" || got[0].Repo != "demo" || got[0].AuthToken != "good" {
		t.Fatalf("issues = %+v", got)
	}
}

func TestIdempotencyKeyDeduplicates(t *testing.T) {
	h := NewServer([]string{"good"})
	a := post(h, "good", "k1", `{"title":"once"}`)
	b := post(h, "good", "k1", `{"title":"once"}`)
	if a.Code != 201 || b.Code != 201 || a.Body.String() != b.Body.String() {
		t.Fatalf("replay differs: %d %s / %d %s", a.Code, a.Body, b.Code, b.Body)
	}
	post(h, "good", "k2", `{"title":"twice"}`)
	if n := len(issues(t, h)); n != 2 {
		t.Fatalf("issues = %d, want 2", n)
	}
}

func TestListIssues(t *testing.T) {
	h := NewServer([]string{"good"})
	post(h, "good", "", `{"title":"a"}`)
	req := httptest.NewRequest("GET", "/repos/demo/issues", nil)
	req.Header.Set("Authorization", "Bearer good")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"title":"a"`) {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
}

// A slow API records the issue before it answers: a client that dies while
// waiting has still created it (the case idempotency keys exist for).
func TestDelayRecordsBeforeReplying(t *testing.T) {
	h := NewServer([]string{"good"})
	h.Delay = 50 * time.Millisecond
	done := make(chan struct{})
	go func() { post(h, "good", "k1", `{"title":"slow"}`); close(done) }()
	time.Sleep(20 * time.Millisecond)
	if n := len(issues(t, h)); n != 1 {
		t.Fatalf("issues while replying = %d, want 1", n)
	}
	select {
	case <-done:
		t.Fatal("replied before the delay")
	default:
	}
	<-done
}
