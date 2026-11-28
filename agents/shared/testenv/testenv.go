// Package testenv gates infrastructure tests on DATABASE_URL and Docker.
package testenv

import (
	"fmt"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

// DatabaseURL returns DATABASE_URL or skips the test.
func DatabaseURL(t testing.TB) string {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("skipped: DATABASE_URL not set")
	}
	return url
}

// RequireDocker skips the test unless the docker CLI can reach a daemon.
func RequireDocker(t testing.TB) {
	t.Helper()
	if os.Getenv("AGENTS_DOCKER_TESTS") == "" {
		t.Skip("skipped: AGENTS_DOCKER_TESTS not set")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("skipped: docker unavailable")
	}
}

var counter atomic.Uint32

// FreshSchema returns a schema / prefix name unique to this test run.
func FreshSchema(prefix string) string {
	return fmt.Sprintf("%s_%d_%d_%d", prefix, os.Getpid(), time.Now().UnixNano()%1_000_000_000, counter.Add(1))
}
