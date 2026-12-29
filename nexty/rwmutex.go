package nexty

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// RWMutex is a zero-value-valid, cache-line-padded reader/writer mutual
// exclusion lock in the shape of sync.RWMutex, with zero allocations on the
// uncontended fast paths and context/timeout-bounded acquisition methods.
//
// Concurrent readers share the lock via RLock/RUnlock. Waiting writers block
// new readers from barging ahead, preventing writer starvation; when a writer
// unlocks with both readers and writers waiting, it wakes the queued batch of
// readers while keeping writers queued ahead of newcomers for alternating
// progress.
//
// An RWMutex must not be copied after first use.
type RWMutex struct {
	_ noCopy

	st rwState

	_ [cacheLineSize - unsafe.Sizeof(rwState{})]byte
}

type rwState struct {
	state atomic.Uintptr
	queue atomic.Pointer[rwQueue]
}

type rwQueue struct {
	mu      sync.Mutex
	readers waitList
	writers waitList
	spare   *waiter
}

func (q *rwQueue) take() *waiter {
	if w := q.spare; w != nil {
		q.spare = nil
		return w
	}

	return getWaiter(&q.mu)
}

func (q *rwQueue) keep(w *waiter) {
	if q.spare != nil {
		putWaiter(w)
		return
	}

	w.reset()
	q.spare = w
}

const (
	rwWriterHeld    lockWord = 1
	rwWriterWaiting lockWord = 2
	rwReaderWaiting lockWord = 4
	rwReaderShift            = 3
	rwReaderUnit    lockWord = 1 << rwReaderShift
	rwNegative      lockWord = 1 << (lockWordBits - 1)
	rwNegReaderUnit lockWord = ^(rwReaderUnit - 1)
)

// RLock acquires a shared read lock, blocking if a writer holds or waits for
// the lock.
func (rw *RWMutex) RLock() {
	s := rw.st.state.Add(rwReaderUnit)
	if s&(rwWriterHeld|rwWriterWaiting) == 0 {
		return
	}

	rw.rLockUndoAndSlow()
}

//go:noinline
func (rw *RWMutex) rLockUndoAndSlow() {
	if undo := rw.st.state.Add(rwNegReaderUnit); undo>>rwReaderShift == 0 && undo&rwWriterWaiting != 0 {
		rw.rUnlockSlow()
	}

	rw.rLockSlow(0, nil)
}

// TryRLock acquires a shared read lock without waiting, reporting success.
// It fails if a writer holds or is waiting for the lock.
func (rw *RWMutex) TryRLock() bool {
	for {
		s := rw.st.state.Load()
		if s&(rwWriterHeld|rwWriterWaiting) != 0 {
			return false
		}

		if rw.st.state.CompareAndSwap(s, s+rwReaderUnit) {
			return true
		}
	}
}

// RLockContext acquires a shared read lock, blocking until available or ctx is
// done. A nil ctx returns ErrNilContext.
func (rw *RWMutex) RLockContext(ctx context.Context) error {
	if ctx == nil {
		return ErrNilContext
	}

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	if rw.TryRLock() {
		return nil
	}

	if rw.rLockSlow(0, ctx) == acquired {
		return nil
	}

	return context.Cause(ctx)
}

// RLockTimeout tries immediately without allocating a timer, then waits up to
// timeout or until ctx is done. A nil ctx returns ErrNilContext.
func (rw *RWMutex) RLockTimeout(ctx context.Context, timeout time.Duration) error {
	if ctx == nil {
		return ErrNilContext
	}

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	if rw.TryRLock() {
		return nil
	}

	if timeout <= 0 {
		return cancelErr(ctx)
	}

	if rw.rLockSlow(timeout, ctx) == acquired {
		return nil
	}

	return cancelErr(ctx)
}

// RUnlock releases a single shared read lock. It panics if rw is not locked
// for reading.
func (rw *RWMutex) RUnlock() {
	s := rw.st.state.Add(rwNegReaderUnit)
	if s&rwNegative != 0 {
		// Restore the wrapped word so subsequent diagnostics stay consistent.
		rw.st.state.Add(rwReaderUnit)
		panic("nexty: RUnlock of unlocked RWMutex")
	}

	if s>>rwReaderShift != 0 || s&rwWriterWaiting == 0 {
		return
	}

	rw.rUnlockSlow()
}

// Lock acquires the exclusive write lock, blocking until available.
func (rw *RWMutex) Lock() {
	if rw.st.state.CompareAndSwap(0, rwWriterHeld) {
		return
	}

	if rw.spinLock() {
		return
	}

	rw.lockSlow(0, nil)
}

// TryLock acquires the exclusive write lock without waiting, reporting success.
func (rw *RWMutex) TryLock() bool {
	return rw.st.state.CompareAndSwap(0, rwWriterHeld)
}

// LockContext acquires the exclusive write lock, blocking until available or
// ctx is done. A nil ctx returns ErrNilContext.
func (rw *RWMutex) LockContext(ctx context.Context) error {
	if ctx == nil {
		return ErrNilContext
	}

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	if rw.st.state.CompareAndSwap(0, rwWriterHeld) {
		return nil
	}

	if rw.lockSlow(0, ctx) == acquired {
		return nil
	}

	return context.Cause(ctx)
}

// LockTimeout tries immediately without allocating a timer, then waits up to
// timeout or until ctx is done. A nil ctx returns ErrNilContext.
func (rw *RWMutex) LockTimeout(ctx context.Context, timeout time.Duration) error {
	if ctx == nil {
		return ErrNilContext
	}

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	if timeout > 0 && rw.st.state.CompareAndSwap(0, rwWriterHeld) {
		return nil
	}

	if timeout <= 0 {
		if rw.TryLock() {
			return nil
		}

		return cancelErr(ctx)
	}

	if rw.lockSlow(timeout, ctx) == acquired {
		return nil
	}

	return cancelErr(ctx)
}

// Unlock releases the exclusive write lock. It panics if rw is not locked for
// writing.
func (rw *RWMutex) Unlock() {
	if rw.st.state.CompareAndSwap(rwWriterHeld, 0) {
		return
	}

	if rw.st.state.Load()&rwWriterHeld == 0 {
		panic("nexty: Unlock of unlocked RWMutex")
	}

	rw.unlockSlow()
}

func (rw *RWMutex) getQueue() *rwQueue {
	q := rw.st.queue.Load()
	if q == nil {
		q = new(rwQueue)
		if !rw.st.queue.CompareAndSwap(nil, q) {
			q = rw.st.queue.Load()
		}
	}

	return q
}

func (rw *RWMutex) clearFlag(flag lockWord) {
	for {
		s := rw.st.state.Load()
		if s&flag == 0 || rw.st.state.CompareAndSwap(s, s&^flag) {
			return
		}
	}
}

//go:noinline
func (rw *RWMutex) rLockSlow(timeout time.Duration, ctx context.Context) acquireResult {
	q := rw.getQueue()
	q.mu.Lock()

	for {
		s := rw.st.state.Load()
		if s&(rwWriterHeld|rwWriterWaiting) == 0 {
			if rw.st.state.CompareAndSwap(s, s+rwReaderUnit) {
				q.mu.Unlock()
				return acquired
			}

			continue
		}

		if s&rwReaderWaiting != 0 || rw.st.state.CompareAndSwap(s, s|rwReaderWaiting) {
			break
		}
	}

	w := q.take()
	q.readers.pushBack(w)

	c := w.arm(timeout, ctx)
	for !w.granted && !w.canceled {
		w.cond.Wait()
	}

	w.disarm(c)
	granted := w.granted

	if !granted && q.readers.head == nil {
		rw.clearFlag(rwReaderWaiting)
	}

	q.keep(w)
	q.mu.Unlock()

	if granted {
		return acquired
	}

	return canceled
}

//go:noinline
func (rw *RWMutex) lockSlow(timeout time.Duration, ctx context.Context) acquireResult {
	q := rw.getQueue()
	q.mu.Lock()

	for {
		s := rw.st.state.Load()
		if s&rwWriterHeld == 0 && s>>rwReaderShift == 0 && q.writers.head == nil {
			if rw.st.state.CompareAndSwap(s, s|rwWriterHeld) {
				q.mu.Unlock()
				return acquired
			}

			continue
		}

		if s&rwWriterWaiting != 0 || rw.st.state.CompareAndSwap(s, s|rwWriterWaiting) {
			break
		}
	}

	w := q.take()
	q.writers.pushBack(w)

	c := w.arm(timeout, ctx)
	for !w.granted && !w.canceled {
		w.cond.Wait()
	}

	w.disarm(c)
	granted := w.granted

	if !granted && q.writers.head == nil {
		rw.grantReadersOrClearWriterWaiting(q)
	}

	q.keep(w)
	q.mu.Unlock()

	if granted {
		return acquired
	}

	return canceled
}

// grantReadersOrClearWriterWaiting runs under q.mu when the last waiting writer
// was canceled. If no writer holds the lock and readers are parked, it wakes
// the parked reader batch immediately (regardless of active reader count) so
// they never strand waiting on an RUnlock that only checks rwWriterWaiting.
func (rw *RWMutex) grantReadersOrClearWriterWaiting(q *rwQueue) {
	for {
		s := rw.st.state.Load()
		if s&rwWriterHeld == 0 && q.readers.head != nil {
			next := (s &^ (rwWriterWaiting | rwReaderWaiting)) + lockWord(q.readers.n)*rwReaderUnit
			if rw.st.state.CompareAndSwap(s, next) {
				q.readers.grantAll()
				return
			}

			continue
		}

		if s&rwWriterWaiting == 0 || rw.st.state.CompareAndSwap(s, s&^rwWriterWaiting) {
			return
		}
	}
}

//go:noinline
func (rw *RWMutex) rUnlockSlow() {
	q := rw.getQueue()
	q.mu.Lock()

	for {
		s := rw.st.state.Load()
		if s>>rwReaderShift != 0 || s&rwWriterHeld != 0 {
			q.mu.Unlock()
			return
		}

		w := q.writers.head
		if w == nil {
			rw.clearFlag(rwWriterWaiting)
			q.mu.Unlock()

			return
		}

		next := (s &^ rwWriterWaiting) | rwWriterHeld
		if w.next != nil {
			next |= rwWriterWaiting
		}

		if rw.st.state.CompareAndSwap(s, next) {
			q.writers.remove(w)
			w.granted = true
			w.cond.Signal()
			q.mu.Unlock()

			return
		}
	}
}

//go:noinline
func (rw *RWMutex) unlockSlow() {
	q := rw.getQueue()
	q.mu.Lock()

	for {
		s := rw.st.state.Load()
		if s&rwWriterHeld == 0 {
			q.mu.Unlock()
			panic("nexty: Unlock of unlocked RWMutex")
		}

		if q.readers.head != nil {
			next := (s &^ (rwWriterHeld | rwReaderWaiting)) + lockWord(q.readers.n)*rwReaderUnit
			if rw.st.state.CompareAndSwap(s, next) {
				q.readers.grantAll()
				q.mu.Unlock()

				return
			}

			continue
		}

		if w := q.writers.head; w != nil {
			next := s
			if w.next == nil {
				next &^= rwWriterWaiting
			}

			if rw.st.state.CompareAndSwap(s, next) {
				q.writers.remove(w)
				w.granted = true
				w.cond.Signal()
				q.mu.Unlock()

				return
			}

			continue
		}

		next := s &^ (rwWriterHeld | rwWriterWaiting | rwReaderWaiting)
		if rw.st.state.CompareAndSwap(s, next) {
			q.mu.Unlock()
			return
		}
	}
}
