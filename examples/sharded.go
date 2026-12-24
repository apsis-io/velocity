package examples

import (
	"context"
	"fmt"

	"github.com/apsis-io/velocity/ownership"
)

// Scenario: a voxel-style world stages buildings on chunks whose terrain is
// generated on demand by background workers. A building span may only write
// once every chunk in its footprint has terrain, and it must never hold a
// borrow while waiting for that.
//
// Packages chained: ownership.ShardMap (keyed cells, cells created on
// demand) + Span options (WithNeed / WithMark / WithBackfill / WithDemandHook)
// for the two-phase wait. The demand hook is the bridge: while the span
// sits in Phase 1 holding no borrows, it tells the terrain workers which
// chunks are blocking someone; the workers generate and MarkReady, and the
// span's Phase 2 acquires the moment the last need lands — deadlock is
// impossible by construction, because the waiter holds nothing the worker
// needs.
func StageBuildings(ctx context.Context, footprints [][]ChunkPos) (int, error) {
	const (
		StageTerrain   = 1 << 0
		StageBuildings = 1 << 1
	)

	type chunk struct{ name string }

	demand := make(chan ChunkPos, 64)
	stop := make(chan struct{})

	world, err := ownership.NewShardMap[ChunkPos, chunk](
		ownership.WithShardFactory(func(p ChunkPos) chunk { return chunk{name: fmt.Sprintf("%d,%d", p.X, p.Z)} }),
		ownership.WithDemandHook[ChunkPos, chunk](func(p ChunkPos, _ uint64) {
			select {
			case demand <- p: // the span told us which chunk is blocking it
			default: // already queued; one worker pass covers it
			}
		}),
	)
	if err != nil {
		return 0, err
	}

	defer func() { _ = world.Close() }()

	// The terrain worker: generate the chunk, mark its stage atomically.
	// Real code would bound this with a Runner; one goroutine keeps the
	// scenario legible.
	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case p := <-demand:
				_ = world.MarkReady(p, StageTerrain) // wakes the waiting span
			}
		}
	}()

	built := 0

	for _, footprint := range footprints {
		err := world.WithSpanWrite(ctx, footprint, func(cells []*chunk) error {
			for _, c := range cells {
				c.name += "+built"
			}

			return nil
		},
			ownership.WithNeed(StageTerrain),
			ownership.WithMark(StageBuildings),
			ownership.WithBackfill(2), // let emergency writes pass while we wait
		)
		if err != nil {
			return built, err
		}

		built++
	}

	close(stop) // all spans landed; drain the worker before the world closes
	<-done

	return built, nil
}

// ChunkPos is the chunk coordinate key.
type ChunkPos struct{ X, Z int }
