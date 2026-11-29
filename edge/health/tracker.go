// Package health turns a stream of check results into an up/down state with
// hysteresis, so one failed or passed check never flips it.
package health

// Tracker needs Fall consecutive failures to go down and Rise consecutive
// successes to go up (zero values mean 2 and 2). It starts down.
type Tracker struct {
	Fall, Rise int
	up         bool
	streak     int // consecutive results disagreeing with the current state
}

// Observe records one check result and returns the state and whether it changed.
func (t *Tracker) Observe(ok bool) (up, changed bool) {
	if ok == t.up {
		t.streak = 0
		return t.up, false
	}
	t.streak++
	need := t.Fall
	if ok {
		need = t.Rise
	}
	if need == 0 {
		need = 2
	}
	if t.streak < need {
		return t.up, false
	}
	t.up, t.streak = ok, 0
	return t.up, true
}
