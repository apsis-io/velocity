// Package recipes holds the canonical multi-package recipes from for_llm.md
// §5 as compilable code. A doc test at the repository root fails when the
// markdown and these bodies drift apart, and velocityvet checks the recipes
// for lost handles on every `just lint` — so a recipe in the LLM reference is
// always code that compiles, passes the analyzer, and says exactly what the
// doc shows. The fixture declarations below are the context a reader is
// assumed to have; the function bodies are the recipes, verbatim.
package recipes

import (
	"context"
	"slices"

	"github.com/apsis-io/velocity/async"
	"github.com/apsis-io/velocity/mem"
	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/pool"
)

const chunkSize = 64 << 10

// bufPool is the pooled 1 MiB scratch buffers the first recipe checks out of.
var bufPool = pool.Must(pool.New(pool.Config[[]byte]{
	New:   func(context.Context) ([]byte, error) { return make([]byte, 1<<20), nil },
	Close: func([]byte) error { return nil },
	Max:   16,
}))

// runner bounds the parallel chunk fills.
var runner = async.Must(async.New(async.Limited(8)))

// fillChunk writes one disjoint chunk of the buffer. Real code would decode
// or generate here.
var fillChunk = func(_ context.Context, chunk mem.RW) error {
	chunk.Fill(0)

	return nil
}

// PooledBufferToFrozen is the "pooled buffer → parallel mem.RW.Chunks →
// Frozen[mem.RO]" recipe. Run it to check the shape still behaves: the buffer
// goes back to the pool when the returned frozen value is released.
func PooledBufferToFrozen(ctx context.Context) (*ownership.Frozen[mem.RO], error) {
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
		return nil, err // scope.Close releases checkout
	}

	chunks := slices.Collect(mem.NewRW(raw).Chunks(chunkSize))

	if err := runner.ForEach(ctx, chunks, fillChunk); err != nil {
		return nil, err // scope.Close releases checkout
	}

	frozen, err := ownership.NewFrozen(
		mem.B(raw),
		ownership.WithDrop(func(mem.RO) error { return checkout.Release() }),
	)
	if err != nil {
		return nil, err // scope.Close releases checkout
	}

	scope.Disarm() // frozen's Drop now owns checkout

	return frozen, nil // callers read via frozen.View; last Release returns buffer to bufPool
}

// ChunkPos is a chunk coordinate; Chunk is the staged cell value.
type ChunkPos struct{ X, Z int32 }

// Chunk is the per-cell value the staged span pipeline builds up.
type Chunk struct{}

// StageTerrain and StageBuildings are the readiness bits the recipe marks.
const (
	StageTerrain   = 1 << 0
	StageBuildings = 1 << 1
)

// newChunk creates a cell on demand; prioritize orders demand growth.
func newChunk(ChunkPos) Chunk { return Chunk{} }

func prioritize(ChunkPos, uint64) {}

var footprint = []ChunkPos{{1, 1}, {1, 2}, {2, 1}, {2, 2}}

var genTerrain = func(*Chunk) error { return nil }

var placeBuilding = func([]*Chunk) error { return nil }

// StagedShardMapSpan is the "staged ShardMap span with demand
// prioritization" recipe. It assumes the footprint cells already carry
// StageTerrain — that is the staging story the doc tells — so a runnable
// variant would mark them before the span.
func StagedShardMapSpan(ctx context.Context, pos ChunkPos) error {
	world, err := ownership.NewShardMap[ChunkPos, Chunk](
		ownership.WithShardFactory(newChunk),
		ownership.WithDemandHook[ChunkPos, Chunk](func(p ChunkPos, need uint64) {
			prioritize(p, need)
		}),
	)
	if err != nil {
		return err
	}
	defer func() { _ = world.Close() }()

	if err := world.WithWriteAndMark(ctx, pos, StageTerrain, genTerrain); err != nil {
		return err
	}

	if err := world.WithSpanWrite(ctx, footprint, placeBuilding,
		ownership.WithNeed(StageTerrain),
		ownership.WithMark(StageBuildings),
		ownership.WithBackfill(3),
	); err != nil {
		return err
	}

	return nil
}
