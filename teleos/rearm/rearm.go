// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

// Package rearm is the level-reconcile companion for ephemeral, in-process
// state established reactively off edges (such as pidfd watches, probe timers,
// or setup caches).
//
// Reactive edges remain the fast path; Reconciler periodically (and at startup)
// re-derives the desired key set from ground truth and idempotently re-arms any
// gap lost to restarts or dropped events.
package rearm

import (
	"context"
	"time"
)

// Reconciler converges a set of edge-armed, in-process arms to ground truth.
// It owns no state: the armed set lives in the caller, and Arm must be
// idempotent (returning false when k is already armed).
type Reconciler[K comparable] struct {
	// Name identifies this arm set in callbacks.
	Name string
	// Desired yields the keys ground truth says should be armed right now.
	Desired func(context.Context) ([]K, error)
	// Arm idempotently (re-)establishes k, returning true iff newly armed.
	Arm func(context.Context, K) bool
	// OnArmed is invoked when a pass newly arms one or more keys.
	OnArmed func(name string, count int)
	// OnError is invoked by Run when Desired fails, reporting the consecutive
	// failure count (reset on the first success) so callers can escalate
	// sustained failures without hard-coding a logger.
	OnError func(name string, consecutiveFailures int, err error)
}

// Reconcile arms every desired key once and returns how many were newly armed
// plus any ground-truth read error. A read error is non-fatal and leaves
// existing arms untouched.
func (r Reconciler[K]) Reconcile(ctx context.Context) (int, error) {
	if r.Desired == nil || r.Arm == nil {
		return 0, nil
	}

	keys, err := r.Desired(ctx)
	if err != nil {
		return 0, err
	}

	n := 0

	for _, k := range keys {
		if ctx.Err() != nil {
			break
		}

		if r.Arm(ctx, k) {
			n++
		}
	}

	if n > 0 && r.OnArmed != nil {
		r.OnArmed(r.Name, n)
	}

	return n, nil
}

// Run reconciles once immediately (startup adoption of survivors) and then
// every interval until ctx is done. A non-positive interval runs the single
// startup pass only.
func (r Reconciler[K]) Run(ctx context.Context, interval time.Duration) {
	fails := 0

	pass := func() {
		_, err := r.Reconcile(ctx)
		if err != nil {
			fails++

			if r.OnError != nil {
				r.OnError(r.Name, fails, err)
			}

			return
		}

		fails = 0
	}

	pass()

	if interval <= 0 {
		return
	}

	t := time.NewTicker(interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}
