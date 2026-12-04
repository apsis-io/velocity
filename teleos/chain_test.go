// Copyright (C) 2025-2026 Malformed C. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package teleos

import (
	"slices"
	"testing"
)

// chainWorld is a three-link foundation: a netns under mounts under a
// process.
type chainWorld struct {
	hasNet, wantNet       bool
	hasMounts, wantMounts bool
	proc, wantProc        string // "running" | "stopped"

	// netDriftResolved stands in for an observed configuration change that
	// has not been applied yet: the link exists but is not at rest.
	netDriftResolved bool
}

// chainHarness builds the netns → mounts → process chain and the effect
// applier the audit's traces run against.
func chainHarness() ([]Resource[chainWorld, string], func(*chainWorld, string)) {
	resources := []Resource[chainWorld, string]{
		{
			Exists: func(w chainWorld) bool { return w.hasNet },
			Invariant: Align(
				func(w chainWorld) bool { return w.wantNet },
				func(w chainWorld) bool { return w.hasNet },
				func(target bool, _ chainWorld) string {
					if target {
						return "CREATE_NETNS"
					}

					return "DELETE_NETNS"
				},
			),
		},
		{
			Exists: func(w chainWorld) bool { return w.hasMounts },
			Invariant: Align(
				func(w chainWorld) bool { return w.wantMounts },
				func(w chainWorld) bool { return w.hasMounts },
				func(target bool, _ chainWorld) string {
					if target {
						return "MOUNT"
					}

					return "UNMOUNT"
				},
			),
		},
		{
			// The process's desired state is existence-style: "running" or
			// not, never the empty string — a resource's not-existing is a
			// state reality can actually reach.
			Exists: func(w chainWorld) bool { return w.proc == "running" },
			Invariant: Align(
				func(w chainWorld) bool { return w.wantProc == "running" },
				func(w chainWorld) bool { return w.proc == "running" },
				func(target bool, _ chainWorld) string {
					if target {
						return "START_PROCESS"
					}

					return "SIGTERM_PROCESS"
				},
			),
		},
	}

	apply := func(w *chainWorld, eff string) {
		switch eff {
		case "CREATE_NETNS":
			w.hasNet = true
		case "DELETE_NETNS":
			w.hasNet = false
		case "MOUNT":
			w.hasMounts = true
		case "UNMOUNT":
			w.hasMounts = false
		case "START_PROCESS":
			w.proc = "running"
		case "SIGTERM_PROCESS":
			w.proc = "stopped"
		}
	}

	return resources, apply
}

// runChain drives a chain to rest, one effect per pass, and returns where
// the world ended up and what was applied to get there.
func runChain(t *testing.T, chain Invariant[chainWorld, string], apply func(*chainWorld, string), world chainWorld) (chainWorld, []string) {
	t.Helper()

	var applied []string

	for range 16 {
		done, want := chain(world)
		if done {
			return world, applied
		}

		if len(want) != 1 {
			t.Fatalf("want = %v, want one effect per pass", want)
		}

		applied = append(applied, want[0])
		apply(&world, want[0])
	}

	t.Fatalf("the chain never converged in 16 passes: applied=%v world=%+v", applied, world)

	return world, applied
}

// TestChainDeletionStopsTheProcessFirst is the deletion trace: everything
// wanted gone, everything observed present. The process stops, then the
// mounts unmount, then the netns deletes — no phase flag anywhere in the
// plan, because the release sweep runs leaf to root.
func TestChainDeletionStopsTheProcessFirst(t *testing.T) {
	resources, apply := chainHarness()

	world, applied := runChain(t, Chain(resources...), apply, chainWorld{hasNet: true, hasMounts: true, proc: "running"})

	if want := []string{"SIGTERM_PROCESS", "UNMOUNT", "DELETE_NETNS"}; !slices.Equal(applied, want) {
		t.Fatalf("applied = %v, want teardown as the leaf-to-root release", applied)
	}

	if world.hasNet || world.hasMounts || world.proc != "stopped" {
		t.Fatalf("world = %+v, want everything released", world)
	}
}

// TestChainBringupHoldsUntilTheFoundationDoes is the acquire trace: the
// process starts only after the netns and mounts hold.
func TestChainBringupHoldsUntilTheFoundationDoes(t *testing.T) {
	resources, apply := chainHarness()

	world, applied := runChain(t, Chain(resources...), apply, chainWorld{wantNet: true, wantMounts: true, wantProc: "running"})

	if want := []string{"CREATE_NETNS", "MOUNT", "START_PROCESS"}; !slices.Equal(applied, want) {
		t.Fatalf("applied = %v, want bringup as the root-to-leaf acquire", applied)
	}

	if !world.hasNet || !world.hasMounts || world.proc != "running" {
		t.Fatalf("world = %+v, want everything acquired", world)
	}
}

// TestChainCrashedProcessRestartsWithoutTouchingTheFoundation is the acid
// trace: the process died, the foundation holds, and the chain must start
// the process without deleting or rebuilding anything beneath it. The
// release sweep finds nothing pending; the acquire sweep finds one gap.
func TestChainCrashedProcessRestartsWithoutTouchingTheFoundation(t *testing.T) {
	resources, apply := chainHarness()

	started := chainWorld{wantNet: true, hasNet: true, wantMounts: true, hasMounts: true, wantProc: "running", proc: "stopped"}

	world, applied := runChain(t, Chain(resources...), apply, started)

	if want := []string{"START_PROCESS"}; !slices.Equal(applied, want) {
		t.Fatalf("applied = %v, want only the process started", applied)
	}

	if world.proc != "running" || !world.hasNet || !world.hasMounts {
		t.Fatalf("world = %+v, want the process started on an untouched foundation", world)
	}
}

// TestChainDriftingFoundationPreemptsDownstreamBuilds pins the conservative
// reading of a link that exists but is not at rest: the process's start
// waits until the drifting netns settles, because the release sweep halts
// on an existing, open link before the acquire sweep runs at all.
func TestChainDriftingFoundationPreemptsDownstreamBuilds(t *testing.T) {
	resources, apply := chainHarness()

	// The netns exists but is drifting: a second subnet was requested and
	// has not been applied. Its Rule opens on the drift until it resolves.
	drifted := []Resource[chainWorld, string]{
		{
			Exists: func(w chainWorld) bool { return w.hasNet },
			Invariant: Rule(
				func(w chainWorld) bool { return w.netDriftResolved },
				func(chainWorld) []string { return []string{"ATTACH_SUBNET"} },
			),
		},
		resources[2],
	}

	world := chainWorld{hasNet: true, wantNet: true, wantProc: "running"}

	done, want := Chain(drifted...)(world)
	if done {
		t.Fatal("chain reported done with the foundation drifting")
	}

	if len(want) != 1 || want[0] != "ATTACH_SUBNET" {
		t.Fatalf("want = %v, want the drift's effect before any downstream acquire", want)
	}

	world.netDriftResolved = true

	world, applied := runChain(t, Chain(drifted...), apply, world)

	// The drift's own effect was asserted above; from the resolved world
	// only the process start remains.
	if want := []string{"START_PROCESS"}; !slices.Equal(applied, want) {
		t.Fatalf("applied = %v, want only the process started once the drift resolved", applied)
	}
}

// TestForwardPlanDeletesTheNetnsUnderARunningUnit keeps the trap that Chain
// exists to close: a forward sweep over bringup invariants, handed a
// terminating world, halts at the first gap it meets and deletes the netns
// while the process still runs in it.
func TestForwardPlanDeletesTheNetnsUnderARunningUnit(t *testing.T) {
	world := podWorld{wantNet: false, hasNet: true, wantUnit: "stopped", unitState: "running"}

	done, want := Plan(podPlan()...)(world)
	if done {
		t.Fatal("forward plan reported done mid-teardown")
	}

	if len(want) != 1 || want[0] != "NETNS_DELETE" {
		t.Fatalf("want = %v, want the trap: NETNS_DELETE first", want)
	}
}

func TestChainWithNoLinksIsDone(t *testing.T) {
	done, want := Chain[chainWorld, string]()(chainWorld{})
	if !done || want != nil {
		t.Fatalf("vacuous chain = (%v, %v), want done", done, want)
	}
}

// TestChainReleasePreemptsAnUnrelatedAcquire pins the rolling-replacement
// shape: one link releasing (the old process stopping) happens before a
// different, independent link acquires (a netns being created) — the
// release sweep runs to the bottom before the acquire sweep starts.
func TestChainReleasePreemptsAnUnrelatedAcquire(t *testing.T) {
	resources, apply := chainHarness()

	// Mounts wanted gone (and present); netns wanted present (and absent).
	// The chain is mounts under netns is not the physical story here — what
	// matters is that a pending release anywhere preempts every acquire.
	mixed := []Resource[chainWorld, string]{
		{
			Exists: func(w chainWorld) bool { return w.hasNet },
			Invariant: Align(
				func(w chainWorld) bool { return w.wantNet },
				func(w chainWorld) bool { return w.hasNet },
				func(target bool, _ chainWorld) string {
					if target {
						return "CREATE_NETNS"
					}

					return "DELETE_NETNS"
				},
			),
		},
		resources[1], // the mounts link, wanted gone
	}

	world := chainWorld{wantNet: true, hasMounts: true, wantMounts: false}

	done, want := Chain(mixed...)(world)
	if done {
		t.Fatal("mixed chain reported done with both gaps open")
	}

	if len(want) != 1 || want[0] != "UNMOUNT" {
		t.Fatalf("want = %v, want the release to preempt the acquire", want)
	}

	apply(&world, want[0])

	done, want = Chain(mixed...)(world)
	if done || len(want) != 1 || want[0] != "CREATE_NETNS" {
		t.Fatalf("after the release: (%v, %v), want the acquire next", done, want)
	}
}

// TestChainDesiredRepairsInPlaceDriftRootToLeaf verifies Bug #6: when Desired
// is set on links, in-place configuration drift on existing links that remain
// desired is repaired root-to-leaf rather than triggering leaf-to-root release.
func TestChainDesiredRepairsInPlaceDriftRootToLeaf(t *testing.T) {
	type driftWorld struct {
		hasNet, wantNet, netConfigured    bool
		hasProc, wantProc, procConfigured bool
	}

	chain := Chain(
		Resource[driftWorld, string]{
			Exists:  func(w driftWorld) bool { return w.hasNet },
			Desired: func(w driftWorld) bool { return w.wantNet },
			Invariant: Rule(
				func(w driftWorld) bool { return w.hasNet == w.wantNet && (!w.wantNet || w.netConfigured) },
				func(w driftWorld) []string {
					if !w.wantNet {
						return []string{"DELETE_NET"}
					}

					return []string{"CONFIGURE_NET"}
				},
			),
		},
		Resource[driftWorld, string]{
			Exists:  func(w driftWorld) bool { return w.hasProc },
			Desired: func(w driftWorld) bool { return w.wantProc },
			Invariant: Rule(
				func(w driftWorld) bool { return w.hasProc == w.wantProc && (!w.wantProc || w.procConfigured) },
				func(w driftWorld) []string {
					if !w.wantProc {
						return []string{"STOP_PROC"}
					}

					return []string{"RELOAD_PROC"}
				},
			),
		},
	)

	// Both links exist and remain desired, and both have in-place drift:
	// root (CONFIGURE_NET) must run before leaf (RELOAD_PROC).
	w := driftWorld{hasNet: true, wantNet: true, hasProc: true, wantProc: true}

	done, want := chain(w)
	if done || !slices.Equal(want, []string{"CONFIGURE_NET"}) {
		t.Fatalf("first pass = (%v, %v), want CONFIGURE_NET (root-to-leaf drift repair)", done, want)
	}
}
