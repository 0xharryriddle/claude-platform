package health

import "testing"

func TestTrackerThresholds(t *testing.T) {
	var tr Tracker
	steps := []struct {
		ok, up, changed bool
	}{
		{true, false, false},
		{true, true, true},
		{false, true, false},
		{false, false, true},
	}
	for i, s := range steps {
		up, changed := tr.Observe(s.ok)
		if up != s.up || changed != s.changed {
			t.Fatalf("step %d: up=%v changed=%v, want %v %v", i, up, changed, s.up, s.changed)
		}
	}
}

func TestTrackerDoesNotFlap(t *testing.T) {
	var tr Tracker
	tr.Observe(true)
	tr.Observe(true)
	for i := range 20 {
		up, changed := tr.Observe(i%2 == 1)
		if !up || changed {
			t.Fatalf("step %d: up=%v changed=%v", i, up, changed)
		}
	}
}
