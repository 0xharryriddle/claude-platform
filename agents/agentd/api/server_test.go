package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"

	"platform/agents/agentd/eventlog"
	"platform/agents/agentd/loop"
	"platform/agents/agentd/model"
	"platform/agents/agentd/sandbox"
	"platform/agents/agentd/worker"
	"platform/agents/shared/platformpb"
)

type env struct {
	srv    *httptest.Server
	log    *eventlog.Memory
	gate   chan struct{} // when non-nil, the model waits on it
	vault  *httptest.Server
	vaultH atomic.Value // last vault request: "METHOD path auth body"
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{log: eventlog.NewMemory()}
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if e.gate != nil {
			select {
			case <-e.gate:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = w.Write([]byte(`{"id":"m","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn"}`))
	}))
	t.Cleanup(modelSrv.Close)
	e.vault = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		e.vaultH.Store(r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization") + " " + string(b))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(e.vault.Close)
	sb := sandbox.NewMemory(nil)
	runner := &loop.Runner{Log: e.log, Model: &model.Client{BaseURL: modelSrv.URL, Model: "m"}, Sandbox: sb,
		Limits: loop.DefaultLimits, Tracer: noop.NewTracerProvider().Tracer("t"),
		TokenKey: []byte("api-test-key-api-test-key-api-te"), LeaseTTL: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	p := &worker.Pool{Log: e.log, Runner: runner, Owner: "w", LeaseTTL: time.Second, Renew: 100 * time.Millisecond, Poll: 50 * time.Millisecond}
	done := make(chan struct{})
	go func() { _ = p.Run(ctx); close(done) }()
	s := &Server{Log: e.log, Sandbox: sb, Verifier: DevKeys{"key-a": "org-a", "key-b": "org-b"},
		VaultURL: e.vault.URL, VaultToken: "agentd-secret", Ping: 50 * time.Millisecond}
	e.srv = httptest.NewServer(s.Handler())
	t.Cleanup(func() { e.srv.Close(); cancel(); <-done })
	return e
}

func (e *env) do(t *testing.T, method, path, key, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("x-api-key", key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res, out
}

func (e *env) session(t *testing.T, key string) string {
	t.Helper()
	res, out := e.do(t, "POST", "/v1/sessions", key, `{"system":"s","tools":["bash"],"allow":["POST fakeapi.local/repos/*/issues"]}`)
	if res.StatusCode != 201 || out["status"] != "idle" {
		t.Fatalf("create: %d %v", res.StatusCode, out)
	}
	return out["id"].(string)
}

type sseEvent struct {
	id  int64
	typ string
}

// stream reads SSE events (pings skipped) until n events or timeout.
func (e *env) stream(t *testing.T, id, lastEventID string, n int) ([]sseEvent, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/v1/sessions/"+id+"/events", nil)
	req.Header.Set("x-api-key", "key-a")
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, res.StatusCode
	}
	var out []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(res.Body)
	for len(out) < n && sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			cur.id, _ = strconv.ParseInt(line[4:], 10, 64)
		case strings.HasPrefix(line, "event: "):
			cur.typ = line[7:]
		case line == "":
			if cur.typ != "" && cur.typ != "ping" {
				out = append(out, cur)
			}
			cur = sseEvent{}
		}
	}
	return out, 200
}

func TestCreateSessionAndRunTurn(t *testing.T) {
	e := newEnv(t)
	id := e.session(t, "key-a")
	if res, _ := e.do(t, "POST", "/v1/sessions/"+id+"/messages", "key-a", `{"content":"hello"}`); res.StatusCode != 202 {
		t.Fatalf("message: %d", res.StatusCode)
	}
	evs, _ := e.stream(t, id, "", 4)
	var types []string
	for _, ev := range evs {
		types = append(types, ev.typ)
	}
	if strings.Join(types, ",") != "USER_MESSAGE,MODEL_REQUESTED,MODEL_RESPONDED,ASSISTANT_DONE" {
		t.Fatalf("events = %v", types)
	}
	_, got := e.do(t, "GET", "/v1/sessions/"+id, "key-a", "")
	if got["status"] != "idle" || got["last_seq"] != float64(4) {
		t.Fatalf("session = %v", got)
	}
}

func TestUnauthorized401(t *testing.T) {
	e := newEnv(t)
	for _, key := range []string{"", "wrong"} {
		res, out := e.do(t, "POST", "/v1/sessions", key, `{}`)
		if res.StatusCode != 401 || out["type"] != "error" {
			t.Fatalf("key %q: %d %v", key, res.StatusCode, out)
		}
	}
}

func TestBearerAuthAccepted(t *testing.T) {
	e := newEnv(t)
	req, _ := http.NewRequest("POST", e.srv.URL+"/v1/sessions", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer key-a")
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 201 {
		t.Fatalf("%v %v", res.StatusCode, err)
	}
	res.Body.Close()
}

func TestInvalidSessionBody400(t *testing.T) {
	e := newEnv(t)
	for _, body := range []string{`{"tools":["rm"]}`, `{"allow":["nospace"]}`, `{"integrations":["../x"]}`, `not json`} {
		if res, _ := e.do(t, "POST", "/v1/sessions", "key-a", body); res.StatusCode != 400 {
			t.Fatalf("%s: %d", body, res.StatusCode)
		}
	}
}

func TestOtherOrgSession404(t *testing.T) {
	e := newEnv(t)
	id := e.session(t, "key-a")
	for _, p := range []string{"GET /v1/sessions/" + id, "POST /v1/sessions/" + id + "/messages", "POST /v1/sessions/" + id + "/cancel", "GET /v1/sessions/" + id + "/events"} {
		m, path, _ := strings.Cut(p, " ")
		if res, _ := e.do(t, m, path, "key-b", `{"content":"x"}`); res.StatusCode != 404 {
			t.Fatalf("%s: %d", p, res.StatusCode)
		}
	}
	if res, _ := e.do(t, "GET", "/v1/sessions/not-a-uuid", "key-a", ""); res.StatusCode != 404 {
		t.Fatalf("bad id: %d", res.StatusCode)
	}
}

func TestConcurrentMessage409(t *testing.T) {
	e := newEnv(t)
	e.gate = make(chan struct{})
	defer close(e.gate)
	id := e.session(t, "key-a")
	if res, _ := e.do(t, "POST", "/v1/sessions/"+id+"/messages", "key-a", `{"content":"one"}`); res.StatusCode != 202 {
		t.Fatal(res.StatusCode)
	}
	if res, out := e.do(t, "POST", "/v1/sessions/"+id+"/messages", "key-a", `{"content":"two"}`); res.StatusCode != 409 {
		t.Fatalf("%d %v", res.StatusCode, out)
	}
	if res, _ := e.do(t, "POST", "/v1/sessions/"+id+"/messages", "key-a", `{"content":""}`); res.StatusCode != 400 {
		t.Fatalf("empty content: %d", res.StatusCode)
	}
}

func TestResumeFromLastEventIDWithoutDuplicates(t *testing.T) {
	e := newEnv(t)
	id := e.session(t, "key-a")
	e.do(t, "POST", "/v1/sessions/"+id+"/messages", "key-a", `{"content":"hello"}`)
	first, _ := e.stream(t, id, "", 3)
	if len(first) != 3 || first[2].id != 3 {
		t.Fatalf("first = %v", first)
	}
	next, _ := e.stream(t, id, "3", 1)
	if len(next) != 1 || next[0].id != 4 {
		t.Fatalf("after 3 = %v", next)
	}
	if _, code := e.stream(t, id, "abc", 1); code != 400 {
		t.Fatalf("bad Last-Event-ID: %d", code)
	}
	// Caught up at 4: the next event delivered is the next turn's, once.
	go func() {
		time.Sleep(100 * time.Millisecond)
		e.do(t, "POST", "/v1/sessions/"+id+"/messages", "key-a", `{"content":"again"}`)
	}()
	live, _ := e.stream(t, id, "4", 2)
	if len(live) != 2 || live[0].id != 5 || live[1].id != 6 {
		t.Fatalf("live = %v", live)
	}
}

func TestCancelEndpoint(t *testing.T) {
	e := newEnv(t)
	e.gate = make(chan struct{})
	defer close(e.gate)
	id := e.session(t, "key-a")
	e.do(t, "POST", "/v1/sessions/"+id+"/messages", "key-a", `{"content":"hello"}`)
	deadline := time.Now().Add(2 * time.Second)
	for {
		evs, _ := e.log.Events(context.Background(), id, 0)
		if len(evs) >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	res, out := e.do(t, "POST", "/v1/sessions/"+id+"/cancel", "key-a", "")
	if res.StatusCode != 200 || out["status"] != "cancelled" {
		t.Fatalf("cancel: %d %v", res.StatusCode, out)
	}
	if res, _ := e.do(t, "POST", "/v1/sessions/"+id+"/messages", "key-a", `{"content":"more"}`); res.StatusCode != 409 {
		t.Fatalf("message after cancel: %d", res.StatusCode)
	}
}

func TestIntegrationPutForwardsToVault(t *testing.T) {
	e := newEnv(t)
	if res, _ := e.do(t, "PUT", "/v1/integrations/fakeapi", "key-a", `{"token":"ghp_x"}`); res.StatusCode != 204 {
		t.Fatalf("put: %d", res.StatusCode)
	}
	got, _ := e.vaultH.Load().(string)
	if got != `PUT /secrets/org-a/fakeapi Bearer agentd-secret {"token":"ghp_x"}` {
		t.Fatalf("vault saw %q", got)
	}
	if res, _ := e.do(t, "PUT", "/v1/integrations/fakeapi", "key-a", `{"token":""}`); res.StatusCode != 400 {
		t.Fatalf("empty token: %d", res.StatusCode)
	}
	if res, _ := e.do(t, "GET", "/v1/integrations/fakeapi", "key-a", ""); res.StatusCode == 200 {
		t.Fatal("secret readable back")
	}
}

type fakeAuth struct {
	platformpb.UnimplementedAuthServer
	calls atomic.Int32
}

func (f *fakeAuth) VerifyKey(_ context.Context, req *platformpb.VerifyKeyRequest) (*platformpb.VerifyKeyResponse, error) {
	f.calls.Add(1)
	if len(req.KeySha256) != 32 {
		return &platformpb.VerifyKeyResponse{}, nil
	}
	if string(req.KeySha256) == string(sha("good")) {
		return &platformpb.VerifyKeyResponse{Valid: true, OrgId: "org-g"}, nil
	}
	return &platformpb.VerifyKeyResponse{Valid: false}, nil
}

func TestGRPCVerifierCaches(t *testing.T) {
	lis, _ := net.Listen("tcp", "127.0.0.1:0")
	gs := grpc.NewServer()
	fa := &fakeAuth{}
	platformpb.RegisterAuthServer(gs, fa)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	v, err := NewGRPCVerifier(lis.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if org, err := v.Verify(ctx, "good"); err != nil || org != "org-g" {
			t.Fatalf("%q %v", org, err)
		}
		if _, err := v.Verify(ctx, "bad"); err != ErrInvalidKey {
			t.Fatalf("bad key: %v", err)
		}
	}
	if fa.calls.Load() != 2 {
		t.Fatalf("auth called %d times, want 2 (one per key)", fa.calls.Load())
	}
	v.now = func() time.Time { return time.Now().Add(45 * time.Second) } // negative entry (30 s) expired, positive (60 s) not
	_, _ = v.Verify(ctx, "good")
	_, _ = v.Verify(ctx, "bad")
	if fa.calls.Load() != 3 {
		t.Fatalf("auth called %d times, want 3", fa.calls.Load())
	}
}
