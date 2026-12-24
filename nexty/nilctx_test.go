package nexty

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A non-positive timeout is one nonblocking attempt — the contract
// Semaphore.AcquireTimeout already stated, and NamedMutex.LockTimeout already
// kept. These two pin the shapes the old fast path got wrong.
func TestLockTimeoutNonPositiveIsASingleTry(t *testing.T) {
	// A free permit under a merely-waiting queued flag: the fast-path CAS on
	// the empty word misses it, and the old slow path answered
	// DeadlineExceeded for a lock TryLock wins. The queue exists — a queued
	// flag is only ever set by a waiter that created it.
	var ls lockState
	ls.state.Store(stateQueued)
	ls.queue.Store(&waitQueue{})

	if err := ls.lockTimeout(context.Background(), 0); err != nil {
		t.Fatalf("LockTimeout(0) on a free lock with a waiting queue = %v", err)
	}

	ls.unlock()
}

func TestLockTimeoutExpiredBudgetTakesAFreeLock(t *testing.T) {
	// An expired budget is not a special success path: it is the try, and on
	// a free lock the try wins.
	var ls lockState

	if err := ls.lockTimeout(context.Background(), -time.Second); err != nil {
		t.Fatalf("LockTimeout(-1s) on a free lock = %v, want acquired", err)
	}

	ls.unlock()
}

func TestLockTimeoutNonPositiveOnAHeldLockReportsDeadline(t *testing.T) {
	var ls lockState

	ls.lock()

	if err := ls.lockTimeout(context.Background(), 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockTimeout(0) on a held lock = %v, want DeadlineExceeded", err)
	}

	ls.unlock()
}

// A nil context is rejected with ErrNilContext at every ctx-taking entry —
// Invariant 1's promise, kept here instead of a panic inside ctx.Err().
func TestNilContextReturnsErrNilContext(t *testing.T) {
	var m Mutex

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := m.LockContext(nil); !errors.Is(err, ErrNilContext) {
		t.Errorf("Mutex.LockContext(nil) = %v", err)
	}

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := m.LockTimeout(nil, time.Second); !errors.Is(err, ErrNilContext) {
		t.Errorf("Mutex.LockTimeout(nil) = %v", err)
	}

	tm := NewTryMutex()

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := tm.LockContext(nil); !errors.Is(err, ErrNilContext) {
		t.Errorf("TryMutex.LockContext(nil) = %v", err)
	}

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := tm.LockTimeout(nil, time.Second); !errors.Is(err, ErrNilContext) {
		t.Errorf("TryMutex.LockTimeout(nil) = %v", err)
	}

	var nm NamedMutex

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := nm.LockContext(nil, "k"); !errors.Is(err, ErrNilContext) {
		t.Errorf("NamedMutex.LockContext(nil) = %v", err)
	}

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := nm.LockTimeout(nil, "k", time.Second); !errors.Is(err, ErrNilContext) {
		t.Errorf("NamedMutex.LockTimeout(nil) = %v", err)
	}

	s := NewSemaphore(1)

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := s.AcquireContext(nil); !errors.Is(err, ErrNilContext) {
		t.Errorf("Semaphore.AcquireContext(nil) = %v", err)
	}

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := s.AcquireTimeout(nil, time.Second); !errors.Is(err, ErrNilContext) {
		t.Errorf("Semaphore.AcquireTimeout(nil) = %v", err)
	}

	var om OnceMutex

	//lint:ignore SA1012 a nil context is exactly what is under test
	if _, err := om.LockContext(nil); !errors.Is(err, ErrNilContext) {
		t.Errorf("OnceMutex.LockContext(nil) = %v", err)
	}

	var nom NamedOnceMutex

	//lint:ignore SA1012 a nil context is exactly what is under test
	if _, err := nom.LockContext(nil, "k"); !errors.Is(err, ErrNilContext) {
		t.Errorf("NamedOnceMutex.LockContext(nil) = %v", err)
	}

	var wg WaitGroup

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := wg.WaitContext(nil); !errors.Is(err, ErrNilContext) {
		t.Errorf("WaitGroup.WaitContext(nil) = %v", err)
	}

	cwg := NewControlWaitGroup(1)

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := cwg.DoContext(nil, func() {}); !errors.Is(err, ErrNilContext) {
		t.Errorf("ControlWaitGroup.DoContext(nil) = %v", err)
	}

	//lint:ignore SA1012 a nil context is exactly what is under test
	if err := cwg.WaitContext(nil); !errors.Is(err, ErrNilContext) {
		t.Errorf("ControlWaitGroup.WaitContext(nil) = %v", err)
	}
}
