package ownership_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apsis-io/velocity/ownership"
)

func TestSpanWithTimeoutFastPathZeroTimerAllocs(t *testing.T) {
	a := ownership.Own(1)
	b := ownership.Own(2)

	defer a.Release()
	defer b.Release()

	owners := []*ownership.Owner[int]{a, b}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const stage uint64 = 1 << 0

	_ = a.MarkReady(stage)
	_ = b.MarkReady(stage)

	fn := func(ptrs []*int) (int, error) {
		*ptrs[0]++
		return *ptrs[0], nil
	}

	// Warm up span state.
	if _, err := ownership.SpanMut(ctx, owners, fn, ownership.WithNeed(stage), ownership.WithTimeout(time.Second)); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}

	baseAllocs := testing.AllocsPerRun(100, func() {
		if _, err := ownership.SpanMut(
			ctx,
			owners,
			fn,
			ownership.WithNeed(stage),
			ownership.WithMark(stage),
		); err != nil {
			t.Fatalf("uncontended SpanMut failed: %v", err)
		}
	})

	withTimeoutAllocs := testing.AllocsPerRun(100, func() {
		if _, err := ownership.SpanMut(
			ctx,
			owners,
			fn,
			ownership.WithNeed(stage),
			ownership.WithMark(stage),
			ownership.WithTimeout(time.Second),
		); err != nil {
			t.Fatalf("uncontended SpanMut with WithTimeout failed: %v", err)
		}
	})
	if withTimeoutAllocs != baseAllocs {
		t.Fatalf("uncontended SpanMut with WithTimeout allocated %.0f times vs %.0f baseline (want 0 extra)", withTimeoutAllocs, baseAllocs)
	}
}

func TestSpanWithTimeoutPhase1Readiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := ownership.Own(1)
		b := ownership.Own(2)

		defer a.Release()
		defer b.Release()

		const stage1 uint64 = 1 << 0

		_ = a.MarkReady(stage1)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		start := time.Now()
		err := ownership.WithSpanWrite(ctx, []*ownership.Owner[int]{a, b}, func([]*int) error {
			t.Fatal("callback ran before readiness")
			return nil
		}, ownership.WithNeed(stage1), ownership.WithTimeout(15*time.Millisecond))

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}

		if ctx.Err() != nil {
			t.Fatalf("parent ctx unexpectedly done: %v", ctx.Err())
		}

		if elapsed := time.Since(start); elapsed != 15*time.Millisecond {
			t.Fatalf("elapsed = %v, want 15ms", elapsed)
		}
	})
}

func TestSpanWithTimeoutPhase2EagerAndBackfill(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []ownership.SpanOption
	}{
		{"Eager", []ownership.SpanOption{ownership.WithTimeout(20 * time.Millisecond)}},
		{"Backfill", []ownership.SpanOption{ownership.WithBackfill(3), ownership.WithTimeout(20 * time.Millisecond)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := ownership.Own(1)
				b := ownership.Own(2)

				defer a.Release()
				defer b.Release()

				held, err := b.BorrowMut()
				if err != nil {
					t.Fatal(err)
				}

				start := time.Now()
				err = ownership.WithSpanWrite(context.Background(), []*ownership.Owner[int]{a, b}, func([]*int) error {
					t.Fatal("callback ran while b was borrowed")
					return nil
				}, tc.opts...)

				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err = %v, want DeadlineExceeded", err)
				}

				if elapsed := time.Since(start); elapsed != 20*time.Millisecond {
					t.Fatalf("elapsed = %v, want 20ms", elapsed)
				}

				if err := held.Release(); err != nil {
					t.Fatal(err)
				}

				// Cells must be completely clean after timeout rollback.
				if err := ownership.WithSpanWrite(context.Background(), []*ownership.Owner[int]{a, b}, func(ptrs []*int) error {
					*ptrs[0] += *ptrs[1]
					return nil
				}); err != nil {
					t.Fatalf("post-timeout span failed: %v", err)
				}
			})
		})
	}
}

func TestSpanWithTimeoutSharedBudgetAcrossPhases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := ownership.Own(1)
		b := ownership.Own(2)

		defer a.Release()
		defer b.Release()

		const stage1 uint64 = 1 << 0

		held, err := b.BorrowMut()
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()

		go func() {
			time.Sleep(10 * time.Millisecond)

			_ = a.MarkReady(stage1)
			_ = b.MarkReady(stage1)
		}()

		start := time.Now()
		err = ownership.WithSpanWrite(
			context.Background(),
			[]*ownership.Owner[int]{a, b},
			func([]*int) error {
				t.Fatal("callback ran while b was held")
				return nil
			},
			ownership.WithNeed(stage1),
			ownership.WithTimeout(25*time.Millisecond),
		)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}

		// Phase 1 took 10ms, Phase 2 got the remaining 15ms -> 25ms total.
		if elapsed := time.Since(start); elapsed != 25*time.Millisecond {
			t.Fatalf("elapsed = %v, want 25ms", elapsed)
		}
	})
}

func TestSpanWithTimeoutContextCauseWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := ownership.Own(1)
		b := ownership.Own(2)

		defer a.Release()
		defer b.Release()

		held, err := b.BorrowMut()
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()

		wantCause := errors.New("parent canceled")
		ctx, cancel := context.WithCancelCause(context.Background())

		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel(wantCause)
		}()

		start := time.Now()
		err = ownership.WithSpanWrite(ctx, []*ownership.Owner[int]{a, b}, func([]*int) error {
			return nil
		}, ownership.WithTimeout(time.Hour))

		if !errors.Is(err, wantCause) {
			t.Fatalf("err = %v, want %v", err, wantCause)
		}

		if elapsed := time.Since(start); elapsed != 10*time.Millisecond {
			t.Fatalf("elapsed = %v, want 10ms", elapsed)
		}
	})
}

func TestSpanWithTimeoutZeroNonBlocking(t *testing.T) {
	a := ownership.Own(1)
	b := ownership.Own(2)

	defer a.Release()
	defer b.Release()

	const stage1 uint64 = 1 << 0

	// Phase 1 missing readiness fails immediately with DeadlineExceeded.
	if err := ownership.WithSpanWrite(
		context.Background(),
		[]*ownership.Owner[int]{a, b},
		func([]*int) error { return nil },
		ownership.WithNeed(stage1),
		ownership.WithTimeout(0),
	); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unready immediate span = %v, want DeadlineExceeded", err)
	}

	// Phase 2 busy cell fails immediately without fencing.
	held, err := b.BorrowMut()
	if err != nil {
		t.Fatal(err)
	}

	if err := ownership.WithSpanWrite(
		context.Background(),
		[]*ownership.Owner[int]{a, b},
		func([]*int) error { return nil },
		ownership.WithTimeout(0),
	); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("busy immediate span = %v, want DeadlineExceeded", err)
	}

	// Done ctx wins over immediate timeout.
	doneCtx, cancel := context.WithCancelCause(context.Background())
	wantCause := errors.New("already canceled")
	cancel(wantCause)

	if err := ownership.WithSpanWrite(
		doneCtx,
		[]*ownership.Owner[int]{a, b},
		func([]*int) error { return nil },
		ownership.WithTimeout(0),
	); !errors.Is(err, wantCause) {
		t.Fatalf("done ctx immediate span = %v, want %v", err, wantCause)
	}

	if err := held.Release(); err != nil {
		t.Fatal(err)
	}

	// Free and ready succeeds immediately.
	if err := ownership.WithSpanWrite(
		context.Background(),
		[]*ownership.Owner[int]{a, b},
		func(ptrs []*int) error {
			*ptrs[0] = 42
			return nil
		},
		ownership.WithTimeout(0),
	); err != nil {
		t.Fatalf("free immediate span failed: %v", err)
	}
}

func TestSpanWithTimeoutHeterogeneousAsyncAndOwnSpan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := ownership.Own(10)
		b := ownership.Own("hello")

		defer a.Release()
		defer b.Release()

		held, err := b.BorrowMut()
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()

		// Multiple WithTimeout keeps tighter duration.
		s := ownership.NewSpan(ownership.WithTimeout(time.Hour), ownership.WithTimeout(12*time.Millisecond))
		_ = ownership.SpanWriteOwner(s, a)
		_ = ownership.SpanWriteOwner(s, b)

		start := time.Now()

		if err := s.Run(context.Background(), func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Span.Run = %v, want DeadlineExceeded", err)
		}

		if elapsed := time.Since(start); elapsed != 12*time.Millisecond {
			t.Fatalf("Span.Run elapsed = %v, want 12ms", elapsed)
		}

		// Span.RunAsync respects WithTimeout too.
		start = time.Now()
		f := s.RunAsync(context.Background(), func() error { return nil })

		if _, err := f.Await(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Span.RunAsync = %v, want DeadlineExceeded", err)
		}

		if elapsed := time.Since(start); elapsed != 12*time.Millisecond {
			t.Fatalf("Span.RunAsync elapsed = %v, want 12ms", elapsed)
		}

		// SpanMutAsync with WithTimeout(0) fails immediately without parking.
		fa := ownership.SpanMutAsync(context.Background(), []*ownership.Owner[string]{b}, func([]*string) (int, error) {
			return 1, nil
		}, ownership.WithTimeout(0))

		if _, err := fa.Await(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("SpanMutAsync(0) = %v, want DeadlineExceeded", err)
		}

		// OwnSpanMut with WithTimeout expires cleanly.
		if _, err := ownership.OwnSpanMut(context.Background(), []*ownership.Owner[string]{b}, ownership.WithTimeout(8*time.Millisecond)); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("OwnSpanMut = %v, want DeadlineExceeded", err)
		}
	})
}
