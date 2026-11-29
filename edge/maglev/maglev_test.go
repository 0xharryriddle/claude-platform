package maglev

import (
	"fmt"
	"math"
	"testing"
)

func names(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("l7-%02d", i)
	}
	return out
}

func TestBuildBalance(t *testing.T) {
	for _, n := range []int{3, 5, 16, 64} {
		table, err := Build(names(n), DefaultM)
		if err != nil {
			t.Fatal(err)
		}
		counts := make([]int, n)
		for _, b := range table {
			counts[b]++
		}
		ideal := float64(DefaultM) / float64(n)
		for i, c := range counts {
			if math.Abs(float64(c)-ideal)/ideal > 0.01 {
				t.Errorf("n=%d backend %d owns %d slots, ideal %.0f", n, i, c, ideal)
			}
		}
	}
}

// moved returns the fraction of slots whose owner (by name) differs.
func moved(before, after []int, bNames, aNames []string) float64 {
	n := 0
	for i := range before {
		if bNames[before[i]] != aNames[after[i]] {
			n++
		}
	}
	return float64(n) / float64(len(before))
}

func without(s []string, i int) []string {
	return append(append([]string{}, s[:i]...), s[i+1:]...)
}

// Maglev's disruption is near-minimal, not perfect: the paper notes that a few
// slots of other backends also change owner. Removing 1 of 10 backends must
// move its own ~10% plus at most 1% of the table.
func TestBuildMinimalDisruption(t *testing.T) {
	all := names(10)
	less := without(all, 4)
	before, _ := Build(all, DefaultM)
	after, _ := Build(less, DefaultM)
	others := 0
	for i := range before {
		if all[before[i]] != "l7-04" && all[before[i]] != less[after[i]] {
			others++
		}
	}
	if f := float64(others) / DefaultM; f > 0.01 {
		t.Fatalf("%.2f%% of slots owned by other backends moved", 100*f)
	}
	t.Logf("maglev: removing 1 of 10 moved %.1f%% of slots (%d slots of other backends)",
		100*moved(before, after, all, less), others)
}

func TestModuloDisruption(t *testing.T) {
	all := names(10)
	less := without(all, 4)
	f := moved(Modulo(10, DefaultM), Modulo(9, DefaultM), all, less)
	if f < 0.8 {
		t.Fatalf("modulo moved only %.2f", f)
	}
	t.Logf("modulo: removing 1 of 10 moved %.1f%% of slots", 100*f)
}

func TestBuildDeterministic(t *testing.T) {
	a, _ := Build(names(7), DefaultM)
	b, _ := Build(names(7), DefaultM)
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("slot %d differs", i)
		}
	}
}

func TestBuildRejects(t *testing.T) {
	if _, err := Build(names(3), 65536); err == nil {
		t.Error("non-prime m accepted")
	}
	if _, err := Build(nil, DefaultM); err == nil {
		t.Error("empty backends accepted")
	}
	if _, err := Build(names(4), 3); err == nil {
		t.Error("more backends than slots accepted")
	}
}
