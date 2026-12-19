package focus

import "github.com/puzpuzpuz/xsync/v4"

// Focus is a generic, goroutine-safe, internally sharded concurrent map keyed
// by string. The zero value is not usable; construct with New.
//
// Method names map directly to xsync.Map: Update and Mutate wrap Compute,
// Take wraps LoadAndDelete, Swap wraps LoadAndStore, and GetOrSet wraps
// LoadOrStore.
type Focus[V any] struct {
	m *xsync.Map[string, V]
}

// New creates an empty Focus backed by xsync.Map.
func New[V any]() *Focus[V] {
	return &Focus[V]{m: xsync.NewMap[string, V]()}
}

// Get returns the value for key and whether it was present.
func (s *Focus[V]) Get(key string) (V, bool) { return s.m.Load(key) }

// Set stores v under key.
func (s *Focus[V]) Set(key string, v V) { s.m.Store(key, v) }

// Delete removes key if present.
func (s *Focus[V]) Delete(key string) { s.m.Delete(key) }

// Update atomically read-modify-writes key under xsync's per-bucket lock and
// returns the stored value.
//
// Every call stores fn's result unconditionally with no identity short-circuit,
// so in-place slice appends reusing the backing array are never dropped.
//
// fn must stay short: the bucket is locked for its duration. Do not call back
// into the same Focus key from fn.
func (s *Focus[V]) Update(key string, fn func(cur V, ok bool) V) V {
	v, _ := s.m.Compute(key, func(old V, loaded bool) (V, xsync.ComputeOp) {
		return fn(old, loaded), xsync.UpdateOp
	})

	return v
}

// Mutate atomically read-modify-writes or deletes key: fn returns
// (newValue, keep) and the key is removed when keep is false.
func (s *Focus[V]) Mutate(key string, fn func(cur V, ok bool) (V, bool)) {
	s.m.Compute(key, func(old V, loaded bool) (V, xsync.ComputeOp) {
		next, keep := fn(old, loaded)
		if !keep {
			var zero V

			return zero, xsync.DeleteOp
		}

		return next, xsync.UpdateOp
	})
}

// Take atomically returns and removes the value at key.
func (s *Focus[V]) Take(key string) (V, bool) { return s.m.LoadAndDelete(key) }

// Swap atomically stores v for key and returns the previous value, if any.
// When loaded is false, prev is v (matching xsync.Map.LoadAndStore).
func (s *Focus[V]) Swap(key string, v V) (prev V, loaded bool) {
	return s.m.LoadAndStore(key, v)
}

// GetOrSet atomically returns the existing value for key if present, or stores
// and returns v otherwise.
func (s *Focus[V]) GetOrSet(key string, v V) (actual V, loaded bool) {
	return s.m.LoadOrStore(key, v)
}

// Range visits every entry. Concurrent mutation may cause missing or
// double-seen keys — weakly consistent, matching xsync.Map.Range.
func (s *Focus[V]) Range(fn func(key string, v V)) {
	s.m.Range(func(k string, v V) bool {
		fn(k, v)

		return true
	})
}

// Len returns the approximate number of stored entries.
func (s *Focus[V]) Len() int { return s.m.Size() }
