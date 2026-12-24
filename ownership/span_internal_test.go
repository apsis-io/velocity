package ownership

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestOwnSpanDropIsOptIn(t *testing.T) {
	t.Parallel()

	c0 := Own(1)
	c1 := Own(2)

	// Without WithDrop: no Drop and no drop net armed.
	owned, err := OwnSpanMut(context.Background(), []*Owner[int]{c0, c1})
	if err != nil {
		t.Fatalf("OwnSpanMut: %v", err)
	}

	if owned.c.drop != nil || owned.c.netArg != nil {
		t.Fatal("OwnSpanMut without WithDrop must not install Drop or arm drop net")
	}

	// Map without WithDrop preserves no-Drop / no-net AND still transfers span teardown.
	mapped, err := owned.Map(func(ptrs []*int) (int, error) {
		*ptrs[0] += 10
		return *ptrs[0] + *ptrs[1], nil
	})
	if err != nil {
		t.Fatalf("Map: %v", err)
	}

	if mapped.c.drop != nil || mapped.c.netArg != nil {
		t.Fatal("Map of no-Drop OwnSpanMut without WithDrop must not install Drop or arm drop net")
	}

	if err := mapped.Close(); err != nil {
		t.Fatalf("mapped.Close: %v", err)
	}

	// Underlying cells were released by mapped.Close().
	if err := c0.WithWrite(func(v *int) error { *v += 1; return nil }); err != nil {
		t.Fatalf("c0 still locked after mapped.Close: %v", err)
	}

	// Opt-in WithDrop via OwnSpan DOES install Drop and arm the drop net.
	span := NewSpan()
	_ = SpanWriteOwner(span, c0)
	_ = SpanWriteOwner(span, c1)

	withDrop, err := OwnSpan(context.Background(), span, func() (struct{}, error) {
		return struct{}{}, nil
	}, WithDrop(func(struct{}) error {
		return nil
	}))
	if err != nil {
		t.Fatalf("OwnSpan(WithDrop): %v", err)
	}

	if withDrop.c.drop == nil || withDrop.c.netArg == nil {
		t.Fatal("OwnSpan with WithDrop must install Drop and arm drop net")
	}

	if err := withDrop.Close(); err != nil {
		t.Fatalf("withDrop.Close: %v", err)
	}
}

// A target enrolled while an episode is live is refused: it was not in the
// snapshot Acquire captured, so its slot would pass the held check and reach
// the cell with no borrow — the write path that outruns the borrow checker.
// The refused slot is inert, and the span's composition is untouched.
func TestSpanRefusesEnrollmentWhileLive(t *testing.T) {
	t.Parallel()

	a, b := Own(1), Own(2)

	s := NewSpan()
	_ = SpanWriteOwner(s, a)

	err := s.Run(context.Background(), func() error {
		sneaky := SpanWriteOwner(s, b)

		if err := sneaky.WithWrite(func(*int) error {
			t.Error("a mid-episode slot reached the cell without a borrow")
			return nil
		}); !errors.Is(err, ErrReleased) {
			t.Errorf("mid-episode slot = %v, want ErrReleased", err)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	s.mu.Lock()
	got := len(s.targets)
	s.mu.Unlock()

	if got != 1 {
		t.Fatalf("targets = %d after a refused enrollment, want 1", got)
	}

	if err := b.WithWrite(func(*int) error { return nil }); err != nil {
		t.Errorf("refused target became unmutatable: %v", err)
	}
}

// A callback that hands work to another goroutine and returns must not wedge
// the span: Run waits the in-flight Update out before releasing, so the cells
// go free afterward instead of staying borrowed forever behind a nil error.
func TestSpanRunDrainsInFlightUpdate(t *testing.T) {
	t.Parallel()

	o := Own(1)

	s := NewSpan()
	w := SpanWriteOwner(s, o)

	var (
		entered  = make(chan struct{})
		release  = make(chan struct{})
		finished atomic.Bool
	)

	errCh := make(chan error, 1)

	go func() {
		errCh <- s.Run(context.Background(), func() error {
			go func() {
				_ = w.WithWrite(func(*int) error {
					close(entered)
					<-release
					finished.Store(true)

					return nil
				})
			}()

			// Do not return until the goroutine is in flight: a drain that
			// starts before it enters would close the door in its face, and
			// this test is about the one already inside.
			<-entered

			return nil
		})
	}()

	close(release)

	if err := <-errCh; err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !finished.Load() {
		t.Fatal("Run returned while an in-flight Update was still running")
	}

	if err := s.Run(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("span wedged after Run: %v", err)
	}
}

// RunAsync's finish waits the same way: by the time the Future resolves, the
// entries are released and every lagging Update has left — which is what
// makes handing the cells to other writers afterwards safe.
func TestSpanRunAsyncDrainsInFlightUpdate(t *testing.T) {
	t.Parallel()

	o := Own(1)

	s := NewSpan()
	w := SpanWriteOwner(s, o)

	var (
		release  = make(chan struct{})
		finished atomic.Bool
	)

	f := s.RunAsync(context.Background(), func() error {
		entered := make(chan struct{})

		go func() {
			_ = w.WithWrite(func(*int) error {
				close(entered)
				<-release
				finished.Store(true)

				return nil
			})
		}()

		<-entered

		return nil
	})

	close(release)

	if _, err := f.Await(context.Background()); err != nil {
		t.Fatalf("RunAsync: %v", err)
	}

	if !finished.Load() {
		t.Fatal("Future resolved while an in-flight Update was still running")
	}

	if err := s.Run(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("span wedged after RunAsync: %v", err)
	}
}

// The release hook behind an OwnSpan owner uses the draining finish: a
// Release racing a lagging Update waits it out, so the hook cannot fail with
// nowhere to retry and leak the lease and every cell under it.
func TestOwnSpanReleaseDrainsInFlightUpdate(t *testing.T) {
	t.Parallel()

	o := Own(1)

	s := NewSpan()
	w := SpanWriteOwner(s, o)

	var (
		release  = make(chan struct{})
		finished atomic.Bool
	)

	owned, err := OwnSpan(context.Background(), s, func() (int, error) {
		entered := make(chan struct{})

		go func() {
			_ = w.WithWrite(func(*int) error {
				close(entered)
				<-release
				finished.Store(true)

				return nil
			})
		}()

		<-entered

		return 7, nil
	}, WithDrop(func(int) error { return nil }))
	if err != nil {
		t.Fatalf("OwnSpan: %v", err)
	}

	close(release)

	if err := owned.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if !finished.Load() {
		t.Fatal("Release returned while an in-flight Update was still running")
	}

	if err := s.Run(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("span wedged after the owner's Release: %v", err)
	}
}

// A Future returned before any borrow exists — a readiness gate still open —
// hangs the pending guard on every cell, so Release and Move conflict while
// the work is owed instead of ending a cell under the Future.
func TestSpanMutAsyncFutureHoldsPending(t *testing.T) {
	t.Parallel()

	const stage = 1 << 3

	o1, o2 := Own(1), Own(2)

	t.Cleanup(func() { _ = o2.Release() })

	if err := o2.MarkReady(stage); err != nil {
		t.Fatal(err)
	}

	f := SpanMutAsync(context.Background(), []*Owner[int]{o1, o2}, func([]*int) (int, error) {
		return 1, nil
	}, WithNeed(stage))

	if got := o2.State().Pending; got != 1 {
		t.Fatalf("o2.Pending = %d while the Future is outstanding, want 1", got)
	}

	if _, err := o2.Move(); !errors.Is(err, ErrConflict) {
		t.Fatalf("Move under an outstanding staged Future = %v, want ErrConflict", err)
	}

	if err := o1.MarkReady(stage); err != nil {
		t.Fatal(err)
	}

	if _, err := f.Await(context.Background()); err != nil {
		t.Fatalf("staged span: %v", err)
	}

	if got := o2.State().Pending; got != 0 {
		t.Fatalf("o2.Pending = %d after completion, want 0", got)
	}
}

// Scheduling and commit options mean nothing on a per-target slot: backfill
// and timeout belong to the span or the operation, and a mark is a
// write-commit concept. They were silently dropped before; now the slot
// constructor records the configuration error and the episode refuses to
// start.
func TestSpanTargetSlotsRejectSpanLevelOptions(t *testing.T) {
	t.Parallel()

	if err := func() error {
		o := Own(1)
		s := NewSpan()
		_ = SpanWriteOwner(s, o, WithBackfill(3))

		return s.Run(context.Background(), func() error { return nil })
	}(); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("per-target WithBackfill = %v, want ErrInvalidConfig", err)
	}

	if err := func() error {
		o := Own(1)
		s := NewSpan()
		_ = SpanWriteOwner(s, o, WithTimeout(time.Second))

		return s.Run(context.Background(), func() error { return nil })
	}(); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("per-target WithTimeout = %v, want ErrInvalidConfig", err)
	}

	if err := func() error {
		o := Own(1)
		s := NewSpan()
		_ = SpanReadOwner(s, o, WithMark(1))

		return s.Run(context.Background(), func() error { return nil })
	}(); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("read-slot WithMark = %v, want ErrInvalidConfig", err)
	}
}

// busy stays true through the drain: while episode 1's entries are still out
// behind a lagging in-flight Update, a second Run on the same span must see
// the episode as live and refuse, not set held back up and share inFlight
// and the composition with a finishing episode.
func TestSpanStaysBusyThroughDrain(t *testing.T) {
	t.Parallel()

	o := Own(1)

	s := NewSpan()
	w := SpanWriteOwner(s, o)

	var (
		entered  = make(chan struct{})
		release  = make(chan struct{})
		finished atomic.Bool
	)

	errCh := make(chan error, 1)

	go func() {
		errCh <- s.Run(context.Background(), func() error {
			go func() {
				_ = w.WithWrite(func(*int) error {
					close(entered)
					<-release
					finished.Store(true)

					return nil
				})
			}()

			<-entered

			return nil
		})
	}()

	<-entered // episode 1 is parked in the drain behind the lagging Update

	err := s.Run(context.Background(), func() error {
		t.Error("a second episode ran while the first was still draining")
		return nil
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("second Run during a drain = %v, want ErrConflict", err)
	}

	close(release)

	if err := <-errCh; err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !finished.Load() {
		t.Fatal("Run returned while the lagging Update was still running")
	}

	if err := s.Run(context.Background(), func() error { return nil }); err != nil {
		t.Fatalf("span wedged after the drain: %v", err)
	}
}
