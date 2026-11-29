package l7

import (
	"math/rand/v2"
	"net/url"
	"testing"
)

func backends(inflight ...int64) []*Backend {
	out := make([]*Backend, len(inflight))
	for i, n := range inflight {
		u, _ := url.Parse("http://b" + string(rune('0'+i)))
		out[i] = &Backend{Name: "b" + string(rune('0'+i)), URL: u}
		out[i].inflight.Store(n)
	}
	return out
}

func rnd() *rand.Rand { return rand.New(rand.NewPCG(1, 2)) }

func TestP2CPicksLessLoaded(t *testing.T) {
	p, _ := NewPolicy("p2c", rnd())
	bs := backends(5, 1)
	for range 100 {
		if p.Pick(bs) != bs[1] {
			t.Fatal("p2c over two backends must pick the less loaded")
		}
	}
	bs = backends(0, 0, 10)
	loaded := 0
	for range 1000 {
		if p.Pick(bs) == bs[2] {
			loaded++
		}
	}
	if loaded > 150 {
		t.Fatalf("loaded backend picked %d/1000 times", loaded)
	}
}

func TestPoliciesWithZeroAndOneBackend(t *testing.T) {
	for _, name := range []string{"p2c", "random", "round-robin", "least"} {
		p, err := NewPolicy(name, rnd())
		if err != nil {
			t.Fatal(err)
		}
		if p.Pick(nil) != nil {
			t.Errorf("%s: pick from none is not nil", name)
		}
		one := backends(3)
		if p.Pick(one) != one[0] {
			t.Errorf("%s: pick from one is not that one", name)
		}
	}
	if _, err := NewPolicy("fastest", rnd()); err == nil {
		t.Error("unknown policy accepted")
	}
}

func TestRoundRobinCycles(t *testing.T) {
	p, _ := NewPolicy("round-robin", rnd())
	bs := backends(0, 0, 0)
	seen := map[*Backend]int{}
	for range 9 {
		seen[p.Pick(bs)]++
	}
	for _, b := range bs {
		if seen[b] != 3 {
			t.Fatalf("round robin counts %v", seen)
		}
	}
}

func TestLeastPicksMinimum(t *testing.T) {
	p, _ := NewPolicy("least", rnd())
	bs := backends(4, 2, 7, 2)
	if p.Pick(bs) != bs[1] {
		t.Fatal("least must pick the first minimum")
	}
}

func TestAcquireReleaseCountsInflight(t *testing.T) {
	p, _ := NewPolicy("least", rnd())
	pool := &Pool{Backends: backends(0, 0), Policy: p}
	b, release, err := pool.Acquire()
	if err != nil || b.Inflight() != 1 {
		t.Fatalf("acquire: %v inflight %d", err, b.Inflight())
	}
	release(true)
	if b.Inflight() != 0 {
		t.Fatal("release did not decrement")
	}
	empty := &Pool{Policy: p}
	if _, _, err := empty.Acquire(); err != ErrNoBackend {
		t.Fatalf("err %v, want ErrNoBackend", err)
	}
}
