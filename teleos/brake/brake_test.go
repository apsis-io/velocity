// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

package brake

import "testing"

// A decision type whose no-op is deliberately NOT the zero value.
type mode int

const (
	modeResident mode = iota // zero value, and a REAL decision
	modeHold                 // the no-op, deliberately not zero
	modePark
)

func advance(p Policy, st State[mode], raw mode) (mode, State[mode]) {
	return Advance(p, st, raw, modeHold)
}

func TestAdvance_HonoursAnExplicitNoneThatIsNotTheZeroValue(t *testing.T) {
	p := Policy{Hysteresis: 2, DwellTicks: 0}

	var st State[mode]

	for i := range 5 {
		got, next := advance(p, st, modeHold)
		st = next

		if got != modeHold {
			t.Fatalf("tick %d: none must not fire, got %v", i, got)
		}
	}

	got, st := advance(p, st, modeResident)
	if got != modeHold {
		t.Fatalf("first sustained tick should not fire yet, got %v", got)
	}

	if got, _ := advance(p, st, modeResident); got != modeResident {
		t.Fatalf("a real decision that happens to be the zero value must fire, got %v", got)
	}
}

func TestAdvance_HysteresisRequiresConsecutiveAgreement(t *testing.T) {
	p := Policy{Hysteresis: 3, DwellTicks: 0}

	var st State[mode]

	for i := range 2 {
		var got mode
		if got, st = advance(p, st, modePark); got != modeHold {
			t.Fatalf("tick %d fired before hysteresis was met: %v", i, got)
		}
	}

	if got, _ := advance(p, st, modePark); got != modePark {
		t.Fatalf("third consecutive tick must fire, got %v", got)
	}
}

func TestAdvance_AChangedDesireRestartsTheStreak(t *testing.T) {
	p := Policy{Hysteresis: 3, DwellTicks: 0}

	var st State[mode]

	_, st = advance(p, st, modePark)
	_, st = advance(p, st, modePark)

	got, st := advance(p, st, modeResident)
	if got != modeHold {
		t.Fatalf("a switched desire must restart the streak, got %v", got)
	}

	if got, _ := advance(p, st, modeResident); got != modeHold {
		t.Fatalf("second tick of the new desire should still hold, got %v", got)
	}
}

func TestAdvance_DwellBlocksASecondTransition(t *testing.T) {
	p := Policy{Hysteresis: 1, DwellTicks: 3}

	var st State[mode]

	for range 3 {
		_, st = advance(p, st, modeHold)
	}

	got, st := advance(p, st, modePark)
	if got != modePark {
		t.Fatalf("first transition should fire once dwell is aged, got %v", got)
	}

	for i := range 2 {
		var g mode
		if g, st = advance(p, st, modeResident); g != modeHold {
			t.Fatalf("tick %d after a transition must be blocked by dwell, got %v", i, g)
		}
	}

	if got, _ := advance(p, st, modeResident); got != modeResident {
		t.Fatalf("dwell should have expired by now, got %v", got)
	}
}

func TestAdvance_DwellSaturatesDuringNone(t *testing.T) {
	p := Policy{Hysteresis: 2, DwellTicks: 3}

	var st State[mode]
	for range 10 {
		_, st = advance(p, st, modeHold)
	}

	if st.sinceTransition != p.DwellTicks {
		t.Fatalf("sinceTransition=%d, want saturated at DwellTicks=%d", st.sinceTransition, p.DwellTicks)
	}
}

func TestAdvance_ZeroHysteresisIsTreatedAsOne(t *testing.T) {
	p := Policy{Hysteresis: 0, DwellTicks: 0}

	var st State[mode]
	if got, _ := advance(p, st, modePark); got != modePark {
		t.Fatalf("Hysteresis 0 should behave as 1 and fire on the first tick, got %v", got)
	}
}
