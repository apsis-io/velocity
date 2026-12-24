package nexty

import (
	"context"
	"time"
)

// TryMutex provides blocking, nonblocking, timed, and context-aware lock
// acquisition. Use NewTryMutex to initialize it. Copies refer to the same
// underlying lock.
type TryMutex struct{ state *lockState }

// NewTryMutex creates an unlocked mutex.
func NewTryMutex() *TryMutex {
	// Allocate the public handle and its shared state together. Value copies
	// still refer to the same state, without a second heap allocation.
	m := new(struct {
		handle TryMutex
		state  lockState
	})
	m.handle.state = &m.state

	return &m.handle
}

// Lock acquires the mutex, blocking if it is already locked.
func (tm TryMutex) Lock() { tm.state.lock() }

// TryLock acquires the mutex without waiting, returning true on success.
func (tm TryMutex) TryLock() bool { return tm.state.tryLock() }

// LockTimeout tries immediately without allocating a timer, then waits up to
// timeout or until ctx is done. It returns nil once acquired,
// context.Cause(ctx) if ctx is done, or context.DeadlineExceeded if timeout
// expires first. If ctx is already done, LockTimeout does not try to acquire;
// otherwise a non-positive timeout makes a single nonblocking attempt. A nil
// ctx returns ErrNilContext.
func (tm TryMutex) LockTimeout(ctx context.Context, timeout time.Duration) error {
	return tm.state.lockTimeout(ctx, timeout)
}

// LockContext acquires the mutex, blocking until it is available or ctx is
// done. It returns nil once the mutex is acquired, or context.Cause(ctx)
// without acquiring it. If ctx is already done, LockContext does not try to
// acquire. A nil ctx returns ErrNilContext.
func (tm TryMutex) LockContext(ctx context.Context) error { return tm.state.lockContext(ctx) }

// Unlock releases the mutex. It panics if the mutex is unlocked.
func (tm TryMutex) Unlock() { tm.state.unlock() }
