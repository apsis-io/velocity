package ownership

import (
	"context"
	"errors"
	"runtime"
	"slices"

	"github.com/apsis-io/velocity/nexty"
	"github.com/apsis-io/velocity/traits"
)

type mode uint8

const (
	modeUnique mode = iota
	modeShared
	modeFrozen
	modeReleased
)

type handleState uint8

const (
	handleActive handleState = iota
	handleMoved
	handleReleased
)

// State is a synchronized point-in-time ownership snapshot. It never contains
// or formats the owned value.
type State struct {
	Shared       bool
	Frozen       bool
	Sealed       bool
	Released     bool
	Moved        bool
	Readers      int
	Writer       bool
	Shares       int
	Pending      int
	Ready        uint64
	ReadyWaiters int
	DropError    error
}

// spanState holds per-cell span queuing, monotonic stage readiness, and
// owned-span teardown state. It is allocated lazily on first span or readiness
// use so plain ownership cells keep their baseline size class and zero extra
// allocation cost.
type spanState struct {
	spanQueue       []*spanEntry
	spanWriteQueued int
	ready           uint64
	readyWaiters    []*readyWaiter
	onRelease       func(commit bool) error
}

type cell[T any] struct {
	mu nexty.TryMutex

	value T
	mode  mode

	readers int
	writer  bool
	shares  int

	// sealed rejects new borrows so an in-progress retirement cannot be
	// extended. drained closes once sealing has taken effect and the last
	// borrow has gone, which is the point it is safe to release.
	sealed        bool
	drained       chan struct{}
	drainedClosed bool

	// pending counts submitted mutations that have been handed a Future but not
	// yet admitted — work the caller has committed and that no borrow accounts
	// for. Release and Move refuse while it is non-zero, so ending a handle is
	// the caller's decision rather than a race with a goroutine this cell has
	// already promised to run.
	pending int

	// wait is the broadcast channel for admission waiters, built LAZILY by
	// waitForChange and closed once by changedLocked. The inversion is the
	// point: a state change with nobody waiting on it — the overwhelmingly
	// common case, every View, Mutate, and Release in code that never uses
	// MutateAsync — allocates nothing. The old channel was closed and
	// rebuilt on every state move whether or not anyone would ever receive
	// the close, which profiling showed as the single largest allocation in
	// the package.
	//
	// Semantics are unchanged: a **broadcast, not a queue** — closing it
	// hands every waiter a chance and holds nothing, so a waiter can never
	// block a release and this package still contains no blocking operation.
	// A waiter that loses the race simply re-reads the state.
	//
	// Deliberately unordered. An ordered waiter list would be a queue the
	// cell owns, and a re-entrant caller would silently queue behind itself
	// with nothing timing it out, which is the deadlock this broadcast
	// exists to avoid. Fairness is a question for a measurement, not a
	// default.
	wait chan struct{}

	sp *spanState

	drop    traits.Drop[T]
	clone   traits.Clone[T]
	dropErr error
	nextID  uint64

	// The drop net and the state its cleanup runs against; both zero on a cell
	// built without a Drop. See backstop.go.
	net    runtime.Cleanup
	netArg *backstop[T]
}

type handle struct {
	state   handleState
	pending uint32
	borrows int
}

func (c *cell[T]) spanStateLocked() *spanState {
	if c.sp == nil {
		c.sp = &spanState{}
	}

	return c.sp
}

// newCell builds a cell with its lock initialized; every constructor goes
// through it, so no cell can exist with a nil lock state. See trymutex.go:
// a TryMutex's zero value is not usable, and the constructor pairs the
// public handle with its shared state in one allocation.
func newCell[T any](value T, m mode, shares int, drop traits.Drop[T], clone traits.Clone[T]) *cell[T] {
	return &cell[T]{
		mu:     *nexty.NewTryMutex(),
		value:  value,
		mode:   m,
		shares: shares,
		drop:   drop,
		clone:  clone,
	}
}

func (c *cell[T]) stateFor(h *handle) State {
	if c == nil {
		return State{Released: true}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	state := State{
		Shared:    c.mode == modeShared,
		Frozen:    c.mode == modeFrozen,
		Sealed:    c.sealed,
		Released:  c.mode == modeReleased,
		Readers:   c.readers,
		Writer:    c.writer,
		Shares:    c.shares,
		Pending:   c.pending,
		DropError: c.dropErr,
	}
	if c.sp != nil {
		state.Ready = c.sp.ready
		state.ReadyWaiters = len(c.sp.readyWaiters)
	}

	if h != nil {
		state.Moved = h.state == handleMoved
		state.Released = state.Released || h.state == handleReleased
	}

	return state
}

func (c *cell[T]) conflict(op Operation) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.conflictLocked(op)
}

func (c *cell[T]) conflictLocked(op Operation) error {
	return &ConflictError{Operation: op, Readers: c.readers, Writer: c.writer, Shares: c.shares, Pending: c.pending}
}

func (c *cell[T]) checkHandle(h *handle, op Operation) error {
	if c == nil || h == nil {
		return &ReleasedError{Operation: op}
	}

	switch h.state {
	case handleMoved:
		return &MovedError{Operation: op}
	case handleReleased:
		return &ReleasedError{Operation: op}
	}

	if c.mode == modeReleased {
		return &ReleasedError{Operation: op}
	}

	return nil
}

// admitReadLocked applies every precondition for a read borrow and, if they
// hold, counts it. Scoped and advanced borrows share it, so they cannot
// disagree about what a read is allowed to coexist with.
func (c *cell[T]) admitReadLocked(h *handle, expected mode) error {
	if err := c.checkHandle(h, OpBorrow); err != nil {
		return err
	}

	if c.mode != expected {
		return &MovedError{Operation: OpBorrow}
	}

	if c.sealed {
		return &SealedError{Operation: OpBorrow}
	}

	if c.writer || (c.sp != nil && c.sp.spanWriteQueued > 0) {
		return c.conflictLocked(OpBorrow)
	}

	c.readers++
	h.borrows++

	return nil
}

// admitWriteLocked is admitReadLocked for an exclusive borrow.
func (c *cell[T]) admitWriteLocked(h *handle, expected mode) error {
	if err := c.checkHandle(h, OpBorrowMut); err != nil {
		return err
	}

	if c.mode != expected {
		return &MovedError{Operation: OpBorrowMut}
	}

	if c.sealed {
		return &SealedError{Operation: OpBorrowMut}
	}

	if c.writer || c.readers != 0 || (c.sp != nil && len(c.sp.spanQueue) > 0) {
		return c.conflictLocked(OpBorrowMut)
	}

	c.writer = true
	h.borrows++

	return nil
}

// endReadLocked undoes admitReadLocked; endWriteLocked, admitWriteLocked.
func (c *cell[T]) endReadLocked(h *handle) {
	c.readers--
	h.borrows--

	if c.sp != nil {
		c.grantSpansLocked()
	}

	c.changedLocked()
	c.signalDrainedLocked()
}

func (c *cell[T]) endWriteLocked(h *handle) {
	c.endWriteMarkLocked(h, 0)
}

func (c *cell[T]) endWriteMarkLocked(h *handle, markBits uint64) {
	c.writer = false
	h.borrows--

	// Whatever held the write borrow may have replaced c.value in place —
	// Mutate, MutateAsync, or a WriteBorrow.Update before Release — and the net
	// drops what the cell owns now.
	c.syncNetLocked()

	if markBits != 0 {
		c.markReadyLocked(markBits)
	}

	if c.sp != nil {
		c.grantSpansLocked()
	}

	c.changedLocked()
	c.signalDrainedLocked()
}

func (c *cell[T]) readyBits() uint64 {
	if c == nil {
		return 0
	}

	c.mu.Lock()

	var bits uint64
	if c.sp != nil {
		bits = c.sp.ready
	}

	c.mu.Unlock()

	return bits
}

func (c *cell[T]) markReady(h *handle, expected mode, bits uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(h, OpSpan); err != nil {
		return err
	}

	if c.mode != expected {
		return &MovedError{Operation: OpSpan}
	}

	if bits != 0 {
		c.markReadyLocked(bits)
	}

	return nil
}

func (c *cell[T]) markReadyLocked(bits uint64) {
	sp := c.spanStateLocked()
	sp.ready |= bits

	if len(sp.readyWaiters) == 0 {
		return
	}

	n := 0

	for i, w := range sp.readyWaiters {
		if (sp.ready & w.need) == w.need {
			w.done = true
			w.gate.satisfyOne()

			sp.readyWaiters[i] = nil

			continue
		}

		sp.readyWaiters[n] = w
		if n != i {
			sp.readyWaiters[i] = nil
		}

		n++
	}

	if n == 0 {
		sp.readyWaiters = nil
	} else {
		sp.readyWaiters = sp.readyWaiters[:n]
	}
}

func (c *cell[T]) abortReadyWaitersLocked(err error) {
	if c.sp == nil || len(c.sp.readyWaiters) == 0 {
		return
	}

	for i, w := range c.sp.readyWaiters {
		c.sp.readyWaiters[i] = nil
		w.done = true
		w.gate.abort(err)
	}

	c.sp.readyWaiters = nil
}

// registerReady checks whether this cell already satisfies need; if not, it
// enrolls a Phase-1 waiter on c.sp.readyWaiters without acquiring or fencing
// any borrow. Returns (waiter, demanded, err) where demanded is true iff the
// cell did not yet satisfy need.
func (c *cell[T]) registerReady(h *handle, expected mode, need uint64, ensureGate func() *readyGate) (*readyWaiter, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(h, OpSpan); err != nil {
		return nil, false, err
	}

	if c.mode != expected {
		return nil, false, &MovedError{Operation: OpSpan}
	}

	if c.sealed {
		return nil, false, &SealedError{Operation: OpSpan}
	}

	if c.sp != nil && (c.sp.ready&need) == need {
		return nil, false, nil
	}

	g := ensureGate()
	g.remaining.Add(1)

	w := &readyWaiter{
		gate: g,
		need: need,
	}

	sp := c.spanStateLocked()
	sp.readyWaiters = append(sp.readyWaiters, w)

	return w, true, nil
}

func (c *cell[T]) unregisterReady(w *readyWaiter) {
	if w == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if w.done || c.sp == nil {
		return
	}

	w.done = true
	if idx := slices.Index(c.sp.readyWaiters, w); idx >= 0 {
		c.sp.readyWaiters = slices.Delete(c.sp.readyWaiters, idx, idx+1)
		if len(c.sp.readyWaiters) == 0 {
			c.sp.readyWaiters = nil
		}
	}
}

// grantSpansLocked hands this cell directly to the head of spanQueue whenever
// its mode is compatible with the current borrows, before waking any
// single-cell waiters. Consecutive queued read spans are granted together.
func (c *cell[T]) grantSpansLocked() {
	sp := c.sp
	for len(sp.spanQueue) > 0 {
		head := sp.spanQueue[0]

		if head.kind == borrowWrite {
			if c.writer || c.readers != 0 {
				return
			}

			c.popSpanHeadLocked()

			sp.spanWriteQueued--
			c.writer = true
			head.h.borrows++
			head.granted = true
			head.span.grantOne()

			return
		}

		if c.writer {
			return
		}

		c.popSpanHeadLocked()
		c.readers++
		head.h.borrows++
		head.granted = true
		head.span.grantOne()
	}
}

func (c *cell[T]) popSpanHeadLocked() {
	sp := c.sp
	sp.spanQueue[0] = nil
	sp.spanQueue = sp.spanQueue[1:]

	if len(sp.spanQueue) == 0 {
		sp.spanQueue = nil
	}
}

// holdSpanPending increments the cell's pending count without reserving a
// span slot. It is the guard behind the async span operations: a Future is in
// the caller's hands before any borrow exists, so the pending count is what
// keeps Release, Move, and friends from ending the cell under it. entry
// records the hold; when the entry later reserves a slot, reserveSpan skips
// its own increment, so the cell's pending counts the obligation exactly
// once from hold to releaseSpan.
func (c *cell[T]) holdSpanPending(h *handle, expected mode, slot *spanEntry) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(h, OpSpan); err != nil {
		return err
	}

	if c.mode != expected {
		return &MovedError{Operation: OpSpan}
	}

	if c.sealed {
		return &SealedError{Operation: OpSpan}
	}

	c.pending++
	h.pending++

	slot.h = h
	slot.pendingHeld = true

	return nil
}

// reserveSpan reserves a multi-cell span entry on this cell into slot. If the
// cell is compatible and no earlier span is queued, slot is granted immediately
// without needing a waiter; otherwise ensureWaiter provides the shared
// spanWaiter, increments its remaining count, and queues slot so arriving
// single-cell operations cannot jump ahead of it.
func (c *cell[T]) reserveSpan(h *handle, expected mode, slot *spanEntry, kind borrowKind, ensureWaiter func() *spanWaiter) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(h, OpSpan); err != nil {
		return err
	}

	if c.mode != expected {
		return &MovedError{Operation: OpSpan}
	}

	if c.sealed {
		return &SealedError{Operation: OpSpan}
	}

	// A slot that arrived holding a pending count from holdSpanPending keeps
	// it; the hold becomes the reservation's count.
	if !slot.pendingHeld {
		c.pending++
		h.pending++
	}

	slot.pendingHeld = false
	slot.h = h
	slot.kind = kind
	slot.active = true

	if c.sp == nil || len(c.sp.spanQueue) == 0 {
		if kind == borrowWrite && !c.writer && c.readers == 0 {
			c.writer = true
			h.borrows++
			slot.granted = true

			return nil
		}

		if kind == borrowRead && !c.writer {
			c.readers++
			h.borrows++
			slot.granted = true

			return nil
		}
	}

	w := ensureWaiter()
	w.remaining.Add(1)
	slot.span = w

	sp := c.spanStateLocked()
	sp.spanQueue = append(sp.spanQueue, slot)

	if kind == borrowWrite {
		sp.spanWriteQueued++
	}

	return nil
}

// tryReserveSpan attempts an immediate non-queuing span grant for SpanBackfill
// mode. On conflict it leaves the cell untouched and returns the cell's change
// broadcast channel along with ErrConflict so the caller can sleep without
// holding partial cells.
func (c *cell[T]) tryReserveSpan(h *handle, expected mode, slot *spanEntry, kind borrowKind) (<-chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(h, OpSpan); err != nil {
		return nil, err
	}

	if c.mode != expected {
		return nil, &MovedError{Operation: OpSpan}
	}

	if c.sealed {
		return nil, &SealedError{Operation: OpSpan}
	}

	if c.sp == nil || len(c.sp.spanQueue) == 0 {
		if kind == borrowWrite && !c.writer && c.readers == 0 {
			if !slot.pendingHeld {
				c.pending++
				h.pending++
			}

			slot.pendingHeld = false
			c.writer = true
			h.borrows++
			slot.h = h
			slot.kind = kind
			slot.active = true
			slot.granted = true

			return nil, nil
		}

		if kind == borrowRead && !c.writer {
			if !slot.pendingHeld {
				c.pending++
				h.pending++
			}

			slot.pendingHeld = false
			c.readers++
			h.borrows++
			slot.h = h
			slot.kind = kind
			slot.active = true
			slot.granted = true

			return nil, nil
		}
	}

	return c.waitForChange(), c.conflictLocked(OpSpan)
}

// releaseSpan ends a span entry whether it was granted, still queued, or
// already aborted by Seal. When markBits != 0 and the entry held a write
// borrow, markBits are ORed into the cell's readiness mask atomically with the
// release.
func (c *cell[T]) releaseSpan(entry *spanEntry, markBits uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !entry.active || entry.aborted {
		// A hold from holdSpanPending that never reached a reservation still
		// owes the cell its pending count — the async span operation failed or
		// was canceled in Phase 1. Drop it exactly once.
		if entry.pendingHeld && !entry.aborted {
			entry.pendingHeld = false
			c.pending--
			entry.h.pending--

			c.changedLocked()
			c.signalDrainedLocked()
		}

		return
	}

	entry.active = false

	if entry.granted {
		entry.granted = false
		c.pending--
		entry.h.pending--

		if entry.kind == borrowWrite {
			c.endWriteMarkLocked(entry.h, markBits)
		} else {
			c.endReadLocked(entry.h)
		}

		return
	}

	if c.sp == nil {
		return
	}

	sp := c.sp
	if idx := slices.Index(sp.spanQueue, entry); idx >= 0 {
		sp.spanQueue = slices.Delete(sp.spanQueue, idx, idx+1)
		if len(sp.spanQueue) == 0 {
			sp.spanQueue = nil
		}

		c.pending--
		entry.h.pending--

		if entry.kind == borrowWrite {
			sp.spanWriteQueued--
		}

		c.grantSpansLocked()
		c.changedLocked()
		c.signalDrainedLocked()
	}
}

// waitView runs fn under a read borrow, waiting under ctx when the cell is
// busy or fenced by a pending write span, without spawning a goroutine.
func waitView[T, R any](ctx context.Context, c *cell[T], h *handle, expected mode, fn func(T) (R, error)) (R, error) {
	if fn == nil {
		return zero[R](), &ProjectionError{Operation: OpProject}
	}

	if ctx == nil {
		return zero[R](), traits.ErrNilContext
	}

	if c == nil {
		return zero[R](), &ReleasedError{Operation: OpBorrow}
	}

	var value T

	for {
		if err := ctx.Err(); err != nil {
			return zero[R](), context.Cause(ctx)
		}

		c.mu.Lock()

		admitErr := c.admitReadLocked(h, expected)
		if admitErr == nil {
			value = c.value
			c.mu.Unlock()

			break
		}

		if !errors.Is(admitErr, ErrConflict) {
			c.mu.Unlock()
			return zero[R](), admitErr
		}

		changed := c.waitForChange()
		c.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
			return zero[R](), context.Cause(ctx)
		}
	}

	defer func() {
		c.mu.Lock()
		c.endReadLocked(h)
		c.mu.Unlock()
	}()

	return fn(value)
}

// waitMutate runs fn under an exclusive write borrow, waiting under ctx when
// the cell is busy or fenced by a pending span, without spawning a goroutine.
func waitMutate[T, R any](ctx context.Context, c *cell[T], h *handle, expected mode, fn func(*T) (R, error)) (R, error) {
	return waitMutateAndMark(ctx, c, h, expected, 0, fn)
}

// waitMutateAndMark is waitMutate that atomically ORs mark into the cell's
// readiness mask when fn returns a nil error.
func waitMutateAndMark[T, R any](ctx context.Context, c *cell[T], h *handle, expected mode, mark uint64, fn func(*T) (R, error)) (R, error) {
	if fn == nil {
		return zero[R](), &ProjectionError{Operation: OpUpdate}
	}

	if ctx == nil {
		return zero[R](), traits.ErrNilContext
	}

	if c == nil {
		return zero[R](), &ReleasedError{Operation: OpBorrowMut}
	}

	for {
		if err := ctx.Err(); err != nil {
			return zero[R](), context.Cause(ctx)
		}

		c.mu.Lock()

		admitErr := c.admitWriteLocked(h, expected)
		if admitErr == nil {
			c.mu.Unlock()
			break
		}

		if !errors.Is(admitErr, ErrConflict) {
			c.mu.Unlock()
			return zero[R](), admitErr
		}

		changed := c.waitForChange()
		c.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
			return zero[R](), context.Cause(ctx)
		}
	}

	var markOnExit uint64

	defer func() {
		c.mu.Lock()
		c.endWriteMarkLocked(h, markOnExit)
		c.mu.Unlock()
	}()

	res, err := fn(&c.value)
	if err == nil {
		markOnExit = mark
	}

	return res, err
}

// settlePending drops one submission's count. Called on every path a submitted
// mutation can finish, because a count that only falls on the happy path
// blocks Release and Move for good — and the paths that are easiest to forget
// are exactly the ones a release or a seal causes.
func (c *cell[T]) settlePending() {
	c.mu.Lock()
	c.pending--
	c.mu.Unlock()
}

// changedLocked wakes every goroutine waiting for admission to re-read the
// cell's state. Closing a channel is not a wait, so this adds a signal without
// adding a blocking operation — and builds nothing when nobody is waiting,
// which is the path every non-async caller takes.
func (c *cell[T]) changedLocked() {
	if c.wait == nil {
		return
	}

	close(c.wait)
	c.wait = nil
}

// waitForChange returns the channel to select on until the cell's state next
// moves, or ctx ends. Called with the lock held; the caller releases it before
// selecting, which is what keeps a waiter from blocking a release.
func (c *cell[T]) waitForChange() <-chan struct{} {
	if c.wait == nil {
		c.wait = make(chan struct{})
	}

	return c.wait
}

func (c *cell[T]) acquireRead(h *handle, expected mode) (*lease[T], error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.admitReadLocked(h, expected); err != nil {
		return nil, err
	}

	c.nextID++

	return &lease[T]{cell: c, issuer: h, id: c.nextID, kind: borrowRead}, nil
}

func (c *cell[T]) acquireWrite(h *handle, expected mode) (*lease[T], error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.admitWriteLocked(h, expected); err != nil {
		return nil, err
	}

	c.nextID++

	return &lease[T]{cell: c, issuer: h, id: c.nextID, kind: borrowWrite}, nil
}

func (c *cell[T]) releaseLease(l *lease[T], op Operation) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.releaseLeaseLocked(l, op)
}

// releaseLeaseLocked assumes [c.mu] is held.
// Map needs to release its lease and commit the transfer in one critical section,
// so that no borrow can be acquired in between.
func (c *cell[T]) releaseLeaseLocked(l *lease[T], op Operation) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.released {
		return false, nil
	}

	if l.active != 0 {
		return false, c.conflictLocked(op)
	}

	l.released = true

	switch l.kind {
	case borrowRead:
		c.endReadLocked(l.issuer)

	case borrowWrite:
		c.endWriteLocked(l.issuer)
	}

	return true, nil
}

// drainedChanLocked returns the drain channel, creating it on first use.
func (c *cell[T]) drainedChanLocked() chan struct{} {
	if c.drained == nil {
		c.drained = make(chan struct{})
	}

	return c.drained
}

// signalDrainedLocked closes the drain channel once sealing is in effect and
// no borrow remains. Sealing is irreversible and rejects new borrows, so that
// condition is terminal rather than transient, which is what makes closing a
// channel the right signal for it.
func (c *cell[T]) signalDrainedLocked() {
	if c.drainedClosed || !c.sealed || c.readers != 0 || c.writer {
		return
	}

	c.drainedClosed = true
	close(c.drainedChanLocked())
}

// seal rejects further borrows and reports whether the cell is already drained.
func (c *cell[T]) seal(h *handle) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.checkHandle(h, OpSeal); err != nil {
		return err
	}

	c.sealed = true

	// Any multi-cell span still waiting on this cell can never be admitted;
	// abort it immediately so it rolls back its other reservations instead of
	// sleeping until its context expires.
	if c.sp != nil {
		for i, entry := range c.sp.spanQueue {
			c.sp.spanQueue[i] = nil
			entry.aborted = true
			c.pending--
			entry.h.pending--

			if entry.kind == borrowWrite {
				c.sp.spanWriteQueued--
			}

			entry.span.abort(&SealedError{Operation: OpSpan})
		}

		c.sp.spanQueue = nil
		c.abortReadyWaitersLocked(&SealedError{Operation: OpSpan})
	}

	c.changedLocked()
	c.signalDrainedLocked()

	return nil
}

// runRelease runs an opt-in user Drop (if configured) followed by any internal
// span release hook, joining their errors.
func runRelease[T any](value T, drop traits.Drop[T], onRelease func(commit bool) error) error {
	var dropErr error
	if drop != nil {
		dropErr = drop(value)
	}

	var releaseErr error
	if onRelease != nil {
		releaseErr = onRelease(dropErr == nil)
	}

	return errors.Join(dropErr, releaseErr)
}

func (c *cell[T]) drainedChan() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.drainedChanLocked()
}
