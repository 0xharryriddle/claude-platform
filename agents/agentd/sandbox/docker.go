package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DockerConfig: container limits follow spec §6.
type DockerConfig struct {
	Image   string // "agents-sandbox"
	Network string // internal network: no route out, egress is the only peer
	CAFile  string // development CA the sandbox trusts (mounted read-only)
	Warm    int    // pre-started containers
	CPUs    string // "1"
	Memory  string // "512m"
	PIDs    int    // 256
}

// Docker drives the docker CLI. Containers start "warm" without any session
// data; Acquire renames one to agents-sbx-<session> and remembers the
// session environment, which every exec passes with -e.
type Docker struct {
	cfg    DockerConfig
	mu     sync.Mutex
	warm   []string
	closed bool
}

const namePrefix = "agents-sbx-"

func NewDocker(cfg DockerConfig) *Docker {
	if cfg.CPUs == "" {
		cfg.CPUs = "1"
	}
	if cfg.Memory == "" {
		cfg.Memory = "512m"
	}
	if cfg.PIDs == 0 {
		cfg.PIDs = 256
	}
	return &Docker{cfg: cfg}
}

func docker(ctx context.Context, stdin []byte, args ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = cliEnv()
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out.String(), exit.ExitCode(), nil
	}
	return out.String(), 0, err
}

// cliEnv is agentd's environment minus OTEL_*: the docker CLI is itself
// instrumented and would otherwise write its diagnostics into tool output.
func cliEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "OTEL_") {
			env = append(env, kv)
		}
	}
	return env
}

func randomName() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return namePrefix + "warm-" + hex.EncodeToString(b)
}

func (d *Docker) start(ctx context.Context) (string, error) {
	name := randomName()
	args := []string{"run", "-d", "--name", name,
		"--network", d.cfg.Network,
		"--read-only",
		"--tmpfs", Workspace + ":rw,size=64m,uid=1000,gid=1000,mode=0700",
		"--tmpfs", "/tmp:rw,size=16m",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--cpus", d.cfg.CPUs, "--memory", d.cfg.Memory, "--pids-limit", strconv.Itoa(d.cfg.PIDs),
		"--user", "1000:1000", "--workdir", Workspace,
		"--label", "agents.sandbox=1",
	}
	if d.cfg.CAFile != "" {
		args = append(args, "-v", d.cfg.CAFile+":/etc/agents/ca.pem:ro")
	}
	args = append(args, d.cfg.Image, "sleep", "infinity")
	if out, code, err := docker(ctx, nil, args...); err != nil || code != 0 {
		return "", fmt.Errorf("docker run: %v %s", err, strings.TrimSpace(out))
	}
	return name, nil
}

// Warmup fills the warm pool.
func (d *Docker) Warmup(ctx context.Context) error {
	for {
		d.mu.Lock()
		need := !d.closed && len(d.warm) < d.cfg.Warm
		d.mu.Unlock()
		if !need {
			return nil
		}
		name, err := d.start(ctx)
		if err != nil {
			return err
		}
		d.mu.Lock()
		if d.closed { // closed while starting: do not leak the container
			d.mu.Unlock()
			_, _, _ = docker(context.Background(), nil, "rm", "-f", name)
			return nil
		}
		d.warm = append(d.warm, name)
		d.mu.Unlock()
	}
}

func (d *Docker) Acquire(ctx context.Context, sessionID string, env map[string]string) (Box, error) {
	d.mu.Lock()
	var name string
	if n := len(d.warm); n > 0 {
		name, d.warm = d.warm[n-1], d.warm[:n-1]
	}
	d.mu.Unlock()
	if name == "" {
		var err error
		if name, err = d.start(ctx); err != nil {
			return nil, err
		}
	}
	go func() { _ = d.Warmup(context.Background()) }() // refill in the background
	final := namePrefix + sessionID
	if out, code, err := docker(ctx, nil, "rename", name, final); err != nil || code != 0 {
		_, _, _ = docker(context.Background(), nil, "rm", "-f", name)
		return nil, fmt.Errorf("docker rename: %v %s", err, strings.TrimSpace(out))
	}
	return &dockerBox{name: final, env: env}, nil
}

func (d *Docker) FindAlive(ctx context.Context, sessionID string) (Box, bool) {
	b := &dockerBox{name: namePrefix + sessionID}
	if !b.Alive(ctx) {
		return nil, false
	}
	return b, true
}

// Close removes the warm containers.
func (d *Docker) Close(ctx context.Context) {
	d.mu.Lock()
	warm := d.warm
	d.warm, d.closed = nil, true
	d.mu.Unlock()
	for _, n := range warm {
		_, _, _ = docker(ctx, nil, "rm", "-f", n)
	}
}

type dockerBox struct {
	name string
	mu   sync.Mutex
	env  map[string]string
}

func (b *dockerBox) SetEnv(env map[string]string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.env = env
}

func (b *dockerBox) envArgs(extra map[string]string) []string {
	b.mu.Lock()
	all := merge(b.env, extra)
	b.mu.Unlock()
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var args []string
	for _, k := range keys {
		args = append(args, "-e", k+"="+all[k])
	}
	return args
}

// Exec runs cmd under `timeout -s KILL` inside the container, so a command
// that outlives its budget is killed in the container, not just abandoned.
func (b *dockerBox) Exec(ctx context.Context, cmd string, timeout time.Duration, env map[string]string) (ExecResult, error) {
	secs := strconv.Itoa(int(timeout.Seconds() + 0.999))
	args := append([]string{"exec", "-i", "-w", Workspace}, b.envArgs(env)...)
	args = append(args, b.name, "timeout", "-s", "KILL", secs+"s", "bash", "-c", cmd)
	cctx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()
	out, code, err := docker(cctx, nil, args...)
	if err != nil {
		return ExecResult{}, fmt.Errorf("docker exec: %w", err)
	}
	res := ExecResult{ExitCode: code, TimedOut: code == 137 || code == 124}
	res.Output, res.Truncated = TruncateOutput([]byte(out), MaxOutput)
	return res, nil
}

// confine resolves symlinks inside the container and refuses paths that
// leave /workspace (exit code 3).
const confine = `p=$(realpath -m -- "$1") || exit 3; case "$p" in /workspace|/workspace/*) ;; *) echo "outside workspace" >&2; exit 3;; esac; `

func (b *dockerBox) ReadFile(ctx context.Context, p string) ([]byte, error) {
	full, err := ResolveInWorkspace(Workspace, p)
	if err != nil {
		return nil, err
	}
	out, code, err := docker(ctx, nil, "exec", b.name, "bash", "-c", confine+`cat -- "$p"`, "_", full)
	switch {
	case err != nil:
		return nil, err
	case code == 3:
		return nil, ErrOutsideWorkspace
	case code != 0:
		return nil, fmt.Errorf("read %s: %s", full, strings.TrimSpace(out))
	}
	return []byte(out), nil
}

func (b *dockerBox) WriteFile(ctx context.Context, p string, data []byte) error {
	full, err := ResolveInWorkspace(Workspace, p)
	if err != nil {
		return err
	}
	out, code, err := docker(ctx, data, "exec", "-i", b.name, "bash", "-c",
		confine+`mkdir -p -- "$(dirname -- "$p")" && cat > "$p"`, "_", full)
	switch {
	case err != nil:
		return err
	case code == 3:
		return ErrOutsideWorkspace
	case code != 0:
		return fmt.Errorf("write %s: %s", full, strings.TrimSpace(out))
	}
	return nil
}

func (b *dockerBox) Alive(ctx context.Context) bool {
	out, code, err := docker(ctx, nil, "inspect", "-f", "{{.State.Running}}", b.name)
	return err == nil && code == 0 && strings.TrimSpace(out) == "true"
}

func (b *dockerBox) Destroy(ctx context.Context) error {
	_, _, err := docker(ctx, nil, "rm", "-f", b.name)
	return err
}
