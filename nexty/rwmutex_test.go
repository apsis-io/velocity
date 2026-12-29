package nexty_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apsis-io/velocity/nexty"
)

func TestRWMutexConcurrentReaders(t *testing.T) {
	var rw nexty.RWMutex

	const readers = 8

	var entered, ready nexty.WaitGroup

	entered.Add(readers)
	ready.Add(1)

	for range readers {
		go func() {
			rw.RLock()
			entered.Done()
			ready.Wait()
			rw.RUnlock()
		}()
	}

	entered.Wait()

	if rw.TryLock() {
		rw.Unlock()
		t.Fatal("TryLock succeeded while readers held lock")
	}

	ready.Done()

	rw.Lock()

	if rw.TryRLock() {
		rw.RUnlock()
		rw.Unlock()
		t.Fatal("TryRLock succeeded while writer held lock")
	}

	rw.Unlock()
}

func TestRWMutexWriterBlocksNewReaders(t *testing.T) {
	var rw nexty.RWMutex

	rw.RLock()

	writerStarted := make(chan struct{})
	writerDone := make(chan struct{})

	go func() {
		close(writerStarted)
		rw.Lock()
		close(writerDone)
		rw.Unlock()
	}()

	<-writerStarted
	waitUntil(t, func() bool { return !rw.TryRLock() })

	rw.RUnlock()
	<-writerDone
}

func TestRWMutexContextAndTimeout(t *testing.T) {
	var rw nexty.RWMutex

	var nilCtx context.Context

	if err := rw.RLockContext(nilCtx); !errors.Is(err, nexty.ErrNilContext) {
		t.Fatalf("RLockContext(nil) = %v, want ErrNilContext", err)
	}

	if err := rw.LockContext(nilCtx); !errors.Is(err, nexty.ErrNilContext) {
		t.Fatalf("LockContext(nil) = %v, want ErrNilContext", err)
	}

	rw.Lock()

	if err := rw.RLockTimeout(t.Context(), 10*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RLockTimeout = %v, want DeadlineExceeded", err)
	}

	if err := rw.LockTimeout(t.Context(), 10*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockTimeout = %v, want DeadlineExceeded", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := rw.RLockContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RLockContext(canceled) = %v, want Canceled", err)
	}

	if err := rw.LockContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("LockContext(canceled) = %v, want Canceled", err)
	}

	rw.Unlock()
}

func TestRWMutexCanceledWriterWakesParkedReaders(t *testing.T) {
	var rw nexty.RWMutex

	rw.RLock()

	writerCtx, cancelWriter := context.WithCancel(t.Context())
	writerErr := make(chan error, 1)

	go func() {
		writerErr <- rw.LockContext(writerCtx)
	}()

	waitUntil(t, func() bool { return !rw.TryRLock() })

	readerDone := make(chan error, 1)

	go func() {
		err := rw.RLockContext(t.Context())
		if err == nil {
			rw.RUnlock()
		}

		readerDone <- err
	}()

	time.Sleep(10 * time.Millisecond)
	cancelWriter()

	if err := <-writerErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("writer err = %v, want Canceled", err)
	}

	rw.RUnlock()

	if err := <-readerDone; err != nil {
		t.Fatalf("reader err = %v, want nil", err)
	}
}

func TestRWMutexStressRace(t *testing.T) {
	var rw nexty.RWMutex

	var val atomic.Int64

	var readersInCS atomic.Int64

	var wg nexty.WaitGroup

	for range 8 {
		wg.Go(func() {
			for range 2000 {
				rw.RLock()
				readersInCS.Add(1)

				_ = val.Load()

				readersInCS.Add(-1)
				rw.RUnlock()
			}
		})
	}

	for w := range 4 {
		wg.Go(func() {
			for i := range 500 {
				rw.Lock()

				if r := readersInCS.Load(); r != 0 {
					t.Errorf("writer observed %d active readers", r)
				}

				val.Store(int64(w*1000 + i))
				rw.Unlock()
			}
		})
	}

	wg.Wait()
}

func TestRWMutexPanicsOnMisuse(t *testing.T) {
	assertPanics := func(name string, fn func()) {
		t.Helper()

		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic", name)
			}
		}()

		fn()
	}

	var rw nexty.RWMutex

	assertPanics("RUnlock unlocked", rw.RUnlock)
	assertPanics("Unlock unlocked", rw.Unlock)

	rw.RLock()
	assertPanics("Unlock with reader held", rw.Unlock)
	rw.RUnlock()
}

func waitUntil(t *testing.T, fn func() bool) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}

		time.Sleep(time.Millisecond)
	}
}
