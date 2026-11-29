package l7

import (
	"math/rand/v2"
	"slices"
	"testing"
)

// simulate runs many balancers that share stale load information (refreshed
// every few ticks) and returns the mean, over ticks, of the most loaded
// backend's in-flight requests.
func simulate(policy string) float64 {
	const (
		balancers, nBackends = 10, 10
		perTick, life        = 50, 5 // requests arriving per tick, ticks each lasts
		refresh, ticks       = 5, 1000
	)
	arrivals := rand.New(rand.NewPCG(7, 7))
	policies := make([]Policy, balancers)
	for i := range policies {
		policies[i], _ = NewPolicy(policy, rand.New(rand.NewPCG(uint64(i), 1)))
	}
	load := make([]int64, nBackends)
	type req struct{ backend, end int }
	var active []req
	snap := make([]*Backend, nBackends) // what every balancer believes
	index := map[*Backend]int{}
	sum := 0.0
	for t := range ticks {
		kept := active[:0]
		for _, q := range active {
			if q.end > t {
				kept = append(kept, q)
			} else {
				load[q.backend]--
			}
		}
		active = kept
		if t%refresh == 0 {
			clear(index)
			for j := range snap {
				snap[j] = &Backend{}
				snap[j].inflight.Store(load[j])
				index[snap[j]] = j
			}
		}
		for range perTick {
			j := index[policies[arrivals.IntN(balancers)].Pick(snap)]
			load[j]++
			active = append(active, req{j, t + life})
		}
		sum += float64(slices.Max(load))
	}
	return sum / ticks
}

// With stale information, "least loaded" sends every balancer to the same
// backend until the next refresh (herding); P2C's random pairs do not.
func TestHerdSimulation(t *testing.T) {
	least, p2c, random := simulate("least"), simulate("p2c"), simulate("random")
	t.Logf("mean max backend load: least=%.1f p2c=%.1f random=%.1f (mean load 25)", least, p2c, random)
	if least < 2*p2c {
		t.Fatalf("least (%.1f) should herd to at least twice p2c's peak (%.1f)", least, p2c)
	}
}
