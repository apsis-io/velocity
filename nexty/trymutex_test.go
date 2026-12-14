//lint:file-ignore SA2001 lock/unlock smoke tests intentionally exercise empty critical sections

package nexty

import (
	"context"
	"testing"
	"time"
)

func TestTryMutexLock(t *testing.T) {
	l := NewTryMutex()
	l.Lock()
	if l.TryLock() {
		t.Error("Lock acquired twice")
	}
	l.Unlock()
}

func TestTryMutexTryLock(t *testing.T) {
	l := NewTryMutex()
	if !l.TryLock() {
		t.Error("Lock must be acquired")
	}
	if l.TryLock() {
		t.Error("Lock must not be acquired")
	}
}

func TestTryMutexTryLock2(t *testing.T) {
	l := NewTryMutex()
	l.Lock()
	go func() {
		time.Sleep(time.Millisecond * 10)
		l.Unlock()
	}()

	l.Lock()
	l.Unlock()
}

func TestTryMutexLockTimeout(t *testing.T) {
	l := NewTryMutex()
	l.Lock()
	st := time.Now().UnixNano()

	_ = l.LockTimeout(context.Background(), time.Millisecond*10)

	et := time.Now().UnixNano()
	if et-st < int64(time.Millisecond*9) {
		t.Error("Wrong timeout")
	}
}
