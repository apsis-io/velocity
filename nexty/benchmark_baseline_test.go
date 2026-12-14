//go:build nexty_baseline

package nexty

import (
	"time"

	"github.com/apsis-io/velocity/nexty/internal/baseline"
)

var (
	newBenchTryMutex         = baseline.NewTryMutex
	newBenchSemaphore        = baseline.NewSemaphore
	newBenchNamedMutex       = baseline.NewNamedMutex
	newBenchNamedOnceMutex   = baseline.NewNamedOnceMutex
	newBenchControlWaitGroup = baseline.NewControlWaitGroup
)

type benchOnceMutex = baseline.OnceMutex
type benchSyncFlag = baseline.SyncFlag

func benchTryMutexTimeout(m *baseline.TryMutex, d time.Duration) bool {
	return m.TryLockTimeout(d)
}

func benchSemaphoreTimeout(s *baseline.Semaphore, d time.Duration) bool {
	return s.TryAcquireTimeout(d)
}
