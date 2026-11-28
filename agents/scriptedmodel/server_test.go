package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var steps = []Step{
	{Content: []json.RawMessage{json.RawMessage(`{"type":"tool_use","id":"toolu_1","name":"bash","input":{"command":"ls"}}`)}, StopReason: "tool_use"},
	{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"step two"}`)}, StopReason: "end_turn"},
}

func call(t *testing.T, h http.Handler, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body)))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func msgs(assistantTurns int) string {
	m := []string{`{"role":"user","content":"go"}`}
	for range assistantTurns {
		m = append(m, `{"role":"assistant","content":"x"}`, `{"role":"user","content":"y"}`)
	}
	return `{"model":"scripted","max_tokens":64,"messages":[` + strings.Join(m, ",") + `]}`
}

func TestScriptIndexFollowsAssistantTurns(t *testing.T) {
	h := NewServer(steps)
	_, first := call(t, h, msgs(0))
	if first["stop_reason"] != "tool_use" || first["type"] != "message" || first["role"] != "assistant" {
		t.Fatalf("step 0 = %v", first)
	}
	_, second := call(t, h, msgs(1))
	if second["stop_reason"] != "end_turn" {
		t.Fatalf("step 1 = %v", second)
	}
}

func TestReplayGivesSameAnswer(t *testing.T) {
	h := NewServer(steps)
	_, a := call(t, h, msgs(0))
	_, b := call(t, h, msgs(0))
	if a["content"] == nil || len(a["content"].([]any)) != len(b["content"].([]any)) || a["stop_reason"] != b["stop_reason"] {
		t.Fatalf("replay differs: %v vs %v", a, b)
	}
}

func TestScriptExhausted(t *testing.T) {
	_, out := call(t, NewServer(steps), msgs(5))
	content := out["content"].([]any)[0].(map[string]any)
	if content["text"] != "script exhausted" || out["stop_reason"] != "end_turn" {
		t.Fatalf("exhausted = %v", out)
	}
}

func TestStreamRejected(t *testing.T) {
	code, out := call(t, NewServer(steps), `{"model":"m","max_tokens":1,"stream":true,"messages":[{"role":"user","content":"x"}]}`)
	if code != 400 || out["type"] != "error" {
		t.Fatalf("stream = %d %v", code, out)
	}
}

func TestDemoScriptParses(t *testing.T) {
	s, err := LoadScript("demo.json")
	if err != nil || len(s) != 4 {
		t.Fatalf("demo.json = %d steps, %v", len(s), err)
	}
}
