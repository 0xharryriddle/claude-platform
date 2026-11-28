// Package loop runs one agent turn durably: every step is appended to the
// event log before or after it happens, so any worker can resume a turn from
// the log alone (spec §5.3, recovery table §5.4).
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"platform/agents/agentd/eventlog"
	"platform/agents/agentd/model"
	"platform/agents/agentd/sandbox"
	"platform/agents/agentd/tools"
	"platform/agents/shared/otelx"
	"platform/agents/shared/token"
)

type Limits struct {
	MaxModelCalls int
	ToolTimeout   time.Duration
	TurnTimeout   time.Duration
}

var DefaultLimits = Limits{MaxModelCalls: 25, ToolTimeout: 120 * time.Second, TurnTimeout: 15 * time.Minute}

const (
	mayHaveRun    = "the previous worker stopped while this command ran; it may or may not have completed"
	workspaceLost = "[note: the sandbox was recreated; files written earlier in this session are gone]\n"
)

type Runner struct {
	Log      eventlog.Log
	Model    *model.Client
	Sandbox  sandbox.Sandbox
	Limits   Limits
	Tracer   trace.Tracer
	TokenKey []byte
	LeaseTTL time.Duration
	ProxyURL string // egress proxy, e.g. http://egress:8300; the sandbox token is added as its password
}

type intent struct {
	ToolUseID      string          `json:"tool_use_id"`
	Name           string          `json:"name"`
	Input          json.RawMessage `json:"input"`
	IdempotencyKey string          `json:"idempotency_key"`
}

type result struct {
	ToolUseID string `json:"tool_use_id"`
	Output    string `json:"output"`
	IsError   bool   `json:"is_error"`
}

// turn is the state of one session's current turn, rebuilt from the log.
type turn struct {
	r        *Runner
	sid      string
	epoch    int64
	tools    []string
	system   string
	seq      int64
	msgs     []model.Message
	calls    int               // MODEL_REQUESTED events in this turn
	unanswer bool              // last event is MODEL_REQUESTED
	pending  []model.Block     // tool uses of the last response
	intents  map[string]intent // tool_use_id → intent without a result
	results  map[string]bool   // tool_use_id → has a result
	usedBox  bool              // the session ran tools before (a new box means a lost workspace)
	box      sandbox.Box
	finished bool
}

// RunTurn drives the session's turn to ASSISTANT_DONE or FAILED. It returns
// eventlog.ErrConflict unchanged when another worker fenced this one out, and
// the context error when ctx is cancelled (nothing is written then).
func (r *Runner) RunTurn(ctx context.Context, sid string, epoch int64) error {
	ctx, span := r.Tracer.Start(ctx, "agent turn", trace.WithAttributes(
		attribute.String(otelx.SpanType, otelx.Agent), attribute.String("session.id", sid)))
	defer span.End()
	turnCtx, cancel := context.WithTimeout(ctx, r.Limits.TurnTimeout)
	defer cancel()

	err := r.runTurn(turnCtx, sid, epoch)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		t, rerr := r.load(ctx, sid, epoch)
		if rerr != nil {
			return rerr
		}
		err = t.fail(ctx, fmt.Sprintf("turn time limit (%s) reached", r.Limits.TurnTimeout))
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

func (r *Runner) load(ctx context.Context, sid string, epoch int64) (*turn, error) {
	sess, err := r.Log.Session(ctx, sid)
	if err != nil {
		return nil, err
	}
	evs, err := r.Log.Events(ctx, sid, 0)
	if err != nil {
		return nil, err
	}
	t := &turn{r: r, sid: sid, epoch: epoch, tools: sess.Config.Tools, system: sess.Config.System}
	t.rebuild(evs)
	return t, nil
}

func (r *Runner) runTurn(ctx context.Context, sid string, epoch int64) error {
	t, err := r.load(ctx, sid, epoch)
	if err != nil || t.finished {
		return err
	}
	if err := r.Log.SetStatus(ctx, sid, eventlog.StatusRunning); err != nil {
		return err
	}
	for {
		if len(t.pending) == 0 {
			if t.calls >= r.Limits.MaxModelCalls {
				return t.fail(ctx, fmt.Sprintf("model call limit (%d) reached", r.Limits.MaxModelCalls))
			}
			resp, err := t.callModel(ctx)
			var me *modelError
			if errors.As(err, &me) {
				return t.fail(ctx, "model error: "+me.err.Error())
			}
			if err != nil {
				return err
			}
			t.pending = resp.ToolUses()
			if len(t.pending) == 0 {
				return t.done(ctx, resp)
			}
		}
		for _, call := range t.pending {
			if t.results[call.ID] {
				continue
			}
			if err := t.runTool(ctx, call); err != nil {
				return err
			}
		}
		t.pending = nil
	}
}

// rebuild replays the log into the conversation and the current turn's state.
func (t *turn) rebuild(evs []eventlog.Event) {
	for _, e := range evs {
		t.seq = e.Seq
		t.unanswer = e.Type == eventlog.TypeModelRequested
		t.finished = eventlog.Finished(e.Type)
		switch e.Type {
		case eventlog.TypeUserMessage:
			var p struct{ Content string }
			_ = json.Unmarshal(e.Payload, &p)
			t.msgs = append(t.msgs, model.UserText(p.Content))
			t.calls, t.pending = 0, nil
		case eventlog.TypeModelRequested:
			t.calls++
		case eventlog.TypeModelResponded:
			var resp model.Response
			_ = json.Unmarshal(e.Payload, &resp)
			t.msgs = append(t.msgs, model.Message{Role: "assistant", Content: resp.Content})
			t.pending = resp.ToolUses()
			t.intents, t.results = map[string]intent{}, map[string]bool{}
		case eventlog.TypeToolIntent:
			var in intent
			_ = json.Unmarshal(e.Payload, &in)
			t.intents[in.ToolUseID] = in
			t.usedBox = true
		case eventlog.TypeToolResult:
			var res result
			_ = json.Unmarshal(e.Payload, &res)
			delete(t.intents, res.ToolUseID)
			t.results[res.ToolUseID] = true
			t.addResult(res)
		}
	}
}

func (t *turn) addResult(res result) {
	b := model.Block{Type: "tool_result", ToolUseID: res.ToolUseID, Content: res.Output, IsError: res.IsError}
	if n := len(t.msgs); n > 0 && t.msgs[n-1].Role == "user" && t.msgs[n-1].Content[0].Type == "tool_result" {
		t.msgs[n-1].Content = append(t.msgs[n-1].Content, b)
		return
	}
	t.msgs = append(t.msgs, model.Message{Role: "user", Content: []model.Block{b}})
}

func (t *turn) append(ctx context.Context, typ string, payload any) error {
	if err := t.r.Log.Append(ctx, t.sid, t.seq+1, t.epoch, typ, payload); err != nil {
		return err
	}
	t.seq++
	return nil
}

type modelError struct{ err error }

func (e *modelError) Error() string { return e.err.Error() }

func (t *turn) callModel(ctx context.Context) (model.Response, error) {
	if !t.unanswer { // a MODEL_REQUESTED left by a crashed worker is reused
		if err := t.append(ctx, eventlog.TypeModelRequested, map[string]int{"call": t.calls + 1}); err != nil {
			return model.Response{}, err
		}
		t.calls++
	}
	t.unanswer = true
	ctx, span := t.r.Tracer.Start(ctx, "chat model", trace.WithAttributes(attribute.String(otelx.SpanType, otelx.ChatModel)))
	defer span.End()
	resp, err := t.r.Model.Create(ctx, model.Request{System: t.system, Messages: t.msgs, Tools: tools.Definitions(t.tools)})
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		if ctx.Err() != nil {
			return resp, ctx.Err()
		}
		return resp, &modelError{err}
	}
	span.SetAttributes(attribute.Int("gen_ai.usage.input_tokens", resp.Usage.InputTokens),
		attribute.Int("gen_ai.usage.output_tokens", resp.Usage.OutputTokens))
	if err := t.append(ctx, eventlog.TypeModelResponded, resp); err != nil {
		return resp, err
	}
	t.unanswer = false
	t.msgs = append(t.msgs, model.Message{Role: "assistant", Content: resp.Content})
	t.intents, t.results = map[string]intent{}, map[string]bool{}
	return resp, nil
}

func (t *turn) runTool(ctx context.Context, call model.Block) error {
	in, recovering := t.intents[call.ID]
	if recovering && in.Name != "http_request" {
		return t.record(ctx, result{ToolUseID: call.ID, Output: mayHaveRun, IsError: true})
	}
	if !recovering {
		in = intent{ToolUseID: call.ID, Name: call.Name, Input: call.Input, IdempotencyKey: fmt.Sprintf("%s:%d", t.sid, t.seq+1)}
		if err := t.append(ctx, eventlog.TypeToolIntent, in); err != nil {
			return err
		}
	}
	if !tools.Enabled(t.tools, call.Name) {
		return t.record(ctx, result{ToolUseID: call.ID, Output: fmt.Sprintf("tool %q is not available in this session", call.Name), IsError: true})
	}
	note, err := t.ensureBox(ctx)
	if err != nil {
		return t.record(ctx, result{ToolUseID: call.ID, Output: "sandbox unavailable: " + err.Error(), IsError: true})
	}
	ctx, span := t.r.Tracer.Start(ctx, "tool "+call.Name, trace.WithAttributes(
		attribute.String(otelx.SpanType, otelx.Tool), attribute.String("tool.name", call.Name)))
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	out, isErr := tools.Runner{Box: t.box, Timeout: t.r.Limits.ToolTimeout}.Run(ctx, call, in.IdempotencyKey, carrier.Get("traceparent"))
	if isErr {
		span.SetStatus(codes.Error, "tool reported an error")
	}
	span.End()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return t.record(ctx, result{ToolUseID: call.ID, Output: note + out, IsError: isErr})
}

func (t *turn) record(ctx context.Context, res result) error {
	if err := t.append(ctx, eventlog.TypeToolResult, res); err != nil {
		return err
	}
	t.results[res.ToolUseID] = true
	delete(t.intents, res.ToolUseID)
	t.addResult(res)
	t.usedBox = true
	return nil
}

// ensureBox reuses the session's live container or creates one; a new
// container for a session that already ran tools means its files are gone.
func (t *turn) ensureBox(ctx context.Context) (string, error) {
	if t.box != nil {
		return "", nil
	}
	env, err := t.sandboxEnv()
	if err != nil {
		return "", err
	}
	if box, ok := t.r.Sandbox.FindAlive(ctx, t.sid); ok {
		box.SetEnv(env)
		t.box = box
		return "", nil
	}
	box, err := t.r.Sandbox.Acquire(ctx, t.sid, env)
	if err != nil {
		return "", err
	}
	t.box = box
	if t.usedBox {
		return workspaceLost, nil
	}
	return "", nil
}

func (t *turn) sandboxEnv() (map[string]string, error) {
	tok := token.Sign(t.r.TokenKey, t.sid, time.Now().Add(t.r.LeaseTTL+t.r.Limits.TurnTimeout))
	env := map[string]string{"SANDBOX_TOKEN": tok}
	if t.r.ProxyURL != "" {
		u, err := url.Parse(t.r.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("proxy url: %w", err)
		}
		u.User = url.UserPassword("sbx", tok)
		env["HTTPS_PROXY"], env["HTTP_PROXY"] = u.String(), u.String()
		env["https_proxy"], env["http_proxy"] = u.String(), u.String()
	}
	return env, nil
}

func (t *turn) done(ctx context.Context, resp model.Response) error {
	var text []string
	for _, b := range resp.Content {
		if b.Type == "text" {
			text = append(text, b.Text)
		}
	}
	if err := t.append(ctx, eventlog.TypeAssistantDone, map[string]string{"text": strings.Join(text, "")}); err != nil {
		return err
	}
	return t.end(ctx, eventlog.StatusIdle)
}

func (t *turn) fail(ctx context.Context, reason string) error {
	if err := t.append(ctx, eventlog.TypeFailed, map[string]string{"reason": reason}); err != nil {
		return err
	}
	return t.end(ctx, eventlog.StatusFailed)
}

func (t *turn) end(ctx context.Context, status string) error {
	if err := t.r.Log.SetStatus(ctx, t.sid, status); err != nil {
		return err
	}
	return t.r.Log.Release(ctx, t.sid, t.epoch)
}
