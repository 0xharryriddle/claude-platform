package l7

import (
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func fail(o *Outlier, b *Backend, n int) {
	for range n {
		o.Report(b, false, 3)
	}
}

func newOutlier() (*Outlier, *clock) {
	c := &clock{t: time.Unix(1000, 0)}
	return &Outlier{Now: c.now}, c
}

func TestEjectAfterConsecutiveFailures(t *testing.T) {
	o, _ := newOutlier()
	b := backends(0)[0]
	fail(o, b, 4)
	if o.Ejected(b) {
		t.Fatal("ejected after 4 failures")
	}
	o.Report(b, true, 3)
	fail(o, b, 4)
	if o.Ejected(b) {
		t.Fatal("a success must reset the count")
	}
	fail(o, b, 1)
	if !o.Ejected(b) {
		t.Fatal("not ejected after 5 consecutive failures")
	}
}

func TestEjectionBackoff(t *testing.T) {
	o, c := newOutlier()
	b := backends(0)[0]
	for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		fail(o, b, 5)
		c.add(want - time.Millisecond)
		if !o.Ejected(b) {
			t.Fatalf("ejection %d ended before %v", i+1, want)
		}
		c.add(time.Millisecond)
		if o.Ejected(b) {
			t.Fatalf("ejection %d lasted past %v", i+1, want)
		}
	}
}

func TestEjectionReturns(t *testing.T) {
	o, c := newOutlier()
	b := backends(0)[0]
	fail(o, b, 5)
	c.add(31 * time.Second)
	if o.Ejected(b) {
		t.Fatal("still ejected after its duration")
	}
}

func TestMaxEjectionPercent(t *testing.T) {
	o, _ := newOutlier()
	bs := backends(0, 0, 0)
	fail(o, bs[0], 5)
	fail(o, bs[1], 5)
	if !o.Ejected(bs[0]) || o.Ejected(bs[1]) {
		t.Fatalf("ejected: %v %v, want only the first (50%% of 3 is 1)", o.Ejected(bs[0]), o.Ejected(bs[1]))
	}
}

func TestPoolSkipsEjected(t *testing.T) {
	o, _ := newOutlier()
	p, _ := NewPolicy("least", rnd())
	pool := &Pool{Backends: backends(0, 0, 0), Policy: p, Outlier: o}
	for range 5 {
		b, release, _ := pool.Acquire()
		if b != pool.Backends[0] {
			t.Fatalf("least picked %s", b.Name)
		}
		release(false)
	}
	for _, b := range pool.Available() {
		if b == pool.Backends[0] {
			t.Fatal("ejected backend still available")
		}
	}
}
