package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"platform/agents/agentd/model"
	"platform/agents/agentd/sandbox"
)

func box(t *testing.T, h map[string]func(string) sandbox.ExecResult) (*sandbox.Memory, Runner) {
	sb := sandbox.NewMemory(h)
	b, _ := sb.Acquire(context.Background(), "s", nil)
	return sb, Runner{Box: b, Timeout: time.Second}
}

func call(name, input string) model.Block {
	return model.Block{Type: "tool_use", ID: "t", Name: name, Input: json.RawMessage(input)}
}

func TestDefinitionsOnlyEnabled(t *testing.T) {
	defs := Definitions([]string{"bash", "http_request", "nope"})
	if len(defs) != 2 || defs[0].Name != "bash" || !json.Valid(defs[1].InputSchema) {
		t.Fatalf("defs = %+v", defs)
	}
}

func TestWriteThenReadFile(t *testing.T) {
	_, r := box(t, nil)
	if out, isErr := r.Run(context.Background(), call("write_file", `{"path":"a.txt","content":"hi"}`), "", ""); isErr {
		t.Fatal(out)
	}
	if out, isErr := r.Run(context.Background(), call("read_file", `{"path":"/workspace/a.txt"}`), "", ""); isErr || out != "hi" {
		t.Fatalf("%q %v", out, isErr)
	}
	if _, isErr := r.Run(context.Background(), call("read_file", `{"path":"../../etc/passwd"}`), "", ""); !isErr {
		t.Fatal("escape not reported")
	}
}

func TestBashExitCodeAndTimeoutAreErrors(t *testing.T) {
	_, r := box(t, map[string]func(string) sandbox.ExecResult{
		"false": func(string) sandbox.ExecResult { return sandbox.ExecResult{Output: "x", ExitCode: 2} },
		"sleep": func(string) sandbox.ExecResult { time.Sleep(time.Second); return sandbox.ExecResult{} },
	})
	if out, isErr := r.Run(context.Background(), call("bash", `{"command":"false"}`), "", ""); !isErr || !strings.Contains(out, "exit code 2") {
		t.Fatalf("%q %v", out, isErr)
	}
	r.Timeout = 10 * time.Millisecond
	if out, isErr := r.Run(context.Background(), call("bash", `{"command":"sleep 5"}`), "", ""); !isErr || !strings.Contains(out, "timed out") {
		t.Fatalf("%q %v", out, isErr)
	}
}

func TestHTTPRequestPassesArgumentsByEnvironment(t *testing.T) {
	var cmd string
	sb, r := box(t, map[string]func(string) sandbox.ExecResult{
		"http-request": func(c string) sandbox.ExecResult { cmd = c; return sandbox.ExecResult{Output: "HTTP 201\n"} },
	})
	body := `{"title":"a'; rm -rf / #"}`
	in, _ := json.Marshal(map[string]string{"method": "POST", "url": "https://x/y", "body": body})
	if out, isErr := r.Run(context.Background(), call("http_request", string(in)), "s:4", "00-abc"); isErr {
		t.Fatal(out)
	}
	env := sb.Box("s").LastEnv
	if strings.Contains(cmd, "rm -rf") || env["HTTP_BODY"] != body || env["IDEMPOTENCY_KEY"] != "s:4" || env["TRACEPARENT"] != "00-abc" {
		t.Fatalf("cmd=%q env=%v", cmd, env)
	}
}

func TestBadInputIsError(t *testing.T) {
	_, r := box(t, nil)
	if _, isErr := r.Run(context.Background(), call("bash", `{"command":""}`), "", ""); !isErr {
		t.Fatal("empty command accepted")
	}
	if _, isErr := r.Run(context.Background(), call("http_request", `{"method":"POST"}`), "", ""); !isErr {
		t.Fatal("missing url accepted")
	}
}
