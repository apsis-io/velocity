package ownership_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apsis-io/velocity/ownership"
)

const (
	stageTerrain   uint64 = 1 << 0
	stageBuildings uint64 = 1 << 1
	stageLighting  uint64 = 1 << 2
)

type chunkPos struct{ x, y int }

type worldChunk struct {
	pos       chunkPos
	height    int
	buildings []string
	lit       bool
}

func TestTerrainToBuildingsPipelineASAP(t *testing.T) {
	t.Parallel()

	var (
		demandMu sync.Mutex
		demanded []chunkPos
	)

	world, err := ownership.NewShardMap[chunkPos, worldChunk](
		ownership.WithShardFactory(func(pos chunkPos) worldChunk {
			return worldChunk{pos: pos}
		}),
		ownership.WithDemandHook[chunkPos, worldChunk](func(pos chunkPos, need uint64) {
			if need == stageTerrain {
				demandMu.Lock()

				demanded = append(demanded, pos)
				demandMu.Unlock()
			}
		}),
	)
	if err != nil {
		t.Fatalf("NewShardMap: %v", err)
	}

	defer func() { _ = world.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Chunks (3,4) and (4,5) finish terrain early.
	for _, pos := range []chunkPos{{3, 4}, {4, 5}} {
		if err := world.WithWriteAndMark(ctx, pos, stageTerrain, func(c *worldChunk) error {
			c.height = 10
			return nil
		}); err != nil {
			t.Fatalf("terrain %v: %v", pos, err)
		}
	}

	// Distant chunk (99,99) starts terrain gen and stays unfinished for the
	// entire building test — proving buildings do NOT wait for the whole map.
	distantTerrainStarted := make(chan struct{})
	finishDistantTerrain := make(chan struct{})
	distantDone := make(chan error, 1)

	go func() {
		distantDone <- world.WithWriteAndMark(ctx, chunkPos{99, 99}, stageTerrain, func(c *worldChunk) error {
			close(distantTerrainStarted)
			<-finishDistantTerrain

			c.height = 99

			return nil
		})
	}()

	<-distantTerrainStarted

	// Submit a building spanning {(3,4), (3,5), (4,4), (4,5)} BEFORE terrain
	// has even started on (3,5) and (4,4).
	footprint := []chunkPos{{3, 4}, {3, 5}, {4, 4}, {4, 5}}
	buildingDone := world.SpanMutAsync(ctx, footprint, func(chunks []*worldChunk) (int, error) {
		sum := 0

		for _, c := range chunks {
			if c.height == 0 {
				return 0, errors.New("building ran before terrain")
			}

			c.buildings = append(c.buildings, "citadel")
			sum += c.height
		}

		return sum, nil
	}, ownership.WithNeed(stageTerrain), ownership.WithMark(stageBuildings))

	// Downstream lighting pass waiting on stageBuildings for (4,4) and (4,5).
	lightingDone := world.SpanMutAsync(ctx, []chunkPos{{4, 4}, {4, 5}}, func(chunks []*worldChunk) (bool, error) {
		for _, c := range chunks {
			if len(c.buildings) == 0 {
				return false, errors.New("lighting ran before buildings")
			}

			c.lit = true
		}

		return true, nil
	}, ownership.WithNeed(stageBuildings), ownership.WithMark(stageLighting))

	// Demand hook must have flagged the exact unready terrain chunks: (3,5) and (4,4).
	demandMu.Lock()

	gotDemand := append([]chunkPos(nil), demanded...)
	demandMu.Unlock()

	if len(gotDemand) != 2 || gotDemand[0] != (chunkPos{3, 5}) || gotDemand[1] != (chunkPos{4, 4}) {
		t.Fatalf("demanded = %v, want [(3,5) (4,4)]", gotDemand)
	}

	// While the citadel is waiting in Phase 1 for (3,5) and (4,4), it holds NO
	// borrow on (3,4) — so another ready building touching (3,4) runs freely!
	if err := world.WithWriteAndMark(ctx, chunkPos{3, 3}, stageTerrain, func(c *worldChunk) error {
		c.height = 5
		return nil
	}); err != nil {
		t.Fatalf("terrain (3,3): %v", err)
	}

	if err := world.WithSpanWrite(ctx, []chunkPos{{3, 3}, {3, 4}}, func(chunks []*worldChunk) error {
		chunks[0].buildings = append(chunks[0].buildings, "hut")
		chunks[1].buildings = append(chunks[1].buildings, "hut")

		return nil
	}, ownership.WithNeed(stageTerrain)); err != nil {
		t.Fatalf("ready hut span blocked by waiting citadel: %v", err)
	}

	// Terrain workers now finish the demanded chunks (3,5) and (4,4) — NOT
	// blocked by the waiting building span!
	for _, pos := range gotDemand {
		if err := world.WithWriteAndMark(ctx, pos, stageTerrain, func(c *worldChunk) error {
			c.height = 20
			return nil
		}); err != nil {
			t.Fatalf("terrain %v: %v", pos, err)
		}
	}

	// Citadel and downstream lighting must both complete ASAP while (99,99) is
	// STILL generating terrain!
	heightSum, err := buildingDone.Await(ctx)
	if err != nil || heightSum != 60 {
		t.Fatalf("buildingDone = (%d, %v), want (60, nil)", heightSum, err)
	}

	lit, err := lightingDone.Await(ctx)
	if err != nil || !lit {
		t.Fatalf("lightingDone = (%v, %v), want (true, nil)", lit, err)
	}

	if world.Ready(chunkPos{4, 4}) != (stageTerrain | stageBuildings | stageLighting) {
		t.Fatalf("chunk (4,4) ready mask = %b, want all 3 stages", world.Ready(chunkPos{4, 4}))
	}

	if world.Ready(chunkPos{99, 99}) != 0 {
		t.Fatal("distant chunk should still be mid-terrain")
	}

	close(finishDistantTerrain)

	if err := <-distantDone; err != nil {
		t.Fatalf("distant terrain: %v", err)
	}
}

func TestStagedSpanMultipleDAGPrerequisites(t *testing.T) {
	t.Parallel()

	const (
		passHeight uint64 = 1 << 0
		passBiomes uint64 = 1 << 1
		passRivers uint64 = 1 << 2
	)

	c0 := ownership.Own(0)
	c1 := ownership.Own(0)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Multiple WithNeed options OR together.
	fut := ownership.SpanMutAsync(ctx, []*ownership.Owner[int]{c0, c1}, func(ptrs []*int) (int, error) {
		*ptrs[0]++
		*ptrs[1]++

		return *ptrs[0] + *ptrs[1], nil
	}, ownership.WithNeed(passHeight), ownership.WithNeed(passBiomes|passRivers), ownership.WithMark(1<<3))

	_ = c0.MarkReady(passHeight)
	_ = c1.MarkReady(passRivers)
	_ = c0.MarkReady(passBiomes | passRivers)
	_ = c1.MarkReady(passHeight)

	if _, ready := fut.Try(); ready {
		t.Fatal("span fired before c1 satisfied passBiomes")
	}

	_ = c1.MarkReady(passBiomes)

	got, err := fut.Await(ctx)
	if err != nil || got != 2 {
		t.Fatalf("fut = (%d, %v), want (2, nil)", got, err)
	}

	if c0.Ready()&(1<<3) == 0 || c1.Ready()&(1<<3) == 0 {
		t.Fatalf("output stage bit not marked: c0=%b c1=%b", c0.Ready(), c1.Ready())
	}
}

func TestStagedSpanErrorDoesNotMarkOutputStage(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(0)
	c1 := ownership.Own(0)
	boom := errors.New("failed")

	if err := c0.WithWriteAndMark(stageTerrain, func(*int) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("WithWriteAndMark err = %v, want boom", err)
	}

	if c0.Ready() != 0 {
		t.Fatalf("c0 marked despite error: %b", c0.Ready())
	}

	_ = c0.MarkReady(stageTerrain)
	_ = c1.MarkReady(stageTerrain)

	if err := ownership.WithSpanWrite(context.Background(), []*ownership.Owner[int]{c0, c1}, func([]*int) error {
		return boom
	}, ownership.WithNeed(stageTerrain), ownership.WithMark(stageBuildings)); !errors.Is(err, boom) {
		t.Fatalf("WithSpanWrite err = %v, want boom", err)
	}

	if c0.Ready()&stageBuildings != 0 || c1.Ready()&stageBuildings != 0 {
		t.Fatalf("stageBuildings marked despite error: c0=%b c1=%b", c0.Ready(), c1.Ready())
	}
}

func TestStagedSpanCancelSealAndReleaseWhileWaiting(t *testing.T) {
	t.Parallel()

	// 1. Context cancel cleans up ReadyWaiters cleanly.
	c0 := ownership.Own(0)
	cancelCtx, cancel := context.WithCancel(context.Background())

	fut := ownership.SpanMutAsync(cancelCtx, []*ownership.Owner[int]{c0}, func([]*int) (int, error) {
		return 1, nil
	}, ownership.WithNeed(stageTerrain))

	if c0.State().ReadyWaiters != 1 {
		t.Fatalf("ReadyWaiters = %d, want 1", c0.State().ReadyWaiters)
	}

	cancel()

	if _, err := fut.Await(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled staged span = %v, want context.Canceled", err)
	}

	if c0.State().ReadyWaiters != 0 {
		t.Fatalf("ReadyWaiters after cancel = %d, want 0", c0.State().ReadyWaiters)
	}

	// 2. Seal aborts Phase-1 waiters immediately.
	c1 := ownership.Own(0)

	longCtx, longCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer longCancel()

	sealFut := ownership.SpanViewAsync(longCtx, []*ownership.Owner[int]{c1}, func([]int) (int, error) {
		return 1, nil
	}, ownership.WithNeed(stageTerrain))

	if err := c1.Seal(); err != nil {
		t.Fatalf("c1.Seal: %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()

	if _, err := sealFut.Await(waitCtx); !errors.Is(err, ownership.ErrSealed) {
		t.Fatalf("sealed staged span = %v, want ErrSealed", err)
	}

	// 3. Release conflicts while the staged span's Future is outstanding —
	// the Future holds Pending on the cell precisely so a chunk unload cannot
	// end it under the promised work. The abort path is Seal (or ctx cancel,
	// as in case 1): Seal rejects the cell and aborts the Phase-1 waiter
	// immediately, which is what releases the pending count.
	c2 := ownership.Own(0)
	relFut := ownership.SpanMutAsync(longCtx, []*ownership.Owner[int]{c2}, func([]*int) (int, error) {
		return 1, nil
	}, ownership.WithNeed(stageTerrain))

	if err := c2.Release(); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("c2.Release under a staged Future = %v, want ErrConflict", err)
	}

	if err := c2.Seal(); err != nil {
		t.Fatalf("c2.Seal: %v", err)
	}

	if _, err := relFut.Await(waitCtx); !errors.Is(err, ownership.ErrSealed) {
		t.Fatalf("sealed staged span = %v, want ErrSealed", err)
	}

	if err := c2.Release(); err != nil {
		t.Fatalf("c2.Release after Seal: %v", err)
	}
}

func TestHeterogeneousSpanWhenAndCommitVsRelease(t *testing.T) {
	t.Parallel()

	o := ownership.Own(10)

	sh, err := ownership.NewShared(20)
	if err != nil {
		t.Fatalf("NewShared: %v", err)
	}

	defer func() { _ = sh.Release() }()

	span := ownership.NewSpan(ownership.WithNeed(stageTerrain))
	oSlot := ownership.SpanWriteOwner(span, o, ownership.WithMark(stageBuildings))
	shSlot := ownership.SpanReadShared(span, sh)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Acquire waits in Phase 1 until both cells reach stageTerrain.
	acquired := make(chan *ownership.SpanLease, 1)
	acqErr := make(chan error, 1)

	go func() {
		l, aerr := span.Acquire(ctx)
		if aerr != nil {
			acqErr <- aerr
			return
		}

		acquired <- l
	}()

	_ = o.MarkReady(stageTerrain)
	_ = sh.MarkReady(stageTerrain)

	var lease *ownership.SpanLease
	select {
	case err := <-acqErr:
		t.Fatalf("span.Acquire: %v", err)
	case lease = <-acquired:
	case <-ctx.Done():
		t.Fatal("span.Acquire timed out")
	}

	// Release without Commit must NOT mark stageBuildings.
	if err := lease.Release(); err != nil {
		t.Fatalf("lease.Release: %v", err)
	}

	if o.Ready()&stageBuildings != 0 {
		t.Fatal("Release should not mark output bits")
	}

	// Acquire again and Commit MUST mark stageBuildings atomically.
	lease2, err := span.Acquire(ctx)
	if err != nil {
		t.Fatalf("second Acquire: %v", err)
	}

	if err := shSlot.WithRead(func(v int) error {
		return oSlot.WithWrite(func(dst *int) error {
			*dst += v
			return nil
		})
	}); err != nil {
		t.Fatalf("slot ops: %v", err)
	}

	if err := lease2.Commit(); err != nil {
		t.Fatalf("lease2.Commit: %v", err)
	}

	if o.Ready()&stageBuildings == 0 {
		t.Fatal("Commit did not mark stageBuildings")
	}

	got, _ := o.View(func(v int) (int, error) { return v, nil })
	if got != 30 {
		t.Fatalf("o value = %d, want 30", got)
	}
}

func TestSpanBackfillEliminatesCascadingConvoyAndEscalates(t *testing.T) {
	t.Parallel()

	shards := ownership.NewShards(0, 0, 0, 0)
	defer func() { _ = shards.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Device 1 holds [0, 1].
	dev1Entered := make(chan struct{})
	dev1Release := make(chan struct{})
	dev1Fut := shards.SpanMutAsync(ctx, []int{0, 1}, func(ptrs []*int) (int, error) {
		close(dev1Entered)
		<-dev1Release

		*ptrs[0]++
		*ptrs[1]++

		return 1, nil
	})

	<-dev1Entered

	// Device 2 wants [1, 2] with WithBackfill(3): because cell 1 is busy, it
	// must NOT hold or fence cell 2 while waiting!
	dev2Fut := shards.SpanMutAsync(ctx, []int{1, 2}, func(ptrs []*int) (int, error) {
		*ptrs[0] += 10
		*ptrs[1] += 10

		return 2, nil
	}, ownership.WithBackfill(3))

	// Give dev2 a moment to hit cell 1 conflict and park in backfill wait.
	time.Sleep(5 * time.Millisecond)

	// Device 3 wants [2, 3]: MUST run immediately in parallel with Device 1
	// (no cascading convoy through Device 2 on cell 2!).
	dev3Ran := make(chan struct{})

	if err := shards.WithSpanWrite(ctx, []int{2, 3}, func(ptrs []*int) error {
		*ptrs[0] += 100
		*ptrs[1] += 100

		close(dev3Ran)

		return nil
	}, ownership.WithBackfill(3)); err != nil {
		t.Fatalf("dev3 blocked by cascading convoy: %v", err)
	}

	<-dev3Ran

	// Release Device 1; Device 2 now finishes promptly.
	close(dev1Release)

	if _, err := dev1Fut.Await(ctx); err != nil {
		t.Fatalf("dev1Fut: %v", err)
	}

	if _, err := dev2Fut.Await(ctx); err != nil {
		t.Fatalf("dev2Fut: %v", err)
	}

	// Verify escalation prevents starvation under continuous single-shard load.
	stop := make(chan struct{})

	var (
		wg        sync.WaitGroup
		workersUp sync.WaitGroup
	)

	workersUp.Add(2)

	for _, idx := range []int{0, 1} {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			signaled := false

			for {
				select {
				case <-stop:
					return
				default:
				}

				if err := shards.WithWrite(ctx, i, func(v *int) error { *v++; return nil }); err != nil {
					if !signaled {
						workersUp.Done()
					}

					return
				}

				if !signaled {
					signaled = true

					workersUp.Done()
				}
			}
		}(idx)
	}

	workersUp.Wait()

	for range 15 {
		if err := shards.WithSpanWrite(ctx, []int{0, 1}, func(ptrs []*int) error {
			*ptrs[0]++
			*ptrs[1]++

			return nil
		}, ownership.WithBackfill(2)); err != nil {
			t.Fatalf("backfill span starved: %v", err)
		}
	}

	close(stop)
	wg.Wait()

	// Invalid WithBackfill options rejected cleanly.
	if err := shards.WithSpanWrite(ctx, []int{0, 1}, func([]*int) error { return nil }, ownership.WithBackfill(0)); !errors.Is(err, ownership.ErrInvalidConfig) {
		t.Fatalf("WithBackfill(0) = %v, want ErrInvalidConfig", err)
	}

	if err := shards.WithSpanWrite(ctx, []int{0, 1}, func([]*int) error { return nil }, ownership.WithBackfill(1), ownership.WithBackfill(2)); !errors.Is(err, ownership.ErrDuplicateOption) {
		t.Fatalf("duplicate WithBackfill = %v, want ErrDuplicateOption", err)
	}
}

func TestShardMapLifecycleAndOptions(t *testing.T) {
	t.Parallel()

	// Nil / duplicate option validation.
	if _, err := ownership.NewShardMap[string, int](nil); !errors.Is(err, ownership.ErrNilOption) {
		t.Fatalf("nil option = %v, want ErrNilOption", err)
	}

	if _, err := ownership.NewShardMap[string, int](
		ownership.WithShardFactory[string, int](func(string) int { return 1 }),
		ownership.WithShardFactory[string, int](func(string) int { return 2 }),
	); !errors.Is(err, ownership.ErrDuplicateOption) {
		t.Fatalf("duplicate factory = %v, want ErrDuplicateOption", err)
	}

	var dropped atomic.Int32

	m, err := ownership.NewShardMap[string, int](
		ownership.WithShardFactory(func(k string) int { return len(k) }),
		ownership.WithShardOptions[string, int](ownership.WithDrop(func(int) error {
			dropped.Add(1)
			return nil
		})),
	)
	if err != nil {
		t.Fatalf("NewShardMap: %v", err)
	}

	ctx := context.Background()

	if _, ok := m.Lookup("alpha"); ok {
		t.Fatal("expected alpha absent before creation")
	}

	v, err := m.View(ctx, "alpha", func(x int) (int, error) { return x, nil })
	if err != nil || v != 5 {
		t.Fatalf("View(alpha) = (%d, %v), want (5, nil)", v, err)
	}

	if err := m.WithWrite(ctx, "beta", func(x *int) error { *x += 10; return nil }); err != nil {
		t.Fatalf("WithWrite(beta): %v", err)
	}

	if m.Len() != 2 {
		t.Fatalf("Len = %d, want 2", m.Len())
	}

	// Delete transfers ownership out; caller releases it.
	deleted, ok := m.Delete("beta")
	if !ok {
		t.Fatal("expected beta to be deleted")
	}

	if err := deleted.Release(); err != nil {
		t.Fatalf("deleted.Release: %v", err)
	}

	if err := m.Close(); err != nil {
		t.Fatalf("m.Close: %v", err)
	}

	if dropped.Load() != 2 {
		t.Fatalf("dropped = %d, want 2", dropped.Load())
	}

	// Post-close operations return ErrReleased.
	if _, err := m.Cell("gamma"); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("Cell after Close = %v, want ErrReleased", err)
	}
}
