// Package nexty provides timed and context-aware locks, named locks,
// semaphores, one-time initializers, wait groups, a bounded goroutine
// executor, atomic aliases, and an atomic flag with an external lock.
//
// Acquisitions use atomic fast paths and park on condition variables, without
// channels. Waiters queue in arrival order; a released lock may still go to a
// running goroutine first, until a waiter has waited long enough to receive
// it directly. Timed and context-aware waits wake only the waiter that gives
// up.
//
// Mutex provides an inline, zero-value-valid exclusive lock; RWMutex is the
// inline, zero-value-valid reader/writer lock; TryMutex is the
// handle-backed form whose copies share the same lock. NamedMutex keeps a lock
// for each string name while it is held or awaited, plus at most 129 idle locks
// for reuse, so its memory does not grow with the number of names ever locked.
// NamedOnceMutex combines overlapping operations for a comparable key and
// removes completed operations. Semaphore bounds concurrent acquisitions,
// WaitGroup waits for a collection of goroutines to finish, and
// ControlWaitGroup bounds concurrently running functions and supports canceling
// pending submissions. Once, OnceFunc, OnceValue, and OnceValues perform
// one-time initialization, and Locker plus atomic type/function aliases let
// callers avoid importing sync or sync/atomic directly.
//
// TryMutex, Semaphore, and ControlWaitGroup require their constructors. The
// zero values of Mutex, Once, WaitGroup, NamedMutex, OnceMutex,
// NamedOnceMutex, and SyncFlag are usable.
package nexty
