package ownership

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"time"

	"github.com/apsis-io/velocity/nexty"
	"github.com/apsis-io/velocity/traits"
)

// smallSpanCap is the stack-allocated capacity for small spans. Spans up to
// this width avoid heap allocations for entries, owner lists, and value views
// on the uncontended fast path.
const smallSpanCap = 8

// SpanPolicy selects how Phase-2 multi-cell borrow acquisition handles
// contending cells.
type SpanPolicy uint8

const (
	// SpanEager (default) immediately fences every target cell on entry so
	// in-flight borrows drain in parallel and the span starts ASAP with zero
	// starvation.
	SpanEager SpanPolicy = iota

	// SpanBackfill uses work-conserving all-or-nothing acquisition while busy
	// so blocked spans hold no idle cells (eliminating cascading convoys
	// across many overlapping spans). Once bypassed MaxSkips times, a span
	// escalates automatically to SpanEager fencing so it can never starve.
	SpanBackfill
)

type spanConfig struct {
	need       uint64
	mark       uint64
	policy     SpanPolicy
	maxSkips   int
	hasPolicy  bool
	timeout    time.Duration
	hasTimeout bool
}

type spanOptKind uint8

const (
	spanOptInvalid spanOptKind = iota
	spanOptNeed
	spanOptMark
	spanOptBackfill
	spanOptTimeout
)

// SpanOption configures a multi-cell span operation. Construct values with
// WithNeed, WithMark, WithBackfill, or WithTimeout; the zero value is invalid.
type SpanOption struct {
	kind spanOptKind
	bits uint64
	val  int64
}

func buildSpanConfig(opts []SpanOption) (spanConfig, error) {
	var cfg spanConfig

	for i, opt := range opts {
		switch opt.kind {
		case spanOptNeed:
			cfg.need |= opt.bits
		case spanOptMark:
			cfg.mark |= opt.bits
		case spanOptBackfill:
			maxSkips := int(opt.val)
			if maxSkips <= 0 {
				return cfg, &ConfigError{Option: "backfill", Reason: fmt.Errorf("maxSkips must be positive: %d", maxSkips)}
			}

			if cfg.hasPolicy {
				return cfg, &ConfigError{Option: "backfill", Reason: ErrDuplicateOption}
			}

			cfg.policy = SpanBackfill
			cfg.maxSkips = maxSkips
			cfg.hasPolicy = true
		case spanOptTimeout:
			d := time.Duration(opt.val)
			if !cfg.hasTimeout || d < cfg.timeout {
				cfg.timeout = d
				cfg.hasTimeout = true
			}
		default:
			return cfg, &ConfigError{Option: fmt.Sprintf("span option %d", i), Reason: ErrNilOption}
		}
	}

	return cfg, nil
}

// buildSpanTargetConfig validates the per-target options a heterogeneous
// slot constructor accepts: stage bits only. Backfill and timeout are
// scheduling for the whole acquisition and belong to NewSpan or the span
// operation; a mark is a write-commit concept and means nothing on a read
// slot. Both were silently dropped before, which read as accepted and
// ignored.
func buildSpanTargetConfig(opts []SpanOption, wantMark bool) (spanConfig, error) {
	for i, opt := range opts {
		switch opt.kind {
		case spanOptBackfill, spanOptTimeout:
			return spanConfig{}, &ConfigError{
				Option: fmt.Sprintf("span option %d", i),
				Reason: fmt.Errorf("%w: backfill and timeout are span-level options, set them on NewSpan or the operation", ErrInvalidConfig),
			}
		case spanOptMark:
			if !wantMark {
				return spanConfig{}, &ConfigError{
					Option: fmt.Sprintf("span option %d", i),
					Reason: fmt.Errorf("%w: WithMark does nothing on a read slot", ErrInvalidConfig),
				}
			}
		}
	}

	return buildSpanConfig(opts)
}

// WithNeed requires every target cell's monotonic readiness mask to satisfy
// (ready & bits) == bits before Phase-2 borrow acquisition begins. Waiting in
// Phase 1 holds zero borrows and fences nothing. Multiple WithNeed options OR
// together.
func WithNeed(bits uint64) SpanOption {
	return SpanOption{kind: spanOptNeed, bits: bits}
}

// WithMark atomically ORs bits into every write target cell's readiness mask
// as its borrow releases when the span succeeds or commits. Multiple WithMark
// options OR together.
func WithMark(bits uint64) SpanOption {
	return SpanOption{kind: spanOptMark, bits: bits}
}

// WithBackfill enables SpanBackfill scheduling: a blocked span holds zero
// cells while waiting for a busy target to change, allowing non-overlapping
// spans to run in parallel without cascading convoys. After maxSkips wakeups
// without acquiring all cells, the span escalates to SpanEager fencing so it
// cannot starve.
func WithBackfill(maxSkips int) SpanOption {
	return SpanOption{kind: spanOptBackfill, val: int64(maxSkips)}
}

// WithTimeout bounds how long a span waits to acquire its cells (across both
// Phase-1 readiness gates and Phase-2 borrow contention), without allocating a
// timer when every cell is already ready and available.
//
// When waiting, whichever finishes first wins: parent ctx cancellation returns
// context.Cause(ctx); timeout expiry returns context.DeadlineExceeded. If ctx
// already carries a deadline at or before d, no extra timer is created. A
// non-positive duration makes a single non-blocking acquisition attempt
// (returning context.DeadlineExceeded if any cell is not ready or is busy,
// without parking or fencing).
//
// Multiple WithTimeout options keep the tighter duration.
func WithTimeout(d time.Duration) SpanOption {
	return SpanOption{kind: spanOptTimeout, val: int64(d)}
}

// spanDeadline lazily starts at most one time.Timer across Phase-1 and Phase-2
// waits of a single span acquisition. When every cell is already ready and
// uncontended — or when ctx already carries an earlier deadline — no timer is
// allocated.
type spanDeadline struct {
	timer     *time.Timer
	ch        <-chan time.Time
	remaining time.Duration
	has       bool
	immediate bool
	fired     bool
}

func newSpanDeadline(ctx context.Context, cfg spanConfig) spanDeadline {
	if !cfg.hasTimeout {
		return spanDeadline{}
	}

	if cfg.timeout <= 0 {
		return spanDeadline{has: true, immediate: true}
	}

	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= cfg.timeout {
			return spanDeadline{}
		}
	}

	return spanDeadline{has: true, remaining: cfg.timeout}
}

func (d *spanDeadline) arm() <-chan time.Time {
	if !d.has || d.immediate || d.fired {
		return nil
	}

	if d.timer == nil {
		d.timer = time.NewTimer(d.remaining)
		d.ch = d.timer.C
	}

	return d.ch
}

func (d *spanDeadline) expired() bool {
	if !d.has {
		return false
	}

	if d.immediate || d.fired {
		return true
	}

	if d.ch == nil {
		return false
	}

	select {
	case <-d.ch:
		d.fired = true
		return true
	default:
		return false
	}
}

func (d *spanDeadline) stop() {
	if d.timer != nil {
		d.timer.Stop()
	}
}

// spanRegMu serializes only the brief registration phase of multi-cell spans
// (len(targets) > 1). It is never held while waiting for busy cells, never held
// while executing user callbacks, and never touched by single-cell operations.
//
// Because every multi-cell span stamps its reservations across all target cells
// before the next span stamps any, overlapping spans appear in the same FIFO
// order on every shared cell regardless of caller-supplied slice order, making
// multi-cell deadlock impossible.
var spanRegMu nexty.Mutex

type readyGate struct {
	remaining nexty.Int32
	ready     chan struct{}
	aborted   chan struct{}
	abortOnce nexty.Once
	abortErr  error
}

func (g *readyGate) satisfyOne() {
	if g.remaining.Add(-1) == 0 {
		close(g.ready)
	}
}

func (g *readyGate) abort(err error) {
	g.abortOnce.Do(func() {
		g.abortErr = err
		close(g.aborted)
	})
}

type readyWaiter struct {
	gate *readyGate
	need uint64
	done bool
}

type spanWaiter struct {
	remaining nexty.Int32
	ready     chan struct{}
	aborted   chan struct{}
	abortOnce nexty.Once
	abortErr  error
}

func (w *spanWaiter) grantOne() {
	if w.remaining.Add(-1) == 0 {
		close(w.ready)
	}
}

func (w *spanWaiter) abort(err error) {
	w.abortOnce.Do(func() {
		w.abortErr = err
		close(w.aborted)
	})
}

type spanEntry struct {
	span    *spanWaiter
	h       *handle
	kind    borrowKind
	active  bool
	granted bool
	aborted bool
	// pendingHeld marks an entry that carries the cell's pending count from
	// holdSpanPending and has not yet reserved a slot; reserveSpan skips its
	// own increment for it, and releaseSpan drops the hold when no reservation
	// ever happened.
	pendingHeld bool
}

// ---------------------------------------------------------------------------
// Homogeneous []*Owner[T] zero-allocation fast path
// ---------------------------------------------------------------------------

func validateOwners[T any](owners []*Owner[T]) error {
	if len(owners) <= smallSpanCap {
		for i, o := range owners {
			if o == nil || o.c == nil {
				return &ReleasedError{Operation: OpSpan}
			}

			c := o.c
			for j := range i {
				if owners[j].c == c {
					return &SpanError{Operation: OpSpan, Cause: ErrDuplicateCell}
				}
			}
		}

		return nil
	}

	seen := make(map[*cell[T]]struct{}, len(owners))
	for _, o := range owners {
		if o == nil || o.c == nil {
			return &ReleasedError{Operation: OpSpan}
		}

		if _, dup := seen[o.c]; dup {
			return &SpanError{Operation: OpSpan, Cause: ErrDuplicateCell}
		}

		seen[o.c] = struct{}{}
	}

	return nil
}

func registerOwnersReadyGate[T any](
	ctx context.Context,
	owners []*Owner[T],
	need uint64,
	onDemand func(index int, need uint64),
) (*readyGate, []*readyWaiter, error) {
	if ctx == nil {
		return nil, nil, traits.ErrNilContext
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, context.Cause(ctx)
	}

	if err := validateOwners(owners); err != nil {
		return nil, nil, err
	}

	if len(owners) == 0 || need == 0 {
		return nil, nil, nil
	}

	var (
		gate     *readyGate
		waiters  []*readyWaiter
		demanded []int
	)

	ensureGate := func() *readyGate {
		if gate == nil {
			gate = &readyGate{
				ready:   make(chan struct{}),
				aborted: make(chan struct{}),
			}
			gate.remaining.Store(1)

			waiters = make([]*readyWaiter, len(owners))
		}

		return gate
	}

	for i, o := range owners {
		rw, needDemand, err := o.c.registerReady(&o.h, modeUnique, need, ensureGate)
		if err != nil {
			unregisterOwnerReadyWaiters(owners[:i], waiters)
			return nil, nil, err
		}

		if rw != nil {
			waiters[i] = rw
		}

		if needDemand && onDemand != nil {
			demanded = append(demanded, i)
		}
	}

	if gate != nil {
		gate.satisfyOne()
	}

	for _, i := range demanded {
		onDemand(i, need)
	}

	return gate, waiters, nil
}

func awaitOwnersReadyGate[T any](ctx context.Context, gate *readyGate, owners []*Owner[T], waiters []*readyWaiter, dl *spanDeadline) error {
	if gate == nil {
		return nil
	}

	select {
	case <-gate.ready:
		return nil
	default:
	}

	if dl.expired() {
		unregisterOwnerReadyWaiters(owners, waiters)
		return context.DeadlineExceeded
	}

	timerCh := dl.arm()

	select {
	case <-gate.ready:
		return nil
	case <-gate.aborted:
		unregisterOwnerReadyWaiters(owners, waiters)
		return gate.abortErr
	case <-ctx.Done():
		unregisterOwnerReadyWaiters(owners, waiters)
		return context.Cause(ctx)
	case <-timerCh:
		dl.fired = true

		unregisterOwnerReadyWaiters(owners, waiters)

		return context.DeadlineExceeded
	}
}

func unregisterOwnerReadyWaiters[T any](owners []*Owner[T], waiters []*readyWaiter) {
	if len(waiters) == 0 {
		return
	}

	for i, o := range owners {
		if i < len(waiters) && waiters[i] != nil {
			o.c.unregisterReady(waiters[i])
		}
	}
}

func registerOwnersSpan[T any](owners []*Owner[T], kind borrowKind, entries []spanEntry) (*spanWaiter, error) {
	if len(owners) == 0 {
		return nil, nil
	}

	var w *spanWaiter

	ensureWaiter := func() *spanWaiter {
		if w == nil {
			w = &spanWaiter{
				ready:   make(chan struct{}),
				aborted: make(chan struct{}),
			}
			w.remaining.Store(1)
		}

		return w
	}

	multi := len(owners) > 1
	if multi {
		spanRegMu.Lock()
	}

	for i, o := range owners {
		if err := o.c.reserveSpan(&o.h, modeUnique, &entries[i], kind, ensureWaiter); err != nil {
			if multi {
				spanRegMu.Unlock()
			}

			releaseOwnerEntries(owners[:i], entries[:i], 0)

			return nil, err
		}
	}

	if multi {
		spanRegMu.Unlock()
	}

	if w != nil {
		w.grantOne()
	}

	return w, nil
}

func tryAcquireOwnersAll[T any](owners []*Owner[T], kind borrowKind, entries []spanEntry) (<-chan struct{}, error) {
	if len(owners) == 0 {
		return nil, nil
	}

	multi := len(owners) > 1
	if multi {
		spanRegMu.Lock()
	}

	for i, o := range owners {
		changed, err := o.c.tryReserveSpan(&o.h, modeUnique, &entries[i], kind)
		if err != nil {
			if multi {
				spanRegMu.Unlock()
			}

			releaseOwnerEntries(owners[:i], entries[:i], 0)

			return changed, err
		}
	}

	if multi {
		spanRegMu.Unlock()
	}

	return nil, nil
}

func awaitOwnersSpan[T any](ctx context.Context, w *spanWaiter, owners []*Owner[T], entries []spanEntry, dl *spanDeadline) error {
	if w == nil {
		return nil
	}

	select {
	case <-w.ready:
		return nil
	default:
	}

	if dl.expired() {
		releaseOwnerEntries(owners, entries, 0)
		return context.DeadlineExceeded
	}

	timerCh := dl.arm()

	select {
	case <-w.ready:
		return nil
	case <-w.aborted:
		releaseOwnerEntries(owners, entries, 0)
		return w.abortErr
	case <-ctx.Done():
		releaseOwnerEntries(owners, entries, 0)
		return context.Cause(ctx)
	case <-timerCh:
		dl.fired = true

		releaseOwnerEntries(owners, entries, 0)

		return context.DeadlineExceeded
	}
}

func acquireOwnersPhase2[T any](ctx context.Context, owners []*Owner[T], kind borrowKind, cfg spanConfig, entries []spanEntry, dl *spanDeadline) error {
	if len(owners) == 0 {
		return nil
	}

	if dl.immediate {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}

		_, err := tryAcquireOwnersAll(owners, kind, entries)
		if err == nil {
			return nil
		}

		if errors.Is(err, ErrConflict) {
			return context.DeadlineExceeded
		}

		return err
	}

	if cfg.policy == SpanBackfill {
		for skips := 0; skips < cfg.maxSkips; skips++ {
			if err := ctx.Err(); err != nil {
				return context.Cause(ctx)
			}

			if dl.expired() {
				return context.DeadlineExceeded
			}

			changed, err := tryAcquireOwnersAll(owners, kind, entries)
			if err == nil {
				return nil
			}

			if !errors.Is(err, ErrConflict) {
				return err
			}

			timerCh := dl.arm()

			select {
			case <-changed:
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-timerCh:
				dl.fired = true
				return context.DeadlineExceeded
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}

	if dl.expired() {
		return context.DeadlineExceeded
	}

	w, err := registerOwnersSpan(owners, kind, entries)
	if err != nil {
		return err
	}

	return awaitOwnersSpan(ctx, w, owners, entries, dl)
}

// holdOwnersPending is holdTargetsPending for the []*Owner[T] operations,
// which reach their cells directly rather than through the spanTarget
// interface.
func holdOwnersPending[T any](owners []*Owner[T], entries []spanEntry) error {
	for i, o := range owners {
		if err := o.c.holdSpanPending(&o.h, modeUnique, &entries[i]); err != nil {
			releaseOwnerEntries(owners, entries, 0)

			return err
		}
	}

	return nil
}

func releaseOwnerEntries[T any](owners []*Owner[T], entries []spanEntry, mark uint64) {
	for i := range entries {
		owners[i].c.releaseSpan(&entries[i], mark)
	}
}

// ---------------------------------------------------------------------------
// Generic async Future executor (DRY across SpanMutAsync, SpanViewAsync, RunAsync)
// ---------------------------------------------------------------------------

func runAsyncFuture[R any](f *traits.Future[R], run func() (R, error)) {
	go func() {
		var (
			r        R
			err      error
			panicked any
			returned bool
		)

		func() {
			defer func() {
				if v := recover(); v != nil {
					panicked = v
				}

				switch {
				case panicked != nil:
					f.Complete(zero[R](), &traits.Panic{Value: panicked, Stack: debug.Stack()})

				case !returned:
					f.Complete(zero[R](), traits.ErrCallbackExit)

				default:
					f.Complete(r, err)
				}
			}()

			r, err = run()
			returned = true
		}()
	}()
}

// ---------------------------------------------------------------------------
// Homogeneous public API
// ---------------------------------------------------------------------------

// SpanMut acquires exclusive mutable access to all owners simultaneously and
// runs fn with pointers to their values in the caller's slice order.
//
// Pass WithNeed to wait in Phase 1 (without holding or fencing borrows) until
// every owner satisfies a readiness bitmask, WithMark to atomically OR output
// bits on clean return, and WithBackfill to use work-conserving all-or-nothing
// scheduling with bounded-skip escalation to SpanEager fencing.
func SpanMut[T, R any](ctx context.Context, owners []*Owner[T], fn func([]*T) (R, error), opts ...SpanOption) (R, error) {
	return spanMut(ctx, owners, nil, fn, opts...)
}

func spanMut[T, R any](
	ctx context.Context,
	owners []*Owner[T],
	onDemand func(index int, need uint64),
	fn func([]*T) (R, error),
	opts ...SpanOption,
) (R, error) {
	if fn == nil {
		return zero[R](), &ProjectionError{Operation: OpUpdate}
	}

	var (
		cfg spanConfig
		err error
	)

	if len(opts) > 0 {
		cfg, err = buildSpanConfig(opts)
		if err != nil {
			return zero[R](), err
		}
	}

	dl := newSpanDeadline(ctx, cfg)
	defer dl.stop()

	gate, waiters, err := registerOwnersReadyGate(ctx, owners, cfg.need, onDemand)
	if err != nil {
		return zero[R](), err
	}

	if err := awaitOwnersReadyGate(ctx, gate, owners, waiters, &dl); err != nil {
		return zero[R](), err
	}

	var (
		entryBuf [smallSpanCap]spanEntry
		entries  []spanEntry
	)

	if len(owners) <= smallSpanCap {
		entries = entryBuf[:len(owners)]
	} else {
		entries = make([]spanEntry, len(owners))
	}

	if err := acquireOwnersPhase2(ctx, owners, borrowWrite, cfg, entries, &dl); err != nil {
		return zero[R](), err
	}

	var markOnExit uint64

	defer func() {
		releaseOwnerEntries(owners, entries, markOnExit)
	}()

	var (
		ptrBuf [smallSpanCap]*T
		ptrs   []*T
	)

	if len(owners) <= smallSpanCap {
		ptrs = ptrBuf[:len(owners)]
	} else {
		ptrs = make([]*T, len(owners))
	}

	for i, o := range owners {
		ptrs[i] = &o.c.value
	}

	res, err := fn(ptrs)
	if err == nil {
		markOnExit = cfg.mark
	}

	return res, err
}

// WithSpanWrite is SpanMut for callbacks that report only an error.
func WithSpanWrite[T any](ctx context.Context, owners []*Owner[T], fn func([]*T) error, opts ...SpanOption) error {
	if fn == nil {
		return &ProjectionError{Operation: OpUpdate}
	}

	_, err := spanMut(ctx, owners, nil, func(ptrs []*T) (struct{}, error) {
		return struct{}{}, fn(ptrs)
	}, opts...)

	return err
}

// SpanMutAsync schedules SpanMut on its own goroutine and returns a Future for
// the outcome. Readiness gates — and, under SpanEager when already ready,
// borrow fences — are registered synchronously before the Future is returned.
func SpanMutAsync[T, R any](ctx context.Context, owners []*Owner[T], fn func([]*T) (R, error), opts ...SpanOption) *traits.Future[R] {
	return spanMutAsync(ctx, owners, nil, fn, opts...)
}

func spanMutAsync[T, R any](
	ctx context.Context,
	owners []*Owner[T],
	onDemand func(index int, need uint64),
	fn func([]*T) (R, error),
	opts ...SpanOption,
) *traits.Future[R] {
	f := traits.NewFuture[R]()

	if fn == nil {
		f.Complete(zero[R](), &ProjectionError{Operation: OpUpdate})
		return f
	}

	var (
		cfg spanConfig
		err error
	)

	if len(opts) > 0 {
		cfg, err = buildSpanConfig(opts)
		if err != nil {
			f.Complete(zero[R](), err)
			return f
		}
	}

	dl := newSpanDeadline(ctx, cfg)

	cloned := slices.Clone(owners)

	gate, waiters, err := registerOwnersReadyGate(ctx, cloned, cfg.need, onDemand)
	if err != nil {
		f.Complete(zero[R](), err)
		return f
	}

	if dl.immediate && gate != nil {
		if err := awaitOwnersReadyGate(ctx, gate, cloned, waiters, &dl); err != nil {
			f.Complete(zero[R](), err)
			return f
		}

		gate = nil
	}

	entries := make([]spanEntry, len(cloned))

	var (
		w          *spanWaiter
		preFenced  bool
		preGranted bool
	)

	if gate == nil && len(cloned) > 0 {
		switch {
		case dl.immediate:
			_, tryErr := tryAcquireOwnersAll(cloned, borrowWrite, entries)
			if tryErr == nil {
				preGranted = true
			} else if errors.Is(tryErr, ErrConflict) {
				f.Complete(zero[R](), context.DeadlineExceeded)
				return f
			} else {
				f.Complete(zero[R](), tryErr)
				return f
			}
		case cfg.policy == SpanEager:
			w, err = registerOwnersSpan(cloned, borrowWrite, entries)
			if err != nil {
				f.Complete(zero[R](), err)
				return f
			}

			preFenced = true
		default:
			_, tryErr := tryAcquireOwnersAll(cloned, borrowWrite, entries)
			if tryErr == nil {
				preGranted = true
			} else if !errors.Is(tryErr, ErrConflict) {
				f.Complete(zero[R](), tryErr)
				return f
			}
		}
	}

	// A Future that leaves this function before any borrow exists — a
	// readiness gate still open, or a backfill try that conflicted — hangs the
	// pending guard on every cell now, so Release and Move conflict while the
	// work is owed instead of ending a cell under the Future (Invariant 5).
	// Every other path already holds borrows or a waiter when it returns.
	if !preGranted && !preFenced && len(cloned) > 0 {
		if err := holdOwnersPending(cloned, entries); err != nil {
			f.Complete(zero[R](), err)

			return f
		}
	}

	runAsyncFuture(f, func() (R, error) {
		defer dl.stop()

		// Registered before anything that can hold or reserve: every failure
		// below — the gate, a partial Phase-2 registration, cancellation —
		// unwinds through it, and releaseSpan is flag-idempotent against the
		// internal rollbacks the await helpers already run.
		var markOnExit uint64

		defer func() {
			releaseOwnerEntries(cloned, entries, markOnExit)
		}()

		if gate != nil {
			if err := awaitOwnersReadyGate(ctx, gate, cloned, waiters, &dl); err != nil {
				return zero[R](), err
			}
		}

		switch {
		case preGranted:
		case preFenced:
			if err := awaitOwnersSpan(ctx, w, cloned, entries, &dl); err != nil {
				return zero[R](), err
			}
		default:
			if err := acquireOwnersPhase2(ctx, cloned, borrowWrite, cfg, entries, &dl); err != nil {
				return zero[R](), err
			}
		}

		ptrs := make([]*T, len(cloned))
		for i, o := range cloned {
			ptrs[i] = &o.c.value
		}

		res, err := fn(ptrs)
		if err == nil {
			markOnExit = cfg.mark
		}

		return res, err
	})

	return f
}

// SpanView acquires shared read borrows on all owners simultaneously and runs
// fn with shallow copies of their values in the caller's slice order.
func SpanView[T, R any](ctx context.Context, owners []*Owner[T], fn func([]T) (R, error), opts ...SpanOption) (R, error) {
	return spanView(ctx, owners, nil, fn, opts...)
}

func spanView[T, R any](
	ctx context.Context,
	owners []*Owner[T],
	onDemand func(index int, need uint64),
	fn func([]T) (R, error),
	opts ...SpanOption,
) (R, error) {
	if fn == nil {
		return zero[R](), &ProjectionError{Operation: OpProject}
	}

	var (
		cfg spanConfig
		err error
	)

	if len(opts) > 0 {
		cfg, err = buildSpanConfig(opts)
		if err != nil {
			return zero[R](), err
		}
	}

	dl := newSpanDeadline(ctx, cfg)
	defer dl.stop()

	gate, waiters, err := registerOwnersReadyGate(ctx, owners, cfg.need, onDemand)
	if err != nil {
		return zero[R](), err
	}

	if err := awaitOwnersReadyGate(ctx, gate, owners, waiters, &dl); err != nil {
		return zero[R](), err
	}

	var (
		entryBuf [smallSpanCap]spanEntry
		entries  []spanEntry
	)

	if len(owners) <= smallSpanCap {
		entries = entryBuf[:len(owners)]
	} else {
		entries = make([]spanEntry, len(owners))
	}

	if err := acquireOwnersPhase2(ctx, owners, borrowRead, cfg, entries, &dl); err != nil {
		return zero[R](), err
	}

	defer releaseOwnerEntries(owners, entries, 0)

	var (
		valBuf [smallSpanCap]T
		vals   []T
	)

	if len(owners) <= smallSpanCap {
		vals = valBuf[:len(owners)]
	} else {
		vals = make([]T, len(owners))
	}

	for i, o := range owners {
		vals[i] = o.c.value
	}

	return fn(vals)
}

// WithSpanRead is SpanView for callbacks that report only an error.
func WithSpanRead[T any](ctx context.Context, owners []*Owner[T], fn func([]T) error, opts ...SpanOption) error {
	if fn == nil {
		return &ProjectionError{Operation: OpProject}
	}

	_, err := spanView(ctx, owners, nil, func(vals []T) (struct{}, error) {
		return struct{}{}, fn(vals)
	}, opts...)

	return err
}

// SpanViewAsync schedules SpanView on its own goroutine and returns a Future
// for the outcome.
func SpanViewAsync[T, R any](ctx context.Context, owners []*Owner[T], fn func([]T) (R, error), opts ...SpanOption) *traits.Future[R] {
	return spanViewAsync(ctx, owners, nil, fn, opts...)
}

func spanViewAsync[T, R any](
	ctx context.Context,
	owners []*Owner[T],
	onDemand func(index int, need uint64),
	fn func([]T) (R, error),
	opts ...SpanOption,
) *traits.Future[R] {
	f := traits.NewFuture[R]()

	if fn == nil {
		f.Complete(zero[R](), &ProjectionError{Operation: OpProject})
		return f
	}

	var (
		cfg spanConfig
		err error
	)

	if len(opts) > 0 {
		cfg, err = buildSpanConfig(opts)
		if err != nil {
			f.Complete(zero[R](), err)
			return f
		}
	}

	dl := newSpanDeadline(ctx, cfg)

	cloned := slices.Clone(owners)

	gate, waiters, err := registerOwnersReadyGate(ctx, cloned, cfg.need, onDemand)
	if err != nil {
		f.Complete(zero[R](), err)
		return f
	}

	if dl.immediate && gate != nil {
		if err := awaitOwnersReadyGate(ctx, gate, cloned, waiters, &dl); err != nil {
			f.Complete(zero[R](), err)
			return f
		}

		gate = nil
	}

	entries := make([]spanEntry, len(cloned))

	var (
		w          *spanWaiter
		preFenced  bool
		preGranted bool
	)

	if gate == nil && len(cloned) > 0 {
		switch {
		case dl.immediate:
			_, tryErr := tryAcquireOwnersAll(cloned, borrowRead, entries)
			if tryErr == nil {
				preGranted = true
			} else if errors.Is(tryErr, ErrConflict) {
				f.Complete(zero[R](), context.DeadlineExceeded)
				return f
			} else {
				f.Complete(zero[R](), tryErr)
				return f
			}
		case cfg.policy == SpanEager:
			w, err = registerOwnersSpan(cloned, borrowRead, entries)
			if err != nil {
				f.Complete(zero[R](), err)
				return f
			}

			preFenced = true
		default:
			_, tryErr := tryAcquireOwnersAll(cloned, borrowRead, entries)
			if tryErr == nil {
				preGranted = true
			} else if !errors.Is(tryErr, ErrConflict) {
				f.Complete(zero[R](), tryErr)
				return f
			}
		}
	}

	// The pending guard, as in spanMutAsync: a Future returned with no
	// borrow yet protects its cells through Pending.
	if !preGranted && !preFenced && len(cloned) > 0 {
		if err := holdOwnersPending(cloned, entries); err != nil {
			f.Complete(zero[R](), err)

			return f
		}
	}

	runAsyncFuture(f, func() (R, error) {
		defer dl.stop()

		// The unwind defer, as in spanMutAsync: registered before anything
		// that can hold or reserve.
		var markOnExit uint64

		defer func() {
			releaseOwnerEntries(cloned, entries, markOnExit)
		}()

		if gate != nil {
			if err := awaitOwnersReadyGate(ctx, gate, cloned, waiters, &dl); err != nil {
				return zero[R](), err
			}
		}

		switch {
		case preGranted:
		case preFenced:
			if err := awaitOwnersSpan(ctx, w, cloned, entries, &dl); err != nil {
				return zero[R](), err
			}
		default:
			if err := acquireOwnersPhase2(ctx, cloned, borrowRead, cfg, entries, &dl); err != nil {
				return zero[R](), err
			}
		}

		defer releaseOwnerEntries(cloned, entries, 0)

		vals := make([]T, len(cloned))
		for i, o := range cloned {
			vals[i] = o.c.value
		}

		return fn(vals)
	})

	return f
}

// OwnSpanMut acquires exclusive mutable ownership of all owners ASAP and
// promotes the span itself into a first-class *Owner[[]*T].
//
// Drop is opt-in: no Drop or drop net is installed by default. Releasing the
// returned Owner releases every underlying cell borrow (and commits any
// WithMark bits). Use Owner.Map with WithDrop or OwnSpan when a user Drop is
// needed.
//
//velocity:acquires
func OwnSpanMut[T any](ctx context.Context, owners []*Owner[T], opts ...SpanOption) (*Owner[[]*T], error) {
	return ownSpanMut(ctx, owners, nil, opts...)
}

func ownSpanMut[T any](
	ctx context.Context,
	owners []*Owner[T],
	onDemand func(index int, need uint64),
	opts ...SpanOption,
) (*Owner[[]*T], error) {
	var (
		cfg spanConfig
		err error
	)

	if len(opts) > 0 {
		cfg, err = buildSpanConfig(opts)
		if err != nil {
			return nil, err
		}
	}

	dl := newSpanDeadline(ctx, cfg)
	defer dl.stop()

	cloned := slices.Clone(owners)

	gate, waiters, err := registerOwnersReadyGate(ctx, cloned, cfg.need, onDemand)
	if err != nil {
		return nil, err
	}

	if err := awaitOwnersReadyGate(ctx, gate, cloned, waiters, &dl); err != nil {
		return nil, err
	}

	entries := make([]spanEntry, len(cloned))
	if err := acquireOwnersPhase2(ctx, cloned, borrowWrite, cfg, entries, &dl); err != nil {
		return nil, err
	}

	ptrs := make([]*T, len(cloned))
	for i, o := range cloned {
		ptrs[i] = &o.c.value
	}

	mark := cfg.mark
	c := newCell(ptrs, modeUnique, 0, nil, nil)
	c.sp = &spanState{
		onRelease: func(commit bool) error {
			var m uint64
			if commit {
				m = mark
			}

			releaseOwnerEntries(cloned, entries, m)

			return nil
		},
	}

	return &Owner[[]*T]{c: c}, nil
}

// OwnSpanView acquires shared read ownership of all owners ASAP and promotes
// the span itself into a first-class *Owner[[]T]. Drop is opt-in.
//
//velocity:acquires
func OwnSpanView[T any](ctx context.Context, owners []*Owner[T], opts ...SpanOption) (*Owner[[]T], error) {
	return ownSpanView(ctx, owners, nil, opts...)
}

func ownSpanView[T any](
	ctx context.Context,
	owners []*Owner[T],
	onDemand func(index int, need uint64),
	opts ...SpanOption,
) (*Owner[[]T], error) {
	var (
		cfg spanConfig
		err error
	)

	if len(opts) > 0 {
		cfg, err = buildSpanConfig(opts)
		if err != nil {
			return nil, err
		}
	}

	dl := newSpanDeadline(ctx, cfg)
	defer dl.stop()

	cloned := slices.Clone(owners)

	gate, waiters, err := registerOwnersReadyGate(ctx, cloned, cfg.need, onDemand)
	if err != nil {
		return nil, err
	}

	if err := awaitOwnersReadyGate(ctx, gate, cloned, waiters, &dl); err != nil {
		return nil, err
	}

	entries := make([]spanEntry, len(cloned))
	if err := acquireOwnersPhase2(ctx, cloned, borrowRead, cfg, entries, &dl); err != nil {
		return nil, err
	}

	vals := make([]T, len(cloned))
	for i, o := range cloned {
		vals[i] = o.c.value
	}

	c := newCell(vals, modeUnique, 0, nil, nil)
	c.sp = &spanState{
		onRelease: func(bool) error {
			releaseOwnerEntries(cloned, entries, 0)
			return nil
		},
	}

	return &Owner[[]T]{c: c}, nil
}

// ---------------------------------------------------------------------------
// Heterogeneous Span (mixed types and Owner / Shared / Frozen handles)
// ---------------------------------------------------------------------------

type spanTarget interface {
	cellKey() any
	needBits() uint64
	registerReady(ensureGate func() *readyGate) (*readyWaiter, bool, error)
	unregisterReady(w *readyWaiter)
	reserve(slot *spanEntry, ensureWaiter func() *spanWaiter) error
	tryReserve(slot *spanEntry) (<-chan struct{}, error)
	release(entry *spanEntry, commit bool)
	hold(slot *spanEntry) error
}

type cellSpanTarget[T any] struct {
	c        *cell[T]
	h        *handle
	expected mode
	kind     borrowKind
	need     uint64
	mark     uint64
}

func (t cellSpanTarget[T]) cellKey() any {
	if t.c == nil {
		return nil
	}

	return t.c
}

func (t cellSpanTarget[T]) needBits() uint64 { return t.need }

func (t cellSpanTarget[T]) registerReady(ensureGate func() *readyGate) (*readyWaiter, bool, error) {
	if t.c == nil {
		return nil, false, &ReleasedError{Operation: OpSpan}
	}

	if t.need == 0 {
		return nil, false, nil
	}

	return t.c.registerReady(t.h, t.expected, t.need, ensureGate)
}

func (t cellSpanTarget[T]) unregisterReady(w *readyWaiter) {
	if t.c == nil || w == nil {
		return
	}

	t.c.unregisterReady(w)
}

func (t cellSpanTarget[T]) reserve(slot *spanEntry, ensureWaiter func() *spanWaiter) error {
	if t.c == nil {
		return &ReleasedError{Operation: OpSpan}
	}

	return t.c.reserveSpan(t.h, t.expected, slot, t.kind, ensureWaiter)
}

func (t cellSpanTarget[T]) tryReserve(slot *spanEntry) (<-chan struct{}, error) {
	if t.c == nil {
		return nil, &ReleasedError{Operation: OpSpan}
	}

	return t.c.tryReserveSpan(t.h, t.expected, slot, t.kind)
}

func (t cellSpanTarget[T]) release(entry *spanEntry, commit bool) {
	if t.c == nil || entry == nil {
		return
	}

	var mark uint64
	if commit {
		mark = t.mark
	}

	t.c.releaseSpan(entry, mark)
}

func (t cellSpanTarget[T]) hold(slot *spanEntry) error {
	if t.c == nil {
		return &ReleasedError{Operation: OpSpan}
	}

	return t.c.holdSpanPending(t.h, t.expected, slot)
}

// holdTargetsPending hangs the pending guard on every target whose entry does
// not yet hold one, rolling back on the first refusal. It is what an async
// span operation calls before returning a Future from a path where no borrow
// exists yet: with Pending counted, Release, Move, and friends conflict
// instead of ending a cell the Future still owes borrows on.
func holdTargetsPending(targets []spanTarget, entries []spanEntry) error {
	for i := range targets {
		if err := targets[i].hold(&entries[i]); err != nil {
			releaseSpanEntries(targets, entries, false)

			return err
		}
	}

	return nil
}

func validateSpanTargets(targets []spanTarget) error {
	if len(targets) <= smallSpanCap {
		for i, t := range targets {
			if t == nil || t.cellKey() == nil {
				return &ReleasedError{Operation: OpSpan}
			}

			key := t.cellKey()
			for j := range i {
				if targets[j].cellKey() == key {
					return &SpanError{Operation: OpSpan, Cause: ErrDuplicateCell}
				}
			}
		}

		return nil
	}

	seen := make(map[any]struct{}, len(targets))
	for _, t := range targets {
		if t == nil || t.cellKey() == nil {
			return &ReleasedError{Operation: OpSpan}
		}

		key := t.cellKey()
		if _, dup := seen[key]; dup {
			return &SpanError{Operation: OpSpan, Cause: ErrDuplicateCell}
		}

		seen[key] = struct{}{}
	}

	return nil
}

func anyNeedBits(targets []spanTarget) bool {
	for _, t := range targets {
		if t != nil && t.needBits() != 0 {
			return true
		}
	}

	return false
}

func registerReadyGate(ctx context.Context, targets []spanTarget) (*readyGate, []*readyWaiter, error) {
	if ctx == nil {
		return nil, nil, traits.ErrNilContext
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, context.Cause(ctx)
	}

	if err := validateSpanTargets(targets); err != nil {
		return nil, nil, err
	}

	if len(targets) == 0 || !anyNeedBits(targets) {
		return nil, nil, nil
	}

	var (
		gate    *readyGate
		waiters []*readyWaiter
	)

	ensureGate := func() *readyGate {
		if gate == nil {
			gate = &readyGate{
				ready:   make(chan struct{}),
				aborted: make(chan struct{}),
			}
			gate.remaining.Store(1)

			waiters = make([]*readyWaiter, len(targets))
		}

		return gate
	}

	for i, t := range targets {
		if t.needBits() == 0 {
			continue
		}

		rw, _, err := t.registerReady(ensureGate)
		if err != nil {
			unregisterReadyWaiters(targets[:i], waiters)
			return nil, nil, err
		}

		if rw != nil {
			waiters[i] = rw
		}
	}

	if gate != nil {
		gate.satisfyOne()
	}

	return gate, waiters, nil
}

func awaitReadyGate(ctx context.Context, gate *readyGate, targets []spanTarget, waiters []*readyWaiter, dl *spanDeadline) error {
	if gate == nil {
		return nil
	}

	select {
	case <-gate.ready:
		return nil
	default:
	}

	if dl.expired() {
		unregisterReadyWaiters(targets, waiters)
		return context.DeadlineExceeded
	}

	timerCh := dl.arm()

	select {
	case <-gate.ready:
		return nil
	case <-gate.aborted:
		unregisterReadyWaiters(targets, waiters)
		return gate.abortErr
	case <-ctx.Done():
		unregisterReadyWaiters(targets, waiters)
		return context.Cause(ctx)
	case <-timerCh:
		dl.fired = true

		unregisterReadyWaiters(targets, waiters)

		return context.DeadlineExceeded
	}
}

func unregisterReadyWaiters(targets []spanTarget, waiters []*readyWaiter) {
	if len(waiters) == 0 {
		return
	}

	for i := range targets {
		if i < len(waiters) && waiters[i] != nil {
			targets[i].unregisterReady(waiters[i])
		}
	}
}

func registerTargetsSpan(targets []spanTarget, entries []spanEntry) (*spanWaiter, error) {
	if len(targets) == 0 {
		return nil, nil
	}

	var w *spanWaiter

	ensureWaiter := func() *spanWaiter {
		if w == nil {
			w = &spanWaiter{
				ready:   make(chan struct{}),
				aborted: make(chan struct{}),
			}
			w.remaining.Store(1)
		}

		return w
	}

	multi := len(targets) > 1
	if multi {
		spanRegMu.Lock()
	}

	for i, t := range targets {
		if err := t.reserve(&entries[i], ensureWaiter); err != nil {
			if multi {
				spanRegMu.Unlock()
			}

			releaseSpanEntries(targets[:i], entries[:i], false)

			return nil, err
		}
	}

	if multi {
		spanRegMu.Unlock()
	}

	if w != nil {
		w.grantOne()
	}

	return w, nil
}

func tryAcquireTargetsAll(targets []spanTarget, entries []spanEntry) (<-chan struct{}, error) {
	if len(targets) == 0 {
		return nil, nil
	}

	multi := len(targets) > 1
	if multi {
		spanRegMu.Lock()
	}

	for i, t := range targets {
		changed, err := t.tryReserve(&entries[i])
		if err != nil {
			if multi {
				spanRegMu.Unlock()
			}

			releaseSpanEntries(targets[:i], entries[:i], false)

			return changed, err
		}
	}

	if multi {
		spanRegMu.Unlock()
	}

	return nil, nil
}

func awaitTargetsSpan(ctx context.Context, w *spanWaiter, targets []spanTarget, entries []spanEntry, dl *spanDeadline) error {
	if w == nil {
		return nil
	}

	select {
	case <-w.ready:
		return nil
	default:
	}

	if dl.expired() {
		releaseSpanEntries(targets, entries, false)
		return context.DeadlineExceeded
	}

	timerCh := dl.arm()

	select {
	case <-w.ready:
		return nil
	case <-w.aborted:
		releaseSpanEntries(targets, entries, false)
		return w.abortErr
	case <-ctx.Done():
		releaseSpanEntries(targets, entries, false)
		return context.Cause(ctx)
	case <-timerCh:
		dl.fired = true

		releaseSpanEntries(targets, entries, false)

		return context.DeadlineExceeded
	}
}

func acquireTargetsPhase2(ctx context.Context, targets []spanTarget, cfg spanConfig, entries []spanEntry, dl *spanDeadline) error {
	if len(targets) == 0 {
		return nil
	}

	if dl.immediate {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}

		_, err := tryAcquireTargetsAll(targets, entries)
		if err == nil {
			return nil
		}

		if errors.Is(err, ErrConflict) {
			return context.DeadlineExceeded
		}

		return err
	}

	if cfg.policy == SpanBackfill {
		for skips := 0; skips < cfg.maxSkips; skips++ {
			if err := ctx.Err(); err != nil {
				return context.Cause(ctx)
			}

			if dl.expired() {
				return context.DeadlineExceeded
			}

			changed, err := tryAcquireTargetsAll(targets, entries)
			if err == nil {
				return nil
			}

			if !errors.Is(err, ErrConflict) {
				return err
			}

			timerCh := dl.arm()

			select {
			case <-changed:
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-timerCh:
				dl.fired = true
				return context.DeadlineExceeded
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}

	if dl.expired() {
		return context.DeadlineExceeded
	}

	w, err := registerTargetsSpan(targets, entries)
	if err != nil {
		return err
	}

	return awaitTargetsSpan(ctx, w, targets, entries, dl)
}

func releaseSpanEntries(targets []spanTarget, entries []spanEntry, commit bool) {
	for i := range entries {
		targets[i].release(&entries[i], commit)
	}
}

// Span coordinates simultaneous ownership across heterogeneous cells of
// arbitrary types (Owner, Shared, Frozen) with mixed read, write, readiness,
// and scheduling options.
//
// Add cells with SpanWriteOwner, SpanReadOwner, SpanWriteShared,
// SpanReadShared, or SpanReadFrozen, then execute with Run, RunAsync, Acquire,
// or OwnSpan.
type Span struct {
	_ noCopy

	mu       nexty.Mutex
	busy     bool
	held     bool
	inFlight int
	cfg      spanConfig
	cfgErr   error
	targets  []spanTarget

	// draining and drain implement the in-flight wait: a finishing path that
	// must release the entries creates the channel under mu, and the Update or
	// Project whose decrement reaches zero closes it. A drain can therefore
	// never miss a wake — both sides hold mu across their half.
	drain    chan struct{}
	draining bool
}

// NewSpan constructs an empty heterogeneous multi-cell Span. Span-level
// options (WithNeed, WithMark, WithBackfill, WithTimeout) apply as defaults to
// all enrolled targets.
func NewSpan(opts ...SpanOption) *Span {
	cfg, err := buildSpanConfig(opts)
	return &Span{cfg: cfg, cfgErr: err}
}

// SpanWrite grants exclusive mutable access to one cell enrolled in a Span
// while that Span is held.
type SpanWrite[T any] struct {
	span  *Span
	c     *cell[T]
	mu    nexty.Mutex
	inUse bool
}

// SpanRead grants shared read access to one cell enrolled in a Span while that
// Span is held.
type SpanRead[T any] struct {
	span *Span
	c    *cell[T]
}

// drainInFlight closes the door to new Update and Project calls, then waits
// for the ones already running to leave. It is how a finishing path that owns
// the entries — Run, RunAsync's goroutine, the lease behind OwnSpan's release
// hook — handles a callback that handed work to another goroutine and walked
// away: held and busy drop first, so nothing new enters, and the entries stay
// put until the last in-flight body has returned, which is what makes
// releasing them afterwards safe.
func (s *Span) drainInFlight() {
	s.mu.Lock()

	// held drops first: no new Update or Project may enter. busy stays true
	// until the very end — a second Run or Acquire on this span must see the
	// episode as live for as long as the entries are out, or it would walk
	// past the guard while the drain is parked, set held back up, and share
	// inFlight and the composition with an episode that has not finished.
	s.held = false

	for s.inFlight != 0 {
		if !s.draining {
			s.draining = true
			s.drain = make(chan struct{})
		}

		ch := s.drain
		s.mu.Unlock()

		<-ch

		s.mu.Lock()
	}

	s.busy = false
	s.mu.Unlock()
}

// inFlightZeroLocked wakes a drain waiting for this decrement. Called with
// s.mu held.
func (s *Span) inFlightZeroLocked() {
	if s.inFlight == 0 && s.draining {
		close(s.drain)
		s.drain = nil
		s.draining = false
	}
}

// enrollTarget appends t to the span's composition and reports whether it
// was taken. Enrollment is refused while an episode is live — busy between
// snapshot and finish, held while the borrows are out — because a target
// added mid-episode is not in the snapshot Acquire captured: its slot would
// pass the held check and reach the cell with no borrow, which is the data
// race this guard exists for. The refused constructor call returns an inert
// slot; the span itself is untouched and reusable once the episode ends.
func (s *Span) enrollTarget(t spanTarget, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.busy || s.held {
		return false
	}

	if err != nil && s.cfgErr == nil {
		s.cfgErr = err
	}

	s.targets = append(s.targets, t)

	return true
}

// SpanWriteOwner enrolls o in s for exclusive mutable access. Optional
// WithNeed / WithMark options add per-target stage bits on top of s's defaults.
func SpanWriteOwner[T any](s *Span, o *Owner[T], opts ...SpanOption) *SpanWrite[T] {
	if s == nil {
		return &SpanWrite[T]{}
	}

	optCfg, err := buildSpanTargetConfig(opts, true)

	var (
		t spanTarget
		c *cell[T]
	)

	if o != nil {
		c = o.c
		t = cellSpanTarget[T]{
			c:        o.c,
			h:        &o.h,
			expected: modeUnique,
			kind:     borrowWrite,
			need:     s.cfg.need | optCfg.need,
			mark:     s.cfg.mark | optCfg.mark,
		}
	}

	if !s.enrollTarget(t, err) {
		return &SpanWrite[T]{span: s}
	}

	return &SpanWrite[T]{span: s, c: c}
}

// SpanReadOwner enrolls o in s for shared read access.
func SpanReadOwner[T any](s *Span, o *Owner[T], opts ...SpanOption) *SpanRead[T] {
	if s == nil {
		return &SpanRead[T]{}
	}

	optCfg, err := buildSpanTargetConfig(opts, false)

	var (
		t spanTarget
		c *cell[T]
	)

	if o != nil {
		c = o.c
		t = cellSpanTarget[T]{
			c:        o.c,
			h:        &o.h,
			expected: modeUnique,
			kind:     borrowRead,
			need:     s.cfg.need | optCfg.need,
		}
	}

	if !s.enrollTarget(t, err) {
		return &SpanRead[T]{span: s}
	}

	return &SpanRead[T]{span: s, c: c}
}

// SpanWriteShared enrolls sh in s for exclusive mutable access.
func SpanWriteShared[T any](s *Span, sh *Shared[T], opts ...SpanOption) *SpanWrite[T] {
	if s == nil {
		return &SpanWrite[T]{}
	}

	optCfg, err := buildSpanTargetConfig(opts, true)

	var (
		t spanTarget
		c *cell[T]
	)

	if sh != nil {
		c = sh.c
		t = cellSpanTarget[T]{
			c:        sh.c,
			h:        &sh.h,
			expected: modeShared,
			kind:     borrowWrite,
			need:     s.cfg.need | optCfg.need,
			mark:     s.cfg.mark | optCfg.mark,
		}
	}

	if !s.enrollTarget(t, err) {
		return &SpanWrite[T]{span: s}
	}

	return &SpanWrite[T]{span: s, c: c}
}

// SpanReadShared enrolls sh in s for shared read access.
func SpanReadShared[T any](s *Span, sh *Shared[T], opts ...SpanOption) *SpanRead[T] {
	if s == nil {
		return &SpanRead[T]{}
	}

	optCfg, err := buildSpanTargetConfig(opts, false)

	var (
		t spanTarget
		c *cell[T]
	)

	if sh != nil {
		c = sh.c
		t = cellSpanTarget[T]{
			c:        sh.c,
			h:        &sh.h,
			expected: modeShared,
			kind:     borrowRead,
			need:     s.cfg.need | optCfg.need,
		}
	}

	if !s.enrollTarget(t, err) {
		return &SpanRead[T]{span: s}
	}

	return &SpanRead[T]{span: s, c: c}
}

// SpanReadFrozen enrolls f in s for shared read access.
func SpanReadFrozen[T any](s *Span, f *Frozen[T], opts ...SpanOption) *SpanRead[T] {
	if s == nil {
		return &SpanRead[T]{}
	}

	optCfg, err := buildSpanTargetConfig(opts, false)

	var (
		t spanTarget
		c *cell[T]
	)

	if f != nil {
		c = f.c
		t = cellSpanTarget[T]{
			c:        f.c,
			h:        &f.h,
			expected: modeFrozen,
			kind:     borrowRead,
			need:     s.cfg.need | optCfg.need,
		}
	}

	if !s.enrollTarget(t, err) {
		return &SpanRead[T]{span: s}
	}

	return &SpanRead[T]{span: s, c: c}
}

// Update invokes fn with exclusive mutable access while this slot's Span is
// currently held.
func (w *SpanWrite[T]) Update[R any](fn func(*T) (R, error)) (R, error) {
	if fn == nil {
		return zero[R](), &ProjectionError{Operation: OpUpdate}
	}

	if w == nil || w.span == nil || w.c == nil {
		return zero[R](), &ReleasedError{Operation: OpUpdate}
	}

	w.span.mu.Lock()
	if !w.span.held {
		w.span.mu.Unlock()
		return zero[R](), &ReleasedError{Operation: OpUpdate}
	}

	w.span.inFlight++
	w.span.mu.Unlock()

	defer func() {
		w.span.mu.Lock()
		w.span.inFlight--
		w.span.inFlightZeroLocked()
		w.span.mu.Unlock()
	}()

	w.mu.Lock()
	if w.inUse {
		w.mu.Unlock()
		return zero[R](), w.c.conflict(OpUpdate)
	}

	w.inUse = true
	w.mu.Unlock()

	defer func() {
		w.mu.Lock()
		w.inUse = false
		w.mu.Unlock()
	}()

	return fn(&w.c.value)
}

// WithWrite is Update for callbacks that report only an error.
func (w *SpanWrite[T]) WithWrite(fn func(*T) error) error {
	_, err := w.Update(errOnly(fn))
	return err
}

// Project invokes fn with a shallow copy of T while this slot's Span is
// currently held.
func (r *SpanRead[T]) Project[R any](fn func(T) (R, error)) (R, error) {
	if fn == nil {
		return zero[R](), &ProjectionError{Operation: OpProject}
	}

	if r == nil || r.span == nil || r.c == nil {
		return zero[R](), &ReleasedError{Operation: OpProject}
	}

	r.span.mu.Lock()
	if !r.span.held {
		r.span.mu.Unlock()
		return zero[R](), &ReleasedError{Operation: OpProject}
	}

	r.span.inFlight++
	r.span.mu.Unlock()

	defer func() {
		r.span.mu.Lock()
		r.span.inFlight--
		r.span.inFlightZeroLocked()
		r.span.mu.Unlock()
	}()

	return fn(r.c.value)
}

// WithRead is Project for callbacks that report only an error.
func (r *SpanRead[T]) WithRead(fn func(T) error) error {
	_, err := r.Project(errOnly(fn))
	return err
}

// SpanLease is an explicitly released handle returned by Span.Acquire. It must
// be released exactly once via Commit, Release, or Close.
type SpanLease struct {
	_ noCopy

	mu       nexty.Mutex
	span     *Span
	targets  []spanTarget
	entries  []spanEntry
	released bool
}

func (l *SpanLease) finish(commit bool) error {
	if l == nil {
		return nil
	}

	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}

	span := l.span
	span.mu.Lock()

	if span.inFlight != 0 {
		span.mu.Unlock()
		l.mu.Unlock()

		return &ConflictError{Operation: OpRelease}
	}

	span.held = false
	span.busy = false
	span.mu.Unlock()

	l.released = true
	targets := l.targets
	entries := l.entries
	l.span = nil
	l.targets = nil
	l.entries = nil
	l.mu.Unlock()

	releaseSpanEntries(targets, entries, commit)

	return nil
}

// finishDraining is the variant of finish for the paths whose lease is
// unreachable by hand — Run's deferred commit, RunAsync's goroutine, the
// release hook behind an OwnSpan owner. Instead of reporting ConflictError
// when callbacks handed work to goroutines still inside Update, it closes
// the door, waits for them, and lets go of every entry: a caller with no
// handle on the lease cannot retry, so an error would only leak the cells.
func (l *SpanLease) finishDraining(commit bool) error {
	if l == nil {
		return nil
	}

	l.mu.Lock()
	if l.released {
		l.mu.Unlock()

		return nil
	}

	span := l.span
	targets := l.targets
	entries := l.entries
	l.released = true
	l.span = nil
	l.targets = nil
	l.entries = nil
	l.mu.Unlock()

	span.drainInFlight()
	releaseSpanEntries(targets, entries, commit)

	return nil
}

// Commit ends all borrows held by this span lease and atomically marks any
// configured output readiness bits on its write targets. It is idempotent.
func (l *SpanLease) Commit() error { return l.finish(true) }

// Release ends all borrows held by this span lease without marking output
// readiness bits. It is idempotent.
func (l *SpanLease) Release() error { return l.finish(false) }

// Close is an exact alias of Release.
func (l *SpanLease) Close() error { return l.Release() }

// Acquire waits for any configured readiness bits (Phase 1) and then acquires
// every cell enrolled in s according to its SpanPolicy (Phase 2), returning a
// SpanLease that must be released via Commit, Release, or Close.
//
//velocity:acquires
func (s *Span) Acquire(ctx context.Context) (*SpanLease, error) {
	if s == nil {
		return nil, &ReleasedError{Operation: OpSpan}
	}

	s.mu.Lock()
	if s.cfgErr != nil {
		err := s.cfgErr
		s.mu.Unlock()

		return nil, err
	}

	if s.busy {
		s.mu.Unlock()
		return nil, &ConflictError{Operation: OpSpan}
	}

	targets := slices.Clone(s.targets)
	cfg := s.cfg
	s.busy = true
	s.mu.Unlock()

	dl := newSpanDeadline(ctx, cfg)
	defer dl.stop()

	gate, waiters, err := registerReadyGate(ctx, targets)
	if err != nil {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()

		return nil, err
	}

	if err := awaitReadyGate(ctx, gate, targets, waiters, &dl); err != nil {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()

		return nil, err
	}

	entries := make([]spanEntry, len(targets))
	if err := acquireTargetsPhase2(ctx, targets, cfg, entries, &dl); err != nil {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()

		return nil, err
	}

	s.mu.Lock()
	s.held = true
	s.mu.Unlock()

	return &SpanLease{
		span:    s,
		targets: targets,
		entries: entries,
	}, nil
}

// Run acquires every cell enrolled in s, invokes fn while all cells are held,
// and commits output readiness bits when fn returns nil (or releases without
// marking on error/panic).
func (s *Span) Run(ctx context.Context, fn func() error) error {
	if fn == nil {
		return &ProjectionError{Operation: OpUpdate}
	}

	lease, err := s.Acquire(ctx)
	if err != nil {
		return err
	}

	commit := false

	defer func() {
		_ = lease.finishDraining(commit)
	}()

	err = fn()
	if err == nil {
		commit = true
	}

	return err
}

// RunAsync schedules Run on its own goroutine and returns a Future for the
// outcome. Readiness gates — and, under SpanEager when already ready, borrow
// fences — are registered synchronously before returning.
func (s *Span) RunAsync(ctx context.Context, fn func() error) *traits.Future[struct{}] {
	f := traits.NewFuture[struct{}]()

	if fn == nil {
		f.Complete(struct{}{}, &ProjectionError{Operation: OpUpdate})
		return f
	}

	if s == nil {
		f.Complete(struct{}{}, &ReleasedError{Operation: OpSpan})
		return f
	}

	s.mu.Lock()
	if s.cfgErr != nil {
		err := s.cfgErr
		s.mu.Unlock()
		f.Complete(struct{}{}, err)

		return f
	}

	if s.busy {
		s.mu.Unlock()
		f.Complete(struct{}{}, &ConflictError{Operation: OpSpan})

		return f
	}

	targets := slices.Clone(s.targets)
	cfg := s.cfg
	s.busy = true
	s.mu.Unlock()

	dl := newSpanDeadline(ctx, cfg)

	gate, waiters, err := registerReadyGate(ctx, targets)
	if err != nil {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
		f.Complete(struct{}{}, err)

		return f
	}

	if dl.immediate && gate != nil {
		if err := awaitReadyGate(ctx, gate, targets, waiters, &dl); err != nil {
			s.mu.Lock()
			s.busy = false
			s.mu.Unlock()
			f.Complete(struct{}{}, err)

			return f
		}

		gate = nil
	}

	entries := make([]spanEntry, len(targets))

	var (
		w          *spanWaiter
		preFenced  bool
		preGranted bool
	)

	if gate == nil && len(targets) > 0 {
		switch {
		case dl.immediate:
			_, tryErr := tryAcquireTargetsAll(targets, entries)
			if tryErr == nil {
				preGranted = true
			} else if errors.Is(tryErr, ErrConflict) {
				s.mu.Lock()
				s.busy = false
				s.mu.Unlock()
				f.Complete(struct{}{}, context.DeadlineExceeded)

				return f
			} else {
				s.mu.Lock()
				s.busy = false
				s.mu.Unlock()
				f.Complete(struct{}{}, tryErr)

				return f
			}
		case cfg.policy == SpanEager:
			w, err = registerTargetsSpan(targets, entries)
			if err != nil {
				s.mu.Lock()
				s.busy = false
				s.mu.Unlock()
				f.Complete(struct{}{}, err)

				return f
			}

			preFenced = true
		default:
			_, tryErr := tryAcquireTargetsAll(targets, entries)
			if tryErr == nil {
				preGranted = true
			} else if !errors.Is(tryErr, ErrConflict) {
				s.mu.Lock()
				s.busy = false
				s.mu.Unlock()
				f.Complete(struct{}{}, tryErr)

				return f
			}
		}
	}

	// The pending guard, as in the async span operations: with no borrow yet
	// handed out, Pending is what keeps the cells alive under the Future.
	if !preGranted && !preFenced && len(targets) > 0 {
		if err := holdTargetsPending(targets, entries); err != nil {
			s.mu.Lock()
			s.busy = false
			s.mu.Unlock()
			f.Complete(struct{}{}, err)

			return f
		}
	}

	runAsyncFuture(f, func() (struct{}, error) {
		defer dl.stop()

		// The unwind defer, as in the async span operations: registered
		// before anything that can hold or reserve. finishDraining drops
		// held and busy, waits out any in-flight Update, and releases every
		// entry — on success with the commit bits, on any failure without.
		commit := false

		defer func() {
			lease := &SpanLease{span: s, targets: targets, entries: entries}
			_ = lease.finishDraining(commit)
		}()

		if gate != nil {
			if err := awaitReadyGate(ctx, gate, targets, waiters, &dl); err != nil {
				return struct{}{}, err
			}
		}

		switch {
		case preGranted:
		case preFenced:
			if err := awaitTargetsSpan(ctx, w, targets, entries, &dl); err != nil {
				return struct{}{}, err
			}
		default:
			if err := acquireTargetsPhase2(ctx, targets, cfg, entries, &dl); err != nil {
				return struct{}{}, err
			}
		}

		s.mu.Lock()
		s.held = true
		s.mu.Unlock()

		err := fn()
		if err == nil {
			commit = true
		}

		return struct{}{}, err
	})

	return f
}

// OwnSpan acquires a heterogeneous Span (honoring any readiness and scheduling
// options), runs build while all enrolled slots are live to construct U, and
// returns a first-class *Owner[U].
//
// Drop is opt-in: without WithDrop, no Drop or drop net is installed. All
// enrolled SpanWrite and SpanRead slots remain live until Release/Close runs
// (including during any opt-in Drop).
//
//velocity:acquires
func OwnSpan[U any](ctx context.Context, s *Span, build func() (U, error), opts ...Option[U]) (*Owner[U], error) {
	if build == nil {
		return nil, &ProjectionError{Operation: OpUpdate}
	}

	var (
		cfg config[U]
		err error
	)

	if len(opts) > 0 {
		cfg, err = buildConfig(opts)
		if err != nil {
			return nil, err
		}
	}

	lease, err := s.Acquire(ctx)
	if err != nil {
		return nil, err
	}

	var (
		val     U
		builtOK bool
	)

	defer func() {
		if !builtOK {
			_ = lease.Release()
		}
	}()

	val, err = build()
	if err != nil {
		return nil, err
	}

	builtOK = true

	c := newCell(val, modeUnique, 0, cfg.drop, cfg.clone)
	c.sp = &spanState{
		onRelease: func(commit bool) error {
			return lease.finishDraining(commit)
		},
	}
	armNet(c)

	return &Owner[U]{c: c}, nil
}
