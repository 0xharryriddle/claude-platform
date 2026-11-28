package eventlog

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"platform/agents/shared/db"
	"platform/agents/shared/session"
	"platform/agents/shared/testenv"
)

const ttl = 200 * time.Millisecond

// forEachLog runs f against the in-memory log and, when DATABASE_URL is set,
// the Postgres log: both must have identical semantics.
func forEachLog(t *testing.T, f func(t *testing.T, l Log)) {
	t.Run("memory", func(t *testing.T) { f(t, NewMemory()) })
	t.Run("postgres", func(t *testing.T) { f(t, newTestPostgres(t)) })
}

func newTestPostgres(t *testing.T) *Postgres {
	t.Helper()
	url := testenv.DatabaseURL(t)
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	p := NewPostgres(pool, testenv.FreshSchema("t_log"))
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return p
}

func newSession(t *testing.T, l Log, id string) {
	t.Helper()
	err := l.CreateSession(context.Background(), Session{ID: id, OrgID: "acme", Config: session.Config{System: "s"}, Status: StatusIdle})
	if err != nil {
		t.Fatal(err)
	}
}

const s1 = "00000000-0000-0000-0000-000000000001"
const s2 = "00000000-0000-0000-0000-000000000002"

func TestAppendNextSeqOnly(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		if err := l.Append(ctx, s1, 1, 0, TypeUserMessage, map[string]string{"content": "hi"}); err != nil {
			t.Fatal(err)
		}
		for _, seq := range []int64{1, 3} {
			if err := l.Append(ctx, s1, seq, 0, TypeUserMessage, nil); !errors.Is(err, ErrConflict) {
				t.Fatalf("seq %d: %v, want ErrConflict", seq, err)
			}
		}
		if err := l.Append(ctx, s1, 2, 0, TypeUserMessage, nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAppendRejectsStaleEpoch(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		e1, ok, err := l.Claim(ctx, s1, "a", ttl)
		if err != nil || !ok || e1 != 1 {
			t.Fatalf("claim = %d %v %v", e1, ok, err)
		}
		if err := l.Append(ctx, s1, 1, 0, TypeUserMessage, nil); !errors.Is(err, ErrConflict) {
			t.Fatalf("epoch 0 with a live lease: %v", err)
		}
		time.Sleep(ttl + 50*time.Millisecond)
		e2, ok, err := l.Claim(ctx, s1, "b", ttl)
		if err != nil || !ok || e2 != 2 {
			t.Fatalf("reclaim = %d %v %v", e2, ok, err)
		}
		if err := l.Append(ctx, s1, 1, e1, TypeModelRequested, nil); !errors.Is(err, ErrConflict) {
			t.Fatalf("stale epoch: %v", err)
		}
		if err := l.Append(ctx, s1, 1, e2, TypeModelRequested, nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestClaimExclusive(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		if _, ok, _ := l.Claim(ctx, s1, "a", ttl); !ok {
			t.Fatal("first claim failed")
		}
		if _, ok, _ := l.Claim(ctx, s1, "b", ttl); ok {
			t.Fatal("second claim succeeded while the lease is live")
		}
	})
}

func TestRenewByOtherOwnerFails(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		e, _, _ := l.Claim(ctx, s1, "a", ttl)
		if err := l.Renew(ctx, s1, "a", e, ttl); err != nil {
			t.Fatal(err)
		}
		if err := l.Renew(ctx, s1, "b", e, ttl); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("renew by other owner: %v", err)
		}
		if err := l.Renew(ctx, s1, "a", e+1, ttl); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("renew with wrong epoch: %v", err)
		}
	})
}

func TestReleaseMakesClaimable(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		e, _, _ := l.Claim(ctx, s1, "a", time.Minute)
		if err := l.Release(ctx, s1, e); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := l.Claim(ctx, s1, "b", ttl); !ok {
			t.Fatal("not claimable after release")
		}
	})
}

func TestRunnableExcludesFinishedAndLeased(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		newSession(t, l, s2)
		if ids, _ := l.Runnable(ctx, 10); len(ids) != 0 {
			t.Fatalf("sessions without events are not runnable: %v", ids)
		}
		must(t, l.Append(ctx, s1, 1, 0, TypeUserMessage, nil))
		must(t, l.Append(ctx, s2, 1, 0, TypeUserMessage, nil))
		e, _, _ := l.Claim(ctx, s2, "w", time.Minute)
		must(t, l.Append(ctx, s2, 2, e, TypeAssistantDone, nil))
		must(t, l.Release(ctx, s2, e))
		ids, err := l.Runnable(ctx, 10)
		if err != nil || len(ids) != 1 || ids[0] != s1 {
			t.Fatalf("runnable = %v %v, want [s1]", ids, err)
		}
		if _, ok, _ := l.Claim(ctx, s1, "w", time.Minute); !ok {
			t.Fatal("claim")
		}
		if ids, _ := l.Runnable(ctx, 10); len(ids) != 0 {
			t.Fatalf("leased session listed: %v", ids)
		}
	})
}

func TestEventsAfter(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		for seq := int64(1); seq <= 3; seq++ {
			must(t, l.Append(ctx, s1, seq, 0, TypeUserMessage, map[string]int64{"n": seq}))
		}
		evs, err := l.Events(ctx, s1, 1)
		if err != nil || len(evs) != 2 || evs[0].Seq != 2 || evs[1].Seq != 3 {
			t.Fatalf("events after 1 = %+v %v", evs, err)
		}
		var got map[string]int64
		if err := json.Unmarshal(evs[0].Payload, &got); err != nil || got["n"] != 2 {
			t.Fatalf("payload = %s (%v)", evs[0].Payload, err)
		}
	})
}

func TestSubscribeReceivesAppends(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		newSession(t, l, s1)
		ch, err := l.Subscribe(ctx)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond) // let LISTEN take effect
		must(t, l.Append(ctx, s1, 1, 0, TypeUserMessage, nil))
		select {
		case n := <-ch:
			if n.SessionID != s1 || n.Seq != 1 {
				t.Fatalf("notification = %+v", n)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no notification")
		}
	})
}

func TestSessionStatusAndNotFound(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		must(t, l.SetStatus(ctx, s1, StatusRunning))
		s, err := l.Session(ctx, s1)
		if err != nil || s.Status != StatusRunning || s.OrgID != "acme" || s.Config.System != "s" {
			t.Fatalf("session = %+v %v", s, err)
		}
		if _, err := l.Session(ctx, s2); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing session: %v", err)
		}
	})
}

func TestConcurrentAppendsOneWins(t *testing.T) {
	l := newTestPostgres(t)
	ctx := context.Background()
	newSession(t, l, s1)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Append(ctx, s1, 1, 0, TypeUserMessage, nil) == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d appends won, want 1", wins.Load())
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestLeaseReportsCurrentEpoch(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		if e, err := l.Lease(ctx, s1); err != nil || e != 0 {
			t.Fatalf("no lease: %d %v", e, err)
		}
		e, _, _ := l.Claim(ctx, s1, "a", time.Minute)
		_ = l.Release(ctx, s1, e)
		if got, err := l.Lease(ctx, s1); err != nil || got != e {
			t.Fatalf("lease = %d %v, want %d (kept after release)", got, err, e)
		}
	})
}

// Tool output can contain NUL bytes; jsonb rejects \u0000, so the log must
// still accept the event.
func TestAppendAcceptsNULInPayload(t *testing.T) {
	forEachLog(t, func(t *testing.T, l Log) {
		ctx := context.Background()
		newSession(t, l, s1)
		if err := l.Append(ctx, s1, 1, 0, TypeUserMessage, map[string]string{"output": "a\x00b", "lit": `\u0000`}); err != nil {
			t.Fatal(err)
		}
		evs, _ := l.Events(ctx, s1, 0)
		var p map[string]string
		if err := json.Unmarshal(evs[0].Payload, &p); err != nil || !strings.HasPrefix(p["output"], "a") || !strings.HasSuffix(p["output"], "b") || p["lit"] != `\u0000` {
			t.Fatalf("payload = %q (%v)", evs[0].Payload, err)
		}
	})
}

// Every SSE stream subscribes; subscribers must not each pin a pooled
// connection, or a few streams starve appends.
func TestManySubscribersShareOneConnection(t *testing.T) {
	url := testenv.DatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, err := db.Connect(ctx, url+"?pool_max_conns=2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	p := NewPostgres(pool, testenv.FreshSchema("t_hub"))
	if err := p.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	newSession(t, p, s1)
	subCtx, stop := context.WithCancel(ctx)
	defer stop()
	var chans []<-chan Notification
	for i := 0; i < 6; i++ {
		ch, err := p.Subscribe(subCtx)
		if err != nil {
			t.Fatalf("subscribe %d: %v", i, err)
		}
		chans = append(chans, ch)
	}
	if err := p.Append(ctx, s1, 1, 0, TypeUserMessage, nil); err != nil {
		t.Fatalf("append with 6 subscribers: %v", err)
	}
	for i, ch := range chans {
		select {
		case n := <-ch:
			if n.Seq != 1 {
				t.Fatalf("subscriber %d got %+v", i, n)
			}
		case <-ctx.Done():
			t.Fatalf("subscriber %d got nothing", i)
		}
	}
	stop()
	for _, ch := range chans { // unsubscribing closes each channel
		for range ch {
		}
	}
}
