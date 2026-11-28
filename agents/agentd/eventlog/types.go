// Package eventlog is the source of truth of every agent session: an
// append-only log written with conditional appends (next seq + current lease
// epoch), plus the leases that fence out stale workers.
package eventlog

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"platform/agents/shared/session"
)

const (
	TypeUserMessage    = "USER_MESSAGE"
	TypeModelRequested = "MODEL_REQUESTED"
	TypeModelResponded = "MODEL_RESPONDED"
	TypeToolIntent     = "TOOL_INTENT"
	TypeToolResult     = "TOOL_RESULT"
	TypeAssistantDone  = "ASSISTANT_DONE"
	TypeCancelled      = "CANCELLED"
	TypeFailed         = "FAILED"
)

const (
	StatusIdle      = "idle"
	StatusRunning   = "running"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

var (
	// ErrConflict: the append was rejected (not the next seq, or the epoch is
	// no longer the lease's). The writer must stop.
	ErrConflict  = errors.New("event log append rejected")
	ErrLeaseLost = errors.New("lease lost")
	ErrNotFound  = errors.New("session not found")
)

// Finished reports whether an event type ends a turn for good.
func Finished(typ string) bool {
	return typ == TypeAssistantDone || typ == TypeCancelled || typ == TypeFailed
}

type Event struct {
	SessionID string          `json:"session_id"`
	Seq       int64           `json:"seq"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Epoch     int64           `json:"epoch"`
	CreatedAt time.Time       `json:"created_at"`
}

type Session struct {
	ID     string         `json:"id"`
	OrgID  string         `json:"org_id"`
	Config session.Config `json:"config"`
	Status string         `json:"status"`
}

type Notification struct {
	SessionID string
	Seq       int64
}

// Log is implemented by Postgres (production) and Memory (tests).
//
// Append with epoch 0 succeeds only while no worker holds a live lease (the
// API writing a user turn); epoch > 0 must equal the session's lease epoch.
type Log interface {
	CreateSession(ctx context.Context, s Session) error
	Session(ctx context.Context, id string) (Session, error)
	SetStatus(ctx context.Context, id, status string) error
	Append(ctx context.Context, sessionID string, seq, epoch int64, typ string, payload any) error
	Events(ctx context.Context, sessionID string, after int64) ([]Event, error)
	Claim(ctx context.Context, sessionID, owner string, ttl time.Duration) (epoch int64, ok bool, err error)
	Renew(ctx context.Context, sessionID, owner string, epoch int64, ttl time.Duration) error
	Release(ctx context.Context, sessionID string, epoch int64) error
	// Lease returns the session's latest lease epoch, live or not (0: never claimed).
	Lease(ctx context.Context, sessionID string) (int64, error)
	Runnable(ctx context.Context, limit int) ([]string, error)
	Subscribe(ctx context.Context) (<-chan Notification, error)
}

func marshal(payload any) (json.RawMessage, error) {
	if payload == nil {
		return json.RawMessage("{}"), nil
	}
	if raw, ok := payload.(json.RawMessage); ok {
		return raw, nil
	}
	return json.Marshal(payload)
}
