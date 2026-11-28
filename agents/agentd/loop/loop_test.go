package loop

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"platform/agents/agentd/eventlog"
	"platform/agents/agentd/model"
	"platform/agents/agentd/sandbox"
	"platform/agents/shared/session"
	"platform/agents/shared/token"
)

const sid = "00000000-0000-0000-0000-0000000000aa"

var tokenKey = []byte("loop-test-key-loop-test-key-loop")

// scripted answers step N for the Nth assistant turn, like the scripted model.
type scripted struct {
	mu       sync.Mutex
	steps    []string // JSON content arrays
	stops    []string
	requests []model.Request
	fail     int // answer 529 this many times first
	calls    atomic.Int32
	block    chan struct{}
}

func (s *scripted) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls.Add(1)
		if s.block != nil {
			select {
			case <-s.block:
			case <-r.Context().Done():
				return
			}
		}
		var req model.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.requests = append(s.requests, req)
		if s.fail > 0 {
			s.fail--
			s.mu.Unlock()
			w.WriteHeader(529)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`))
			return
		}
		n := 0
		for _, m := range req.Messages {
			if m.Role == "assistant" {
				n++
			}
		}
		content, stop := `[{"type":"text","text":"script exhausted"}]`, "end_turn"
		if n < len(s.steps) {
			content, stop = s.steps[n], s.stops[n]
		}
		s.mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":` + content +
			`,"stop_reason":"` + stop + `","usage":{"input_tokens":10,"output_tokens":5}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (s *scripted) last() model.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[len(s.requests)-1]
}

func toolUse(id, name, input string) string {
	return `[{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":` + input + `}]`
}

type world struct {
	log     *eventlog.Memory
	sb      *sandbox.Memory
	runner  *Runner
	model   *scripted
	spans   *tracetest.SpanRecorder
	toolRun atomic.Int32
}

func newWorld(t *testing.T, s *scripted, handlers map[string]func(string) sandbox.ExecResult) *world {
	t.Helper()
	w := &world{log: eventlog.NewMemory(), model: s, spans: tracetest.NewSpanRecorder()}
	wrapped := map[string]func(string) sandbox.ExecResult{}
	for k, h := range handlers {
		h := h
		wrapped[k] = func(cmd string) sandbox.ExecResult { w.toolRun.Add(1); return h(cmd) }
	}
	w.sb = sandbox.NewMemory(wrapped)
	srv := s.server(t)
	w.runner = &Runner{
		Log:      w.log,
		Model:    &model.Client{BaseURL: srv.URL, APIKey: "k", Model: "m", BaseBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond},
		Sandbox:  w.sb,
		Limits:   DefaultLimits,
		Tracer:   sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(w.spans)).Tracer("agentd"),
		TokenKey: tokenKey,
		LeaseTTL: time.Minute,
		ProxyURL: "http://egress:8300",
	}
	ctx := context.Background()
	cfg := session.Config{System: "be brief", Tools: []string{"bash", "read_file", "write_file", "http_request"}}
	if err := w.log.CreateSession(ctx, eventlog.Session{ID: sid, OrgID: "acme", Config: cfg, Status: eventlog.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	if err := w.log.Append(ctx, sid, 1, 0, eventlog.TypeUserMessage, map[string]string{"content": "go"}); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) run(t *testing.T) error {
	t.Helper()
	epoch, ok, err := w.log.Claim(context.Background(), sid, "worker", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return w.runner.RunTurn(context.Background(), sid, epoch)
}

func (w *world) types(t *testing.T) []string {
	t.Helper()
	evs, _ := w.log.Events(context.Background(), sid, 0)
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

func (w *world) event(t *testing.T, typ string, nth int) map[string]any {
	t.Helper()
	evs, _ := w.log.Events(context.Background(), sid, 0)
	for _, e := range evs {
		if e.Type == typ {
			if nth == 0 {
				var m map[string]any
				_ = json.Unmarshal(e.Payload, &m)
				return m
			}
			nth--
		}
	}
	t.Fatalf("no %s #%d", typ, nth)
	return nil
}

func eq(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events:\n got  %v\n want %v", got, want)
	}
}

const (
	U  = eventlog.TypeUserMessage
	MQ = eventlog.TypeModelRequested
	MR = eventlog.TypeModelResponded
	TI = eventlog.TypeToolIntent
	TR = eventlog.TypeToolResult
	D  = eventlog.TypeAssistantDone
	F  = eventlog.TypeFailed
)

func TestSingleTextAnswer(t *testing.T) {
	w := newWorld(t, &scripted{steps: []string{`[{"type":"text","text":"hello"}]`}, stops: []string{"end_turn"}}, nil)
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	eq(t, w.types(t), []string{U, MQ, MR, D})
	if s, _ := w.log.Session(context.Background(), sid); s.Status != eventlog.StatusIdle {
		t.Fatalf("status = %s", s.Status)
	}
	if req := w.model.last(); req.System != "be brief" || len(req.Tools) != 4 {
		t.Fatalf("request system=%q tools=%d", req.System, len(req.Tools))
	}
}

func TestToolChain(t *testing.T) {
	s := &scripted{
		steps: []string{
			toolUse("t1", "write_file", `{"path":"r.py","content":"print(1)"}`),
			toolUse("t2", "bash", `{"command":"python3 r.py"}`),
			toolUse("t3", "http_request", `{"method":"POST","url":"https://fakeapi.local/repos/demo/issues","body":"{}"}`),
			`[{"type":"text","text":"done"}]`,
		},
		stops: []string{"tool_use", "tool_use", "tool_use", "end_turn"},
	}
	w := newWorld(t, s, map[string]func(string) sandbox.ExecResult{
		"python3":      func(string) sandbox.ExecResult { return sandbox.ExecResult{Output: "1\n"} },
		"http-request": func(string) sandbox.ExecResult { return sandbox.ExecResult{Output: "{\"number\":1}\nHTTP 201\n"} },
	})
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	eq(t, w.types(t), []string{U, MQ, MR, TI, TR, MQ, MR, TI, TR, MQ, MR, TI, TR, MQ, MR, D})
	if out := w.event(t, TR, 1)["output"].(string); !strings.Contains(out, "1") {
		t.Fatalf("bash result = %q", out)
	}
	env := w.sb.Box(sid).LastEnv
	if env["HTTP_METHOD"] != "POST" || env["IDEMPOTENCY_KEY"] == "" || !strings.HasPrefix(env["TRACEPARENT"], "00-") {
		t.Fatalf("http env = %v", env)
	}
	// the tool results went back to the model as tool_result blocks
	last := w.model.last().Messages
	if b := last[len(last)-1].Content[0]; b.Type != "tool_result" || b.ToolUseID != "t3" {
		t.Fatalf("last message = %+v", last[len(last)-1])
	}
}

func TestSandboxGetsTokenAndProxyEnv(t *testing.T) {
	s := &scripted{steps: []string{toolUse("t1", "bash", `{"command":"echo hi"}`), `[{"type":"text","text":"ok"}]`},
		stops: []string{"tool_use", "end_turn"}}
	w := newWorld(t, s, map[string]func(string) sandbox.ExecResult{"echo": func(string) sandbox.ExecResult { return sandbox.ExecResult{} }})
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	env := w.sb.Box(sid).LastEnv
	got, err := token.Verify(tokenKey, env["SANDBOX_TOKEN"], time.Now())
	if err != nil || got != sid {
		t.Fatalf("sandbox token = %q %v", got, err)
	}
	if !strings.Contains(env["HTTPS_PROXY"], env["SANDBOX_TOKEN"]) || !strings.HasPrefix(env["HTTPS_PROXY"], "http://sbx:") {
		t.Fatalf("HTTPS_PROXY = %q", env["HTTPS_PROXY"])
	}
}

func TestToolErrorReachesModel(t *testing.T) {
	s := &scripted{steps: []string{toolUse("t1", "bash", `{"command":"false"}`), `[{"type":"text","text":"saw it"}]`},
		stops: []string{"tool_use", "end_turn"}}
	w := newWorld(t, s, map[string]func(string) sandbox.ExecResult{
		"false": func(string) sandbox.ExecResult { return sandbox.ExecResult{Output: "boom", ExitCode: 1} },
	})
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	if r := w.event(t, TR, 0); r["is_error"] != true {
		t.Fatalf("result = %v", r)
	}
	msgs := w.model.last().Messages
	if b := msgs[len(msgs)-1].Content[0]; !b.IsError || !strings.Contains(b.Content, "boom") {
		t.Fatalf("model saw %+v", b)
	}
}

func TestUnknownToolIsErrorResult(t *testing.T) {
	s := &scripted{steps: []string{toolUse("t1", "rm_rf", `{}`), `[{"type":"text","text":"ok"}]`}, stops: []string{"tool_use", "end_turn"}}
	w := newWorld(t, s, nil)
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	r := w.event(t, TR, 0)
	if r["is_error"] != true || !strings.Contains(r["output"].(string), "not available") || w.toolRun.Load() != 0 {
		t.Fatalf("result = %v, tool runs = %d", r, w.toolRun.Load())
	}
}

func TestModelCallLimit(t *testing.T) {
	loopForever := toolUse("t", "bash", `{"command":"echo"}`)
	s := &scripted{steps: []string{loopForever, loopForever, loopForever, loopForever, loopForever},
		stops: []string{"tool_use", "tool_use", "tool_use", "tool_use", "tool_use"}}
	w := newWorld(t, s, map[string]func(string) sandbox.ExecResult{"echo": func(string) sandbox.ExecResult { return sandbox.ExecResult{} }})
	w.runner.Limits.MaxModelCalls = 3
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	types := w.types(t)
	if types[len(types)-1] != F || !strings.Contains(w.event(t, F, 0)["reason"].(string), "model call limit") {
		t.Fatalf("events = %v", types)
	}
	if s, _ := w.log.Session(context.Background(), sid); s.Status != eventlog.StatusFailed {
		t.Fatalf("status = %s", s.Status)
	}
}

func TestModelRetriesThenFails(t *testing.T) {
	s := &scripted{fail: 100}
	w := newWorld(t, s, nil)
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	eq(t, w.types(t), []string{U, MQ, F})
	if s.calls.Load() != 6 {
		t.Fatalf("model called %d times, want 1 + 5 retries", s.calls.Load())
	}
}

func TestModelRetrySucceeds(t *testing.T) {
	s := &scripted{fail: 2, steps: []string{`[{"type":"text","text":"ok"}]`}, stops: []string{"end_turn"}}
	w := newWorld(t, s, nil)
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	eq(t, w.types(t), []string{U, MQ, MR, D})
}

func TestFencedAppendStops(t *testing.T) {
	s := &scripted{steps: []string{toolUse("t1", "bash", `{"command":"slow"}`), `[{"type":"text","text":"ok"}]`},
		stops: []string{"tool_use", "end_turn"}}
	var w *world
	w = newWorld(t, s, map[string]func(string) sandbox.ExecResult{
		"slow": func(string) sandbox.ExecResult {
			time.Sleep(150 * time.Millisecond) // lease expires meanwhile and another worker takes it
			return sandbox.ExecResult{Output: "late"}
		},
	})
	epoch, _, _ := w.log.Claim(context.Background(), sid, "old", 50*time.Millisecond)
	go func() {
		time.Sleep(80 * time.Millisecond)
		_, _, _ = w.log.Claim(context.Background(), sid, "new", time.Minute)
	}()
	err := w.runner.RunTurn(context.Background(), sid, epoch)
	if !errors.Is(err, eventlog.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	eq(t, w.types(t), []string{U, MQ, MR, TI})
}

func seed(t *testing.T, w *world, toolName, input string) {
	t.Helper()
	ctx := context.Background()
	epoch, _, _ := w.log.Claim(ctx, sid, "crashed", time.Millisecond)
	resp := `{"id":"m","content":` + toolUse("t1", toolName, input) + `,"stop_reason":"tool_use"}`
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(w.log.Append(ctx, sid, 2, epoch, MQ, map[string]int{"call": 1}))
	must(w.log.Append(ctx, sid, 3, epoch, MR, json.RawMessage(resp)))
	must(w.log.Append(ctx, sid, 4, epoch, TI, map[string]any{"tool_use_id": "t1", "name": toolName,
		"input": json.RawMessage(input), "idempotency_key": sid + ":4"}))
	time.Sleep(5 * time.Millisecond) // the crashed worker's lease expires
}

func TestRecoveryFromToolIntentHTTPReruns(t *testing.T) {
	s := &scripted{steps: []string{"", `[{"type":"text","text":"filed"}]`}, stops: []string{"", "end_turn"}}
	w := newWorld(t, s, map[string]func(string) sandbox.ExecResult{
		"http-request": func(string) sandbox.ExecResult { return sandbox.ExecResult{Output: "HTTP 201\n"} },
	})
	seed(t, w, "http_request", `{"method":"POST","url":"https://fakeapi.local/repos/demo/issues","body":"{}"}`)
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	eq(t, w.types(t), []string{U, MQ, MR, TI, TR, MQ, MR, D})
	if key := w.sb.Box(sid).LastEnv["IDEMPOTENCY_KEY"]; key != sid+":4" {
		t.Fatalf("rerun used idempotency key %q, want the intent's", key)
	}
}

func TestRecoveryFromToolIntentBashReportsMayHaveRun(t *testing.T) {
	s := &scripted{steps: []string{"", `[{"type":"text","text":"ok"}]`}, stops: []string{"", "end_turn"}}
	w := newWorld(t, s, map[string]func(string) sandbox.ExecResult{
		"rm": func(string) sandbox.ExecResult { return sandbox.ExecResult{} },
	})
	seed(t, w, "bash", `{"command":"rm -rf /workspace/build"}`)
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	r := w.event(t, TR, 0)
	if r["is_error"] != true || !strings.Contains(r["output"].(string), "may or may not have completed") {
		t.Fatalf("result = %v", r)
	}
	if w.toolRun.Load() != 0 {
		t.Fatal("a shell command with unknown outcome was re-run")
	}
}

func TestSpanTree(t *testing.T) {
	s := &scripted{steps: []string{toolUse("t1", "bash", `{"command":"echo"}`), `[{"type":"text","text":"ok"}]`},
		stops: []string{"tool_use", "end_turn"}}
	w := newWorld(t, s, map[string]func(string) sandbox.ExecResult{"echo": func(string) sandbox.ExecResult { return sandbox.ExecResult{} }})
	if err := w.run(t); err != nil {
		t.Fatal(err)
	}
	var root string
	kinds := map[string]int{}
	spans := w.spans.Ended()
	for _, sp := range spans {
		for _, a := range sp.Attributes() {
			if a.Key == "span.type" {
				kinds[a.Value.AsString()]++
				if a.Value.AsString() == "AGENT" {
					root = sp.SpanContext().SpanID().String()
				}
			}
		}
	}
	if kinds["AGENT"] != 1 || kinds["CHAT_MODEL"] != 2 || kinds["TOOL"] != 1 {
		t.Fatalf("span kinds = %v", kinds)
	}
	for _, sp := range spans {
		if sp.Name() != "agent turn" && sp.Parent().SpanID().String() != root {
			t.Fatalf("span %q is not a child of the AGENT span", sp.Name())
		}
	}
}
