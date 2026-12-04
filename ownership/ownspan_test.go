package ownership_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/apsis-io/velocity/ownership"
)

func TestOwnSpanMutFullLifecycle(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(10)
	c1 := ownership.Own(20)
	_ = c0.MarkReady(stageTerrain)
	_ = c1.MarkReady(stageTerrain)

	ctx := context.Background()

	owned, err := ownership.OwnSpanMut(ctx, []*ownership.Owner[int]{c0, c1},
		ownership.WithNeed(stageTerrain),
		ownership.WithMark(stageBuildings),
	)
	if err != nil {
		t.Fatalf("OwnSpanMut: %v", err)
	}

	// Detach on an owned span is refused so underlying cell borrows can never leak.
	if _, err := owned.Detach(); !errors.Is(err, ownership.ErrSpanDetach) {
		t.Fatalf("owned.Detach = %v, want ErrSpanDetach", err)
	}

	// Underlying cells are exclusively held while owned lives.
	if err := c0.WithRead(func(int) error { return nil }); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("c0 read while owned span live = %v, want ErrConflict", err)
	}

	// Mutate through the owned span handle itself.
	if err := owned.WithWrite(func(ptrs *[]*int) error {
		*(*ptrs)[0] += 5
		*(*ptrs)[1] += 7

		return nil
	}); err != nil {
		t.Fatalf("owned.WithWrite: %v", err)
	}

	// Opt-in Drop via Map chains cleanly while transferring span teardown.
	var dropSawValues []int

	mapped, err := owned.Map(func(ptrs []*int) ([]*int, error) {
		return ptrs, nil
	}, ownership.WithDrop(func(ptrs []*int) error {
		dropSawValues = []int{*ptrs[0], *ptrs[1]}
		*ptrs[0]++

		return nil
	}))
	if err != nil {
		t.Fatalf("owned.Map: %v", err)
	}

	// Detach on mapped owned span is also refused!
	if _, err := mapped.Detach(); !errors.Is(err, ownership.ErrSpanDetach) {
		t.Fatalf("mapped.Detach = %v, want ErrSpanDetach", err)
	}

	// Move transfers the entire multi-cell span to a fresh Owner.
	moved, err := mapped.Move()
	if err != nil {
		t.Fatalf("mapped.Move: %v", err)
	}

	// IntoShared + Clone keeps underlying cells held until the LAST clone releases.
	sh1, err := moved.IntoShared()
	if err != nil {
		t.Fatalf("moved.IntoShared: %v", err)
	}

	sh2, err := sh1.Clone()
	if err != nil {
		t.Fatalf("sh1.Clone: %v", err)
	}

	if err := sh1.Release(); err != nil {
		t.Fatalf("sh1.Release: %v", err)
	}

	// Still held by sh2!
	if err := c1.WithWrite(func(*int) error { return nil }); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("c1 write while sh2 still live = %v, want ErrConflict", err)
	}

	// Seal + Drained on sh2 before final release.
	if err := sh2.Seal(); err != nil {
		t.Fatalf("sh2.Seal: %v", err)
	}

	<-sh2.Drained()

	// Final release runs opt-in user Drop while cells are still held, then commits stageBuildings.
	if err := sh2.Release(); err != nil {
		t.Fatalf("sh2.Release: %v", err)
	}

	if len(dropSawValues) != 2 || dropSawValues[0] != 15 || dropSawValues[1] != 27 {
		t.Fatalf("user Drop saw %v, want [15 27]", dropSawValues)
	}

	if c0.Ready()&stageBuildings == 0 || c1.Ready()&stageBuildings == 0 {
		t.Fatalf("stageBuildings not committed: c0=%b c1=%b", c0.Ready(), c1.Ready())
	}

	v0, _ := c0.View(func(v int) (int, error) { return v, nil })
	v1, _ := c1.View(func(v int) (int, error) { return v, nil })

	if v0 != 16 || v1 != 27 {
		t.Fatalf("final values = [%d, %d], want [16, 27]", v0, v1)
	}
}

func TestOwnSpanDropErrorSkipsMarkCommit(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(1)
	c1 := ownership.Own(2)
	boom := errors.New("flush failed")

	span := ownership.NewSpan(ownership.WithMark(stageBuildings))
	_ = ownership.SpanWriteOwner(span, c0)
	_ = ownership.SpanWriteOwner(span, c1)

	owned, err := ownership.OwnSpan(context.Background(), span, func() (struct{}, error) {
		return struct{}{}, nil
	}, ownership.WithDrop(func(struct{}) error { return boom }))
	if err != nil {
		t.Fatalf("OwnSpan: %v", err)
	}

	if err := owned.Release(); !errors.Is(err, boom) {
		t.Fatalf("owned.Release = %v, want boom", err)
	}

	// Underlying cells are released cleanly, but stageBuildings must NOT be set.
	if c0.Ready()&stageBuildings != 0 || c1.Ready()&stageBuildings != 0 {
		t.Fatalf("stageBuildings committed despite Drop error: c0=%b c1=%b", c0.Ready(), c1.Ready())
	}

	if err := c0.WithWrite(func(v *int) error { *v = 9; return nil }); err != nil {
		t.Fatalf("c0 unusable after Drop error: %v", err)
	}
}

func TestOwnSpanNestedRecursive(t *testing.T) {
	t.Parallel()

	shards := ownership.NewShards(10, 20, 30, 40)
	defer func() { _ = shards.Close() }()

	ctx := context.Background()

	// Device 1 owns shards [0, 1]; Device 2 owns shards [2, 3].
	dev1, err := shards.OwnSpanMut(ctx, []int{0, 1})
	if err != nil {
		t.Fatalf("dev1: %v", err)
	}

	defer func() { _ = dev1.Close() }()

	dev2, err := shards.OwnSpanMut(ctx, []int{2, 3})
	if err != nil {
		t.Fatalf("dev2: %v", err)
	}

	defer func() { _ = dev2.Close() }()

	// Now take an outer Span across BOTH owned device spans!
	total, err := ownership.SpanMut(ctx, []*ownership.Owner[[]*int]{dev1, dev2}, func(devs []*[]*int) (int, error) {
		// Transfer 5 from shard 0 (inside dev1) to shard 3 (inside dev2).
		*(*devs[0])[0] -= 5
		*(*devs[1])[1] += 5

		return *(*devs[0])[0] + *(*devs[0])[1] + *(*devs[1])[0] + *(*devs[1])[1], nil
	})
	if err != nil || total != 100 {
		t.Fatalf("outer SpanMut = (%d, %v), want (100, nil)", total, err)
	}

	if err := dev1.Close(); err != nil {
		t.Fatalf("dev1.Close: %v", err)
	}

	if err := dev2.Close(); err != nil {
		t.Fatalf("dev2.Close: %v", err)
	}

	vals, err := shards.SpanAllView(ctx, func(v []int) ([]int, error) { return v, nil })
	if err != nil {
		t.Fatalf("SpanAllView: %v", err)
	}

	if vals[0] != 5 || vals[1] != 20 || vals[2] != 30 || vals[3] != 45 {
		t.Fatalf("vals = %v, want [5 20 30 45]", vals)
	}
}

func TestOwnSpanHeterogeneousDevice(t *testing.T) {
	t.Parallel()

	type netState struct{ packets int }

	type diskState struct{ flushed int }

	type cfg struct{ batch int }

	type device struct {
		net  *ownership.SpanWrite[netState]
		disk *ownership.SpanWrite[diskState]
		cfg  *ownership.SpanRead[cfg]
	}

	netCell := ownership.Own(netState{packets: 10})

	diskCell, err := ownership.NewShared(diskState{})
	if err != nil {
		t.Fatalf("NewShared: %v", err)
	}

	defer func() { _ = diskCell.Release() }()

	cfgCell, err := ownership.NewFrozen(cfg{batch: 3})
	if err != nil {
		t.Fatalf("NewFrozen: %v", err)
	}

	defer func() { _ = cfgCell.Release() }()

	span := ownership.NewSpan(ownership.WithBackfill(2))
	netSlot := ownership.SpanWriteOwner(span, netCell, ownership.WithMark(stageBuildings))
	diskSlot := ownership.SpanWriteShared(span, diskCell, ownership.WithMark(stageBuildings))
	cfgSlot := ownership.SpanReadFrozen(span, cfgCell)

	// Build error releases the span lease cleanly so we can retry.
	boom := errors.New("init failed")
	if _, err := ownership.OwnSpan(context.Background(), span, func() (*device, error) {
		return nil, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("OwnSpan build error = %v, want boom", err)
	}

	// Now build succeeds and returns a real *Owner[*device].
	dev, err := ownership.OwnSpan(context.Background(), span, func() (*device, error) {
		return &device{net: netSlot, disk: diskSlot, cfg: cfgSlot}, nil
	}, ownership.WithDrop(func(d *device) error {
		// Slots are STILL live during Drop so Shutdown can flush across shards.
		return d.disk.WithWrite(func(ds *diskState) error {
			ds.flushed += 100
			return nil
		})
	}))
	if err != nil {
		t.Fatalf("OwnSpan: %v", err)
	}

	if _, err := dev.Detach(); !errors.Is(err, ownership.ErrSpanDetach) {
		t.Fatalf("dev.Detach = %v, want ErrSpanDetach", err)
	}

	// Operate on the device through its Owner handle.
	if err := dev.WithRead(func(d *device) error {
		batch, err := d.cfg.Project(func(c cfg) (int, error) { return c.batch, nil })
		if err != nil {
			return err
		}

		if err := d.net.WithWrite(func(n *netState) error {
			n.packets += batch
			return nil
		}); err != nil {
			return err
		}

		return d.disk.WithWrite(func(ds *diskState) error {
			ds.flushed += batch
			return nil
		})
	}); err != nil {
		t.Fatalf("dev.WithRead: %v", err)
	}

	// Release flushes via Drop and commits stageBuildings on netCell & diskCell.
	if err := dev.Close(); err != nil {
		t.Fatalf("dev.Close: %v", err)
	}

	if netCell.Ready()&stageBuildings == 0 || diskCell.Ready()&stageBuildings == 0 {
		t.Fatalf("stageBuildings not committed: net=%b disk=%b", netCell.Ready(), diskCell.Ready())
	}

	ns, _ := netCell.View(func(n netState) (netState, error) { return n, nil })
	ds, _ := diskCell.View(func(d diskState) (diskState, error) { return d, nil })

	if ns.packets != 13 || ds.flushed != 103 {
		t.Fatalf("final state net=%+v disk=%+v, want packets=13 flushed=103", ns, ds)
	}
}

func TestShardMapOwnSpanMutWithDemand(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		demanded []chunkPos
	)

	world, err := ownership.NewShardMap[chunkPos, worldChunk](
		ownership.WithShardFactory(func(pos chunkPos) worldChunk { return worldChunk{pos: pos} }),
		ownership.WithDemandHook[chunkPos, worldChunk](func(pos chunkPos, need uint64) {
			if need == stageTerrain {
				mu.Lock()

				demanded = append(demanded, pos)
				mu.Unlock()
			}
		}),
	)
	if err != nil {
		t.Fatalf("NewShardMap: %v", err)
	}

	defer func() { _ = world.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	footprint := []chunkPos{{1, 1}, {1, 2}}

	// Pre-mark (1,1) ready, leave (1,2) unready so demand hook fires for (1,2).
	_ = world.WithWriteAndMark(ctx, chunkPos{1, 1}, stageTerrain, func(c *worldChunk) error {
		c.height = 10
		return nil
	})

	devCh := make(chan *ownership.Owner[[]*worldChunk], 1)
	errCh := make(chan error, 1)

	go func() {
		o, oerr := world.OwnSpanMut(ctx, footprint, ownership.WithNeed(stageTerrain), ownership.WithMark(stageBuildings))
		if oerr != nil {
			errCh <- oerr
			return
		}

		devCh <- o
	}()

	// Wait for demand hook to report (1,2), then finish terrain on (1,2).
	deadline := time.Now().Add(2 * time.Second)

	for {
		mu.Lock()
		n := len(demanded)
		mu.Unlock()

		if n > 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("demand hook did not fire for (1,2)")
		}

		time.Sleep(time.Millisecond)
	}

	if err := world.WithWriteAndMark(ctx, chunkPos{1, 2}, stageTerrain, func(c *worldChunk) error {
		c.height = 20
		return nil
	}); err != nil {
		t.Fatalf("terrain (1,2): %v", err)
	}

	var owned *ownership.Owner[[]*worldChunk]
	select {
	case err := <-errCh:
		t.Fatalf("OwnSpanMut: %v", err)
	case owned = <-devCh:
	case <-ctx.Done():
		t.Fatal("OwnSpanMut timed out")
	}

	// Start a downstream lighting span waiting on stageBuildings.
	litFut := world.SpanViewAsync(ctx, footprint, func(chunks []worldChunk) (int, error) {
		return len(chunks[0].buildings) + len(chunks[1].buildings), nil
	}, ownership.WithNeed(stageBuildings))

	if err := owned.WithWrite(func(chunks *[]*worldChunk) error {
		for _, c := range *chunks {
			c.buildings = append(c.buildings, "tower")
		}

		return nil
	}); err != nil {
		t.Fatalf("owned.WithWrite: %v", err)
	}

	// Closing the owned span releases both chunks and wakes lighting atomically!
	if err := owned.Close(); err != nil {
		t.Fatalf("owned.Close: %v", err)
	}

	count, err := litFut.Await(ctx)
	if err != nil || count != 2 {
		t.Fatalf("litFut = (%d, %v), want (2, nil)", count, err)
	}
}

func TestOwnSpanViewCoexistsAndReleases(t *testing.T) {
	t.Parallel()

	shards := ownership.NewShards(1, 2, 3)
	defer func() { _ = shards.Close() }()

	ctx := context.Background()

	ro1, err := shards.OwnSpanView(ctx, []int{0, 1})
	if err != nil {
		t.Fatalf("ro1: %v", err)
	}

	defer func() { _ = ro1.Close() }()

	ro2, err := shards.OwnSpanView(ctx, []int{1, 2})
	if err != nil {
		t.Fatalf("ro2: %v", err)
	}

	defer func() { _ = ro2.Close() }()

	if _, err := ro1.Detach(); !errors.Is(err, ownership.ErrSpanDetach) {
		t.Fatalf("ro1.Detach = %v, want ErrSpanDetach", err)
	}

	sum1, err := ro1.View(func(vals []int) (int, error) { return vals[0] + vals[1], nil })
	if err != nil || sum1 != 3 {
		t.Fatalf("ro1 = (%d, %v), want (3, nil)", sum1, err)
	}

	sum2, err := ro2.View(func(vals []int) (int, error) { return vals[0] + vals[1], nil })
	if err != nil || sum2 != 5 {
		t.Fatalf("ro2 = (%d, %v), want (5, nil)", sum2, err)
	}

	if err := ro1.Close(); err != nil {
		t.Fatalf("ro1.Close: %v", err)
	}

	if err := ro2.Close(); err != nil {
		t.Fatalf("ro2.Close: %v", err)
	}

	// Writes succeed again once both read-owned spans release.
	if err := shards.WithWrite(ctx, 1, func(v *int) error { *v = 99; return nil }); err != nil {
		t.Fatalf("write after read spans released: %v", err)
	}
}
