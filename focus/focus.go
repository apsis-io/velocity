package focus

import (
	"iter"

	"github.com/puzpuzpuz/xsync/v4"
)

// Focus is a generic, goroutine-safe, internally sharded concurrent map keyed
// by any comparable type. The zero value is not usable; construct with New or
// NewWithCap.
//
// Method names map directly to xsync.Map: Update and Mutate wrap Compute,
// Take wraps LoadAndDelete, Swap wraps LoadAndStore, and GetOrSet wraps
// LoadOrStore.
//
// Focus holds plain values. A value with a Drop or Close — an
// *ownership.Owner, a checkout — must not be overwritten or deleted in
// place: Set and Delete would silently drop the old resource on the floor.
// Take it out with Take or Swap, or let Mutate hand you the removed value
// (see Mutate), and release it outside the bucket lock.
type Focus[K comparable, V any] struct {
	m *xsync.Map[K, V]
}

// New creates an empty Focus backed by xsync.Map. NewWithCap presizes it
// when the eventual size is known.
func New[K comparable, V any]() *Focus[K, V] {
	return &Focus[K, V]{m: xsync.NewMap[K, V]()}
}

// NewWithCap creates a Focus with capacity for sizeHint entries, so a table
// with a known order of size skips its early rehash waves. The capacity is a
// floor: the table grows past it as needed.
func NewWithCap[K comparable, V any](sizeHint int) *Focus[K, V] {
	return &Focus[K, V]{m: xsync.NewMap[K, V](xsync.WithPresize(sizeHint))}
}

// Get returns the value for key and whether it was present.
func (s *Focus[K, V]) Get(key K) (V, bool) { return s.m.Load(key) }

// Set stores v under key.
func (s *Focus[K, V]) Set(key K, v V) { s.m.Store(key, v) }

// Delete removes key if present.
func (s *Focus[K, V]) Delete(key K) { s.m.Delete(key) }

// Update atomically read-modify-writes key under xsync's per-bucket lock and
// returns the stored value.
//
// Every call stores fn's result unconditionally with no identity short-circuit,
// so in-place slice appends reusing the backing array are never dropped.
//
// fn must stay short: the bucket is locked for its duration. Do not call back
// into the same Focus key from fn.
func (s *Focus[K, V]) Update(key K, fn func(cur V, ok bool) V) V {
	v, _ := s.m.Compute(key, func(old V, loaded bool) (V, xsync.ComputeOp) {
		return fn(old, loaded), xsync.UpdateOp
	})

	return v
}

// Mutate atomically read-modify-writes or deletes key: fn returns
// (newValue, keep) and the key is removed when keep is false.
//
// It returns what the underlying Compute does: the value now in the map
// (true), or — when fn deleted an existing entry — the removed previous
// value (false). That hands the eviction case its resource back after the
// bucket lock is gone, so a Drop or Close can run without holding up every
// other key in the bucket:
//
//	if old, removed := tab.Mutate(key, expire); removed && old != nil {
//	    old.Release()
//	}
//
// When the key was absent, fn's deletion finds nothing to remove and the
// zero value comes back — callers of pointer values need no special case.
func (s *Focus[K, V]) Mutate(key K, fn func(cur V, ok bool) (V, bool)) (actual V, ok bool) {
	return s.m.Compute(key, func(old V, loaded bool) (V, xsync.ComputeOp) {
		next, keep := fn(old, loaded)
		if !keep {
			var zero V

			return zero, xsync.DeleteOp
		}

		return next, xsync.UpdateOp
	})
}

// Take atomically returns and removes the value at key.
func (s *Focus[K, V]) Take(key K) (V, bool) { return s.m.LoadAndDelete(key) }

// Swap atomically stores v for key and returns the previous value, if any.
// When loaded is false, prev is v (matching xsync.Map.LoadAndStore).
func (s *Focus[K, V]) Swap(key K, v V) (prev V, loaded bool) {
	return s.m.LoadAndStore(key, v)
}

// GetOrSet atomically returns the existing value for key if present, or stores
// and returns v otherwise.
func (s *Focus[K, V]) GetOrSet(key K, v V) (actual V, loaded bool) {
	return s.m.LoadOrStore(key, v)
}

// Range visits every entry. Concurrent mutation may cause missing or
// double-seen keys — weakly consistent, matching xsync.Map.Range. All is the
// iterator form; it supports break and early return.
func (s *Focus[K, V]) Range(fn func(key K, v V)) {
	s.m.Range(func(k K, v V) bool {
		fn(k, v)

		return true
	})
}

// All returns an iterator over every entry, so a plain range statement walks
// the table and break or return stops it — the thing Range's always-true
// callback cannot express:
//
//	for key, v := range tab.All() {
//	    if key == want {
//	        return v
//	    }
//	}
//
// Consistency matches xsync.Map.All: each key is visited at most once, and
// concurrent mutation may cause missing or double-seen keys.
func (s *Focus[K, V]) All() iter.Seq2[K, V] {
	return s.m.All()
}

// Clear removes every entry and shrinks the table back to its initial
// capacity. Concurrent inserts may repopulate while it runs.
func (s *Focus[K, V]) Clear() { s.m.Clear() }

// Len returns the approximate number of stored entries.
func (s *Focus[K, V]) Len() int { return s.m.Size() }
