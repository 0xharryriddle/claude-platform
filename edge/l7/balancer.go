// Package l7 is the Edge Layer's L7 gateway: it terminates TLS, routes
// Messages API requests and balances them over backends.
package l7

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"sync"
	"sync/atomic"
)

// Backend is one upstream; its load is the number of in-flight requests.
type Backend struct {
	Name string
	URL  *url.URL

	inflight atomic.Int64
	down     atomic.Bool // set by active health checks
}

// Inflight returns the backend's in-flight requests.
func (b *Backend) Inflight() int64 { return b.inflight.Load() }

// Policy picks one backend from the available ones (nil when there are none).
type Policy interface {
	Pick(available []*Backend) *Backend
}

// NewPolicy returns p2c, random, round-robin or least.
func NewPolicy(name string, r *rand.Rand) (Policy, error) {
	switch name {
	case "p2c":
		return &p2c{r: r}, nil
	case "random":
		return &random{r: r}, nil
	case "round-robin":
		return &roundRobin{}, nil
	case "least":
		return least{}, nil
	}
	return nil, fmt.Errorf("unknown policy %q (p2c, random, round-robin, least)", name)
}

// p2c samples two distinct backends and takes the less loaded (ties: the first).
type p2c struct {
	mu sync.Mutex
	r  *rand.Rand
}

func (p *p2c) Pick(bs []*Backend) *Backend {
	switch len(bs) {
	case 0:
		return nil
	case 1:
		return bs[0]
	}
	p.mu.Lock()
	i, j := p.r.IntN(len(bs)), p.r.IntN(len(bs)-1)
	p.mu.Unlock()
	if j >= i {
		j++
	}
	if bs[j].Inflight() < bs[i].Inflight() {
		return bs[j]
	}
	return bs[i]
}

type random struct {
	mu sync.Mutex
	r  *rand.Rand
}

func (p *random) Pick(bs []*Backend) *Backend {
	if len(bs) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return bs[p.r.IntN(len(bs))]
}

type roundRobin struct{ n atomic.Uint64 }

func (p *roundRobin) Pick(bs []*Backend) *Backend {
	if len(bs) == 0 {
		return nil
	}
	return bs[(p.n.Add(1)-1)%uint64(len(bs))]
}

// least picks the backend with the fewest in-flight requests (first on ties).
type least struct{}

func (least) Pick(bs []*Backend) *Backend {
	var best *Backend
	for _, b := range bs {
		if best == nil || b.Inflight() < best.Inflight() {
			best = b
		}
	}
	return best
}

// ErrNoBackend is returned when no backend is available.
var ErrNoBackend = errors.New("no backend available")

// Pool is the set of backends of one route.
type Pool struct {
	Backends []*Backend
	Policy   Policy
	Outlier  *Outlier // optional
}

// Available returns the backends that may take requests.
func (p *Pool) Available() []*Backend {
	out := make([]*Backend, 0, len(p.Backends))
	for _, b := range p.Backends {
		if !b.down.Load() && (p.Outlier == nil || !p.Outlier.Ejected(b)) {
			out = append(out, b)
		}
	}
	return out
}

// Acquire picks a backend and counts the request in flight until release is
// called with whether the backend answered well.
func (p *Pool) Acquire() (*Backend, func(ok bool), error) {
	b := p.Policy.Pick(p.Available())
	if b == nil {
		return nil, nil, ErrNoBackend
	}
	b.inflight.Add(1)
	var once sync.Once
	return b, func(ok bool) {
		once.Do(func() {
			b.inflight.Add(-1)
			if p.Outlier != nil {
				p.Outlier.Report(b, ok, len(p.Backends))
			}
		})
	}, nil
}
