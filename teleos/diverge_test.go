// Copyright (C) 2025-2026 Malformed C. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package teleos_test

import (
	"errors"
	"testing"

	"github.com/apsis-io/velocity/teleos"
)

type wfState struct {
	buildDone    bool
	buildFailed  bool
	unitDone     bool
	lintDone     bool
	deployDone   bool
	rollbackDone bool
	notifyDone   bool
}

func TestDivergeAndConvergeCombinators(t *testing.T) {
	checkBuild := func(s wfState) (teleos.Outcome, []string) {
		if s.buildFailed {
			return teleos.OutcomeFailure, nil
		}

		if s.buildDone {
			return teleos.OutcomeSuccess, nil
		}

		return teleos.OutcomePending, []string{"build"}
	}

	inv := teleos.Diverge(
		checkBuild,
		teleos.Converge(
			teleos.ConvergeAll,
			teleos.Rule(func(s wfState) bool { return s.unitDone }, func(wfState) []string { return []string{"unit"} }),
			teleos.Rule(func(s wfState) bool { return s.lintDone }, func(wfState) []string { return []string{"lint"} }),
		),
		teleos.Rule(func(s wfState) bool { return s.rollbackDone }, func(wfState) []string { return []string{"rollback"} }),
		teleos.Rule(func(s wfState) bool { return s.notifyDone }, func(wfState) []string { return []string{"notify"} }),
	)

	// Step 1: build pending
	done, want := inv(wfState{})
	if done || len(want) != 1 || want[0] != "build" {
		t.Fatalf("step1: got (%v, %v), want (false, [build])", done, want)
	}

	// Step 2: build succeeded -> ConvergeAll fans out unit + lint
	done, want = inv(wfState{buildDone: true})
	if done || len(want) != 2 || want[0] != "unit" || want[1] != "lint" {
		t.Fatalf("step2: got (%v, %v), want (false, [unit lint])", done, want)
	}

	// Step 3: unit + lint done -> onAlways notify runs
	done, want = inv(wfState{buildDone: true, unitDone: true, lintDone: true})
	if done || len(want) != 1 || want[0] != "notify" {
		t.Fatalf("step3: got (%v, %v), want (false, [notify])", done, want)
	}

	// Step 4: build failed -> rollback then notify
	done, want = inv(wfState{buildFailed: true})
	if done || len(want) != 1 || want[0] != "rollback" {
		t.Fatalf("step4: got (%v, %v), want (false, [rollback])", done, want)
	}

	done, want = inv(wfState{buildFailed: true, rollbackDone: true})
	if done || len(want) != 1 || want[0] != "notify" {
		t.Fatalf("step5: got (%v, %v), want (false, [notify])", done, want)
	}

	done, want = inv(wfState{buildFailed: true, rollbackDone: true, notifyDone: true})
	if !done || len(want) != 0 {
		t.Fatalf("step6: got (%v, %v), want (true, [])", done, want)
	}
}

func TestDAGValidationAndExecution(t *testing.T) {
	noop := teleos.FromInvariant(func(s wfState) (bool, []string) { return true, nil })

	// 1. Deadlock: ConvergeAll waiting on mutually exclusive Success + Failure of build
	deadlockDAG := teleos.DAG[wfState, string]{
		Nodes: []teleos.DAGNode[wfState, string]{
			{ID: "build", Check: noop},
			{ID: "ok_path", Pure: true, Check: noop},
			{ID: "err_path", Pure: true, Check: noop},
			{ID: "bad_join", Policy: teleos.ConvergeAll, Pure: true, Check: noop},
		},
		Edges: []teleos.DAGEdge{
			{From: "build", To: "ok_path", On: teleos.OutcomeSuccess},
			{From: "build", To: "err_path", On: teleos.OutcomeFailure},
			{From: "ok_path", To: "bad_join", On: teleos.OutcomeSuccess},
			{From: "err_path", To: "bad_join", On: teleos.OutcomeSuccess},
		},
	}
	if err := deadlockDAG.Validate(); !errors.Is(err, teleos.ErrConvergeAllDeadlock) {
		t.Fatalf("expected ErrConvergeAllDeadlock, got %v", err)
	}

	// 2. Uncovered failure: non-pure node with only on_success
	uncoveredDAG := teleos.DAG[wfState, string]{
		Nodes: []teleos.DAGNode[wfState, string]{
			{ID: "build", Check: noop},
			{ID: "deploy", Check: noop},
		},
		Edges: []teleos.DAGEdge{
			{From: "build", To: "deploy", On: teleos.OutcomeSuccess},
		},
	}
	if err := uncoveredDAG.Validate(); !errors.Is(err, teleos.ErrUncoveredFailure) {
		t.Fatalf("expected ErrUncoveredFailure, got %v", err)
	}

	// 3. Cycle detection
	cyclicDAG := teleos.DAG[wfState, string]{
		Nodes: []teleos.DAGNode[wfState, string]{
			{ID: "a", Pure: true, Check: noop},
			{ID: "b", Pure: true, Check: noop},
		},
		Edges: []teleos.DAGEdge{
			{From: "a", To: "b", On: teleos.OutcomeSuccess},
			{From: "b", To: "a", On: teleos.OutcomeSuccess},
		},
	}
	if err := cyclicDAG.Validate(); !errors.Is(err, teleos.ErrCycle) {
		t.Fatalf("expected ErrCycle, got %v", err)
	}

	// 4. Full AAP-style DAG: build -> (unit & lint [ConvergeAll -> deploy] | rollback) -> notify [ConvergeAlways]
	dag := teleos.DAG[wfState, string]{
		Nodes: []teleos.DAGNode[wfState, string]{
			{
				ID: "build",
				Check: func(s wfState) (teleos.Outcome, []string) {
					if s.buildFailed {
						return teleos.OutcomeFailure, nil
					}

					if s.buildDone {
						return teleos.OutcomeSuccess, nil
					}

					return teleos.OutcomePending, []string{"build"}
				},
			},
			{
				ID:   "unit",
				Pure: true,
				Check: teleos.FromInvariant(teleos.Rule(
					func(s wfState) bool { return s.unitDone },
					func(wfState) []string { return []string{"unit"} },
				)),
			},
			{
				ID:   "lint",
				Pure: true,
				Check: teleos.FromInvariant(teleos.Rule(
					func(s wfState) bool { return s.lintDone },
					func(wfState) []string { return []string{"lint"} },
				)),
			},
			{
				ID:     "deploy",
				Policy: teleos.ConvergeAll,
				Pure:   true,
				Check: teleos.FromInvariant(teleos.Rule(
					func(s wfState) bool { return s.deployDone },
					func(wfState) []string { return []string{"deploy"} },
				)),
			},
			{
				ID:   "rollback",
				Pure: true,
				Check: teleos.FromInvariant(teleos.Rule(
					func(s wfState) bool { return s.rollbackDone },
					func(wfState) []string { return []string{"rollback"} },
				)),
			},
			{
				ID:     "notify",
				Policy: teleos.ConvergeAlways,
				Pure:   true,
				Check: teleos.FromInvariant(teleos.Rule(
					func(s wfState) bool { return s.notifyDone },
					func(wfState) []string { return []string{"notify"} },
				)),
			},
		},
		Edges: []teleos.DAGEdge{
			{From: "build", To: "unit", On: teleos.OutcomeSuccess},
			{From: "build", To: "lint", On: teleos.OutcomeSuccess},
			{From: "unit", To: "deploy", On: teleos.OutcomeSuccess},
			{From: "lint", To: "deploy", On: teleos.OutcomeSuccess},
			{From: "build", To: "rollback", On: teleos.OutcomeFailure},
			{From: "deploy", To: "notify", On: teleos.OutcomeAlways},
			{From: "rollback", To: "notify", On: teleos.OutcomeAlways},
		},
	}

	inv, err := dag.Invariant()
	if err != nil {
		t.Fatalf("DAG.Invariant() failed: %v", err)
	}

	// Run through teleos.Engine on the success path:
	engine, err := teleos.New(teleos.Config[wfState, string]{
		Plan: []teleos.Stage[wfState, string]{{Name: "workflow", Check: inv}},
	})
	if err != nil {
		t.Fatalf("teleos.New failed: %v", err)
	}

	st := wfState{}

	var trace []string

	for {
		rep := engine.Step(st)
		if rep.Status == teleos.Converged {
			break
		}

		if rep.Status != teleos.Frontier {
			t.Fatalf("unexpected status %s", rep.Status)
		}

		for _, eff := range rep.Want {
			trace = append(trace, eff)
			switch eff {
			case "build":
				st.buildDone = true
			case "unit":
				st.unitDone = true
			case "lint":
				st.lintDone = true
			case "deploy":
				st.deployDone = true
			case "notify":
				st.notifyDone = true
			}
		}
	}

	wantTrace := []string{"build", "unit", "lint", "deploy", "notify"}
	if len(trace) != len(wantTrace) {
		t.Fatalf("success trace=%v, want %v", trace, wantTrace)
	}

	for i := range wantTrace {
		if trace[i] != wantTrace[i] {
			t.Fatalf("success trace[%d]=%q, want %q (full=%v)", i, trace[i], wantTrace[i], trace)
		}
	}

	// Run on the failure path: build fails -> rollback -> notify (unit/lint/deploy never fire!)
	engine.Reset()

	st = wfState{buildFailed: true}
	trace = nil

	for {
		rep := engine.Step(st)
		if rep.Status == teleos.Converged {
			break
		}

		if rep.Status != teleos.Frontier {
			t.Fatalf("unexpected failure-path status %s", rep.Status)
		}

		for _, eff := range rep.Want {
			trace = append(trace, eff)
			switch eff {
			case "rollback":
				st.rollbackDone = true
			case "notify":
				st.notifyDone = true
			}
		}
	}

	wantFail := []string{"rollback", "notify"}
	if len(trace) != len(wantFail) || trace[0] != "rollback" || trace[1] != "notify" {
		t.Fatalf("failure trace=%v, want %v", trace, wantFail)
	}
}
