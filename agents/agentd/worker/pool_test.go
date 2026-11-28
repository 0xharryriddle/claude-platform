package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace/noop"

	"platform/agents/agentd/eventlog"
	"platform/agents/agentd/loop"
	"platform/agents/agentd/model"
	"platform/agents/agentd/sandbox"
	"platform/agents/shared/db"
	"platform/agents/shared/session"
	"platform/agents/shared/testenv"
)

const sid = "00000000-0000-0000-0000-0000000000bb"

// forEachLog runs f against the memory log and, when DATABASE_URL is set,
// against Postgres.
func forEachLog(t *testing.T, f func(t *testing.T, l eventlog.Log)) {
	t.Run("memory", func(t *testing.T) { f(t, eventlog.NewMemory()) })
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("DATABASE_URL") == "" {
			t.Skip("skipped: DATABASE_URL not set")
		}
		ctx := context.Background()
		pool, err := db.Connect(ctx, testenv.DatabaseURL(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		p := eventlog.NewPostgres(pool, testenv.FreshSchema("t_pool"))
		if err := p.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		f(t, p)
	})
}

// model answers with an http_request first, then text. block, when set,
// makes the Nth request (1-based) wait until its context is cancelled.
type fakeModel struct {
	calls     atomic.Int32
	blockCall int32
	cancelled chan struct{}
	toolFirst bool
}

func (m *fakeModel) server(t *testing.T) string {
	m.cancelled = make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req model.Request
		_ = json.NewDecoder(r.Body).Decode(&req) // the server sees a disconnect only after the body is read
		n := m.calls.Add(1)
		if n == m.blockCall {
			<-r.Context().Done()
			m.cancelled <- struct{}{}
			return
		}
		assistant := 0
		for _, msg := range req.Messages {
			if msg.Role == "assistant" {
				assistant++
			}
		}
		content, stop := `[{"type":"text","text":"done"}]`, "end_turn"
		if m.toolFirst && assistant == 0 {
			content, stop = `[{"type":"tool_use","id":"t1","name":"http_request","input":{"method":"POST","url":"https://fakeapi.local/repos/demo/issues","body":"{}"}}]`, "tool_use"
		}
		_, _ = w.Write([]byte(`{"id":"m","content":` + content + `,"stop_reason":"` + stop + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// issues stands in for fakeapi: one issue per distinct Idempotency-Key.
type issues struct {
	mu    sync.Mutex
	keys  map[string]bool
	calls int
	hold  chan struct{} // first call blocks until closed
}

func newWorld(t *testing.T, l eventlog.Log, m *fakeModel) (*loop.Runner, *sandbox.Memory, *issues) {
	t.Helper()
	is := &issues{keys: map[string]bool{}}
	var sb *sandbox.Memory
	sb = sandbox.NewMemory(map[string]func(string) sandbox.ExecResult{
		"http-request": func(string) sandbox.ExecResult {
			is.mu.Lock()
			is.calls++
			first := is.calls == 1
			is.keys[sb.Box(sid).Env()["IDEMPOTENCY_KEY"]] = true
			is.mu.Unlock()
			if first && is.hold != nil {
				<-is.hold
			}
			return sandbox.ExecResult{Output: "HTTP 201\n"}
		},
	})
	r := &loop.Runner{
		Log:      l,
		Model:    &model.Client{BaseURL: m.server(t), Model: "m", BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond},
		Sandbox:  sb,
		Limits:   loop.DefaultLimits,
		Tracer:   noop.NewTracerProvider().Tracer("t"),
		TokenKey: []byte("pool-test-key-pool-test-key-pool"),
		LeaseTTL: 200 * time.Millisecond,
	}
	ctx := context.Background()
	cfg := session.Config{Tools: []string{"http_request"}}
	if err := l.CreateSession(ctx, eventlog.Session{ID: sid, OrgID: "acme", Config: cfg, Status: eventlog.StatusIdle}); err != nil {
		t.Fatal(err)
	}
	return r, sb, is
}

func pool(l eventlog.Log, r *loop.Runner, owner string) *Pool {
	return &Pool{Log: l, Runner: r, Owner: owner, Size: 2, LeaseTTL: 200 * time.Millisecond, Renew: 30 * time.Millisecond, Poll: 30 * time.Millisecond}
}

func start(t *testing.T, p *Pool) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = p.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return cancel
}

func userMessage(t *testing.T, l eventlog.Log) {
	t.Helper()
	if err := l.Append(context.Background(), sid, 1, 0, eventlog.TypeUserMessage, map[string]string{"content": "go"}); err != nil {
		t.Fatal(err)
	}
}

func lastType(l eventlog.Log) string {
	evs, _ := l.Events(context.Background(), sid, 0)
	if len(evs) == 0 {
		return ""
	}
	return evs[len(evs)-1].Type
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func count(l eventlog.Log, typ string) int {
	evs, _ := l.Events(context.Background(), sid, 0)
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}

func TestPoolRunsQueuedTurn(t *testing.T) {
	forEachLog(t, func(t *testing.T, l eventlog.Log) {
		m := &fakeModel{toolFirst: true}
		r, _, is := newWorld(t, l, m)
		start(t, pool(l, r, "a"))
		userMessage(t, l)
		waitFor(t, "ASSISTANT_DONE", func() bool { return lastType(l) == eventlog.TypeAssistantDone })
		if len(is.keys) != 1 {
			t.Fatalf("issues = %d", len(is.keys))
		}
	})
}

func TestCrashedWorkerTurnIsResumed(t *testing.T) {
	forEachLog(t, func(t *testing.T, l eventlog.Log) {
		m := &fakeModel{toolFirst: true}
		r, _, is := newWorld(t, l, m)
		is.hold = make(chan struct{})
		crash := start(t, pool(l, r, "a"))
		userMessage(t, l)
		waitFor(t, "TOOL_INTENT", func() bool { return lastType(l) == eventlog.TypeToolIntent })
		crash() // worker a dies while the HTTP call is in flight
		close(is.hold)
		start(t, pool(l, r, "b"))
		waitFor(t, "ASSISTANT_DONE", func() bool { return lastType(l) == eventlog.TypeAssistantDone })
		is.mu.Lock()
		defer is.mu.Unlock()
		if len(is.keys) != 1 || is.calls != 2 {
			t.Fatalf("issues = %d, http calls = %d; want 1 issue from 2 calls", len(is.keys), is.calls)
		}
		if count(l, eventlog.TypeToolIntent) != 1 {
			t.Fatal("the intent was duplicated on recovery")
		}
	})
}

func TestStaleWorkerCannotAppend(t *testing.T) {
	forEachLog(t, func(t *testing.T, l eventlog.Log) {
		r, _, _ := newWorld(t, l, &fakeModel{})
		userMessage(t, l)
		ctx := context.Background()
		stale, _, _ := l.Claim(ctx, sid, "old", time.Millisecond)
		time.Sleep(5 * time.Millisecond)
		if _, ok, _ := l.Claim(ctx, sid, "new", time.Minute); !ok {
			t.Fatal("new claim failed")
		}
		if err := r.RunTurn(ctx, sid, stale); !errors.Is(err, eventlog.ErrConflict) {
			t.Fatalf("err = %v", err)
		}
		if lastType(l) != eventlog.TypeUserMessage {
			t.Fatal("stale worker wrote to the log")
		}
	})
}

func TestTwoPoolsOneSessionRunsOnce(t *testing.T) {
	forEachLog(t, func(t *testing.T, l eventlog.Log) {
		m := &fakeModel{}
		r, _, _ := newWorld(t, l, m)
		start(t, pool(l, r, "a"))
		start(t, pool(l, r, "b"))
		userMessage(t, l)
		waitFor(t, "ASSISTANT_DONE", func() bool { return lastType(l) == eventlog.TypeAssistantDone })
		time.Sleep(100 * time.Millisecond)
		if m.calls.Load() != 1 || count(l, eventlog.TypeModelRequested) != 1 {
			t.Fatalf("model calls = %d", m.calls.Load())
		}
	})
}

func TestCancelDuringModelCallStopsWorker(t *testing.T) {
	forEachLog(t, func(t *testing.T, l eventlog.Log) {
		m := &fakeModel{blockCall: 1}
		r, sb, _ := newWorld(t, l, m)
		start(t, pool(l, r, "a"))
		userMessage(t, l)
		waitFor(t, "model call", func() bool { return m.calls.Load() == 1 })
		if err := Cancel(context.Background(), l, sb, sid); err != nil {
			t.Fatal(err)
		}
		select {
		case <-m.cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("model request was not cancelled")
		}
		time.Sleep(150 * time.Millisecond)
		if lastType(l) != eventlog.TypeCancelled || m.calls.Load() != 1 {
			t.Fatalf("last = %s, model calls = %d", lastType(l), m.calls.Load())
		}
		if s, _ := l.Session(context.Background(), sid); s.Status != eventlog.StatusCancelled {
			t.Fatalf("status = %s", s.Status)
		}
	})
}

func TestCancelIdleSessionIsNoop(t *testing.T) {
	l := eventlog.NewMemory()
	_, sb, _ := newWorld(t, l, &fakeModel{})
	if err := Cancel(context.Background(), l, sb, sid); err != nil || lastType(l) != "" {
		t.Fatalf("err = %v, last = %q", err, lastType(l))
	}
}

// lostLease fails every Renew, as if another worker had stolen the lease.
type lostLease struct{ eventlog.Log }

func (lostLease) Renew(context.Context, string, string, int64, time.Duration) error {
	return eventlog.ErrLeaseLost
}

func TestRenewFailureStopsWorker(t *testing.T) {
	forEachLog(t, func(t *testing.T, l eventlog.Log) {
		m := &fakeModel{blockCall: 1}
		r, _, _ := newWorld(t, l, m)
		stopA := start(t, pool(lostLease{l}, r, "a"))
		userMessage(t, l)
		select {
		case <-m.cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("worker kept running after its renew failed")
		}
		stopA()
		start(t, pool(l, r, "b"))
		waitFor(t, "ASSISTANT_DONE", func() bool { return lastType(l) == eventlog.TypeAssistantDone })
	})
}

// flakySub's first subscription closes at once, like a dropped LISTEN connection.
type flakySub struct {
	eventlog.Log
	calls atomic.Int32
}

func (f *flakySub) Subscribe(ctx context.Context) (<-chan eventlog.Notification, error) {
	if f.calls.Add(1) == 1 {
		ch := make(chan eventlog.Notification)
		close(ch)
		return ch, nil
	}
	return f.Log.Subscribe(ctx)
}

func TestPoolSurvivesLostSubscription(t *testing.T) {
	l := eventlog.NewMemory()
	r, _, _ := newWorld(t, l, &fakeModel{})
	fl := &flakySub{Log: l}
	start(t, pool(fl, r, "a"))
	time.Sleep(50 * time.Millisecond) // the first subscription is gone by now
	userMessage(t, l)
	waitFor(t, "ASSISTANT_DONE", func() bool { return lastType(l) == eventlog.TypeAssistantDone })
	if fl.calls.Load() < 2 {
		t.Fatal("pool never subscribed again")
	}
}
