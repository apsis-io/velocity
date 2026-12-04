package ownership

import (
	"io"
	"runtime"
)

// NewCloser owns an io.Closer, releasing it by calling Close. It is the common
// resource case, which otherwise requires writing the Drop by hand:
//
//	conn := ownership.NewCloser(rawConn)
//	defer conn.Close()
//
// If every handle to the value becomes unreachable without that Close having
// run, the drop net runs it anyway; see below and backstop.go's doc for what
// that guarantees and what it does not.
//
// It cannot fail, so it returns no error. Use New with WithDrop when cleanup is
// not exactly Close, or WithClone alongside it.
func NewCloser[T io.Closer](value T) *Owner[T] {
	c := newCell(value, modeUnique, 0, func(closer T) error { return closer.Close() }, nil)
	armNet(c)

	return &Owner[T]{c: c}
}

// Owner holds the unique ownership handle for a value. It must not be copied
// after first use.
type Owner[T any] struct {
	_ noCopy
	c *cell[T]
	h handle
}

// Own creates a unique owner with no Drop or Clone. It cannot fail, so it
// returns no error; it is New for the case where there is nothing to
// configure, which is most of them.
func Own[T any](value T) *Owner[T] {
	return &Owner[T]{c: newCell(value, modeUnique, 0, nil, nil)}
}

// New creates a unique owner with options. Without options it is exactly
// Own, which does not make the caller handle an error that cannot happen.
//
// A configured Drop is backed by the drop net: if the value becomes
// unreachable without Release having run, the net runs the Drop — the closure
// given to WithDrop must therefore not capture the Owner, or the net can never
// fire. A cleanup is not guaranteed to run before the program exits, so
// nothing may be put off to the net that must happen on the way out.
func New[T any](value T, opts ...Option[T]) (*Owner[T], error) {
	if len(opts) == 0 {
		return Own(value), nil
	}

	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}

	c := newCell(value, modeUnique, 0, cfg.drop, cfg.clone)
	armNet(c)

	return &Owner[T]{c: c}, nil
}

// State returns a synchronized ownership snapshot.
func (o *Owner[T]) State() State {
	if o == nil {
		return State{Released: true}
	}

	return o.c.stateFor(&o.h)
}

// Borrow acquires an advanced shared read borrow.
//
//velocity:acquires
func (o *Owner[T]) Borrow() (*ReadBorrow[T], error) {
	if o == nil || o.c == nil {
		return nil, &ReleasedError{Operation: OpBorrow}
	}

	lease, err := o.c.acquireRead(&o.h, modeUnique)
	if err != nil {
		return nil, err
	}

	return newReadBorrow(lease), nil
}

// BorrowMut acquires an advanced exclusive mutable borrow.
//
//velocity:acquires
func (o *Owner[T]) BorrowMut() (*WriteBorrow[T], error) {
	if o == nil || o.c == nil {
		return nil, &ReleasedError{Operation: OpBorrowMut}
	}

	lease, err := o.c.acquireWrite(&o.h, modeUnique)
	if err != nil {
		return nil, err
	}

	return newWriteBorrow(lease), nil
}

// View runs fn against the value under a read borrow that lasts exactly as
// long as the call. Concurrent Views coexist; a Mutate meanwhile reports
// ErrConflict.
//
// fn receives a shallow copy that must not outlive the call. Retaining a
// slice, map, pointer, or interface reached through it escapes the borrow,
// and nothing can revoke it afterwards.
func (o *Owner[T]) View[R any](fn func(T) (R, error)) (R, error) {
	if o == nil {
		var zero R
		return zero, &ReleasedError{Operation: OpBorrow}
	}

	return scopedView(o.c, &o.h, modeUnique, fn)
}

// Mutate runs fn with exclusive mutable access under a write borrow that
// lasts exactly as long as the call. Mutations are not rolled back when fn
// returns an error.
//
// **A conflicting Mutate reports ErrConflict at once. It does not wait, and
// there is no blocking form.** That is the one property most likely to be
// assumed away, so it is worth stating plainly:
//
//   - This is not a mutex. A mutex.Lock queues contending callers and every one
//     of them eventually runs; a Mutate is refused while any borrow is held.
//     Swapping one for the other turns a working serialised critical section
//     into a workload where a predictable fraction of calls fail — with
//     concurrent writers, roughly all but one.
//   - If the work needs exclusion, take async.Mutex or async.Semaphore, whose
//     Acquire waits under a context and can be given up on. Waiting belongs
//     there rather than here because waiting is a property of the work, not of
//     the resource, and because this package contains no wait: that absence is
//     why a borrow here cannot deadlock, and a wait inside a cell is how a
//     cycle gets one.
//   - A caller that wants to retry can, and should say so — wrap the Mutate in
//     resilience.Retry with ErrConflict as the retryable. Retrying is a policy
//     decision made in the open rather than one baked into a cell.
//
// What a Mutate is for is the other half: a value whose lifetime is checked, so
// use-after-release and a released Drop are errors rather than behaviour.
func (o *Owner[T]) Mutate[R any](fn func(*T) (R, error)) (R, error) {
	if o == nil {
		var zero R
		return zero, &ReleasedError{Operation: OpBorrowMut}
	}

	return scopedMutate(o.c, &o.h, modeUnique, fn)
}

// WithRead is View for callbacks that report only an error.
func (o *Owner[T]) WithRead(fn func(T) error) error {
	_, err := o.View(errOnly(fn))
	return err
}

// WithWrite is Mutate for callbacks that report only an error.
func (o *Owner[T]) WithWrite(fn func(*T) error) error {
	_, err := o.Mutate(errOnly(fn))
	return err
}

// Ready returns the monotonic stage bitmask currently marked ready on this
// cell.
func (o *Owner[T]) Ready() uint64 {
	if o == nil {
		return 0
	}

	return o.c.readyBits()
}

// MarkReady ORs bits into this cell's monotonic stage readiness mask,
// immediately waking any staged spans whose prerequisites on this cell are now
// satisfied.
func (o *Owner[T]) MarkReady(bits uint64) error {
	if o == nil || o.c == nil {
		return &ReleasedError{Operation: OpSpan}
	}

	return o.c.markReady(&o.h, modeUnique, bits)
}

// MutateAndMark is Mutate that atomically ORs mark into this cell's readiness
// mask as the write borrow releases when fn returns a nil error.
func (o *Owner[T]) MutateAndMark[R any](mark uint64, fn func(*T) (R, error)) (R, error) {
	if o == nil {
		var zero R
		return zero, &ReleasedError{Operation: OpBorrowMut}
	}

	return scopedMutateAndMark(o.c, &o.h, modeUnique, mark, fn)
}

// WithWriteAndMark is MutateAndMark for callbacks that report only an error.
func (o *Owner[T]) WithWriteAndMark(mark uint64, fn func(*T) error) error {
	_, err := o.MutateAndMark(mark, errOnly(fn))
	return err
}

// Snapshot clones the value under a temporary read borrow.
func (o *Owner[T]) Snapshot() (T, error) {
	if o == nil || o.c == nil {
		var zero T
		return zero, &ReleasedError{Operation: OpSnapshot}
	}

	o.c.mu.Lock()
	if err := o.c.checkHandle(&o.h, OpSnapshot); err != nil {
		o.c.mu.Unlock()

		var zero T

		return zero, err
	}

	clone := o.c.clone
	o.c.mu.Unlock()

	if clone == nil {
		var zero T
		return zero, &NoCloneError{Operation: OpSnapshot}
	}

	return o.View(clone)
}

// Move transfers the cell to a fresh Owner and invalidates this handle.
func (o *Owner[T]) Move() (*Owner[T], error) {
	if o == nil || o.c == nil {
		return nil, &ReleasedError{Operation: OpMove}
	}

	c := o.c
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(&o.h, OpMove); err != nil {
		return nil, err
	}

	if c.mode != modeUnique {
		return nil, &MovedError{Operation: OpMove}
	}

	if o.h.borrows != 0 || c.readers != 0 || c.writer || c.pending > 0 {
		return nil, c.conflictLocked(OpMove)
	}

	o.h.state = handleMoved

	return &Owner[T]{c: c}, nil
}

// Detach consumes this Owner and returns the bare value, transferring cleanup
// responsibility to the caller: Drop does not run, now or ever, and the drop
// net is disarmed with it.
//
// Use it when the caller genuinely takes over the resource. Do not use it
// merely to pass a value through an API that wants a bare T, because nothing
// will close what the Owner was going to close. Release is the operation that
// keeps cleanup with the Owner.
func (o *Owner[T]) Detach() (T, error) {
	if o == nil || o.c == nil {
		var zero T
		return zero, &ReleasedError{Operation: OpDetach}
	}

	c := o.c
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(&o.h, OpDetach); err != nil {
		var zero T
		return zero, err
	}

	if c.sp != nil && c.sp.onRelease != nil {
		var zero T
		return zero, &SpanError{Operation: OpDetach, Cause: ErrSpanDetach}
	}

	if c.mode != modeUnique || o.h.borrows != 0 || c.readers != 0 || c.writer || c.pending > 0 {
		var zero T
		return zero, c.conflictLocked(OpDetach)
	}

	value := c.value

	var zero T

	c.value = zero
	c.mode = modeReleased
	o.h.state = handleMoved
	// The caller owns the value from here; the net must not close what it
	// handed over.
	c.disarmNetLocked()

	return value, nil
}

// IntoShared consumes this Owner and creates the first Shared handle.
func (o *Owner[T]) IntoShared() (*Shared[T], error) {
	if o == nil || o.c == nil {
		return nil, &ReleasedError{Operation: OpIntoShared}
	}

	c := o.c
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(&o.h, OpIntoShared); err != nil {
		return nil, err
	}

	if c.mode != modeUnique || o.h.borrows != 0 || c.readers != 0 || c.writer || c.pending > 0 {
		return nil, c.conflictLocked(OpIntoShared)
	}

	o.h.state = handleMoved
	c.mode = modeShared
	c.shares = 1

	return &Shared[T]{c: c}, nil
}

// Release gives up unique ownership and invokes Drop at most once.
func (o *Owner[T]) Release() error {
	if o == nil || o.c == nil {
		return nil
	}

	c := o.c

	value, drop, onRelease, first, err := c.beginOwnerRelease(&o.h)
	if err != nil {
		return err
	}

	if !first {
		return nil
	}

	dropErr := runRelease(value, drop, onRelease)

	c.finishDrop(dropErr)
	runtime.KeepAlive(o)

	return dropErr
}

// Close is an exact alias of Release.
func (o *Owner[T]) Close() error { return o.Release() }

func (c *cell[T]) beginOwnerRelease(h *handle) (value T, drop func(T) error, onRelease func(bool) error, first bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if h.state == handleMoved || h.state == handleReleased || c.mode == modeReleased {
		return value, nil, nil, false, nil
	}

	if h.borrows != 0 || c.readers != 0 || c.writer {
		return value, nil, nil, false, c.conflictLocked(OpRelease)
	}

	// A submitted mutation that has not been admitted is work this cell has
	// already promised to run, and no borrow accounts for it. Releasing past it
	// would run the Drop and discard the mutation, and which of the two
	// happened would depend on a race between this and a goroutine the caller
	// has already been handed a Future for. Refusing makes it the caller's
	// decision: await the mutation and release, or Seal to drop it deliberately.
	if c.pending > 0 {
		return value, nil, nil, false, c.conflictLocked(OpRelease)
	}

	h.state = handleReleased

	value = c.value
	if c.sp != nil {
		onRelease = c.sp.onRelease
		c.sp.onRelease = nil
	}
	// The Drop below is the release; the net's copy of the obligation ends
	// here, disarmed before anything observable changes.
	c.disarmNetLocked()

	// Terminal for admission, and a queued MutateAsync waiting on this cell is
	// asleep rather than polling — so without the wake it sleeps until its
	// context ends and then reports the context's cause, which is a different
	// failure from the one that happened. See the note in Move.
	c.abortReadyWaitersLocked(&ReleasedError{Operation: OpSpan})
	c.changedLocked()

	var zero T

	c.value = zero
	c.mode = modeReleased

	return value, c.drop, onRelease, true, nil
}

func (c *cell[T]) finishDrop(err error) {
	c.mu.Lock()
	c.dropErr = err
	c.mu.Unlock()
}
