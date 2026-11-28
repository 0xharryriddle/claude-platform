package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"platform/agents/shared/testenv"
)

const testNet = "agents-test-sandbox-net"

func dockerSandbox(t *testing.T) *Docker {
	t.Helper()
	testenv.RequireDocker(t)
	if out, err := exec.Command("docker", "build", "-q", "-t", "agents-sandbox", "../../sandbox").CombinedOutput(); err != nil {
		t.Fatalf("build image: %v\n%s", err, out)
	}
	_ = exec.Command("docker", "network", "create", "--internal", testNet).Run() // exists is fine
	d := NewDocker(DockerConfig{Image: "agents-sandbox", Network: testNet, Warm: 1})
	t.Cleanup(func() { d.Close(context.Background()) })
	return d
}

func acquire(t *testing.T, d *Docker) Box {
	t.Helper()
	id := "test-" + strings.ReplaceAll(t.Name(), "/", "-") + "-" + time.Now().Format("150405.000")
	box, err := d.Acquire(context.Background(), strings.ToLower(id), map[string]string{"FOO": "bar"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = box.Destroy(context.Background()) })
	return box
}

func run(t *testing.T, box Box, cmd string) ExecResult {
	t.Helper()
	res, err := box.Exec(context.Background(), cmd, 20*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestDockerRootIsReadOnly(t *testing.T) {
	box := acquire(t, dockerSandbox(t))
	if res := run(t, box, "touch /etc/x"); res.ExitCode == 0 {
		t.Fatal("wrote to the root filesystem")
	}
	if res := run(t, box, "id -u"); strings.TrimSpace(res.Output) != "1000" {
		t.Fatalf("runs as uid %q, want 1000", res.Output)
	}
}

func TestDockerWorkspaceWritable(t *testing.T) {
	box := acquire(t, dockerSandbox(t))
	ctx := context.Background()
	if err := box.WriteFile(ctx, "dir/hello.py", []byte("print('hi from sandbox')\n")); err != nil {
		t.Fatal(err)
	}
	if res := run(t, box, "python3 dir/hello.py && echo $FOO"); res.Output != "hi from sandbox\nbar\n" {
		t.Fatalf("output = %q", res.Output)
	}
	if b, err := box.ReadFile(ctx, "dir/hello.py"); err != nil || !strings.Contains(string(b), "hi from sandbox") {
		t.Fatalf("read = %q %v", b, err)
	}
}

func TestDockerNoInternet(t *testing.T) {
	box := acquire(t, dockerSandbox(t))
	if res := run(t, box, "curl -sS -m 3 https://example.com"); res.ExitCode == 0 {
		t.Fatalf("reached the Internet: %q", res.Output)
	}
}

func TestDockerTimeoutKills(t *testing.T) {
	box := acquire(t, dockerSandbox(t))
	start := time.Now()
	res, err := box.Exec(context.Background(), "sleep 30", time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || time.Since(start) > 10*time.Second {
		t.Fatalf("timeout = %+v after %v", res, time.Since(start))
	}
	// PID 1 is the container's own `sleep infinity`; look only for the timed-out command
	if r := run(t, box, "ps -eo args | grep -cx 'sleep 30' || true"); strings.TrimSpace(r.Output) != "0" {
		t.Fatalf("command still running in the container: %q", r.Output)
	}
}

func TestDockerSymlinkEscapeRefused(t *testing.T) {
	box := acquire(t, dockerSandbox(t))
	run(t, box, "ln -s /etc /workspace/etc-link")
	if _, err := box.ReadFile(context.Background(), "etc-link/passwd"); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("symlink escape read: %v", err)
	}
	if err := box.WriteFile(context.Background(), "etc-link/x", []byte("x")); !errors.Is(err, ErrOutsideWorkspace) {
		t.Fatalf("symlink escape write: %v", err)
	}
}

func TestDockerFindAlive(t *testing.T) {
	d := dockerSandbox(t)
	box := acquire(t, d)
	_ = box
	name := box.(*dockerBox).name
	sid := strings.TrimPrefix(name, "agents-sbx-")
	if _, ok := d.FindAlive(context.Background(), sid); !ok {
		t.Fatal("running box not found")
	}
	_ = box.Destroy(context.Background())
	if _, ok := d.FindAlive(context.Background(), sid); ok {
		t.Fatal("destroyed box found")
	}
}

func TestMain(m *testing.M) { os.Exit(m.Run()) }

// The docker CLI is itself instrumented with OpenTelemetry; agentd's OTEL_*
// settings must not reach it, or its diagnostics land in tool output.
func TestDockerOutputFreeOfCLIDiagnostics(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "127.0.0.1:4317")
	box := acquire(t, dockerSandbox(t))
	if res := run(t, box, "echo hi"); res.Output != "hi\n" {
		t.Fatalf("output = %q", res.Output)
	}
}
