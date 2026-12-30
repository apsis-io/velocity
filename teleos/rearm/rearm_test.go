// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

package rearm

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestReconcileArmsOnlyTheGap(t *testing.T) {
	armed := map[string]bool{}
	desired := []string{"a", "b", "c"}

	var reported int

	rc := Reconciler[string]{
		Name:    "test",
		Desired: func(context.Context) ([]string, error) { return desired, nil },
		Arm: func(_ context.Context, k string) bool {
			if armed[k] {
				return false
			}

			armed[k] = true

			return true
		},
		OnArmed: func(name string, count int) {
			if name != "test" {
				t.Errorf("OnArmed name = %q, want test", name)
			}

			reported += count
		},
	}

	if n, err := rc.Reconcile(context.Background()); err != nil || n != 3 {
		t.Fatalf("first pass = (%d, %v), want (3, nil)", n, err)
	}

	if n, err := rc.Reconcile(context.Background()); err != nil || n != 0 {
		t.Fatalf("second pass = (%d, %v), want (0, nil)", n, err)
	}

	desired = append(desired, "d")

	if n, err := rc.Reconcile(context.Background()); err != nil || n != 1 {
		t.Fatalf("gap pass = (%d, %v), want (1, nil)", n, err)
	}

	if reported != 4 {
		t.Fatalf("OnArmed total = %d, want 4", reported)
	}

	for _, k := range []string{"a", "b", "c", "d"} {
		if !armed[k] {
			t.Fatalf("key %q never armed", k)
		}
	}
}

func TestReconcileGroundTruthErrorIsNonFatal(t *testing.T) {
	armCalls := 0
	rc := Reconciler[string]{
		Desired: func(context.Context) ([]string, error) { return nil, errors.New("bus down") },
		Arm:     func(context.Context, string) bool { armCalls++; return true },
	}

	n, err := rc.Reconcile(context.Background())
	if n != 0 {
		t.Fatalf("armed %d on a ground-truth error, want 0", n)
	}

	if err == nil {
		t.Fatal("Reconcile should return the ground-truth error")
	}

	if armCalls != 0 {
		t.Fatalf("Arm called %d times despite Desired error", armCalls)
	}
}

func TestRunTracksConsecutiveFailuresAndResets(t *testing.T) {
	var (
		attempt atomic.Int32
		maxFail atomic.Int32
		resetOK atomic.Bool
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rc := Reconciler[string]{
		Name: "test",
		Desired: func(context.Context) ([]string, error) {
			n := attempt.Add(1)
			if n <= 3 || n == 5 {
				return nil, errors.New("bus down")
			}

			return nil, nil
		},
		Arm: func(context.Context, string) bool { return false },
		OnError: func(name string, consecutive int, _ error) {
			if name != "test" {
				t.Errorf("OnError name = %q, want test", name)
			}

			if int32(consecutive) > maxFail.Load() {
				maxFail.Store(int32(consecutive))
			}

			if attempt.Load() == 5 && consecutive == 1 {
				resetOK.Store(true)
				cancel()
			}
		},
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		rc.Run(ctx, 2*time.Millisecond)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not observe failure streak and reset")
	}

	if got := maxFail.Load(); got != 3 {
		t.Fatalf("max consecutive failures = %d, want 3", got)
	}

	if !resetOK.Load() {
		t.Fatal("expected consecutive failure counter to reset to 1 after success")
	}
}

func TestRunReconcilesThenStops(t *testing.T) {
	var passes atomic.Int32

	ctx, cancel := context.WithCancel(context.Background())
	rc := Reconciler[string]{
		Desired: func(context.Context) ([]string, error) { passes.Add(1); return nil, nil },
		Arm:     func(context.Context, string) bool { return false },
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		rc.Run(ctx, time.Hour)
	}()

	deadline := time.Now().Add(time.Second)
	for passes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	if passes.Load() == 0 {
		t.Fatal("Run did not do the immediate startup reconcile")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after ctx cancel")
	}
}
