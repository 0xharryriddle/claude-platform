package eventlog

import (
	"context"
	"sync"
	"time"
)

type lease struct {
	owner   string
	epoch   int64
	expires time.Time
}

// Memory is an in-process Log with the same semantics as Postgres.
type Memory struct {
	mu       sync.Mutex
	sessions map[string]Session
	events   map[string][]Event
	leases   map[string]lease
	subs     []chan Notification
}

func NewMemory() *Memory {
	return &Memory{sessions: map[string]Session{}, events: map[string][]Event{}, leases: map[string]lease{}}
}

func (m *Memory) CreateSession(_ context.Context, s Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[s.ID] = s
	return nil
}

func (m *Memory) Session(_ context.Context, id string) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	return s, nil
}

func (m *Memory) SetStatus(_ context.Context, id, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return ErrNotFound
	}
	s.Status = status
	m.sessions[id] = s
	return nil
}

func (m *Memory) Append(_ context.Context, sessionID string, seq, epoch int64, typ string, payload any) error {
	raw, err := marshal(payload)
	if err != nil {
		return err
	}
	m.mu.Lock()
	evs := m.events[sessionID]
	l, hasLease := m.leases[sessionID]
	live := hasLease && time.Now().Before(l.expires)
	okEpoch := (epoch == 0 && !live) || (epoch > 0 && hasLease && l.epoch == epoch)
	if seq != int64(len(evs))+1 || !okEpoch {
		m.mu.Unlock()
		return ErrConflict
	}
	m.events[sessionID] = append(evs, Event{SessionID: sessionID, Seq: seq, Type: typ, Payload: raw, Epoch: epoch, CreatedAt: time.Now()})
	subs := append([]chan Notification(nil), m.subs...)
	m.mu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- Notification{SessionID: sessionID, Seq: seq}:
		default: // a slow subscriber re-reads from the log; never block appends
		}
	}
	return nil
}

func (m *Memory) Events(_ context.Context, sessionID string, after int64) ([]Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	evs := m.events[sessionID]
	if after >= int64(len(evs)) {
		return nil, nil
	}
	return append([]Event(nil), evs[after:]...), nil
}

func (m *Memory) Claim(_ context.Context, sessionID, owner string, ttl time.Duration) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.leases[sessionID]
	if ok && time.Now().Before(l.expires) {
		return 0, false, nil
	}
	epoch := l.epoch + 1
	m.leases[sessionID] = lease{owner: owner, epoch: epoch, expires: time.Now().Add(ttl)}
	return epoch, true, nil
}

func (m *Memory) Renew(_ context.Context, sessionID, owner string, epoch int64, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.leases[sessionID]
	if !ok || l.owner != owner || l.epoch != epoch {
		return ErrLeaseLost
	}
	l.expires = time.Now().Add(ttl)
	m.leases[sessionID] = l
	return nil
}

func (m *Memory) Release(_ context.Context, sessionID string, epoch int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.leases[sessionID]; ok && l.epoch == epoch {
		l.expires = time.Now().Add(-time.Second)
		m.leases[sessionID] = l
	}
	return nil
}

func (m *Memory) Runnable(_ context.Context, limit int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for id, evs := range m.events {
		if len(evs) == 0 || Finished(evs[len(evs)-1].Type) {
			continue
		}
		if l, ok := m.leases[id]; ok && time.Now().Before(l.expires) {
			continue
		}
		ids = append(ids, id)
		if len(ids) == limit {
			break
		}
	}
	return ids, nil
}

func (m *Memory) Subscribe(ctx context.Context) (<-chan Notification, error) {
	ch := make(chan Notification, 256)
	m.mu.Lock()
	m.subs = append(m.subs, ch)
	m.mu.Unlock()
	go func() {
		<-ctx.Done()
		m.mu.Lock()
		defer m.mu.Unlock()
		for i, c := range m.subs {
			if c == ch {
				m.subs = append(m.subs[:i], m.subs[i+1:]...)
				break
			}
		}
	}()
	return ch, nil
}

func (m *Memory) Lease(_ context.Context, sessionID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.leases[sessionID].epoch, nil
}
