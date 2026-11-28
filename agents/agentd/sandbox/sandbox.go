// Package sandbox runs agent tools in an isolated workspace that holds no
// secrets. Drivers: Docker (production) and Memory (tests). A microVM driver
// can implement the same interface later.
package sandbox

import (
	"context"
	"errors"
	"path"
	"strings"
	"time"
)

const (
	Workspace = "/workspace"
	// MaxOutput caps a command's combined output stored in the event log.
	MaxOutput        = 64 << 10
	TruncationMarker = "\n[output truncated]"
)

var ErrOutsideWorkspace = errors.New("path is outside /workspace")

type ExecResult struct {
	Output    string `json:"output"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Truncated bool   `json:"truncated"`
}

// Sandbox hands out one Box per session.
type Sandbox interface {
	// Acquire returns a box for the session; env is set for every command.
	Acquire(ctx context.Context, sessionID string, env map[string]string) (Box, error)
	// FindAlive returns the session's box if it survived (after a worker crash).
	FindAlive(ctx context.Context, sessionID string) (Box, bool)
}

type Box interface {
	Exec(ctx context.Context, cmd string, timeout time.Duration, env map[string]string) (ExecResult, error)
	ReadFile(ctx context.Context, path string) ([]byte, error)
	WriteFile(ctx context.Context, path string, data []byte) error
	Alive(ctx context.Context) bool
	Destroy(ctx context.Context) error
	// SetEnv replaces the per-session environment (a reused box gets a fresh token).
	SetEnv(env map[string]string)
}

// ResolveInWorkspace maps a relative or absolute path to a clean absolute
// path inside root, refusing anything that would land outside it.
func ResolveInWorkspace(root, p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) {
		return "", ErrOutsideWorkspace
	}
	if !path.IsAbs(p) {
		p = path.Join(root, p)
	}
	p = path.Clean(p)
	if p != root && !strings.HasPrefix(p, root+"/") {
		return "", ErrOutsideWorkspace
	}
	return p, nil
}

// TruncateOutput makes output valid UTF-8 and caps it at max bytes (on a
// character boundary) with a marker.
func TruncateOutput(b []byte, max int) (string, bool) {
	s := strings.ToValidUTF8(string(b), "�")
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + TruncationMarker, true
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

func merge(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
