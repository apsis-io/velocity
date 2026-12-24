package dedupe

import (
	"context"
	"time"

	"github.com/apsis-io/velocity/ownership"
)

// DoBorrowed deduplicates work while the leader holds a read borrow of input.
// The borrow belongs to the leader alone, taken after joining: a follower
// reaches for nothing, because contending for the loan would conflict with
// the very round it is deduplicating into — always under DoBorrowedMut, and
// under DoBorrowed whenever a writer holds or queues on the owner. A follower
// only checks that the owner still exists. If ctx is canceled after work
// starts, the leader's loan remains held until a non-cooperative callback
// returns; OnComplete signals after that release. There is no batch borrowed
// form because partial acquisition needs application policy.
//
// The result is a plain value, as with Do; an owned group reports
// ErrOwnedResult.
func (g *Group[K, V]) DoBorrowed[I any](ctx context.Context, key K, input *ownership.Owner[I], fn func(context.Context, I) (V, error)) (V, error) {
	var zero V
	if err := g.checkBorrowed(ctx, input == nil, fn != nil); err != nil {
		return zero, err
	}

	return g.doBorrowed(ctx, key, input, func() (func() error, func(context.Context) (V, error), error) {
		borrow, err := input.Borrow()
		if err != nil {
			return nil, nil, err
		}

		return borrow.Release, func(workCtx context.Context) (V, error) {
			return borrow.Project(func(value I) (V, error) { return fn(workCtx, value) })
		}, nil
	})
}

// DoBorrowedMut deduplicates work while the leader holds an exclusive mutable
// borrow of input. Concurrent calls sharing one Owner deduplicate: the first
// to join becomes the leader and takes the borrow, and every other call waits
// on the round instead of conflicting with it. If ctx is canceled after work
// starts, the leader's loan may remain held until a non-cooperative callback
// returns; OnComplete signals after that release.
func (g *Group[K, V]) DoBorrowedMut[I any](ctx context.Context, key K, input *ownership.Owner[I], fn func(context.Context, *I) (V, error)) (V, error) {
	var zero V
	if err := g.checkBorrowed(ctx, input == nil, fn != nil); err != nil {
		return zero, err
	}

	return g.doBorrowed(ctx, key, input, func() (func() error, func(context.Context) (V, error), error) {
		borrow, err := input.BorrowMut()
		if err != nil {
			return nil, nil, err
		}

		return borrow.Release, func(workCtx context.Context) (V, error) {
			return borrow.Update(func(value *I) (V, error) { return fn(workCtx, value) })
		}, nil
	})
}

// checkBorrowed takes the nil-ness of input as a bool because a typed nil
// pointer boxed into an interface would not compare equal to nil.
func (g *Group[K, V]) checkBorrowed(ctx context.Context, nilInput, haveFn bool) error {
	g.ready()

	switch {
	case g.owned:
		return ErrOwnedResult
	case ctx == nil:
		return ErrNilContext
	case nilInput:
		return ErrNilOwner
	case !haveFn:
		return ErrNilFunction
	}

	return context.Cause(ctx)
}

// doBorrowed joins first and borrows on the leader path only. A follower's
// only check is that the owner still exists — reaching for the loan would
// conflict with the round this call is joining. A leader whose borrow fails
// fails the round in place: followers are already parked on it, and a
// goroutine would only race them to complete.
func (g *Group[K, V]) doBorrowed[I any](ctx context.Context, key K, input *ownership.Owner[I], acquire func() (func() error, func(context.Context) (V, error), error)) (V, error) {
	c, leader, err := g.join(ctx, key)
	if err != nil {
		var zero V

		return zero, err
	}

	if !leader {
		if st := input.State(); st.Released || st.Moved {
			g.leave(key, c)

			var zero V

			return zero, ownership.ErrReleased
		}

		return g.wait(ctx, key, c)
	}

	release, wrapped, err := acquire()
	if err != nil {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		g.complete(key, c, time.Now())

		var zero V

		return zero, err
	}

	go g.run(key, c, func(workCtx context.Context) (V, error) {
		// Discarded, as a join failure above already discards it. A borrow
		// release reports a conflict the round is already abandoning, and
		// there is no caller left to hand it to.
		defer func() { _ = release() }()
		return wrapped(workCtx)
	})

	return g.wait(ctx, key, c)
}
