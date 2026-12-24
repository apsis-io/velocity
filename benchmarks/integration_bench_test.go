package benchmarks_test

// The integration benchmark exists because the single-op tables flatter
// neither side fairly: velocity's primitives pay, individually, for
// capabilities the simple baselines do not offer — a Spawn Future, a
// cancellable dedupe round, a retry policy with typed give-ups. This bench
// composes several packages on each side to do ONE capability-matched job,
// so the comparison is between two stacks that behave the same, not between
// a framework and a function.
//
// The job is a read-through cache with coalescing, retrying refreshes: every
// other request invalidates its key, so the run stays hot on both paths —
// hits and coalesced refreshes. Refreshes for half the keys deterministically
// fail their first backend call and succeed on the retry; nothing here is
// left to chance, so the bench cannot flake on a run of bad luck.
//
//	velocity side: focus (cache) + dedupe (coalescing) + resilience (retry)
//	stdlib side:   sync.Map (cache) + x/sync/singleflight (coalescing) +
//	               a hand-rolled retry loop
//
// The stdlib singleflight runs its leader inline on the caller's goroutine —
// that is a real velocity cost and the comparison is meant to carry it, not
// to excuse it.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apsis-io/velocity/dedupe"
	"github.com/apsis-io/velocity/focus"
	"github.com/apsis-io/velocity/resilience"
	"golang.org/x/sync/singleflight"
)

var errTransient = errors.New("transient backend failure")

// flakyKey reports whether key's refresh fails its first backend call.
func flakyKey(key string) bool {
	return (key[len(key)-1]-'a')%2 == 0
}

func benchBackend(key string) int {
	return len(key) * 16
}

const integrationKeys = 64

var integrationKeysPool = func() []string {
	keys := make([]string, integrationKeys)

	for i := range keys {
		keys[i] = "resource-" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
	}

	return keys
}()

func BenchmarkIntegrationCacheRefresh(b *testing.B) {
	ctx := context.Background()

	b.Run("velocity/focus+dedupe+resilience", func(b *testing.B) {
		state := focus.New[string, int]()

		var group dedupe.Group[string, int]

		retry := resilience.Policy{
			MaxAttempts: 3,
			Retryable:   func(err error) bool { return errors.Is(err, errTransient) },
		}

		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := integrationKeysPool[i%integrationKeys]
				i++

				if i%2 == 0 {
					state.Delete(key) // keep the refresh path hot
				}

				if v, ok := state.Get(key); ok {
					_ = v

					continue
				}

				v, err := group.Do(ctx, key, func(ctx context.Context) (int, error) {
					// Per-refresh, deterministic: a flaky key's first
					// attempt fails and its retry succeeds — never a run of
					// bad luck for the bench to trip over.
					attempts := 0

					return resilience.Retry(ctx, retry, func(context.Context) (int, error) {
						attempts++

						if attempts == 1 && flakyKey(key) {
							return 0, errTransient
						}

						return benchBackend(key), nil
					})
				})
				if err != nil {
					b.Error(err)

					return
				}

				state.Set(key, v)
			}
		})
	})

	b.Run("stdlib/syncmap+singleflight+retry-loop", func(b *testing.B) {
		var (
			state sync.Map
			group singleflight.Group
		)

		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := integrationKeysPool[i%integrationKeys]
				i++

				if i%2 == 0 {
					state.Delete(key)
				}

				if v, ok := state.Load(key); ok {
					_ = v.(int)

					continue
				}

				v, err, _ := group.Do(key, func() (any, error) {
					for attempt := 1; attempt <= 3; attempt++ {
						if attempt == 1 && flakyKey(key) {
							continue
						}

						return benchBackend(key), nil
					}

					return nil, errTransient
				})
				if err != nil {
					b.Error(err)

					return
				}

				state.Store(key, v.(int))
			}
		})
	})
}

// BenchmarkIntegrationAbandonment measures the capability the throughput
// bench cannot see: callers with deadlines shorter than the backend. A
// velocity caller abandons its coalesced round at the deadline — its
// latency IS its deadline. A singleflight follower blocks until the
// leader's callback finishes, so its answer arrives late no matter what
// the caller wanted. "On time" therefore means different things per arm,
// and that difference is the capability: an abandoned caller has its
// goroutine back to do something else.
//
// The backend takes 5ms; every caller's deadline is 1ms; 32 callers fire
// against the same small key set so rounds are always shared.
func BenchmarkIntegrationAbandonment(b *testing.B) {
	const (
		backendDelay   = 5 * time.Millisecond
		callerDeadline = time.Millisecond
	)

	backend := func() int { time.Sleep(backendDelay); return 42 }

	b.Run("velocity/focus+dedupe", func(b *testing.B) {
		state := focus.New[string, int]()

		var group dedupe.Group[string, int]

		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := integrationKeysPool[i%integrationKeys]
				i++

				callCtx, cancel := context.WithTimeout(context.Background(), callerDeadline)

				v, err := group.Do(callCtx, key, func(ctx context.Context) (int, error) {
					// Cooperative: a round abandoned by every caller has
					// its exec context cancelled, so this exits at the
					// deadline and frees the backend slot instead of
					// occupying it dead.
					select {
					case <-time.After(backendDelay):
						return backend(), nil
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				})

				cancel()

				if err == nil {
					state.Set(key, v)
				}
				// err here is the deadline: the caller abandoned on time.
			}
		})
	})

	b.Run("stdlib/syncmap+singleflight", func(b *testing.B) {
		var (
			state sync.Map
			group singleflight.Group
		)

		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := integrationKeysPool[i%integrationKeys]
				i++

				callCtx, cancel := context.WithTimeout(context.Background(), callerDeadline)

				v, _, _ := group.Do(key, func() (any, error) {
					time.Sleep(backendDelay)

					return backend(), nil
				})

				cancel()

				_ = callCtx // a singleflight follower cannot leave: it waits

				state.Store(key, v)
			}
		})
	})
}

// BenchmarkIntegrationAbandonmentBounded is the rebuttal arm: the same
// abandonment workload with the backend behind an 8-slot pool, like a real
// database. Nothing above changed except scarcity. The stdlib arms cannot
// cancel a singleflight call — the fn takes no context — so abandoned calls
// occupy slots dead for the full backend delay, and the pool clogs. The
// velocity arm's cooperative callback exits when its round is abandoned,
// freeing the slot at the caller's deadline.
//
// It also exposes the DoChan triangle. DoChan plus a select on the caller's
// context fixes the follower's latency (it returns at the deadline, like
// velocity) but the underlying call still runs detached and still clogs.
// Threading a short deadline into the fn instead — the "cancel the work for
// real" shape — lets the first impatient caller kill the call for every
// patient follower behind it.
func BenchmarkIntegrationAbandonmentBounded(b *testing.B) {
	const (
		backendDelay   = 5 * time.Millisecond
		callerDeadline = time.Millisecond
		poolSlots      = 8
	)

	slots := make(chan struct{}, poolSlots)

	backend := func() int {
		slots <- struct{}{}
		defer func() { <-slots }()

		time.Sleep(backendDelay)

		return 42
	}

	var (
		delivered atomic.Int64
		abandoned atomic.Int64
	)

	b.Run("velocity/focus+dedupe/cooperative", func(b *testing.B) {
		state := focus.New[string, int]()

		var group dedupe.Group[string, int]

		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := integrationKeysPool[i%integrationKeys]
				i++

				callCtx, cancel := context.WithTimeout(context.Background(), callerDeadline)

				v, err := group.Do(callCtx, key, func(ctx context.Context) (int, error) {
					select {
					case <-time.After(backendDelay):
						return backend(), nil
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				})

				cancel()

				if err == nil {
					delivered.Add(1)
					state.Set(key, v)
				} else {
					abandoned.Add(1)
				}
			}
		})

		b.ReportMetric(float64(delivered.Load())/float64(b.N), "delivered/op")
	})

	b.Run("stdlib/syncmap+singleflight/do", func(b *testing.B) {
		var (
			state sync.Map
			group singleflight.Group
		)

		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := integrationKeysPool[i%integrationKeys]
				i++

				v, _, _ := group.Do(key, func() (any, error) { return backend(), nil })

				delivered.Add(1)
				state.Store(key, v)
			}
		})

		b.ReportMetric(float64(delivered.Load())/float64(b.N), "delivered/op")
	})

	b.Run("stdlib/syncmap+singleflight/dochan-select", func(b *testing.B) {
		var (
			state sync.Map
			group singleflight.Group
		)

		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := integrationKeysPool[i%integrationKeys]
				i++

				callCtx, cancel := context.WithTimeout(context.Background(), callerDeadline)

				ch := group.DoChan(key, func() (any, error) { return backend(), nil })

				select {
				case r := <-ch:
					delivered.Add(1)
					state.Store(key, r.Val)
				case <-callCtx.Done():
					abandoned.Add(1) // the follower is free; the slot is not
				}

				cancel()
			}
		})

		b.ReportMetric(float64(delivered.Load())/float64(b.N), "delivered/op")
	})

	b.Run("stdlib/singleflight/leader-ctx", func(b *testing.B) {
		var (
			state sync.Map
			group singleflight.Group
		)

		// The "cancel the work for real" shape: the round's fn runs under
		// the first caller's deadline. When it expires, the call dies for
		// every patient follower queued behind it.
		var leaderCtx context.Context

		var leaderMu sync.Mutex

		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := integrationKeysPool[i%integrationKeys]
				i++

				callCtx, cancel := context.WithTimeout(context.Background(), callerDeadline)

				leaderMu.Lock()
				if leaderCtx == nil {
					leaderCtx = callCtx
				}

				workCtx := leaderCtx
				leaderMu.Unlock()

				v, err, _ := group.Do(key, func() (any, error) {
					select {
					case <-time.After(backendDelay):
						return backend(), nil
					case <-workCtx.Done():
						return nil, workCtx.Err()
					}
				})
				if err == nil {
					delivered.Add(1)
					state.Store(key, v)
				} else {
					abandoned.Add(1)
				}

				cancel()
			}
		})

		b.ReportMetric(float64(delivered.Load())/float64(b.N), "delivered/op")
	})
}
