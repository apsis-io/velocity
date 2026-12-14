package nexty

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type timeoutLockCase struct {
	name  string
	setup func() (acquire func(context.Context, time.Duration) error, lock func(), unlock func())
}

func timeoutLockCases() []timeoutLockCase {
	return []timeoutLockCase{
		{
			name: "Mutex",
			setup: func() (func(context.Context, time.Duration) error, func(), func()) {
				var m Mutex

				return m.LockTimeout, m.Lock, m.Unlock
			},
		},
		{
			name: "TryMutex",
			setup: func() (func(context.Context, time.Duration) error, func(), func()) {
				m := NewTryMutex()

				return m.LockTimeout, m.Lock, m.Unlock
			},
		},
		{
			name: "NamedMutex/first",
			setup: func() (func(context.Context, time.Duration) error, func(), func()) {
				var m NamedMutex

				return func(ctx context.Context, d time.Duration) error { return m.LockTimeout(ctx, "k", d) },
					func() { m.Lock("k") },
					func() { m.Unlock("k") }
			},
		},
		{
			name: "NamedMutex/shard",
			setup: func() (func(context.Context, time.Duration) error, func(), func()) {
				var m NamedMutex
				m.Lock("first")
				m.Unlock("first")

				return func(ctx context.Context, d time.Duration) error { return m.LockTimeout(ctx, "k", d) },
					func() { m.Lock("k") },
					func() { m.Unlock("k") }
			},
		},
		{
			name: "Semaphore/1",
			setup: func() (func(context.Context, time.Duration) error, func(), func()) {
				s := NewSemaphore(1)

				return s.AcquireTimeout, s.Acquire, s.Release
			},
		},
		{
			name: "Semaphore/2",
			setup: func() (func(context.Context, time.Duration) error, func(), func()) {
				s := NewSemaphore(2)
				s.Acquire() // leave 1 free slot so lock/unlock saturates capacity

				return s.AcquireTimeout, s.Acquire, s.Release
			},
		},
	}
}

func TestLockTimeoutFastPathZeroAllocs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, tc := range timeoutLockCases() {
		t.Run(tc.name, func(t *testing.T) {
			acquire, _, unlock := tc.setup()

			// Warm up NamedMutex first/cached slot before measuring.
			if err := acquire(ctx, time.Second); err != nil {
				t.Fatalf("warmup failed: %v", err)
			}

			unlock()

			allocs := testing.AllocsPerRun(100, func() {
				if err := acquire(ctx, time.Second); err != nil {
					t.Fatalf("uncontended LockTimeout failed: %v", err)
				}

				unlock()
			})
			if allocs != 0 {
				t.Fatalf("uncontended LockTimeout allocated %.0f times, want 0", allocs)
			}
		})
	}
}

func TestLockTimeoutContextWinsWithCause(t *testing.T) {
	wantCause := errors.New("parent request canceled")

	for _, tc := range timeoutLockCases() {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				acquire, lock, unlock := tc.setup()
				lock()

				defer unlock()

				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)

				go func() {
					time.Sleep(10 * time.Millisecond)
					cancel(wantCause)
				}()

				start := time.Now()
				err := acquire(ctx, time.Hour)

				if !errors.Is(err, wantCause) {
					t.Fatalf("err = %v, want %v", err, wantCause)
				}

				if elapsed := time.Since(start); elapsed != 10*time.Millisecond {
					t.Fatalf("elapsed = %v, want 10ms", elapsed)
				}
			})
		})
	}
}

func TestLockTimeoutExpiresBeforeContext(t *testing.T) {
	for _, tc := range timeoutLockCases() {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				acquire, lock, unlock := tc.setup()
				lock()

				defer unlock()

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				start := time.Now()
				err := acquire(ctx, 20*time.Millisecond)

				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err = %v, want DeadlineExceeded", err)
				}

				if ctx.Err() != nil {
					t.Fatalf("parent ctx unexpectedly done: %v", ctx.Err())
				}

				if elapsed := time.Since(start); elapsed != 20*time.Millisecond {
					t.Fatalf("elapsed = %v, want 20ms", elapsed)
				}
			})
		})
	}
}

func TestLockTimeoutEarlierContextDeadline(t *testing.T) {
	wantCause := errors.New("caller deadline hit first")

	for _, tc := range timeoutLockCases() {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				acquire, lock, unlock := tc.setup()
				lock()

				defer unlock()

				ctx, cancel := context.WithTimeoutCause(context.Background(), 15*time.Millisecond, wantCause)
				defer cancel()

				start := time.Now()
				err := acquire(ctx, time.Hour)

				if !errors.Is(err, wantCause) {
					t.Fatalf("err = %v, want %v", err, wantCause)
				}

				if elapsed := time.Since(start); elapsed != 15*time.Millisecond {
					t.Fatalf("elapsed = %v, want 15ms", elapsed)
				}
			})
		})
	}
}

func TestLockTimeoutDoneContextAndNonPositive(t *testing.T) {
	wantCause := errors.New("already done")

	for _, tc := range timeoutLockCases() {
		t.Run(tc.name, func(t *testing.T) {
			acquire, lock, unlock := tc.setup()

			doneCtx, cancel := context.WithCancelCause(context.Background())
			cancel(wantCause)

			// Done context must fail with cause even when lock is free.
			for _, d := range []time.Duration{-time.Second, 0, time.Hour} {
				if err := acquire(doneCtx, d); !errors.Is(err, wantCause) {
					t.Fatalf("done ctx timeout=%v: err = %v, want %v", d, err, wantCause)
				}
			}

			// Lock must still be free.
			if err := acquire(context.Background(), 0); err != nil {
				t.Fatalf("lock was acquired by done ctx: %v", err)
			}

			// While held, non-positive timeout fails immediately with DeadlineExceeded.
			for _, d := range []time.Duration{-time.Second, 0} {
				if err := acquire(context.Background(), d); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("held lock timeout=%v: err = %v, want DeadlineExceeded", d, err)
				}
			}

			unlock()

			// Confirm lock/unlock still works cleanly.
			lock()
			unlock()
		})
	}
}

func TestLockTimeoutConcurrentCancelAndExpiry(t *testing.T) {
	for _, tc := range timeoutLockCases() {
		t.Run(tc.name, func(t *testing.T) {
			acquire, lock, unlock := tc.setup()
			for range 100 {
				lock()

				ctx, cancel := context.WithCancelCause(context.Background())
				cause := errors.New("race cancel")

				var wg WaitGroup
				wg.Go(func() {
					if err := acquire(ctx, time.Microsecond); err == nil {
						unlock()
					}
				})
				wg.Go(func() {
					cancel(cause)
				})
				wg.Wait()
				unlock()
			}
		})
	}
}

func TestContextCausePreserved(t *testing.T) {
	cause := errors.New("custom cancel cause")

	t.Run("OnceMutex", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var om OnceMutex
			if !om.Lock() {
				t.Fatal("leader lock failed")
			}

			ctx, cancel := context.WithCancelCause(context.Background())

			go func() {
				time.Sleep(5 * time.Millisecond)
				cancel(cause)
			}()

			if ok, err := om.LockContext(ctx); ok || !errors.Is(err, cause) {
				t.Fatalf("OnceMutex.LockContext = (%v, %v), want (false, %v)", ok, err, cause)
			}

			om.Unlock()
		})
	})

	t.Run("NamedOnceMutex", func(t *testing.T) {
		var nom NamedOnceMutex

		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)

		if ok, err := nom.LockContext(ctx, "k"); ok || !errors.Is(err, cause) {
			t.Fatalf("NamedOnceMutex.LockContext = (%v, %v), want (false, %v)", ok, err, cause)
		}
	})

	t.Run("Once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var o Once

			release := make(chan struct{})

			go o.Do(func() { <-release })

			synctest.Wait()

			ctx, cancel := context.WithCancelCause(context.Background())

			go func() {
				time.Sleep(5 * time.Millisecond)
				cancel(cause)
			}()

			if err := o.DoContext(ctx, func() { t.Error("waiter ran f") }); !errors.Is(err, cause) {
				t.Fatalf("Once.DoContext = %v, want %v", err, cause)
			}

			close(release)
		})
	})

	t.Run("WaitGroup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var wg WaitGroup
			wg.Add(1)

			ctx, cancel := context.WithCancelCause(context.Background())

			go func() {
				time.Sleep(5 * time.Millisecond)
				cancel(cause)
			}()

			if err := wg.WaitContext(ctx); !errors.Is(err, cause) {
				t.Fatalf("WaitGroup.WaitContext = %v, want %v", err, cause)
			}

			wg.Done()
		})
	})

	t.Run("ControlWaitGroup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cwg := NewControlWaitGroup(1)
			release := make(chan struct{})

			cwg.Do(func() { <-release })

			ctx, cancel := context.WithCancelCause(context.Background())

			go func() {
				time.Sleep(5 * time.Millisecond)
				cancel(cause)
			}()

			if err := cwg.DoContext(ctx, func() { t.Error("canceled task ran") }); !errors.Is(err, cause) {
				t.Fatalf("ControlWaitGroup.DoContext = %v, want %v", err, cause)
			}

			ctx2, cancel2 := context.WithCancelCause(context.Background())

			go func() {
				time.Sleep(5 * time.Millisecond)
				cancel2(cause)
			}()

			if err := cwg.WaitContext(ctx2); !errors.Is(err, cause) {
				t.Fatalf("ControlWaitGroup.WaitContext = %v, want %v", err, cause)
			}

			close(release)
			cwg.Wait()
		})
	})
}
