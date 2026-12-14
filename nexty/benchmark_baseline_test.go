//go:build nexty_baseline

package nexty

import "github.com/apsis-io/velocity/nexty/internal/baseline"

var (
	newBenchTryMutex         = baseline.NewTryMutex
	newBenchSemaphore        = baseline.NewSemaphore
	newBenchNamedMutex       = baseline.NewNamedMutex
	newBenchNamedOnceMutex   = baseline.NewNamedOnceMutex
	newBenchControlWaitGroup = baseline.NewControlWaitGroup
)

type benchOnceMutex = baseline.OnceMutex
type benchSyncFlag = baseline.SyncFlag
