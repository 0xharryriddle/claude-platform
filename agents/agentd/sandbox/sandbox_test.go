package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestResolveInWorkspace(t *testing.T) {
	ok := map[string]string{
		"report.py":    "/workspace/report.py",
		"a/b/../c.txt": "/workspace/a/c.txt",
		"/workspace/x": "/workspace/x",
		"./x":          "/workspace/x",
	}
	for in, want := range ok {
		got, err := ResolveInWorkspace("/workspace", in)
		if err != nil || got != want {
			t.Errorf("%q → %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"../etc/passwd", "/etc/passwd", "a/../../x", "/workspace/../x", "/workspacex/y", ""} {
		if _, err := ResolveInWorkspace("/workspace", bad); !errors.Is(err, ErrOutsideWorkspace) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func FuzzResolveInWorkspace(f *testing.F) {
	for _, s := range []string{"x", "../x", "/workspace/a", "a/../../b", "//", "\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		got, err := ResolveInWorkspace("/workspace", p)
		if err == nil && got != "/workspace" && !strings.HasPrefix(got, "/workspace/") {
			t.Fatalf("%q resolved outside the workspace: %q", p, got)
		}
	})
}

func TestTruncateOutput(t *testing.T) {
	s, cut := TruncateOutput([]byte("hello"), 64)
	if s != "hello" || cut {
		t.Fatalf("short = %q %v", s, cut)
	}
	s, cut = TruncateOutput([]byte(strings.Repeat("ệ", 30)), 10)
	if !cut || !utf8.ValidString(s) || !strings.HasSuffix(s, TruncationMarker) {
		t.Fatalf("long = %q %v", s, cut)
	}
}

// Review focus 2: huge or binary output is capped and stored as valid UTF-8.
func TestExecOutputTruncatedAndValidUTF8(t *testing.T) {
	big := append([]byte(strings.Repeat("a", 200<<10)), 0xff, 0xfe)
	sb := NewMemory(map[string]func(string) ExecResult{
		"dump": func(string) ExecResult { return ExecResult{Output: string(big)} },
	})
	box, _ := sb.Acquire(context.Background(), "s1", nil)
	res, err := box.Exec(context.Background(), "dump", time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || !utf8.ValidString(res.Output) || len(res.Output) > MaxOutput+len(TruncationMarker) {
		t.Fatalf("truncated=%v valid=%v len=%d", res.Truncated, utf8.ValidString(res.Output), len(res.Output))
	}
}

func TestMemoryBox(t *testing.T) {
	ctx := context.Background()
	sb := NewMemory(map[string]func(string) ExecResult{
		"echo":  func(cmd string) ExecResult { return ExecResult{Output: strings.TrimPrefix(cmd, "echo ") + "\n"} },
		"sleep": func(string) ExecResult { time.Sleep(time.Second); return ExecResult{} },
	})
	box, err := sb.Acquire(ctx, "s1", map[string]string{"SANDBOX_TOKEN": "t"})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := box.Exec(ctx, "echo hi", time.Second, nil); res.Output != "hi\n" || res.ExitCode != 0 {
		t.Fatalf("echo = %+v", res)
	}
	if res, _ := box.Exec(ctx, "nope", time.Second, nil); res.ExitCode != 127 {
		t.Fatalf("unknown = %+v", res)
	}
	if res, _ := box.Exec(ctx, "sleep", 50*time.Millisecond, nil); !res.TimedOut {
		t.Fatalf("timeout = %+v", res)
	}
	if err := box.WriteFile(ctx, "a.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if b, err := box.ReadFile(ctx, "/workspace/a.txt"); err != nil || string(b) != "x" {
		t.Fatalf("read = %q %v", b, err)
	}
	if err := box.WriteFile(ctx, "../x", []byte("x")); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("escape = %v", err)
	}
	if again, ok := sb.FindAlive(ctx, "s1"); !ok || again == nil {
		t.Fatal("FindAlive lost the box")
	}
	_ = box.Destroy(ctx)
	if box.Alive(ctx) {
		t.Fatal("alive after destroy")
	}
}
