package async

import (
	"context"
	"time"

	"github.com/apsis-io/velocity/nexty"
)

// Semaphore is a counting semaphore whose Acquire waits under the caller's
// context. It is x/sync/semaphore for the common case of unit weights, with
// the permit as a value that is released exactly once and can be found by
// the lostrelease analyzer when it is not.
//
//	permit, err := sem.Acquire(ctx)
//	if err != nil {
//	    return err
//	}
//	defer permit.Release()
type Semaphore struct {
	permits *nexty.Semaphore
}

// NewSemaphore returns a semaphore admitting n holders at once.
func NewSemaphore(n int) (*Semaphore, error) {
	if n <= 0 {
		return nil, &TaskError{Index: -1, Cause: ErrInvalidLimit}
	}

	return &Semaphore{permits: nexty.NewSemaphore(n)}, nil
}

// Acquire takes a permit, waiting under ctx for one to be released. A
// context that is already done fails at once even if a permit is free, so
// a cancelled caller never proceeds by luck.
//
//velocity:acquires
func (s *Semaphore) Acquire(ctx context.Context) (*Permit, error) {
	if s == nil {
		return nil, &TaskError{Index: -1, Cause: ErrNilReceiver}
	}

	if err := s.permits.AcquireContext(ctx); err != nil {
		return nil, err
	}

	return &Permit{permits: s.permits}, nil
}

// AcquireTimeout tries immediately without allocating a timer, then waits up
// to timeout or until ctx is done. It returns context.Cause(ctx) if ctx is
// done or context.DeadlineExceeded if timeout expires first.
//
//velocity:acquires
func (s *Semaphore) AcquireTimeout(ctx context.Context, timeout time.Duration) (*Permit, error) {
	if s == nil {
		return nil, &TaskError{Index: -1, Cause: ErrNilReceiver}
	}

	if err := s.permits.AcquireTimeout(ctx, timeout); err != nil {
		return nil, err
	}

	return &Permit{permits: s.permits}, nil
}

// TryAcquire takes a permit if one is free, without waiting.
//
//velocity:acquires
func (s *Semaphore) TryAcquire() (*Permit, bool) {
	if s == nil {
		return nil, false
	}

	if !s.permits.TryAcquire() {
		return nil, false
	}

	return &Permit{permits: s.permits}, true
}

// Permit is one held unit of a Semaphore, the lock of a Mutex, or a read or
// write lock of an RWMutex. Release hands it back exactly once; later calls do
// nothing.
type Permit struct {
	permits *nexty.Semaphore
	mu      *nexty.Mutex
	once    nexty.Once
	// rw is set only by RWMutex, whose read and write locks are not tokens in a
	// semaphore. It is nil on the Semaphore and Mutex paths, and Release's nil
	// checks are the whole cost of sharing the type.
	//
	// This started as a func() hook, which cost a second allocation per lock
	// acquire because the closure escapes. Fields are a larger struct and one
	// allocation rather than a smaller struct and two.
	rw    *RWMutex
	write bool
}

// Release hands the permit back. It is idempotent, so a deferred Release
// beside an explicit one is safe.
func (p *Permit) Release() {
	if p == nil {
		return
	}

	p.once.Do(func() {
		switch {
		case p.mu != nil:
			p.mu.Unlock()
		case p.rw != nil:
			if p.write {
				p.rw.unlockWrite()
			} else {
				p.rw.unlockRead()
			}
		default:
			p.permits.Release()
		}
	})
}

// Mutex is a zero-value-valid exclusive lock whose Lock waits under the
// caller's context and hands back a Permit tracked by the lostrelease analyzer.
// Unlock is Release on the returned Permit, so a lock is released exactly once
// and a forgotten release is caught statically.
//
//	var mu async.Mutex
//	held, err := mu.Lock(ctx)
//	if err != nil {
//	    return err
//	}
//	defer held.Release()
//
// Backed by an inline nexty.Mutex (zero heap allocation for the Mutex itself).
// Use nexty.Mutex directly when you do not need Permit's idempotent Release
// and static lostrelease tracking.
type Mutex struct {
	mu nexty.Mutex
}

// NewMutex returns an unlocked Mutex. The zero value of Mutex is also ready to use.
func NewMutex() *Mutex {
	return &Mutex{}
}

// Lock takes the lock, waiting under ctx.
//
//velocity:acquires
func (m *Mutex) Lock(ctx context.Context) (*Permit, error) {
	if m == nil {
		return nil, &TaskError{Index: -1, Cause: ErrNilReceiver}
	}

	if ctx == nil {
		return nil, &TaskError{Index: -1, Cause: ErrNilContext}
	}

	if err := m.mu.LockContext(ctx); err != nil {
		return nil, err
	}

	return &Permit{mu: &m.mu}, nil
}

// LockTimeout tries immediately without allocating a timer, then waits up to
// timeout or until ctx is done. It returns context.Cause(ctx) if ctx is done
// or context.DeadlineExceeded if timeout expires first.
//
//velocity:acquires
func (m *Mutex) LockTimeout(ctx context.Context, timeout time.Duration) (*Permit, error) {
	if m == nil {
		return nil, &TaskError{Index: -1, Cause: ErrNilReceiver}
	}

	if ctx == nil {
		return nil, &TaskError{Index: -1, Cause: ErrNilContext}
	}

	if err := m.mu.LockTimeout(ctx, timeout); err != nil {
		return nil, err
	}

	return &Permit{mu: &m.mu}, nil
}

// TryLock takes the lock if it is free, without waiting.
//
//velocity:acquires
func (m *Mutex) TryLock() (*Permit, bool) {
	if m == nil {
		return nil, false
	}

	if !m.mu.TryLock() {
		return nil, false
	}

	return &Permit{mu: &m.mu}, true
}
