package sandbox

import (
	"context"
	"strings"
	"sync"
	"time"
)

// Memory is an in-process sandbox for tests: commands are dispatched to
// handlers by their first word; files live in a map.
type Memory struct {
	handlers map[string]func(cmd string) ExecResult
	mu       sync.Mutex
	boxes    map[string]*memoryBox
}

func NewMemory(handlers map[string]func(cmd string) ExecResult) *Memory {
	return &Memory{handlers: handlers, boxes: map[string]*memoryBox{}}
}

func (m *Memory) Acquire(_ context.Context, sessionID string, env map[string]string) (Box, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := &memoryBox{sb: m, files: map[string][]byte{}, env: env, alive: true}
	m.boxes[sessionID] = b
	return b, nil
}

func (m *Memory) FindAlive(_ context.Context, sessionID string) (Box, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.boxes[sessionID]
	if !ok || !b.isAlive() {
		return nil, false
	}
	return b, true
}

// Box returns the session's box (tests inspect files and environment).
func (m *Memory) Box(sessionID string) *memoryBox {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.boxes[sessionID]
}

type memoryBox struct {
	sb      *Memory
	mu      sync.Mutex
	files   map[string][]byte
	env     map[string]string
	LastEnv map[string]string
	alive   bool
}

func (b *memoryBox) isAlive() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.alive
}

func (b *memoryBox) Exec(ctx context.Context, cmd string, timeout time.Duration, env map[string]string) (ExecResult, error) {
	b.mu.Lock()
	b.LastEnv = merge(b.env, env)
	b.mu.Unlock()
	name, _, _ := strings.Cut(strings.TrimSpace(cmd), " ")
	h, ok := b.sb.handlers[name]
	if !ok {
		return ExecResult{Output: name + ": command not found\n", ExitCode: 127}, nil
	}
	done := make(chan ExecResult, 1)
	go func() { done <- h(cmd) }()
	select {
	case res := <-done:
		res.Output, res.Truncated = TruncateOutput([]byte(res.Output), MaxOutput)
		return res, nil
	case <-time.After(timeout):
		return ExecResult{TimedOut: true, ExitCode: 137}, nil
	case <-ctx.Done():
		return ExecResult{}, ctx.Err()
	}
}

func (b *memoryBox) ReadFile(_ context.Context, p string) ([]byte, error) {
	full, err := ResolveInWorkspace(Workspace, p)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.files[full]
	if !ok {
		return nil, &fileError{full}
	}
	return data, nil
}

func (b *memoryBox) WriteFile(_ context.Context, p string, data []byte) error {
	full, err := ResolveInWorkspace(Workspace, p)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.files[full] = append([]byte(nil), data...)
	return nil
}

func (b *memoryBox) Alive(context.Context) bool { return b.isAlive() }

func (b *memoryBox) Destroy(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.alive = false
	return nil
}

func (b *memoryBox) SetEnv(env map[string]string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.env = env
}

type fileError struct{ path string }

func (e *fileError) Error() string { return e.path + ": no such file" }

// Env returns the environment of the last Exec, safe to call while commands run.
func (b *memoryBox) Env() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.LastEnv
}
