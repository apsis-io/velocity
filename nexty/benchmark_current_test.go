//go:build !nexty_baseline

package nexty

var (
	newBenchTryMutex         = NewTryMutex
	newBenchSemaphore        = NewSemaphore
	newBenchNamedMutex       = NewNamedMutex
	newBenchNamedOnceMutex   = NewNamedOnceMutex
	newBenchControlWaitGroup = NewControlWaitGroup
)

type benchOnceMutex = OnceMutex
type benchSyncFlag = SyncFlag
