//go:build !nexty_baseline

package nexty

import (
	"context"
	"time"
)

var (
	newBenchTryMutex         = NewTryMutex
	newBenchSemaphore        = NewSemaphore
	newBenchNamedMutex       = NewNamedMutex
	newBenchNamedOnceMutex   = NewNamedOnceMutex
	newBenchControlWaitGroup = NewControlWaitGroup
)

type benchOnceMutex = OnceMutex
type benchSyncFlag = SyncFlag

func benchTryMutexTimeout(m *TryMutex, d time.Duration) bool {
	return m.LockTimeout(context.Background(), d) == nil
}

func benchSemaphoreTimeout(s *Semaphore, d time.Duration) bool {
	return s.AcquireTimeout(context.Background(), d) == nil
}
