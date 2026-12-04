package ownership_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/traits"
)

func TestSpanMutBasicAndOrder(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(10)
	c1 := ownership.Own(20)
	c2 := ownership.Own(30)

	got, err := ownership.SpanMut(context.Background(), []*ownership.Owner[int]{c2, c0}, func(ptrs []*int) (int, error) {
		if len(ptrs) != 2 {
			t.Fatalf("got %d ptrs, want 2", len(ptrs))
		}

		if *ptrs[0] != 30 || *ptrs[1] != 10 {
			t.Fatalf("got [%d, %d], want [30, 10]", *ptrs[0], *ptrs[1])
		}

		*ptrs[0] -= 5
		*ptrs[1] += 5

		return *ptrs[0] + *ptrs[1], nil
	})
	if err != nil {
		t.Fatalf("SpanMut failed: %v", err)
	}

	if got != 40 {
		t.Fatalf("got %d, want 40", got)
	}

	v0, _ := c0.View(func(v int) (int, error) { return v, nil })
	v1, _ := c1.View(func(v int) (int, error) { return v, nil })
	v2, _ := c2.View(func(v int) (int, error) { return v, nil })

	if v0 != 15 || v1 != 20 || v2 != 25 {
		t.Fatalf("final values = [%d, %d, %d], want [15, 20, 25]", v0, v1, v2)
	}
}

func TestSpanMutSchedulesASAPAndFencesSingleCellOps(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(0)
	c1 := ownership.Own(0)
	c2 := ownership.Own(0)

	// Hold c0 and c1 busy with in-flight borrows.
	b0, err := c0.BorrowMut()
	if err != nil {
		t.Fatalf("c0.BorrowMut: %v", err)
	}

	b1, err := c1.Borrow()
	if err != nil {
		t.Fatalf("c1.Borrow: %v", err)
	}

	var (
		mu    sync.Mutex
		order []string
	)

	record := func(tag string) {
		mu.Lock()

		order = append(order, tag)
		mu.Unlock()
	}

	ctx := context.Background()

	// Schedule span over [c0, c1] — fences BOTH immediately before returning.
	spanEntered := make(chan struct{})
	spanRelease := make(chan struct{})
	spanFut := ownership.SpanMutAsync(ctx, []*ownership.Owner[int]{c0, c1}, func(ptrs []*int) (int, error) {
		record("span")
		close(spanEntered)
		<-spanRelease

		*ptrs[0] = 1
		*ptrs[1] = 2

		return 3, nil
	})

	// Newly arriving sync reads/writes on fenced cells must be refused immediately.
	if err := c0.WithRead(func(int) error { return nil }); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("c0 sync View while fenced: got %v, want ErrConflict", err)
	}

	if err := c1.WithRead(func(int) error { return nil }); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("c1 sync View while write span queued: got %v, want ErrConflict", err)
	}

	// Queue single-cell async ops on c0 and c1 AFTER the span.
	single0 := c0.WithWriteAsync(ctx, func(v *int) error {
		record("single0")

		*v += 10

		return nil
	})
	single1 := c1.WithReadAsync(ctx, func(int) error {
		record("single1")
		return nil
	})

	// Unrelated c2 must keep running freely while span is waiting.
	if err := c2.WithWrite(func(v *int) error { *v = 99; return nil }); err != nil {
		t.Fatalf("c2 unaffected write failed: %v", err)
	}

	// Release in-flight borrows on c0 and c1. Span must run BEFORE single0 and single1.
	if err := b0.Release(); err != nil {
		t.Fatalf("b0.Release: %v", err)
	}

	if err := b1.Release(); err != nil {
		t.Fatalf("b1.Release: %v", err)
	}

	select {
	case <-spanEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("span did not start promptly after in-flight borrows released")
	}

	// While span is executing, c2 is still completely unaffected.
	if err := c2.WithWrite(func(v *int) error { *v = 100; return nil }); err != nil {
		t.Fatalf("c2 write while span executing failed: %v", err)
	}

	close(spanRelease)

	res, err := spanFut.Await(ctx)
	if err != nil || res != 3 {
		t.Fatalf("spanFut = (%d, %v), want (3, nil)", res, err)
	}

	if _, err := single0.Await(ctx); err != nil {
		t.Fatalf("single0 failed: %v", err)
	}

	if _, err := single1.Await(ctx); err != nil {
		t.Fatalf("single1 failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(order) != 3 || order[0] != "span" {
		t.Fatalf("execution order = %v, want span first before single-cell waiters", order)
	}
}

func TestSpanMutNoStarvationUnderHeavySingleShardLoad(t *testing.T) {
	t.Parallel()

	shards := ownership.NewShards(0, 0, 0, 0)
	defer func() { _ = shards.Release() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stop := make(chan struct{})

	var (
		wg          sync.WaitGroup
		shard3Ops   atomic.Int64
		singleOps   atomic.Int64
		spanApplied atomic.Int64
	)

	// Hammer shards 0, 1, 2 continuously with single-shard workers.
	var workersReady sync.WaitGroup
	workersReady.Add(3*2 + 1)

	for shard := range 3 {
		for range 2 {
			wg.Add(1)

			go func(idx int) {
				defer wg.Done()

				signaled := false

				for {
					select {
					case <-stop:
						return
					default:
					}

					if err := shards.WithWrite(ctx, idx, func(v *int) error {
						*v++
						return nil
					}); err != nil {
						if !signaled {
							workersReady.Done()
						}

						return
					}

					singleOps.Add(1)

					if !signaled {
						signaled = true

						workersReady.Done()
					}
				}
			}(shard)
		}
	}

	// Independent worker on shard 3.
	wg.Add(1)

	go func() {
		defer wg.Done()

		signaled := false

		for {
			select {
			case <-stop:
				return
			default:
			}

			if err := shards.WithWrite(ctx, 3, func(v *int) error {
				*v++
				return nil
			}); err != nil {
				if !signaled {
					workersReady.Done()
				}

				return
			}

			shard3Ops.Add(1)

			if !signaled {
				signaled = true

				workersReady.Done()
			}
		}
	}()

	// Ensure all workers are actively hammering before launching spans.
	workersReady.Wait()

	// Run 25 multi-shard spans over [0, 1, 2]; none may starve.
	for range 25 {
		if err := shards.WithSpanWrite(ctx, []int{0, 1, 2}, func(ptrs []*int) error {
			for _, p := range ptrs {
				*p += 100
			}

			spanApplied.Add(1)

			return nil
		}); err != nil {
			t.Fatalf("WithSpanWrite failed: %v", err)
		}
	}

	close(stop)
	wg.Wait()

	if spanApplied.Load() != 25 {
		t.Fatalf("spanApplied = %d, want 25", spanApplied.Load())
	}

	if shard3Ops.Load() == 0 {
		t.Fatal("expected unrelated shard 3 to make progress")
	}

	// Verify exact accounting: sum(shards[0..2]) == singleOps + 3*100*spanApplied.
	total, err := shards.SpanRangeView(ctx, 0, 3, func(vals []int) (int, error) {
		return vals[0] + vals[1] + vals[2], nil
	})
	if err != nil {
		t.Fatalf("SpanRangeView failed: %v", err)
	}

	want := int(singleOps.Load()) + 3*100*int(spanApplied.Load())
	if total != want {
		t.Fatalf("total = %d, want %d", total, want)
	}
}

func TestSpanDisjointRunConcurrently(t *testing.T) {
	t.Parallel()

	shards := ownership.NewShards(0, 1, 2, 3)
	defer func() { _ = shards.Release() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Both disjoint spans must reach the rendezvous simultaneously.
	arrived := make(chan struct{}, 2)
	proceed := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()

		err := shards.WithSpanWrite(ctx, []int{0, 1}, func(ptrs []*int) error {
			arrived <- struct{}{}

			<-proceed

			*ptrs[0] += 10
			*ptrs[1] += 10

			return nil
		})
		if err != nil {
			t.Errorf("span [0,1] failed: %v", err)
		}
	}()

	go func() {
		defer wg.Done()

		err := shards.WithSpanWrite(ctx, []int{2, 3}, func(ptrs []*int) error {
			arrived <- struct{}{}

			<-proceed

			*ptrs[0] += 10
			*ptrs[1] += 10

			return nil
		})
		if err != nil {
			t.Errorf("span [2,3] failed: %v", err)
		}
	}()

	for range 2 {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("disjoint spans did not run concurrently")
		}
	}

	close(proceed)
	wg.Wait()
}

func TestSpanOverlappingReversedOrderNoDeadlock(t *testing.T) {
	t.Parallel()

	const initial = 1000

	shards := ownership.NewShards(initial, initial, initial, initial)
	defer func() { _ = shards.Release() }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	patterns := [][]int{
		{0, 1},
		{1, 0},
		{1, 2},
		{2, 1},
		{2, 3},
		{3, 0},
		{0, 2, 3},
		{3, 1, 0},
	}

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)

		go func(id int) {
			defer wg.Done()

			for iter := range 150 {
				pat := patterns[(id+iter)%len(patterns)]
				if err := shards.WithSpanWrite(ctx, pat, func(ptrs []*int) error {
					// Conservation transfer across all shards in the span.
					*ptrs[0]--
					*ptrs[len(ptrs)-1]++

					return nil
				}); err != nil {
					t.Errorf("goroutine %d iter %d span %v: %v", id, iter, pat, err)
					return
				}

				if iter%5 == 0 {
					sum, err := shards.SpanAllView(ctx, func(vals []int) (int, error) {
						s := 0
						for _, v := range vals {
							s += v
						}

						return s, nil
					})
					if err != nil {
						t.Errorf("SpanAllView: %v", err)
						return
					}

					if sum != 4*initial {
						t.Errorf("conservation broken: sum=%d want=%d", sum, 4*initial)
						return
					}
				}
			}
		}(g)
	}

	wg.Wait()
}

func TestSpanViewCoexistsWithReadersAndOtherReadSpans(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(1)
	c1 := ownership.Own(2)
	c2 := ownership.Own(3)

	// Hold an active single-cell read borrow on c0.
	rb, err := c0.Borrow()
	if err != nil {
		t.Fatalf("c0.Borrow: %v", err)
	}

	defer func() { _ = rb.Release() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	arrived := make(chan struct{}, 2)
	proceed := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()

		err := ownership.WithSpanRead(ctx, []*ownership.Owner[int]{c0, c1}, func(vals []int) error {
			if vals[0] != 1 || vals[1] != 2 {
				t.Errorf("got %v, want [1 2]", vals)
			}

			arrived <- struct{}{}

			<-proceed

			return nil
		})
		if err != nil {
			t.Errorf("read span [0,1]: %v", err)
		}
	}()

	go func() {
		defer wg.Done()

		err := ownership.WithSpanRead(ctx, []*ownership.Owner[int]{c1, c2}, func(vals []int) error {
			if vals[0] != 2 || vals[1] != 3 {
				t.Errorf("got %v, want [2 3]", vals)
			}

			arrived <- struct{}{}

			<-proceed

			return nil
		})
		if err != nil {
			t.Errorf("read span [1,2]: %v", err)
		}
	}()

	for range 2 {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("overlapping read spans did not coexist with reader")
		}
	}

	close(proceed)
	wg.Wait()
}

func TestSpanCancelWhileWaitingReleasesPartialGrantsAndUnblocksNext(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(10)
	c1 := ownership.Own(20)

	// Hold a read borrow on c0 so a write span queues on c0 while grabbing c1.
	rb0, err := c0.Borrow()
	if err != nil {
		t.Fatalf("c0.Borrow: %v", err)
	}

	defer func() { _ = rb0.Release() }()

	cancelCtx, cancel := context.WithCancel(context.Background())

	writeDone := make(chan error, 1)

	go func() {
		writeDone <- ownership.WithSpanWrite(cancelCtx, []*ownership.Owner[int]{c0, c1}, func([]*int) error {
			return nil
		})
	}()

	// Wait until c1 has been claimed by the write span.
	deadline := time.Now().Add(2 * time.Second)
	for c1.State().Pending == 0 {
		if time.Now().After(deadline) {
			t.Fatal("write span never reserved c1")
		}

		runtime.Gosched()
	}

	// Queue a read span over [c0, c1] behind the write span.
	readFut := ownership.SpanViewAsync(context.Background(), []*ownership.Owner[int]{c0, c1}, func(vals []int) (int, error) {
		return vals[0] + vals[1], nil
	})

	// Cancel the write span; c1 must be freed and the read span behind it must
	// immediately be granted (since c0 only has a read borrow!).
	cancel()

	if err := <-writeDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled write span err = %v, want context.Canceled", err)
	}

	awaitCtx, awaitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer awaitCancel()

	sum, err := readFut.Await(awaitCtx)
	if err != nil || sum != 30 {
		t.Fatalf("readFut = (%d, %v), want (30, nil)", sum, err)
	}

	if st := c1.State(); st.Pending != 0 || st.Writer || st.Readers != 0 {
		t.Fatalf("c1 state after cancel = %+v, want clean", st)
	}
}

func TestSpanSealWhileWaitingAbortsImmediately(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(1)
	c1 := ownership.Own(2)

	b0, err := c0.BorrowMut()
	if err != nil {
		t.Fatalf("c0.BorrowMut: %v", err)
	}

	longCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Span claims c1 and queues on c0.
	fut := ownership.SpanMutAsync(longCtx, []*ownership.Owner[int]{c0, c1}, func([]*int) (int, error) {
		return 1, nil
	})

	// Sealing c0 must abort the waiting span immediately (not wait 30s) and
	// release its partial claim on c1.
	if err := c0.Seal(); err != nil {
		t.Fatalf("c0.Seal: %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()

	_, err = fut.Await(waitCtx)
	if !errors.Is(err, ownership.ErrSealed) {
		t.Fatalf("span after Seal = %v, want ErrSealed", err)
	}

	// c1 must be completely clean and usable.
	if err := c1.WithWrite(func(v *int) error { *v = 42; return nil }); err != nil {
		t.Fatalf("c1 usable after rollback: %v", err)
	}

	if err := b0.Release(); err != nil {
		t.Fatalf("b0.Release: %v", err)
	}

	select {
	case <-c0.Drained():
	case <-time.After(time.Second):
		t.Fatal("c0.Drained did not close")
	}
}

func TestSpanValidationAndErrors(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(1)
	c1 := ownership.Own(2)

	// Nil ctx.
	var nilCtx context.Context
	if _, err := ownership.SpanMut(nilCtx, []*ownership.Owner[int]{c0}, func([]*int) (int, error) { return 0, nil }); !errors.Is(err, traits.ErrNilContext) {
		t.Fatalf("nil ctx: got %v, want ErrNilContext", err)
	}

	// Cancelled ctx never proceeds by luck.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := ownership.SpanMut(cancelled, []*ownership.Owner[int]{c0}, func([]*int) (int, error) {
		t.Fatal("fn must not run on cancelled ctx")
		return 0, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx: got %v, want context.Canceled", err)
	}

	// Nil callback.
	if _, err := ownership.SpanMut[int, int](context.Background(), []*ownership.Owner[int]{c0}, nil); !errors.Is(err, ownership.ErrProjection) {
		t.Fatalf("nil fn: got %v, want ErrProjection", err)
	}

	// Duplicate cell (small <= 8 path).
	if err := ownership.WithSpanWrite(context.Background(), []*ownership.Owner[int]{c0, c1, c0}, func([]*int) error { return nil }); !errors.Is(err, ownership.ErrDuplicateCell) {
		t.Fatalf("duplicate small: got %v, want ErrDuplicateCell", err)
	}

	// Duplicate cell (large > 8 map path).
	many := make([]*ownership.Owner[int], 10)
	for i := range 9 {
		many[i] = ownership.Own(i)
	}

	many[9] = many[3]
	if err := ownership.WithSpanWrite(context.Background(), many, func([]*int) error { return nil }); !errors.Is(err, ownership.ErrDuplicateCell) {
		t.Fatalf("duplicate large: got %v, want ErrDuplicateCell", err)
	}

	// Nil owner in slice.
	if err := ownership.WithSpanWrite(context.Background(), []*ownership.Owner[int]{c0, nil}, func([]*int) error { return nil }); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("nil owner: got %v, want ErrReleased", err)
	}

	// Released cell mid-registration rolls back earlier cells cleanly.
	released := ownership.Own(9)
	_ = released.Release()

	if err := ownership.WithSpanWrite(context.Background(), []*ownership.Owner[int]{c0, released}, func([]*int) error { return nil }); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("released cell: got %v, want ErrReleased", err)
	}

	if st := c0.State(); st.Pending != 0 || st.Writer {
		t.Fatalf("c0 not rolled back after registration failure: %+v", st)
	}

	// Empty slice runs fn with empty slice.
	called := false
	if err := ownership.WithSpanWrite(context.Background(), ([]*ownership.Owner[int])(nil), func(ptrs []*int) error {
		called = true

		if len(ptrs) != 0 {
			t.Fatalf("want 0 ptrs, got %d", len(ptrs))
		}

		return nil
	}); err != nil || !called {
		t.Fatalf("empty span: called=%v err=%v", called, err)
	}
}

func TestSpanBlocksReleaseAndTransfers(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(1)
	c1 := ownership.Own(2)

	b0, err := c0.BorrowMut()
	if err != nil {
		t.Fatalf("c0.BorrowMut: %v", err)
	}

	// Span claims c1 and waits on c0.
	fut := ownership.SpanMutAsync(context.Background(), []*ownership.Owner[int]{c0, c1}, func(ptrs []*int) (int, error) {
		return *ptrs[0] + *ptrs[1], nil
	})

	if c0.State().Pending != 1 || c1.State().Pending != 1 {
		t.Fatalf("expected pending=1 on both cells, got c0=%+v c1=%+v", c0.State(), c1.State())
	}

	if err := c1.Release(); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("c1.Release while claimed by span = %v, want ErrConflict", err)
	}

	if _, err := c1.Move(); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("c1.Move while claimed by span = %v, want ErrConflict", err)
	}

	if err := b0.Release(); err != nil {
		t.Fatalf("b0.Release: %v", err)
	}

	res, err := fut.Await(context.Background())
	if err != nil || res != 3 {
		t.Fatalf("fut = (%d, %v), want (3, nil)", res, err)
	}

	if err := c0.Release(); err != nil {
		t.Fatalf("c0.Release after span: %v", err)
	}

	if err := c1.Release(); err != nil {
		t.Fatalf("c1.Release after span: %v", err)
	}
}

func TestSpanSyncsDropNet(t *testing.T) {
	t.Parallel()

	var dropped int

	c0, err := ownership.New(1, ownership.WithDrop(func(v int) error {
		dropped = v
		return nil
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	c1 := ownership.Own(2)

	if err := ownership.WithSpanWrite(context.Background(), []*ownership.Owner[int]{c0, c1}, func(ptrs []*int) error {
		*ptrs[0] = 77
		return nil
	}); err != nil {
		t.Fatalf("WithSpanWrite: %v", err)
	}

	if err := c0.Release(); err != nil {
		t.Fatalf("c0.Release: %v", err)
	}

	if dropped != 77 {
		t.Fatalf("dropped = %d, want 77", dropped)
	}
}

func TestSpanPanicAndGoexitReleaseCells(t *testing.T) {
	t.Parallel()

	c0 := ownership.Own(1)
	c1 := ownership.Own(2)

	// Sync panic releases all cells.
	func() {
		defer func() { _ = recover() }()

		_ = ownership.WithSpanWrite(context.Background(), []*ownership.Owner[int]{c0, c1}, func([]*int) error {
			panic("boom")
		})
	}()

	if c0.State().Writer || c1.State().Writer || c0.State().Pending != 0 || c1.State().Pending != 0 {
		t.Fatalf("cells stuck after sync panic: c0=%+v c1=%+v", c0.State(), c1.State())
	}

	// Async panic resolves Future with *traits.Panic and releases all cells.
	pf := ownership.SpanMutAsync(context.Background(), []*ownership.Owner[int]{c0, c1}, func([]*int) (int, error) {
		panic("async-boom")
	})

	_, err := pf.Await(context.Background())

	var pErr *traits.Panic
	if !errors.As(err, &pErr) || pErr.Value != "async-boom" {
		t.Fatalf("async panic err = %v, want *traits.Panic(async-boom)", err)
	}

	// Async runtime.Goexit resolves Future with ErrCallbackExit and releases all cells.
	gf := ownership.SpanViewAsync(context.Background(), []*ownership.Owner[int]{c0, c1}, func([]int) (int, error) {
		runtime.Goexit()
		return 0, nil
	})

	_, err = gf.Await(context.Background())
	if !errors.Is(err, traits.ErrCallbackExit) {
		t.Fatalf("async goexit err = %v, want ErrCallbackExit", err)
	}

	if err := c0.WithWrite(func(v *int) error { *v = 5; return nil }); err != nil {
		t.Fatalf("c0 unusable after panic/goexit: %v", err)
	}
}

func TestHeterogeneousSpanAndLease(t *testing.T) {
	t.Parallel()

	type account struct{ balance int }

	type ledger struct{ entries []string }

	type config struct{ fee int }

	acc := ownership.Own(account{balance: 100})

	led, err := ownership.NewShared(ledger{})
	if err != nil {
		t.Fatalf("NewShared: %v", err)
	}

	cfg, err := ownership.NewFrozen(config{fee: 5})
	if err != nil {
		t.Fatalf("NewFrozen: %v", err)
	}

	span := ownership.NewSpan()
	accSlot := ownership.SpanWriteOwner(span, acc)
	ledSlot := ownership.SpanWriteShared(span, led)
	cfgSlot := ownership.SpanReadFrozen(span, cfg)

	// Slots cannot be used before Acquire/Run.
	if err := accSlot.WithWrite(func(*account) error { return nil }); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("accSlot before Run = %v, want ErrReleased", err)
	}

	if err := cfgSlot.WithRead(func(config) error { return nil }); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("cfgSlot before Run = %v, want ErrReleased", err)
	}

	// Run heterogeneous span.
	if err := span.Run(context.Background(), func() error {
		fee, err := cfgSlot.Project(func(c config) (int, error) { return c.fee, nil })
		if err != nil {
			return err
		}

		if err := accSlot.WithWrite(func(a *account) error {
			a.balance -= 20 + fee
			return nil
		}); err != nil {
			return err
		}

		return ledSlot.WithWrite(func(l *ledger) error {
			l.entries = append(l.entries, "debit:25")
			return nil
		})
	}); err != nil {
		t.Fatalf("span.Run: %v", err)
	}

	// Slots refuse access after Run returns.
	if err := accSlot.WithWrite(func(*account) error { return nil }); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("accSlot after Run = %v, want ErrReleased", err)
	}

	// Span is reusable with explicit Acquire / Release.
	lease, err := span.Acquire(context.Background())
	if err != nil {
		t.Fatalf("span.Acquire: %v", err)
	}

	// Concurrent Acquire on the same Span is rejected.
	if _, err := span.Acquire(context.Background()); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("concurrent Acquire = %v, want ErrConflict", err)
	}

	// Shared and Frozen handles refuse Release/IntoOwner while held by span.
	if err := led.Release(); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("led.Release while span held = %v, want ErrConflict", err)
	}

	if _, err := cfg.IntoOwner(); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("cfg.IntoOwner while span held = %v, want ErrConflict", err)
	}

	// Release while Update is active returns ErrConflict.
	if err := accSlot.WithWrite(func(a *account) error {
		if relErr := lease.Release(); !errors.Is(relErr, ownership.ErrConflict) {
			t.Fatalf("Release during Update = %v, want ErrConflict", relErr)
		}

		a.balance -= 5

		return nil
	}); err != nil {
		t.Fatalf("accSlot.WithWrite: %v", err)
	}

	if err := lease.Release(); err != nil {
		t.Fatalf("lease.Release: %v", err)
	}

	// Idempotent Release.
	if err := lease.Close(); err != nil {
		t.Fatalf("second lease.Close: %v", err)
	}

	// RunAsync also works on the same Span.
	fut := span.RunAsync(context.Background(), func() error {
		return accSlot.WithWrite(func(a *account) error {
			a.balance += 10
			return nil
		})
	})
	if _, err := fut.Await(context.Background()); err != nil {
		t.Fatalf("span.RunAsync: %v", err)
	}

	bal, _ := acc.View(func(a account) (int, error) { return a.balance, nil })
	if bal != 80 {
		t.Fatalf("balance = %d, want 80", bal)
	}

	if err := led.Release(); err != nil {
		t.Fatalf("led.Release: %v", err)
	}

	if err := cfg.Release(); err != nil {
		t.Fatalf("cfg.Release: %v", err)
	}
}

func TestShardsOperations(t *testing.T) {
	t.Parallel()

	var drops atomic.Int32

	shards, err := ownership.NewShardsWith([]int{10, 20, 30, 40}, ownership.WithDrop(func(int) error {
		drops.Add(1)
		return nil
	}))
	if err != nil {
		t.Fatalf("NewShardsWith: %v", err)
	}

	if shards.Len() != 4 {
		t.Fatalf("Len = %d, want 4", shards.Len())
	}

	idx := shards.Index("user-42")
	if idx < 0 || idx >= 4 {
		t.Fatalf("Index out of range: %d", idx)
	}

	if shards.Index("user-42") != idx {
		t.Fatal("Index not deterministic for same key")
	}

	ctx := context.Background()

	// Single-shard View/Mutate.
	if err := shards.WithWrite(ctx, 1, func(v *int) error { *v += 5; return nil }); err != nil {
		t.Fatalf("WithWrite: %v", err)
	}

	v1, err := shards.View(ctx, 1, func(v int) (int, error) { return v, nil })
	if err != nil || v1 != 25 {
		t.Fatalf("View = (%d, %v), want (25, nil)", v1, err)
	}

	// Range span.
	sum, err := shards.SpanRangeMut(ctx, 1, 3, func(ptrs []*int) (int, error) {
		*ptrs[0] += 1
		*ptrs[1] += 2

		return *ptrs[0] + *ptrs[1], nil
	})
	if err != nil || sum != 58 {
		t.Fatalf("SpanRangeMut = (%d, %v), want (58, nil)", sum, err)
	}

	// All span.
	allSum, err := shards.SpanAllView(ctx, func(vals []int) (int, error) {
		s := 0
		for _, v := range vals {
			s += v
		}

		return s, nil
	})
	if err != nil || allSum != 108 {
		t.Fatalf("SpanAllView = (%d, %v), want (108, nil)", allSum, err)
	}

	// Invalid indices and ranges.
	if _, err := shards.Cell(-1); !errors.Is(err, ownership.ErrInvalidRange) {
		t.Fatalf("Cell(-1) = %v, want ErrInvalidRange", err)
	}

	if _, err := shards.SpanRangeView(ctx, 3, 2, func([]int) (int, error) { return 0, nil }); !errors.Is(err, ownership.ErrInvalidRange) {
		t.Fatalf("SpanRangeView(3,2) = %v, want ErrInvalidRange", err)
	}

	if _, err := shards.SpanMut(ctx, []int{0, 99}, func([]*int) (int, error) { return 0, nil }); !errors.Is(err, ownership.ErrInvalidRange) {
		t.Fatalf("SpanMut OOB = %v, want ErrInvalidRange", err)
	}

	if err := shards.Close(); err != nil {
		t.Fatalf("shards.Close: %v", err)
	}

	if drops.Load() != 4 {
		t.Fatalf("drops = %d, want 4", drops.Load())
	}

	// Nil Shards safety.
	var nilShards *ownership.Shards[int]
	if nilShards.Len() != 0 || nilShards.Index("k") != -1 {
		t.Fatal("nil Shards Len/Index mismatch")
	}

	if _, err := nilShards.Cell(0); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("nilShards.Cell = %v, want ErrReleased", err)
	}
}

func TestOwnerViewAsync(t *testing.T) {
	t.Parallel()

	o := ownership.Own(42)

	wb, err := o.BorrowMut()
	if err != nil {
		t.Fatalf("BorrowMut: %v", err)
	}

	f1 := o.ViewAsync(context.Background(), func(v int) (int, error) { return v + 1, nil })
	f2 := o.ViewAsync(context.Background(), func(v int) (int, error) { return v + 2, nil })

	if err := wb.Release(); err != nil {
		t.Fatalf("wb.Release: %v", err)
	}

	v1, err := f1.Await(context.Background())
	if err != nil || v1 != 43 {
		t.Fatalf("f1 = (%d, %v), want (43, nil)", v1, err)
	}

	v2, err := f2.Await(context.Background())
	if err != nil || v2 != 44 {
		t.Fatalf("f2 = (%d, %v), want (44, nil)", v2, err)
	}
}
