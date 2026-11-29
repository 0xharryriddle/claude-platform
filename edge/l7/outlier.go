package l7

import (
	"log/slog"
	"sync"
	"time"
)

// Outlier ejects a backend after Consecutive failures in a row for
// Base × 2^(n−1) (n = times ejected), capped at Max, while at most MaxPercent
// of the backends are ejected at once. Zero values mean 5, 30 s, 5 min, 50 %
// and time.Now.
type Outlier struct {
	Consecutive int
	Base, Max   time.Duration
	MaxPercent  int
	Now         func() time.Time

	mu sync.Mutex
	st map[*Backend]*outlierState
}

type outlierState struct {
	fails, times int
	until        time.Time
}

func (o *Outlier) defaults() {
	if o.Consecutive == 0 {
		o.Consecutive = 5
	}
	if o.Base == 0 {
		o.Base = 30 * time.Second
	}
	if o.Max == 0 {
		o.Max = 5 * time.Minute
	}
	if o.MaxPercent == 0 {
		o.MaxPercent = 50
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.st == nil {
		o.st = map[*Backend]*outlierState{}
	}
}

// Report records one request's outcome on b; total is the pool size.
func (o *Outlier) Report(b *Backend, ok bool, total int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.defaults()
	s := o.st[b]
	if s == nil {
		s = &outlierState{}
		o.st[b] = s
	}
	now := o.Now()
	if ok {
		s.fails = 0
		return
	}
	s.fails++
	if s.fails < o.Consecutive || now.Before(s.until) {
		return
	}
	ejected := 0
	for _, x := range o.st {
		if now.Before(x.until) {
			ejected++
		}
	}
	if (ejected+1)*100 > total*o.MaxPercent {
		return // the cap holds; it stays a candidate
	}
	s.times++
	d := o.Base << (s.times - 1)
	if d > o.Max || d <= 0 {
		d = o.Max
	}
	s.until, s.fails = now.Add(d), 0
	slog.Warn("backend ejected", "backend", b.Name, "for", d, "times", s.times)
}

// Ejected reports whether b is ejected now.
func (o *Outlier) Ejected(b *Backend) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.defaults()
	s := o.st[b]
	return s != nil && o.Now().Before(s.until)
}
