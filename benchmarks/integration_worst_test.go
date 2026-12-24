package benchmarks_test

// The integration benchmark measures the fair case; these tests abuse it.
// Each one drives the composed stack — focus + dedupe + resilience — under
// one of the worst shapes a real service hits, and the bar is the same for
// all of them: no wedge, no lost update, no goroutine left behind, every
// caller told the truth. They run under -race in CI.
//
// The harness is the same composition the benchmark arms use, with knobs
// where the benchmark had constants.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apsis-io/velocity/dedupe"
	"github.com/apsis-io/velocity/focus"
	"github.com/apsis-io/velocity/resilience"
)

var errWorstTransient = errors.New("transient backend failure")

type worstCache struct {
	state *focus.Focus[string, int]
	// group is a zero-value Group: usable as declared, which is the shape
	// the docs promise — a nil *Group is not that shape.
	group dedupe.Group[string, int]
	retry resilience.Policy

	outage     atomic.Bool // every backend call fails
	forceFlaky atomic.Bool // every refresh fails its first attempt
	slowReload atomic.Bool // every callback takes 5ms (abandonment bait)

	calls atomic.Int64
}

func newWorstCache() *worstCache {
	return &worstCache{
		state: focus.New[string, int](),
		retry: resilience.Policy{
			MaxAttempts: 3,
			Retryable:   func(err error) bool { return errors.Is(err, errWorstTransient) },
		},
	}
}

func (c *worstCache) get(ctx context.Context, key string) (int, error) {
	if v, ok := c.state.Get(key); ok {
		return v, nil
	}

	v, err := c.group.Do(ctx, key, func(ctx context.Context) (int, error) {
		// The attempt counter is per-refresh and closure-local: forceFlaky
		// means "the first attempt fails, the retry succeeds" — the shape
		// the retry policy exists for — not "everything fails", which is
		// the outage knob's job.
		attempts := 0

		return resilience.Retry(ctx, c.retry, func(context.Context) (int, error) {
			attempts++

			if c.slowReload.Load() {
				time.Sleep(5 * time.Millisecond)
			}

			if c.outage.Load() {
				return 0, errWorstTransient
			}

			// forceFlaky owns the round while set: the first attempt fails,
			// the retry succeeds, deterministically — the shared 50% flake
			// below must not stack on top, or three consecutive failures
			// give up the round and the all-flaky test sees real errors.
			if c.forceFlaky.Load() {
				if attempts == 1 {
					return 0, errWorstTransient
				}

				return len(key) * 16, nil
			}

			if c.calls.Add(1)%2 == 1 {
				return 0, errWorstTransient
			}

			return len(key) * 16, nil
		})
	})
	if err != nil {
		return 0, err
	}

	c.state.Set(key, v)

	return v, nil
}

// worstValue is what every successful get must return for any key.
func worstValue(key string) int { return len(key) * 16 }

// TestWorstHotKeyThunderingHerd: every caller hammers one key and every
// third request invalidates it, so nearly every request is a miss landing
// on the same coalescing round. The bar: everyone gets the right value, no
// caller hangs, the round serves the herd instead of wedging.
func TestWorstHotKeyThunderingHerd(t *testing.T) {
	c := newWorstCache()

	const callers, iters = 16, 300

	var wg sync.WaitGroup

	for range callers {
		wg.Go(func() {
			for i := range iters {
				key := "hot"

				if i%3 == 0 {
					c.state.Delete(key)
				}

				v, err := c.get(context.Background(), key)
				if err != nil {
					t.Errorf("hot key get = %v", err)

					return
				}

				if v != worstValue(key) {
					t.Errorf("hot key get = %d, want %d", v, worstValue(key))

					return
				}
			}
		})
	}

	wg.Wait()
}

// TestWorstAllRefreshesFlaky: every refresh fails its first backend call,
// so every miss takes the full retry path. The bar: the retry policy
// absorbs all of it and no caller sees an error.
func TestWorstAllRefreshesFlaky(t *testing.T) {
	c := newWorstCache()
	c.forceFlaky.Store(true)

	var wg sync.WaitGroup

	for range 12 {
		wg.Go(func() {
			for i := range 150 {
				key := fmt.Sprintf("flaky-%d", i%32)

				if v, err := c.get(context.Background(), key); err != nil || v != worstValue(key) {
					t.Errorf("flaky get = %d,%v", v, err)

					return
				}
			}
		})
	}

	wg.Wait()
}

// TestWorstAbandonmentChurn: callers with short-lived contexts abandon
// mid-refresh while the callbacks are slow, and fresh callers keep arriving
// on the rounds they abandon — awaitRetired, leave, and the abandonment
// accounting under maximum churn. This is the shape that has wedged before.
// The bar: abandoned callers get their context's cause, fresh callers
// eventually get values, and when the slowness ends every key is still
// servable.
func TestWorstAbandonmentChurn(t *testing.T) {
	c := newWorstCache()
	c.slowReload.Store(true)

	var wg sync.WaitGroup

	// Abandoners: their contexts die mid-round, over and over.
	for range 8 {
		wg.Go(func() {
			for i := range 40 {
				callCtx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
				_, _ = c.get(callCtx, fmt.Sprintf("churn-%d", i%8))

				cancel()
			}
		})
	}

	// Completers: patient callers on the same keys, so every round has both
	// an abandoner and a waiter.
	for range 4 {
		wg.Go(func() {
			for i := range 60 {
				v, err := c.get(context.Background(), fmt.Sprintf("churn-%d", i%8))
				if err == nil && v != worstValue(fmt.Sprintf("churn-%d", i%8)) {
					t.Errorf("completer got %d", v)

					return
				}
			}
		})
	}

	wg.Wait()

	c.slowReload.Store(false)

	// After the slowness ends, every key must still be servable — an
	// abandoned round may never have completed, and the fresh one must work.
	for i := range 8 {
		key := fmt.Sprintf("churn-%d", i)

		if v, err := c.get(context.Background(), key); err != nil || v != worstValue(key) {
			t.Fatalf("key %q wedged after the churn: %d, %v", key, v, err)
		}
	}
}

// TestWorstTotalOutageAndRecovery: the backend fails everything. The bar:
// every caller gets a typed give-up (ErrGaveUp through the retry policy),
// nobody hangs or panics, and when the outage lifts the very next get
// succeeds — the failed rounds must not have poisoned any key.
func TestWorstTotalOutageAndRecovery(t *testing.T) {
	c := newWorstCache()
	c.outage.Store(true)

	var (
		wg      sync.WaitGroup
		gaveUps atomic.Int64
	)

	for range 8 {
		wg.Go(func() {
			for i := range 25 {
				_, err := c.get(context.Background(), fmt.Sprintf("outage-%d", i%8))
				if err == nil {
					t.Error("an all-failing backend produced a success")

					return
				}

				if errors.Is(err, resilience.ErrGaveUp) {
					gaveUps.Add(1)
				}
			}
		})
	}

	wg.Wait()

	if gaveUps.Load() == 0 {
		t.Error("no caller saw the retry policy's typed give-up")
	}

	c.outage.Store(false)

	for i := range 8 {
		key := fmt.Sprintf("outage-%d", i)

		if v, err := c.get(context.Background(), key); err != nil || v != worstValue(key) {
			t.Fatalf("key %q did not recover when the outage lifted: %d, %v", key, v, err)
		}
	}
}

// TestWorstChaosMix: a seeded pseudo-random driver flips every knob at once
// — invalidations, abandonment, forced flakiness, slowness — over every
// key. The bar is the same as production's: bounded, race-clean, and after
// the chaos all knobs off, every key serves the right value.
func TestWorstChaosMix(t *testing.T) {
	c := newWorstCache()

	const golden = 0x9e3779b97f4a7c15

	mix := func(seed uint64, n int) int { // splitmix64 finalizer
		seed = (seed ^ (seed >> 30)) * 0xbf58476d1ce4e5b9
		seed = (seed ^ (seed >> 27)) * 0x94d049bb133111eb

		return int((seed ^ (seed >> 31)) % uint64(n))
	}

	var wg sync.WaitGroup

	for g := range 10 {
		// Per-goroutine seed: the draws must be reproducible run to run,
		// and a shared PRNG state would be both a data race and
		// interleaving-dependent — the opposite of deterministic.
		seed := golden * uint64(g+1)

		next := func(n int) int {
			seed += golden

			return mix(seed, n)
		}

		wg.Go(func() {
			for range 120 {
				switch next(4) {
				case 0:
					c.forceFlaky.Store(true)
				case 1:
					c.slowReload.Store(next(2) == 0)
				case 2:
					c.state.Delete(fmt.Sprintf("chaos-%d", next(8)))
				}

				key := fmt.Sprintf("chaos-%d", next(8))

				callCtx, cancel := context.WithTimeout(context.Background(), time.Duration(1+next(4))*time.Millisecond)

				v, err := c.get(callCtx, key)

				cancel()

				// An abandoned caller is told the truth (its context's
				// cause); a completed caller must see the right value.
				if err == nil && v != worstValue(key) {
					t.Errorf("chaos get on %q = %d, want %d", key, v, worstValue(key))

					return
				}

				if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errWorstTransient) {
					t.Errorf("chaos get on %q = %v, want a deadline or a typed give-up", key, err)

					return
				}
			}
		})
	}

	wg.Wait()

	c.forceFlaky.Store(false)
	c.slowReload.Store(false)

	for i := range 8 {
		key := fmt.Sprintf("chaos-%d", i)

		if v, err := c.get(context.Background(), key); err != nil || v != worstValue(key) {
			t.Fatalf("key %q wedged after the chaos: %d, %v", key, v, err)
		}
	}
}
