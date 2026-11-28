package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func server(t *testing.T, h http.HandlerFunc) (*Client, *atomic.Int32) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); h(w, r) }))
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, APIKey: "sk", Model: "m", BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond}, &calls
}

func TestCreateSendsRequestAndDecodes(t *testing.T) {
	c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
		var req Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "sk" || req.Model != "m" || req.MaxTokens == 0 {
			http.Error(w, "bad request shape", 400)
			return
		}
		_, _ = w.Write([]byte(`{"id":"msg","content":[{"type":"tool_use","id":"t","name":"bash","input":{"command":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`))
	})
	resp, err := c.Create(context.Background(), Request{Messages: []Message{UserText("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if uses := resp.ToolUses(); len(uses) != 1 || uses[0].Name != "bash" || resp.Usage.OutputTokens != 4 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestRetriesOverloadedThenSucceeds(t *testing.T) {
	var n atomic.Int32
	c, calls := server(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) <= 3 {
			w.WriteHeader(529)
			return
		}
		_, _ = w.Write([]byte(`{"id":"m","content":[],"stop_reason":"end_turn"}`))
	})
	if _, err := c.Create(context.Background(), Request{}); err != nil || calls.Load() != 4 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}

func TestGivesUpAfterFiveRetries(t *testing.T) {
	c, calls := server(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	if _, err := c.Create(context.Background(), Request{}); err == nil || calls.Load() != 6 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}

func TestClientErrorIsNotRetried(t *testing.T) {
	c, calls := server(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"nope"}}`))
	})
	_, err := c.Create(context.Background(), Request{})
	if err == nil || !strings.Contains(err.Error(), "nope") || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}
