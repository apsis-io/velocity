// Package traits holds the vocabulary shared across this repository: the
// function types a resource's lifecycle is described in, and the two types
// that carry the outcome of work — a Result, and a Future for work that has not
// finished.
package traits

import (
	"context"
	"sync/atomic"
)

// A Future's state: nothing has completed it, a Complete has claimed the
// sole writer role and is writing the Result, or the Result is published
// and readable by any load.
const (
	stateUnresolved int32 = iota
	stateClaimed
	statePublished
)

// Result is the outcome of work: succeeded with a value, or failed with an
// error. It is deliberately not a third state. "Not finished yet" is a property
// of the handle, not of the outcome, so it belongs to Future — which is why the
// two are separate types and why a Future that has not resolved has no Result
// rather than a Result holding a sentinel meaning "wait".
//
// The zero Result is a succeeded zero value, and that is the correct reading:
// there is no "absent" state here. A map of Results is aligned to what was
// requested, and a key whose work legitimately produced a zero value is
// indistinguishable from nothing only if something else could be absent — which
// nothing here allows.
type Result[R any] struct {
	Value R
	Err   error
}

// Ok reports whether the work succeeded.
func (r Result[R]) Ok() bool { return r.Err == nil }

type futureSub[R any] struct {
	fn     func(Result[R])
	next   *futureSub[R]
	closed bool
}

// Future is a handle on work that may not have finished. It is either
// unresolved, or it carries a Result.
//
// The distinction a Future exists to keep: **a Result's Err is the work's
// failure, and a timeout is the wait's** — Try reports the Result and whether
// it is ready, while Await returns the value and whichever error applies (the
// work's failure, or the context's cause when the wait ended first). A caller
// that gives up waiting has learned something about its own patience, not about
// the work, which is why the two facts never collapse into one.
type Future[R any] struct {
	// done is allocated lazily when Done or Await blocks on an unresolved
	// Future. A Future resolved before anyone waits points done at closedDone
	// and never allocates a channel.
	done atomic.Pointer[chan struct{}]

	// subs is a lock-free Treiber stack of OnComplete callbacks, swapped to a
	// closed sentinel when Complete publishes the Result.
	subs atomic.Pointer[futureSub[R]]

	// state carries the round a Future is in: unresolved, claimed by the
	// one Complete that won, or published with its Result readable. The
	// fast path for Try and Await is a load — a published Future answers
	// without the select — and a Complete that loses its claim touches
	// nothing, which is what makes the worker-and-cleanup race in the doc
	// comment above safe: the loser writes nothing at all.
	state atomic.Int32

	// Written by whoever completes the future before done is closed, and read
	// by whoever observes the close or statePublished.
	res Result[R]
}

// NewFuture returns an unresolved Future. Whoever owns the work calls Complete
// exactly once on it. No channel is allocated unless a caller waits on Done or
// Await before Complete runs.
func NewFuture[R any]() *Future[R] {
	return &Future[R]{}
}

// NewResolvedFuture returns a Future that is already resolved with (value, err)
// without allocating a channel.
func NewResolvedFuture[R any](value R, err error) *Future[R] {
	f := &Future[R]{
		res: Result[R]{Value: value, Err: err},
	}
	f.state.Store(statePublished)
	f.done.Store(&closedDoneChan)

	return f
}

// NewResolvedResultFuture returns a Future that is already resolved with res
// without allocating a channel.
func NewResolvedResultFuture[R any](res Result[R]) *Future[R] {
	return NewResolvedFuture(res.Value, res.Err)
}

// Complete resolves the Future. It is safe to call more than once and only the
// first call counts, so a worker that finishes and a deferred cleanup racing to
// signal cannot both win and cannot corrupt.
//
// There is no way to un-resolve a Future, and none is needed: a Future that
// resolved to a failure is finished, not abandoned.
func (f *Future[R]) Complete(value R, err error) bool {
	if f == nil {
		return true
	}

	// Claim first: the winner is the sole writer of res, so the write
	// cannot race a losing Complete. Publishing after the write — and
	// before the close — is what lets a reading load of published see the
	// Result; Go's atomics are sequentially consistent.
	if !f.state.CompareAndSwap(stateUnresolved, stateClaimed) {
		return false
	}

	f.res = Result[R]{Value: value, Err: err}
	f.state.Store(statePublished)

	if !f.done.CompareAndSwap(nil, &closedDoneChan) {
		close(*f.done.Load())
	}

	closedSentinel := &futureSub[R]{closed: true}
	if head := f.subs.Swap(closedSentinel); head != nil && !head.closed {
		var rev *futureSub[R]

		for cur := head; cur != nil; {
			next := cur.next
			cur.next = rev
			rev = cur
			cur = next
		}

		for cur := rev; cur != nil; cur = cur.next {
			cur.fn(f.res)
		}
	}

	return true
}

// CompleteResult resolves the Future with a Result already in hand.
func (f *Future[R]) CompleteResult(res Result[R]) bool {
	return f.Complete(res.Value, res.Err)
}

// OnComplete registers fn to be called with the Result once the Future
// resolves. If the Future is already resolved, fn is invoked immediately on
// the calling goroutine.
func (f *Future[R]) OnComplete(fn func(Result[R])) {
	if fn == nil {
		return
	}

	if f == nil {
		fn(Result[R]{})

		return
	}

	if f.state.Load() == statePublished {
		fn(f.res)

		return
	}

	node := &futureSub[R]{fn: fn}

	for {
		old := f.subs.Load()
		if old != nil && old.closed {
			fn(f.res)

			return
		}

		node.next = old
		if f.subs.CompareAndSwap(old, node) {
			return
		}
	}
}

func (f *Future[R]) doneChan() <-chan struct{} {
	if p := f.done.Load(); p != nil {
		return *p
	}

	if f.state.Load() == statePublished {
		return closedDone
	}

	ch := make(chan struct{})
	if f.done.CompareAndSwap(nil, &ch) {
		return ch
	}

	return *f.done.Load()
}

// Done returns a channel closed once the work has finished, one way or the
// other. A nil Future is already finished, so its channel is closed and every
// read reports a zero Result — a nil handle has no work behind it, which is not
// the same as work that has not started.
func (f *Future[R]) Done() <-chan struct{} {
	if f == nil {
		return closedDone
	}

	return f.doneChan()
}

var closedDoneChan = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)

	return ch
}()

var closedDone <-chan struct{} = closedDoneChan

// Try returns the Result and whether the work has finished. It never blocks, so
// a caller polling in a loop can starve the goroutine it is polling for; use
// Await, OnComplete, or select on Done when the answer matters.
//
// A false second return is not an error and has no sentinel: the outcome is
// unknown, which is a different statement from "the outcome was an error", and
// folding the two into one return is the thing this pair of types exists to
// avoid.
func (f *Future[R]) Try() (Result[R], bool) {
	if f == nil {
		return Result[R]{}, true
	}

	if f.state.Load() == statePublished {
		return f.res, true
	}

	return Result[R]{}, false
}

// Await waits for the work to finish, or for ctx to end, and returns its
// outcome:
//
//   - work succeeded, wait completed — (value, nil)
//   - work failed, wait completed — (the zero value, the work's error)
//   - ctx ended first — (the zero value, ctx's cause), and **the work still
//     runs** and still resolves the Future for anyone else watching
//
// The last is the property that makes a Future droppable: nothing is abandoned,
// so nothing needs cleaning up by whoever let go. A caller that wants the
// work's fate waits for it, or watches Done.
func (f *Future[R]) Await(ctx context.Context) (R, error) {
	var zero R

	if f == nil {
		return zero, nil
	}

	if ctx == nil {
		return zero, ErrNilContext
	}

	if f.state.Load() == statePublished {
		return f.result()
	}

	select {
	case <-f.doneChan():
		return f.result()

	case <-ctx.Done():
		// Not wrapped: a context cause is already a typed, comparable error,
		// and errors.Is against context.Canceled or DeadlineExceeded is a
		// caller's first move with it.
		return zero, context.Cause(ctx)
	}
}

// result shapes a resolved Future's Result for Await.
func (f *Future[R]) result() (R, error) {
	var zero R

	if f.res.Err != nil {
		return zero, f.res.Err
	}

	return f.res.Value, nil
}
