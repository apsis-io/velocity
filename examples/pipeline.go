package examples

import (
	"context"
	"errors"
	"slices"

	"github.com/apsis-io/velocity/async"
	"github.com/apsis-io/velocity/mem"
	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/pool"
)

// Scenario: a media pipeline stages a batch buffer, fills it from parallel
// workers, and publishes it to readers without ever copying the bytes.
//
// Packages chained: pool (bounded buffers) + ownership.Scope (all-or-nothing
// construction) + mem.RW (disjoint parallel writes) + async.Runner (bounded
// workers) + Frozen[mem.RO] (read-only publication). The buffer crosses four
// hands — pool, scope, workers, readers — and is copied zero times.
//
// The ownership arc is the interesting part. The checkout is handed to the
// Scope, which will release it if anything below fails; the workers write
// into disjoint mem.RW views of the checkout's bytes; on success the frozen
// value's Drop takes the checkout over, the Scope disarms, and the pool
// receives the buffer when the last reader releases. A failed fill therefore
// rolls the whole construction back, and a success leaks nothing on any
// later path — velocityvet checks both directions statically.
func FillPipeline(ctx context.Context, chunkCount int) (*ownership.Frozen[mem.RO], error) {
	if chunkCount <= 0 {
		return nil, errors.New("examples: chunkCount must be positive")
	}

	const chunkSize = 4 << 10

	bufPool, err := pool.New(pool.Config[[]byte]{
		New:   func(context.Context) ([]byte, error) { return make([]byte, chunkSize*chunkCount), nil },
		Close: func([]byte) error { return nil }, // byte slices need no teardown
		Max:   4,
	})
	if err != nil {
		return nil, err
	}

	defer func() { _ = bufPool.Close() }()

	runner := async.Must(async.New(async.Limited(4)))

	scope := ownership.NewScope()
	defer func() { _ = scope.Close() }()

	checkout, err := bufPool.Get(ctx)
	if err != nil {
		return nil, err
	}

	if err := scope.OwnCloser(checkout); err != nil {
		_ = checkout.Release()

		return nil, err
	}

	raw, err := checkout.Value()
	if err != nil {
		return nil, err // scope.Close releases the checkout
	}

	// Capacity-capped views: SplitAt/Chunks guarantee the workers cannot
	// bleed writes across chunk boundaries, no matter how they append.
	chunks := slices.Collect(mem.NewRW(raw).Chunks(chunkSize))

	err = runner.ForEach(ctx, chunks, func(_ context.Context, chunk mem.RW) error {
		for i := range chunk.Len() {
			chunk.Set(i, byte((i*7+chunk.Len())%251)) // the "decode" step
		}

		return nil
	})
	if err != nil {
		return nil, err // scope.Close releases the checkout: full rollback
	}

	// Publish read-only. Frozen guards lifetime; mem.RO guards the bytes.
	frozen, err := ownership.NewFrozen(
		mem.B(raw),
		ownership.WithDrop(func(mem.RO) error { return checkout.Release() }),
	)
	if err != nil {
		return nil, err // scope.Close releases the checkout
	}

	scope.Disarm() // the frozen value owns the checkout from here

	return frozen, nil
}
