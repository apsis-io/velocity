package dedupe_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apsis-io/velocity/dedupe"
	"github.com/apsis-io/velocity/ownership"
)

func TestDoBorrowedSharesLeaderResultAndLeavesFollowerInputUntouched(t *testing.T) {
	group := newGroup(t)
	leaderInput := ownership.Own(7)
	followerInput := ownership.Own(99)
	started := make(chan struct{})
	release := make(chan struct{})
	leaderResult := make(chan int, 1)

	go func() {
		value, err := group.DoBorrowed(context.Background(), "key", leaderInput, func(_ context.Context, value int) (int, error) {
			close(started)
			<-release

			return value * 2, nil
		})
		if err != nil {
			t.Errorf("leader = %v", err)
		}

		leaderResult <- value
	}()

	<-started

	followerResult := make(chan int, 1)

	go func() {
		value, err := group.DoBorrowed(context.Background(), "key", followerInput, func(context.Context, int) (int, error) {
			t.Error("follower callback ran")
			return 0, nil
		})
		if err != nil {
			t.Errorf("follower = %v", err)
		}

		followerResult <- value
	}()

	time.Sleep(time.Millisecond)
	close(release)

	for _, value := range []int{<-leaderResult, <-followerResult} {
		if value != 14 {
			t.Fatalf("result = %d, want the leader's 14", value)
		}
	}

	if state := followerInput.State(); state.Readers != 0 || state.Writer || state.Released || state.Moved {
		t.Fatalf("follower input = %+v", state)
	}
}

func TestDoBorrowedCanceledContextDoesNotAcquire(t *testing.T) {
	group := newGroup(t)
	input := ownership.Own(1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	called := false

	if _, err := group.DoBorrowed(ctx, "key", input, func(context.Context, int) (int, error) {
		called = true
		return 1, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("DoBorrowed = %v", err)
	}

	if called {
		t.Fatal("callback ran for canceled context")
	}

	if state := input.State(); state.Readers != 0 || state.Writer {
		t.Fatalf("input = %+v", state)
	}
}

func TestDoBorrowedCancellationMayOutliveCaller(t *testing.T) {
	completed := make(chan struct{}, 1)

	group, err := dedupe.New[string, int](dedupe.WithHooks[string, int](dedupe.Hooks[string]{
		OnComplete: func(string, time.Duration, error) { completed <- struct{}{} },
	}))
	if err != nil {
		t.Fatal(err)
	}

	input := ownership.Own(1)
	started := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)

	go func() {
		_, err := group.DoBorrowed(ctx, "key", input, func(context.Context, int) (int, error) {
			close(started)
			<-release

			return 1, nil
		})
		result <- err
	}()

	<-started
	cancel()

	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("DoBorrowed = %v", err)
	}

	if state := input.State(); state.Readers != 1 {
		t.Fatalf("input after caller return = %+v", state)
	}

	close(release)

	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("OnComplete did not signal loan release")
	}

	if state := input.State(); state.Readers != 0 || state.Writer {
		t.Fatalf("input after completion = %+v", state)
	}
}

func TestDoBorrowedMutPublishesAfterLoanRelease(t *testing.T) {
	group := newGroup(t)
	input := ownership.Own(3)

	result, err := group.DoBorrowedMut(context.Background(), "key", input, func(_ context.Context, value *int) (int, error) {
		*value += 4
		return *value, nil
	})
	if err != nil || result != 7 {
		t.Fatalf("DoBorrowedMut = (%d, %v)", result, err)
	}

	if state := input.State(); state.Readers != 0 || state.Writer {
		t.Fatalf("input at publication = %+v", state)
	}

	value, err := input.View(func(value int) (int, error) { return value, nil })
	if err != nil || value != 7 {
		t.Fatalf("input = (%d, %v)", value, err)
	}
}

func TestDoBorrowedConflictPrecedesRegistration(t *testing.T) {
	group := newGroup(t)
	input := ownership.Own(1)

	write, err := input.BorrowMut()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := group.DoBorrowed(context.Background(), "key", input, func(context.Context, int) (int, error) { return 1, nil }); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("DoBorrowed = %v", err)
	}

	if group.Forget("key") {
		t.Fatal("conflicting borrow registered key")
	}

	_ = write.Release()

	if _, err := group.DoBorrowed(context.Background(), "key", input, func(context.Context, int) (int, error) { return 1, nil }); err != nil {
		t.Fatal(err)
	}
}

func TestDoBorrowedFiresHooks(t *testing.T) {
	var mu sync.Mutex

	joins := make([]bool, 0, 2)
	completes := 0
	completeSignal := make(chan struct{}, 1)

	group, err := dedupe.New[string, int](dedupe.WithHooks[string, int](dedupe.Hooks[string]{
		OnJoin: func(_ string, leader bool) {
			mu.Lock()

			joins = append(joins, leader)
			mu.Unlock()
		},
		OnComplete: func(string, time.Duration, error) {
			mu.Lock()
			completes++
			mu.Unlock()

			select {
			case completeSignal <- struct{}{}:
			default:
			}
		},
	}))
	if err != nil {
		t.Fatal(err)
	}

	leaderInput := ownership.Own(1)
	followerInput := ownership.Own(2)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{}, 2)

	go func() {
		_, _ = group.DoBorrowed(context.Background(), "key", leaderInput, func(context.Context, int) (int, error) {
			close(started)
			<-release

			return 1, nil
		})

		done <- struct{}{}
	}()

	<-started

	go func() {
		_, _ = group.DoBorrowed(context.Background(), "key", followerInput, func(context.Context, int) (int, error) { return 2, nil })

		done <- struct{}{}
	}()

	time.Sleep(time.Millisecond)
	close(release)
	<-done
	<-done

	select {
	case <-completeSignal:
	case <-time.After(time.Second):
		t.Fatal("OnComplete did not fire")
	}

	mu.Lock()
	defer mu.Unlock()

	if len(joins) != 2 || !joins[0] || joins[1] || completes != 1 {
		t.Fatalf("joins=%v completes=%d", joins, completes)
	}
}

// Two concurrent calls sharing one Owner used to be structurally unable to
// deduplicate: both reached for the borrow before joining, and the follower's
// BorrowMut conflicted with the leader's loan before it ever saw the round.
// The borrow now belongs to the leader path alone — the follower waits on the
// round and only checks the owner still exists.
func TestDoBorrowedMutConcurrentCallsShareOneOwner(t *testing.T) {
	joined := make(chan struct{}, 3)

	hooks := dedupe.Hooks[string]{
		OnJoin: func(_ string, leader bool) {
			if !leader {
				joined <- struct{}{}
			}
		},
	}

	group, err := dedupe.New[string, int](dedupe.WithHooks[string, int](hooks))
	if err != nil {
		t.Fatal(err)
	}

	state := ownership.Own(0)

	var runs atomic.Int32

	started := make(chan struct{})

	work := func(_ context.Context, v *int) (int, error) {
		if runs.Add(1) == 1 {
			close(started)

			// Hold the round until all three followers are on it: singleflight
			// deduplicates a window, it does not memoize, and a caller that
			// arrives after the round closed starts a fresh one legitimately.
			for range 3 {
				select {
				case <-joined:
				case <-time.After(2 * time.Second):
					t.Error("a follower never joined the round")
				}
			}
		}

		*v++

		return *v, nil
	}

	const callers = 4

	results := make(chan error, callers)

	for range callers {
		go func() {
			_, err := group.DoBorrowedMut(context.Background(), "refresh", state, work)
			results <- err
		}()
	}

	<-started

	for range callers {
		if err := <-results; err != nil {
			t.Fatalf("DoBorrowedMut = %v — a call conflicted instead of deduplicating", err)
		}
	}

	if got := runs.Load(); got != 1 {
		t.Fatalf("callback ran %d times, want exactly once", got)
	}

	v, _ := state.View(func(v int) (int, error) { return v, nil })

	if v != 1 {
		t.Fatalf("state = %d, want 1 (one mutation, no lost updates)", v)
	}
}

// A follower whose owner was released while joining leaves the round and
// reports it, instead of borrowing or waiting on work for a dead owner.
func TestDoBorrowedFollowerOfReleasedOwner(t *testing.T) {
	group, err := dedupe.New[string, int]()
	if err != nil {
		t.Fatal(err)
	}

	state := ownership.Own(1)

	started := make(chan struct{})

	release := make(chan struct{})

	go func() {
		_, _ = group.DoBorrowed(context.Background(), "k", state, func(context.Context, int) (int, error) {
			close(started)
			<-release

			return 1, nil
		})
	}()

	<-started // the leader holds the read borrow and the round is live

	dying := ownership.Own(2)

	if err := dying.Release(); err != nil {
		t.Fatal(err)
	}

	if _, err := group.DoBorrowed(context.Background(), "k", dying, func(context.Context, int) (int, error) {
		t.Error("a follower reached the callback of a round behind a released owner")

		return 0, nil
	}); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("follower of a released owner = %v, want ErrReleased", err)
	}

	close(release)
}
