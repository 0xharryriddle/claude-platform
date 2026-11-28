// Package tools defines the agent's tools and runs them inside a sandbox box.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"platform/agents/agentd/model"
	"platform/agents/agentd/sandbox"
)

var all = []model.ToolDef{
	{Name: "bash", Description: "Run a shell command in /workspace and return its combined output.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`)},
	{Name: "read_file", Description: "Read a file under /workspace.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
	{Name: "write_file", Description: "Write a file under /workspace, replacing it.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}`)},
	{Name: "http_request", Description: "Make an HTTPS request through the egress proxy; only allowlisted endpoints succeed.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"method":{"type":"string"},"url":{"type":"string"},"body":{"type":"string"}},"required":["method","url"]}`)},
}

// Definitions returns the definitions of the enabled tools, in a fixed order.
func Definitions(enabled []string) []model.ToolDef {
	var out []model.ToolDef
	for _, d := range all {
		if Enabled(enabled, d.Name) {
			out = append(out, d)
		}
	}
	return out
}

func Enabled(enabled []string, name string) bool {
	for _, e := range enabled {
		if e == name {
			return true
		}
	}
	return false
}

type Runner struct {
	Box     sandbox.Box
	Timeout time.Duration
}

// Run executes one tool call. Failures are returned as (message, true): the
// model reads them like any other result.
func (r Runner) Run(ctx context.Context, call model.Block, idemKey, traceparent string) (string, bool) {
	var in struct{ Command, Path, Content, Method, URL, Body string }
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return "invalid tool input: " + err.Error(), true
	}
	env := map[string]string{"TRACEPARENT": traceparent}
	switch call.Name {
	case "bash":
		if strings.TrimSpace(in.Command) == "" {
			return "invalid tool input: command is required", true
		}
		return r.exec(ctx, in.Command, env)
	case "read_file":
		data, err := r.Box.ReadFile(ctx, in.Path)
		if err != nil {
			return err.Error(), true
		}
		out, _ := sandbox.TruncateOutput(data, sandbox.MaxOutput)
		return out, false
	case "write_file":
		if in.Path == "" {
			return "invalid tool input: path is required", true
		}
		if err := r.Box.WriteFile(ctx, in.Path, []byte(in.Content)); err != nil {
			return err.Error(), true
		}
		return fmt.Sprintf("wrote %d bytes to %s", len(in.Content), in.Path), false
	case "http_request":
		if in.Method == "" || in.URL == "" {
			return "invalid tool input: method and url are required", true
		}
		// Arguments travel by environment, never spliced into the shell line.
		env["HTTP_METHOD"], env["HTTP_URL"], env["HTTP_BODY"] = strings.ToUpper(in.Method), in.URL, in.Body
		env["IDEMPOTENCY_KEY"] = idemKey
		return r.exec(ctx, `http-request "$HTTP_METHOD" "$HTTP_URL" "$HTTP_BODY"`, env)
	}
	return fmt.Sprintf("tool %q is not available", call.Name), true
}

func (r Runner) exec(ctx context.Context, cmd string, env map[string]string) (string, bool) {
	res, err := r.Box.Exec(ctx, cmd, r.Timeout, env)
	if err != nil {
		return "sandbox error: " + err.Error(), true
	}
	switch {
	case res.TimedOut:
		return res.Output + fmt.Sprintf("\n[timed out after %s]", r.Timeout), true
	case res.ExitCode != 0:
		return res.Output + fmt.Sprintf("\n[exit code %d]", res.ExitCode), true
	}
	return res.Output, false
}
