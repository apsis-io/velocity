// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

// Package brake is a domain-neutral two-state transition damper: it holds a
// transition until a raw desire has been sustained (hysteresis) and refuses to
// transition again too soon after the last one (dwell).
//
// It carries no domain state — no tier, no phase, no mode — so distinct callers
// cannot accidentally alias unrelated states onto a shared enum.
package brake

// Policy configures the brake's two thresholds, both counted in ticks.
type Policy struct {
	// Hysteresis is the number of consecutive ticks the same raw desire must
	// hold before it fires. Values <= 0 are treated as 1.
	Hysteresis int
	// DwellTicks is the minimum number of ticks between transitions. 0 disables
	// the dwell brake; hysteresis still applies.
	DwellTicks int
}

// State is the per-subject memory carried across Advance calls. Its zero value
// is the starting state for a subject with no history.
//
// D is the caller's decision type. It is only ever compared, never interpreted.
type State[D comparable] struct {
	agree           D
	agreeCount      int
	sinceTransition int
}

// Advance applies hysteresis and dwell to one tick's raw desire and reports
// what to do now, plus the state to carry forward.
//
// raw is the domain's instantaneous desire. none is the value of D meaning
// "no desire this tick", passed explicitly rather than assumed to be D's zero
// value.
func Advance[D comparable](p Policy, st State[D], raw, none D) (D, State[D]) {
	hyst := max(p.Hysteresis, 1)

	// Always age the dwell counter, saturating at DwellTicks so an idle subject
	// never grows the counter without bound.
	if st.sinceTransition < p.DwellTicks {
		st.sinceTransition++
	}

	if raw == none {
		// No desire this tick: break the agreement streak, but keep the dwell
		// clock running.
		st.agree = none
		st.agreeCount = 0

		return none, st
	}

	if raw == st.agree {
		st.agreeCount++
	} else {
		st.agree = raw
		st.agreeCount = 1
	}

	if st.agreeCount >= hyst && st.sinceTransition >= p.DwellTicks {
		st.agree = none
		st.agreeCount = 0
		st.sinceTransition = 0

		return raw, st
	}

	return none, st
}
