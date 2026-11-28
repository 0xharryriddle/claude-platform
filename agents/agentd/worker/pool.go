// Package worker runs agent turns: it discovers sessions that need a worker,
// claims their lease, keeps it renewed and stops the turn when the lease is
// lost or the session is cancelled.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"platform/agents/agentd/eventlog"
	"platform/agents/agentd/loop"
	"platform/agents/agentd/sandbox"
)

type Pool struct {
	Log      eventlog.Log
	Runner   *loop.Runner
	Owner    string
	Size     int           // concurrent turns, default 4
	LeaseTTL time.Duration // default 10 s
	Renew    time.Duration // default 3 s
	Poll     time.Duration // default 2 s
}

// Run works until ctx is cancelled, then waits for its turns to stop.
func (p *Pool) Run(ctx context.Context) error {
	p.defaults()
	notes, err := p.Log.Subscribe(ctx)
	if err != nil {
		return err
	}
	var (
		mu      sync.Mutex
		running = map[string]context.CancelFunc{}
		wg      sync.WaitGroup
	)
	defer wg.Wait()
	tryStart := func(sid string) {
		mu.Lock()
		defer mu.Unlock()
		if _, busy := running[sid]; busy || len(running) >= p.Size {
			return
		}
		epoch, ok, err := p.Log.Claim(ctx, sid, p.Owner, p.LeaseTTL)
		if err != nil || !ok {
			return
		}
		turnCtx, cancel := context.WithCancel(ctx)
		running[sid] = cancel
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.work(turnCtx, cancel, sid, epoch)
			mu.Lock()
			delete(running, sid)
			mu.Unlock()
		}()
	}
	poll := func() {
		ids, err := p.Log.Runnable(ctx, p.Size)
		if err != nil {
			slog.Warn("runnable sessions", "err", err)
			return
		}
		for _, id := range ids {
			tryStart(id)
		}
	}
	tick := time.NewTicker(p.Poll)
	defer tick.Stop()
	poll()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if notes == nil { // lost earlier; polling kept work moving meanwhile
				if notes, err = p.Log.Subscribe(ctx); err != nil {
					notes = nil
				}
			}
			poll()
		case n, ok := <-notes:
			if !ok {
				slog.Warn("event subscription closed; polling until it is back")
				notes = nil // a nil channel never fires
				continue
			}
			switch p.eventType(ctx, n) {
			case eventlog.TypeUserMessage:
				tryStart(n.SessionID)
			case eventlog.TypeCancelled:
				mu.Lock()
				if cancel, ok := running[n.SessionID]; ok {
					cancel()
				}
				mu.Unlock()
			}
		}
	}
}

func (p *Pool) defaults() {
	if p.Size == 0 {
		p.Size = 4
	}
	if p.LeaseTTL == 0 {
		p.LeaseTTL = 10 * time.Second
	}
	if p.Renew == 0 {
		p.Renew = 3 * time.Second
	}
	if p.Poll == 0 {
		p.Poll = 2 * time.Second
	}
}

func (p *Pool) eventType(ctx context.Context, n eventlog.Notification) string {
	evs, err := p.Log.Events(ctx, n.SessionID, n.Seq-1)
	if err != nil || len(evs) == 0 {
		return ""
	}
	return evs[0].Type
}

// work runs one turn while renewing its lease; a failed renew cancels it.
func (p *Pool) work(ctx context.Context, cancel context.CancelFunc, sid string, epoch int64) {
	defer cancel()
	go func() {
		t := time.NewTicker(p.Renew)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := p.Log.Renew(ctx, sid, p.Owner, epoch, p.LeaseTTL); err != nil {
					if ctx.Err() == nil {
						slog.Warn("lease lost; stopping turn", "session", sid, "err", err)
					}
					cancel()
					return
				}
			}
		}
	}()
	err := p.Runner.RunTurn(ctx, sid, epoch)
	if err != nil && ctx.Err() == nil {
		slog.Warn("turn stopped", "session", sid, "epoch", epoch, "err", err)
	}
	// Releasing a lost or already released lease is a no-op (epoch check).
	if rerr := p.Log.Release(context.WithoutCancel(ctx), sid, epoch); rerr != nil {
		slog.Warn("release lease", "session", sid, "err", rerr)
	}
}

// Cancel ends the session's current turn: it appends CANCELLED at the next
// seq under the current lease epoch (so the running worker's next append
// conflicts and its pool stops it on the notification), destroys the
// sandbox (killing any running command) and releases the lease. A session
// with no unfinished turn is left alone.
func Cancel(ctx context.Context, log eventlog.Log, sb sandbox.Sandbox, sid string) error {
	var epoch int64
	for attempt := 0; ; attempt++ {
		evs, err := log.Events(ctx, sid, 0)
		if err != nil {
			return err
		}
		if len(evs) == 0 || eventlog.Finished(evs[len(evs)-1].Type) {
			return nil
		}
		if epoch, err = log.Lease(ctx, sid); err != nil {
			return err
		}
		err = log.Append(ctx, sid, evs[len(evs)-1].Seq+1, epoch, eventlog.TypeCancelled, map[string]string{"reason": "cancelled by client"})
		if err == nil {
			break
		}
		if !errors.Is(err, eventlog.ErrConflict) || attempt == 10 {
			return err
		}
	}
	if box, ok := sb.FindAlive(ctx, sid); ok {
		if err := box.Destroy(ctx); err != nil {
			slog.Warn("destroy sandbox on cancel", "session", sid, "err", err)
		}
	}
	if err := log.SetStatus(ctx, sid, eventlog.StatusCancelled); err != nil {
		return err
	}
	return log.Release(ctx, sid, epoch)
}
