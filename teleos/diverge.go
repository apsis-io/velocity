// Copyright (C) 2025-2026 Malformed C. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package teleos

import (
	"errors"
	"fmt"
	"slices"
)

// Policy controls how a convergent join node combines its upstream branches,
// generalizing Ansible Automation Platform's workflow convergence modes to
// level-triggered invariants.
type Policy int

const (
	// ConvergeAll (AND-join): every reachable upstream branch must satisfy
	// equilibrium before the join (and anything downstream of it) fires.
	ConvergeAll Policy = iota

	// ConvergeAny (OR-join): satisfied as soon as any reachable upstream
	// branch holds equilibrium; every reachable divergent outcome must be
	// covered by a branch or finalizer.
	ConvergeAny

	// ConvergeAlways (unconditional finalizer): fires once all upstream
	// branches have settled regardless of success or failure.
	ConvergeAlways
)

func (p Policy) String() string {
	switch p {
	case ConvergeAll:
		return "converge:ALL"
	case ConvergeAny:
		return "converge:ANY"
	case ConvergeAlways:
		return "converge:ALWAYS"
	default:
		return fmt.Sprintf("policy(%d)", int(p))
	}
}

// Outcome classifies the present observed state of a divergent step.
type Outcome int

const (
	// OutcomePending means the step has not yet settled; its want effects
	// should be applied on this pass.
	OutcomePending Outcome = iota

	// OutcomeSuccess means the step converged to its desired resting state.
	OutcomeSuccess

	// OutcomeFailure means the step observed a failure state that should
	// route along on_failure / on_always edges.
	OutcomeFailure

	// OutcomeAlways is an edge trigger matching either OutcomeSuccess or
	// OutcomeFailure once the upstream node has settled.
	OutcomeAlways
)

func (o Outcome) String() string {
	switch o {
	case OutcomePending:
		return "pending"
	case OutcomeSuccess:
		return "on_success"
	case OutcomeFailure:
		return "on_failure"
	case OutcomeAlways:
		return "on_always"
	default:
		return fmt.Sprintf("outcome(%d)", int(o))
	}
}

// OutcomeCheck is a pure level-triggered sensor over S that classifies a step
// as OutcomePending (emitting restoring effects), OutcomeSuccess, or
// OutcomeFailure.
type OutcomeCheck[S, E any] func(state S) (Outcome, []E)

// FromInvariant adapts a standard binary Invariant into an OutcomeCheck that
// returns OutcomeSuccess when done and OutcomePending with want otherwise.
func FromInvariant[S, E any](inv Invariant[S, E]) OutcomeCheck[S, E] {
	return func(state S) (Outcome, []E) {
		if done, want := inv(state); done {
			return OutcomeSuccess, nil
		} else {
			return OutcomePending, want
		}
	}
}

// Diverge routes level-triggered convergence along onSuccess, onFailure, and
// onAlways branches according to check's observed Outcome. Any nil branch is
// treated as vacuously satisfied.
func Diverge[S, E any](
	check OutcomeCheck[S, E],
	onSuccess Invariant[S, E],
	onFailure Invariant[S, E],
	onAlways Invariant[S, E],
) Invariant[S, E] {
	return func(state S) (bool, []E) {
		out, want := check(state)
		switch out {
		case OutcomePending:
			return false, want
		case OutcomeSuccess:
			if onSuccess != nil {
				if done, w := onSuccess(state); !done {
					return false, w
				}
			}
		case OutcomeFailure:
			if onFailure != nil {
				if done, w := onFailure(state); !done {
					return false, w
				}
			}
		case OutcomeAlways:
			// OutcomeAlways is an edge matcher; treat as settled.
		}

		if onAlways != nil {
			return onAlways(state)
		}

		return true, nil
	}
}

// Converge composes invariants under policy:
//   - ConvergeAll: identical to Concurrent (all children must hold).
//   - ConvergeAny: holds as soon as any child holds; otherwise aggregates wants.
//   - ConvergeAlways: evaluates every child unconditionally and aggregates wants
//     until all finalizers hold.
func Converge[S, E any](policy Policy, invariants ...Invariant[S, E]) Invariant[S, E] {
	if len(invariants) == 0 {
		return func(S) (bool, []E) { return true, nil }
	}

	switch policy {
	case ConvergeAny:
		return func(state S) (bool, []E) {
			var want []E

			for _, inv := range invariants {
				d, w := inv(state)
				if d {
					return true, nil
				}

				want = append(want, w...)
			}

			return false, want
		}
	case ConvergeAll, ConvergeAlways:
		return Concurrent(invariants...)
	default:
		return Concurrent(invariants...)
	}
}

var (
	ErrDuplicateNode       = errors.New("teleos: duplicate DAG node")
	ErrUnknownNode         = errors.New("teleos: edge references unknown DAG node")
	ErrInvalidEdgeOutcome  = errors.New("teleos: edge outcome must be on_success, on_failure, or on_always")
	ErrNilNodeCheck        = errors.New("teleos: DAG node has nil check")
	ErrCycle               = errors.New("teleos: DAG contains cycle")
	ErrConvergeAllDeadlock = errors.New("teleos: converge:ALL join depends on mutually exclusive divergent branches")
	ErrUncoveredFailure    = errors.New("teleos: divergent non-pure node misses on_failure or on_always handler")
)

// DAGNode is one step in a divergent/convergent workflow DAG.
type DAGNode[S, E any] struct {
	ID     string
	Policy Policy
	// Pure marks a node whose Check never yields OutcomeFailure, exempting
	// it from requiring an on_failure / on_always edge when it fans out.
	Pure  bool
	Check OutcomeCheck[S, E]
}

// DAGEdge connects From -> To when From settles with outcome On.
type DAGEdge struct {
	From string
	To   string
	On   Outcome
}

// DAG is a level-triggered divergent/convergent workflow graph. Validate
// enforces acyclicity, valid endpoints, convergence deadlock freedom, and
// failure-branch coverage; Invariant compiles the DAG into a standard
// teleos.Invariant that plugs directly into Engine and converge.Converger.
type DAG[S, E any] struct {
	Nodes []DAGNode[S, E]
	Edges []DAGEdge
}

// Validate checks structural soundness of the divergent/convergent DAG.
func (d DAG[S, E]) Validate() error {
	_, err := d.topoOrder()
	return err
}

func (d DAG[S, E]) topoOrder() ([]int, error) {
	n := len(d.Nodes)
	idxByID := make(map[string]int, n)

	for i, node := range d.Nodes {
		if node.ID == "" {
			return nil, fmt.Errorf("%w: empty node ID at index %d", ErrUnknownNode, i)
		}

		if _, exists := idxByID[node.ID]; exists {
			return nil, fmt.Errorf("%w: %q", ErrDuplicateNode, node.ID)
		}

		if node.Check == nil {
			return nil, fmt.Errorf("%w: %q", ErrNilNodeCheck, node.ID)
		}

		idxByID[node.ID] = i
	}

	outEdges := make([][]DAGEdge, n)
	inEdges := make([][]DAGEdge, n)
	inDeg := make([]int, n)

	for _, e := range d.Edges {
		u, okU := idxByID[e.From]
		if !okU {
			return nil, fmt.Errorf("%w: from %q", ErrUnknownNode, e.From)
		}

		v, okV := idxByID[e.To]
		if !okV {
			return nil, fmt.Errorf("%w: to %q", ErrUnknownNode, e.To)
		}

		if e.On != OutcomeSuccess && e.On != OutcomeFailure && e.On != OutcomeAlways {
			return nil, fmt.Errorf("%w: %s -> %s (%s)", ErrInvalidEdgeOutcome, e.From, e.To, e.On)
		}

		outEdges[u] = append(outEdges[u], e)
		inEdges[v] = append(inEdges[v], e)
		inDeg[v]++
	}

	// Kahn's topological sort for acyclicity.
	queue := make([]int, 0, n)
	for i := range n {
		if inDeg[i] == 0 {
			queue = append(queue, i)
		}
	}

	order := make([]int, 0, n)

	for head := 0; head < len(queue); head++ {
		u := queue[head]
		order = append(order, u)

		for _, e := range outEdges[u] {
			v := idxByID[e.To]

			inDeg[v]--
			if inDeg[v] == 0 {
				queue = append(queue, v)
			}
		}
	}

	if len(order) != n {
		return nil, ErrCycle
	}

	// Coverage check: any non-pure node with an on_success edge must also cover
	// Failure via either an on_failure or on_always edge.
	for i, node := range d.Nodes {
		if node.Pure || len(outEdges[i]) == 0 {
			continue
		}

		var hasSuccess, hasFailureOrAlways bool

		for _, e := range outEdges[i] {
			switch e.On {
			case OutcomeSuccess:
				hasSuccess = true
			case OutcomeFailure, OutcomeAlways:
				hasFailureOrAlways = true
			}
		}

		if hasSuccess && !hasFailureOrAlways {
			return nil, fmt.Errorf("%w: node %q", ErrUncoveredFailure, node.ID)
		}
	}

	// Deadlock check: propagate single-source branch guards (nodeIdx -> required Outcome)
	// along single-incoming-edge chains; if a ConvergeAll node requires both
	// OutcomeSuccess and OutcomeFailure from the same upstream node, it can never fire.
	guards := make([]map[int]Outcome, n)

	for _, u := range order {
		node := d.Nodes[u]

		ins := inEdges[u]
		if len(ins) == 0 {
			continue
		}

		switch node.Policy {
		case ConvergeAll:
			merged := make(map[int]Outcome)

			for _, e := range ins {
				p := idxByID[e.From]
				if err := mergeGuard(merged, p, e.On, node.ID, d.Nodes); err != nil {
					return nil, err
				}

				for src, req := range guards[p] {
					if err := mergeGuard(merged, src, req, node.ID, d.Nodes); err != nil {
						return nil, err
					}
				}
			}

			guards[u] = merged
		case ConvergeAny, ConvergeAlways:
			// OR-join / always-join does not conjoin sibling branch guards;
			// preserve guards only if there is a single predecessor.
			if len(ins) == 1 {
				e := ins[0]
				p := idxByID[e.From]

				g := make(map[int]Outcome, len(guards[p])+1)
				for k, v := range guards[p] {
					g[k] = v
				}

				if e.On == OutcomeSuccess || e.On == OutcomeFailure {
					g[p] = e.On
				}

				guards[u] = g
			}
		}
	}

	return order, nil
}

func mergeGuard[S, E any](merged map[int]Outcome, src int, req Outcome, joinID string, nodes []DAGNode[S, E]) error {
	if req != OutcomeSuccess && req != OutcomeFailure {
		return nil
	}

	if prev, ok := merged[src]; ok && prev != req {
		return fmt.Errorf("%w: join %q requires both %s and %s of %q",
			ErrConvergeAllDeadlock, joinID, prev, req, nodes[src].ID)
	}

	merged[src] = req

	return nil
}

// Invariant validates the DAG and returns a pure level-triggered Invariant.
// On every pass, each node's eligibility is derived purely from upstream
// observed outcomes and its Policy (ConvergeAll, ConvergeAny, ConvergeAlways):
//   - Roots (no incoming edges) are always eligible.
//   - ConvergeAll: eligible once every incoming edge's source has settled AND
//     matched its edge trigger (OutcomeAlways matches Success or Failure).
//   - ConvergeAny: eligible once any incoming edge's source has settled and
//     matched its trigger.
//   - ConvergeAlways: eligible once every incoming edge's source has settled
//     (Success or Failure), regardless of outcome.
//
// Any eligible node whose Check yields OutcomePending contributes its want
// effects; the DAG holds equilibrium once no eligible node is OutcomePending.
func (d DAG[S, E]) Invariant() (Invariant[S, E], error) {
	order, err := d.topoOrder()
	if err != nil {
		return nil, err
	}

	n := len(d.Nodes)

	idxByID := make(map[string]int, n)
	for i, node := range d.Nodes {
		idxByID[node.ID] = i
	}

	type indexedEdge struct {
		from int
		on   Outcome
	}

	inEdges := make([][]indexedEdge, n)

	for _, e := range d.Edges {
		v := idxByID[e.To]
		inEdges[v] = append(inEdges[v], indexedEdge{from: idxByID[e.From], on: e.On})
	}

	nodes := slices.Clone(d.Nodes)

	return func(state S) (bool, []E) {
		outcomes := make([]Outcome, n)
		eligible := make([]bool, n)
		done := true

		var want []E

		for _, u := range order {
			ins := inEdges[u]

			var run bool

			if len(ins) == 0 {
				run = true
			} else {
				switch nodes[u].Policy {
				case ConvergeAll:
					run = true

					for _, e := range ins {
						if !eligible[e.from] || !edgeMatches(outcomes[e.from], e.on) {
							run = false
							break
						}
					}
				case ConvergeAny:
					for _, e := range ins {
						if eligible[e.from] && edgeMatches(outcomes[e.from], e.on) {
							run = true
							break
						}
					}
				case ConvergeAlways:
					// Fires once at least one predecessor was eligible and every
					// eligible predecessor has settled (not Pending).
					var anyEligible bool

					allSettled := true

					for _, e := range ins {
						if eligible[e.from] {
							anyEligible = true

							if outcomes[e.from] == OutcomePending {
								allSettled = false
								break
							}
						}
					}

					run = anyEligible && allSettled
				}
			}

			if !run {
				continue
			}

			eligible[u] = true
			out, w := nodes[u].Check(state)

			outcomes[u] = out
			if out == OutcomePending {
				done = false

				want = append(want, w...)
			}
		}

		return done, want
	}, nil
}

func edgeMatches(actual, trigger Outcome) bool {
	if actual == OutcomePending {
		return false
	}

	if trigger == OutcomeAlways {
		return actual == OutcomeSuccess || actual == OutcomeFailure
	}

	return actual == trigger
}
