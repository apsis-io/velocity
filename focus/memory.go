package focus

import (
	"iter"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
)

// Memory is a Focus with a per-entry deadline: a concurrent, string-keyed cache
// that forgets via lazy expiry with no background sweeper goroutine. The zero
// value is not usable; construct with NewMemory or NewMemoryWithCap.
type Memory[V any] struct {
	m   *xsync.Map[string, memoryEntry[V]]
	ttl time.Duration

	// now is injectable so expiry is testable without sleeping. Nil means
	// time.Now.
	now func() time.Time
}

type memoryEntry[V any] struct {
	val      V
	expireAt time.Time // zero = never expires
}

// NewMemory creates a Memory whose entries expire ttl after they are Set.
// A ttl of zero or less means entries never expire (matching Focus).
func NewMemory[V any](ttl time.Duration) *Memory[V] {
	return &Memory[V]{m: xsync.NewMap[string, memoryEntry[V]](), ttl: ttl}
}

// NewMemoryWithCap creates a Memory with capacity for sizeHint entries, for
// a cache whose steady-state size is known before it fills.
func NewMemoryWithCap[V any](ttl time.Duration, sizeHint int) *Memory[V] {
	return &Memory[V]{
		m:   xsync.NewMap[string, memoryEntry[V]](xsync.WithPresize(sizeHint)),
		ttl: ttl,
	}
}

// SetClock overrides the time source for tests. Not safe to call concurrently
// with other methods.
func (s *Memory[V]) SetClock(now func() time.Time) { s.now = now }

func (s *Memory[V]) clock() time.Time {
	if s.now != nil {
		return s.now()
	}

	return time.Now()
}

// Get returns the value if present and not expired. An expired entry is deleted
// on read so the slot is reclaimed immediately without a background sweeper.
func (s *Memory[V]) Get(key string) (V, bool) {
	e, ok := s.m.Load(key)
	if !ok {
		var zero V

		return zero, false
	}

	if s.expired(e) {
		s.m.Delete(key)

		var zero V

		return zero, false
	}

	return e.val, true
}

// Set stores a value, starting its TTL now.
func (s *Memory[V]) Set(key string, v V) {
	e := memoryEntry[V]{val: v}
	if s.ttl > 0 {
		e.expireAt = s.clock().Add(s.ttl)
	}

	s.m.Store(key, e)
}

// Delete removes a key regardless of expiry.
func (s *Memory[V]) Delete(key string) { s.m.Delete(key) }

// Range visits every live entry. Expired entries are skipped without deleting.
func (s *Memory[V]) Range(fn func(key string, v V)) {
	s.m.Range(func(k string, e memoryEntry[V]) bool {
		if !s.expired(e) {
			fn(k, e.val)
		}

		return true
	})
}

// All returns an iterator over every live entry, matching Focus.All: a plain
// range statement walks the cache and break or return stops it. Expired
// entries are skipped without deleting.
func (s *Memory[V]) All() iter.Seq2[string, V] {
	return func(yield func(string, V) bool) {
		for k, e := range s.m.All() {
			if s.expired(e) {
				continue
			}

			if !yield(k, e.val) {
				return
			}
		}
	}
}

// Clear removes every entry and shrinks the table back to its initial
// capacity.
func (s *Memory[V]) Clear() { s.m.Clear() }

// Len counts entries that are still live.
func (s *Memory[V]) Len() int {
	var n int

	s.Range(func(string, V) { n++ })

	return n
}

func (s *Memory[V]) expired(e memoryEntry[V]) bool {
	return !e.expireAt.IsZero() && s.clock().After(e.expireAt)
}
