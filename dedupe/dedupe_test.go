package dedupe_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apsis-io/velocity/dedupe"
	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/traits"
	"runtime"
)

func newGroup(t *testing.T, opts ...dedupe.Option[string, int]) *dedupe.Group[string, int] {
	t.Helper()

	group, err := dedupe.New[string, int](opts...)
	if err != nil {
		t.Fatal(err)
	}

	return group
}

func TestDoDeduplicatesAndSharesTheValue(t *testing.T) {
	group := newGroup(t)
	started := make(chan struct{})
	release := make(chan struct{})

	var calls atomic.Int32

	fn := func(context.Context) (int, error) {
		calls.Add(1)

		select {
		case <-started:
		default:
			close(started)
		}

		<-release

		return 7, nil
	}
	first := make(chan int, 1)

	go func() {
		value, err := group.Do(context.Background(), "key", fn)
		if err != nil {
			t.Errorf("leader Do = %v", err)
		}

		first <- value
	}()

	<-started

	secondCh := make(chan int, 1)
	secondErr := make(chan error, 1)

	joined := make(chan struct{})
	go func() {
		close(joined)

		value, err := group.Do(context.Background(), "key", fn)
		secondCh <- value

		secondErr <- err
	}()

	<-joined
	time.Sleep(time.Millisecond)
	close(release)

	one := <-first
	second := <-secondCh

	if err := <-secondErr; err != nil {
		t.Fatal(err)
	}

	if calls.Load() != 1 || one != 7 || second != 7 {
		t.Fatalf("calls = %d, values = %d, %d", calls.Load(), one, second)
	}
}

// An owned group builds one cell per round: every caller's handle counts
// toward it, and Drop runs exactly once, when the last of them releases.
func TestDoSharedOwnedGroupDropsAfterLastRelease(t *testing.T) {
	var drops atomic.Int32

	group := newGroup(t,
		dedupe.WithResultDrop[string](func(int) error { drops.Add(1); return nil }),
		dedupe.WithResultClone[string](func(v int) (int, error) { return v, nil }),
	)
	started := make(chan struct{})
	release := make(chan struct{})
	fn := func(context.Context) (int, error) {
		select {
		case <-started:
		default:
			close(started)
		}

		<-release

		return 7, nil
	}
	handles := make(chan *ownership.Shared[int], 2)

	for range 2 {
		go func() {
			handle, err := group.DoShared(context.Background(), "key", fn)
			if err != nil {
				t.Error(err)
			}

			handles <- handle
		}()
	}

	<-started
	time.Sleep(time.Millisecond)
	close(release)

	one, two := <-handles, <-handles
	if state := one.State(); state.Shares != 2 {
		t.Fatalf("shares = %d, want the two callers' handles", state.Shares)
	}

	if v, err := one.Snapshot(); err != nil || v != 7 {
		t.Fatalf("Snapshot = (%d, %v)", v, err)
	}

	if err := one.Release(); err != nil || drops.Load() != 0 {
		t.Fatalf("first release: err=%v drops=%d", err, drops.Load())
	}

	if err := two.Release(); err != nil || drops.Load() != 1 {
		t.Fatalf("last release: err=%v drops=%d", err, drops.Load())
	}

	// The plain forms are refused rather than letting a copy escape Drop.
	if _, err := group.Do(context.Background(), "key", fn); !errors.Is(err, dedupe.ErrOwnedResult) {
		t.Fatalf("Do on owned group = %v", err)
	}

	results := group.DoBatch(context.Background(), []string{"a"}, func(context.Context, []string) (map[string]int, error) { return nil, nil })
	if !errors.Is(results["a"].Err, dedupe.ErrOwnedResult) {
		t.Fatalf("DoBatch on owned group = %v", results["a"].Err)
	}

	input := ownership.Own(1)
	if _, err := group.DoBorrowed(context.Background(), "key", input, func(context.Context, int) (int, error) { return 0, nil }); !errors.Is(err, dedupe.ErrOwnedResult) {
		t.Fatalf("DoBorrowed on owned group = %v", err)
	}
}

// On a plain group DoShared still works: each caller gets its own cell over
// a copy, with nothing to drop, so the handle API is uniform.
func TestDoSharedPlainGroupGivesIndependentHandles(t *testing.T) {
	group := newGroup(t)

	handle, err := group.DoShared(context.Background(), "key", func(context.Context) (int, error) { return 3, nil })
	if err != nil {
		t.Fatal(err)
	}

	if state := handle.State(); state.Shares != 1 {
		t.Fatalf("shares = %d", state.Shares)
	}

	if v, err := handle.View(func(v int) (int, error) { return v, nil }); err != nil || v != 3 {
		t.Fatalf("View = (%d, %v)", v, err)
	}

	if err := handle.Release(); err != nil {
		t.Fatal(err)
	}
}

// An abandoned round's key stays registered until its callback returns, so
// a callback that ignores its context bounds later callers to one in-flight
// call per key instead of stacking fresh rounds behind it. Forget is the
// explicit way to start over.
func TestAbandonedRoundHoldsKeyUntilCallbackReturns(t *testing.T) {
	group := newGroup(t)
	started := make(chan struct{})
	release := make(chan struct{})

	var calls atomic.Int32

	fn := func(context.Context) (int, error) { // ignores ctx: blocks on release
		calls.Add(1)

		select {
		case <-started:
		default:
			close(started)
		}

		<-release

		return 1, nil
	}

	leaderCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	leaderDone := make(chan error, 1)

	go func() { _, err := group.Do(leaderCtx, "key", fn); leaderDone <- err }()

	<-started
	cancel()

	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader = %v, want cancellation", err)
	}

	// The callback is still running. A fresh caller waits for it rather
	// than starting a second one, and its own deadline bounds that wait.
	freshCtx, freshCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer freshCancel()

	if _, err := group.Do(freshCtx, "key", fn); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fresh caller = %v, want its own deadline", err)
	}

	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want the one still running", calls.Load())
	}

	// A patient caller takes the abandoned callback's value when it finally
	// arrives: the work was done, so it is not repeated.
	patient := make(chan int, 1)

	go func() {
		v, err := group.Do(context.Background(), "key", fn)
		if err != nil {
			t.Error(err)
		}

		patient <- v
	}()

	time.Sleep(10 * time.Millisecond)
	close(release)

	if v := <-patient; v != 1 || calls.Load() != 1 {
		t.Fatalf("patient caller = %d after %d calls, want the abandoned round's value without a second call", v, calls.Load())
	}
}

// Forget releases an abandoned round's key so the next caller starts a new
// round at once instead of waiting for a wedged callback.
func TestForgetReleasesAbandonedKey(t *testing.T) {
	group := newGroup(t)
	started := make(chan struct{})
	release := make(chan struct{})

	var calls atomic.Int32

	fn := func(context.Context) (int, error) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
		}

		return int(n), nil
	}
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})

	go func() { _, _ = group.Do(leaderCtx, "key", fn); close(leaderDone) }()

	<-started
	cancel()
	<-leaderDone

	if !group.Forget("key") {
		t.Fatal("Forget = false")
	}

	value, err := group.Do(context.Background(), "key", fn)
	if err != nil || value != 2 {
		t.Fatalf("caller after Forget = (%d, %v), want a second round", value, err)
	}

	close(release)
}

// When the abandoned callback honours its context it returns promptly, and
// the waiting caller then leads a fresh round.
func TestFreshCallerFollowsCooperativeAbandonedRound(t *testing.T) {
	group := newGroup(t)
	started := make(chan struct{})

	var calls atomic.Int32

	fn := func(ctx context.Context) (int, error) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-ctx.Done()

			return 0, ctx.Err()
		}

		return int(n), nil
	}
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})

	go func() { _, _ = group.Do(leaderCtx, "key", fn); close(leaderDone) }()

	<-started
	cancel()
	<-leaderDone // the round is abandoned only once its last caller has left

	value, err := group.Do(context.Background(), "key", fn)
	if err != nil || value != 2 {
		t.Fatalf("fresh caller = (%d, %v), want a second round's value", value, err)
	}
}

func TestForgetAndCancel(t *testing.T) {
	group := newGroup(t)
	started := make(chan struct{})
	release := make(chan struct{})

	fn := func(ctx context.Context) (int, error) {
		close(started)
		<-release

		return 1, ctx.Err()
	}
	go func() { _, _ = group.Do(context.Background(), "key", fn) }()

	<-started

	if !group.Forget("key") {
		t.Fatal("Forget = false")
	}

	if group.Cancel("key") {
		t.Fatal("Cancel found forgotten key")
	}

	close(release)
}

func TestDoBatchCancellationWaitsForAllLeaderKeys(t *testing.T) {
	group := newGroup(t)
	started := make(chan struct{})
	contextDone := make(chan struct{})
	release := make(chan struct{})
	batchDone := make(chan map[string]traits.Result[int], 1)

	batchCtx, cancelBatch := context.WithCancel(context.Background())
	go func() {
		batchDone <- group.DoBatch(batchCtx, []string{"a", "b"}, func(ctx context.Context, keys []string) (map[string]int, error) {
			close(started)

			go func() { <-ctx.Done(); close(contextDone) }()

			<-release

			return map[string]int{"a": 1, "b": 2}, nil
		})
	}()

	<-started

	followerDone := make(chan error, 1)

	go func() {
		value, err := group.Do(context.Background(), "b", func(context.Context) (int, error) {
			t.Error("follower unexpectedly became leader")
			return 0, nil
		})
		if err == nil && value != 2 {
			t.Errorf("follower value = %d, want 2", value)
		}

		followerDone <- err
	}()

	time.Sleep(time.Millisecond)
	cancelBatch()

	select {
	case <-contextDone:
		t.Fatal("batch context canceled while key b still had a waiter")
	case <-time.After(10 * time.Millisecond):
	}

	close(release)
	<-batchDone

	if err := <-followerDone; err != nil {
		t.Fatal(err)
	}
}

func TestDoBatchAlignedMissingErrors(t *testing.T) {
	group := newGroup(t)

	results := group.DoBatch(context.Background(), []string{"a", "b", "a"}, func(context.Context, []string) (map[string]int, error) {
		return map[string]int{"a": 1}, nil
	})
	if !slices.Equal([]string{"a", "b"}, sortedKeys(results)) {
		t.Fatalf("keys = %v", sortedKeys(results))
	}

	if results["a"].Err != nil || results["a"].Value != 1 {
		t.Fatalf("a = %+v", results["a"])
	}

	if !errors.Is(results["b"].Err, dedupe.ErrMissingResult) || results["b"].Value != 0 {
		t.Fatalf("b = %+v", results["b"])
	}
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}

	slices.Sort(keys)

	return keys
}

// A zero-value Group works with every default, as singleflight.Group does,
// so a Group can be a plain struct field.
func TestZeroValueGroupIsUsable(t *testing.T) {
	type manager struct {
		pulls dedupe.Group[string, int]
	}

	m := &manager{}

	value, err := m.pulls.Do(context.Background(), "img", func(context.Context) (int, error) { return 3, nil })
	if err != nil || value != 3 {
		t.Fatalf("Do = (%d, %v)", value, err)
	}

	if m.pulls.Forget("img") {
		t.Fatal("Forget found a finished key")
	}

	results := m.pulls.DoBatch(context.Background(), []string{"a"}, func(context.Context, []string) (map[string]int, error) {
		return map[string]int{"a": 1}, nil
	})
	if results["a"].Value != 1 {
		t.Fatalf("DoBatch = %+v", results)
	}
}

func TestMustPanicsOnlyOnError(t *testing.T) {
	group := dedupe.Must(dedupe.New[string, int]())
	if group == nil {
		t.Fatal("Must returned nil")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("Must did not panic on error")
		}
	}()

	dedupe.Must(dedupe.New[string, int](dedupe.WithSharded[string, int](0)))
}

// A batch whose join loop fails mid-way used to strand its own leader keys
// forever: the rollback called leave, but leave's completion is the running
// goroutine's job — and for a batch leader, runBatch had not been started
// yet. The key sat in the backend with an open done channel, and every later
// caller on it hung in awaitRetired until the process ended. A canceled
// context reached the same wedge, because DoBatch alone among the entry
// points did not refuse a dead context at the door.
func TestDoBatchRollbackDoesNotWedgeLeaderKeys(t *testing.T) {
	group, err := dedupe.New[string, int]()
	if err != nil {
		t.Fatal(err)
	}

	// A foreign round on k1: started, then abandoned by its caller's cancel,
	// still running, key still registered with done open.
	foreignCtx, foreignCancel := context.WithCancel(context.Background())

	entered := make(chan struct{})

	release := make(chan struct{})

	go func() {
		_, _ = group.Do(foreignCtx, "k1", func(context.Context) (int, error) {
			close(entered)
			<-release

			return 9, nil
		})
	}()

	<-entered
	foreignCancel()

	time.Sleep(20 * time.Millisecond) // the caller's leave marks the round abandoned

	// The batch: k0 becomes this call's leader, k1 hits the abandoned round
	// and its wait dies on the batch's own deadline while the foreign round
	// is still running — the join-loop failure the rollback exists for.
	batchCtx, batchCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer batchCancel()

	results := group.DoBatch(batchCtx, []string{"k0", "k1"}, func(context.Context, []string) (map[string]int, error) {
		return map[string]int{"k0": 1, "k1": 2}, nil
	})

	for _, key := range []string{"k0", "k1"} {
		if got := results[key]; got.Err == nil {
			t.Fatalf("key %q reported success %+v, want the joining cause", key, got)
		}
	}

	// The wedge this test exists for: k0 must be reusable. The old rollback
	// left it registered with done open, so this Do hung forever.

	reusable := make(chan error, 1)

	go func() {
		_, err := group.Do(context.Background(), "k0", func(context.Context) (int, error) { return 7, nil })
		reusable <- err
	}()

	select {
	case err := <-reusable:
		if err != nil {
			t.Fatalf("fresh round on the rolled-back key = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("k0 wedged in the backend after the batch rollback")
	}

	close(release)
}

// A canceled context is refused at the door, like every other entry point,
// leaving nothing behind to wedge.
func TestDoBatchRefusesCanceledContext(t *testing.T) {
	group, err := dedupe.New[string, int]()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cause := errors.New("the reason")

	ctx2, cancel2 := context.WithCancelCause(context.Background())
	cancel2(cause)

	defer cancel2(nil)

	results := group.DoBatch(ctx, []string{"a", "b"}, func(context.Context, []string) (map[string]int, error) {
		return map[string]int{"a": 1}, nil
	})

	for _, key := range []string{"a", "b"} {
		if !errors.Is(results[key].Err, context.Canceled) {
			t.Fatalf("key %q = %v, want context.Canceled", key, results[key].Err)
		}
	}

	results = group.DoBatch(ctx2, []string{"a"}, func(context.Context, []string) (map[string]int, error) {
		return map[string]int{"a": 1}, nil
	})

	if !errors.Is(results["a"].Err, cause) {
		t.Fatalf("key a = %v, want the context's cause", results["a"].Err)
	}

	if _, err := group.Do(context.Background(), "a", func(context.Context) (int, error) { return 1, nil }); err != nil {
		t.Fatalf("fresh round after the refused batch = %v", err)
	}
}

// A callback ending through runtime.Goexit — t.Fatal in a test mock — must
// not complete the batch as a nil-error success with zero values for every
// key: the exit is reported, the way the single-key run reports it.
func TestDoBatchGoexitReportsErrCallbackExit(t *testing.T) {
	group, err := dedupe.New[string, int]()
	if err != nil {
		t.Fatal(err)
	}

	results := group.DoBatch(context.Background(), []string{"a", "b"}, func(context.Context, []string) (map[string]int, error) {
		runtime.Goexit()
		return map[string]int{"a": 1, "b": 2}, nil
	})

	for _, key := range []string{"a", "b"} {
		if !errors.Is(results[key].Err, traits.ErrCallbackExit) {
			t.Fatalf("key %q = %+v, want ErrCallbackExit", key, results[key])
		}
	}

	if _, err := group.Do(context.Background(), "a", func(context.Context) (int, error) { return 1, nil }); err != nil {
		t.Fatalf("fresh round after the exited batch = %v", err)
	}
}

// A panic out of wait for one key must not strand the rounds of the keys the
// loop never reached: their seats are left by the unwind, so an abandoned
// round behind one of them is canceled as nobody's business instead of
// running to completion with no one waiting for it.
func TestDoBatchPanicLeavesTheRemainingKeys(t *testing.T) {
	// Two foreign rounds, both live and accepting when the batch joins them
	// as a follower: "boom" panics as soon as the batch has joined it, and
	// "slow" parks until its round's context ends. The batch's panic out of
	// wait("boom") must leave "slow"'s seat — the leave is what makes left
	// catch up to waiting and abandons the round, and the abandon is what
	// cancels the slow callback nobody is waiting for anymore. The release
	// of the boom gate rides OnJoin's first follower join: a gate closed on
	// any of this test's own returns would deadlock against the return it
	// waits for, which is precisely the wedge the test exists to catch in
	// DoBatch.
	var boomReleaseOnce sync.Once

	boomGate := make(chan struct{})

	hooks := dedupe.Hooks[string]{
		OnJoin: func(_ string, leader bool) {
			if !leader {
				boomReleaseOnce.Do(func() { close(boomGate) })
			}
		},
	}

	group, err := dedupe.New[string, int](dedupe.WithHooks[string, int](hooks))
	if err != nil {
		t.Fatal(err)
	}

	slowCanceled := make(chan struct{})

	boomIn := make(chan struct{})

	go func() {
		defer func() { _ = recover() }()

		_, _ = group.Do(context.Background(), "boom", func(context.Context) (int, error) {
			close(boomIn) // the round is live and this caller is parked in wait
			<-boomGate
			panic("round goes boom")
		})
	}()

	slowCallerCtx, slowCallerCancel := context.WithCancel(context.Background())
	defer slowCallerCancel()

	slowIn := make(chan struct{})

	go func() {
		_, _ = group.Do(slowCallerCtx, "slow", func(ctx context.Context) (int, error) {
			close(slowIn) // same for the slow round
			<-ctx.Done()
			close(slowCanceled)

			return 0, context.Cause(ctx)
		})
	}()

	<-boomIn
	<-slowIn

	called := false

	func() {
		defer func() { _ = recover() }()

		results := group.DoBatch(context.Background(), []string{"boom", "slow"}, func(_ context.Context, keys []string) (map[string]int, error) {
			if slices.Contains(keys, "slow") {
				called = true
			}

			return map[string]int{}, nil
		})

		t.Logf("DEBUG batch returned, boom err=%v called=%v", results["boom"].Err, called) // DEBUG-REMOVE

		if results["boom"].Err == nil {
			t.Error("the panicking round reported success")
		}
	}()

	// The foreign slow caller leaves too: left reaches waiting, the round
	// abandons, and the abandon is what cancels work nobody waits for.
	slowCallerCancel()

	select {
	case <-slowCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("the abandoned round behind an unreached key was never canceled")
	}

	if called {
		t.Fatal("the batch fn ran for keys the panic already doomed")
	}
}
