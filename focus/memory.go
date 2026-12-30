package focus

import (
	"container/list"
	"iter"
	"time"

	"github.com/apsis-io/velocity/nexty"
	"github.com/puzpuzpuz/xsync/v4"
)

// MemoryOption configures a Memory cache created with NewMemory.
type MemoryOption func(*memoryConfig)

type memoryConfig struct {
	sizeHint   int
	maxEntries int
}

// WithSizeHint presizes the backing map when the steady-state size is known.
// It is a capacity hint, not an eviction bound; use WithLRU to cap entries.
func WithSizeHint(sizeHint int) MemoryOption {
	return func(c *memoryConfig) { c.sizeHint = sizeHint }
}

// WithLRU bounds the cache to at most maxEntries entries, evicting the
// least-recently-used entry on insert when full. A value of zero or less
// leaves the cache unbounded (backed by lock-free xsync.Map).
func WithLRU(maxEntries int) MemoryOption {
	return func(c *memoryConfig) { c.maxEntries = maxEntries }
}

// Memory is a Focus with optional per-entry TTL and optional bounded LRU
// eviction: a concurrent, comparable-keyed cache that expires lazily with no
// background sweeper goroutine. The zero value is not usable; construct with
// NewMemory or NewMemoryWithCap.
//
// Without WithLRU, Memory uses a lock-free xsync.Map. With WithLRU, Memory
// maintains an O(1) doubly linked list under a mutex; callbacks registered via
// SetOnEvict always run outside the lock.
type Memory[K comparable, V any] struct {
	m   *xsync.Map[K, memoryEntry[V]]
	ttl time.Duration

	// LRU state (non-nil lruList iff bounded LRU mode is enabled).
	maxEntries int
	lruMu      nexty.Mutex
	lruMap     map[K]*list.Element
	lruList    *list.List

	// now is injectable so expiry is testable without sleeping. Nil means
	// time.Now.
	now func() time.Time

	// onEvict is called outside any lock when an entry is evicted by LRU
	// capacity or lazy expiry (never on explicit Delete, Clear, or overwrite).
	onEvict func(key K, v V)
}

type memoryEntry[V any] struct {
	val      V
	expireAt time.Time // zero = never expires
}

type lruEntry[K comparable, V any] struct {
	key      K
	val      V
	expireAt time.Time // zero = never expires
}

// NewMemory creates a Memory whose entries expire ttl after they are Set.
// A ttl of zero or less means entries never expire (matching Focus). Pass
// WithLRU to combine TTL expiry with a bounded LRU capacity (or use ttl=0 with
// WithLRU for a pure LRU cache).
func NewMemory[K comparable, V any](ttl time.Duration, opts ...MemoryOption) *Memory[K, V] {
	var cfg memoryConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	mem := &Memory[K, V]{ttl: ttl}

	if cfg.maxEntries > 0 {
		initialCap := 0
		if cfg.sizeHint > 0 {
			initialCap = min(cfg.sizeHint, cfg.maxEntries)
		}

		mem.maxEntries = cfg.maxEntries
		mem.lruMap = make(map[K]*list.Element, initialCap)
		mem.lruList = list.New()

		return mem
	}

	if cfg.sizeHint > 0 {
		mem.m = xsync.NewMap[K, memoryEntry[V]](xsync.WithPresize(cfg.sizeHint))
	} else {
		mem.m = xsync.NewMap[K, memoryEntry[V]]()
	}

	return mem
}

// NewMemoryWithCap creates a Memory with capacity for sizeHint entries, for
// a cache whose steady-state size is known before it fills.
func NewMemoryWithCap[K comparable, V any](ttl time.Duration, sizeHint int) *Memory[K, V] {
	return NewMemory[K, V](ttl, WithSizeHint(sizeHint))
}

// SetClock overrides the time source for tests. Not safe to call concurrently
// with other methods.
func (s *Memory[K, V]) SetClock(now func() time.Time) { s.now = now }

// SetOnEvict registers a callback invoked after an entry is evicted due to LRU
// capacity or lazy expiry. It is never called on explicit Delete, Clear, or
// overwriting an existing key, and it always runs outside the cache lock. Not
// safe to call concurrently with other methods.
func (s *Memory[K, V]) SetOnEvict(fn func(key K, v V)) { s.onEvict = fn }

func (s *Memory[K, V]) clock() time.Time {
	if s.now != nil {
		return s.now()
	}

	return time.Now()
}

func (s *Memory[K, V]) deadline(ttl time.Duration) time.Time {
	if ttl <= 0 {
		return time.Time{}
	}

	return s.clock().Add(ttl)
}

// Get returns the value if present and not expired. An expired entry is deleted
// on read so the slot is reclaimed immediately without a background sweeper.
// When LRU is enabled, a cache hit promotes the key to most-recently-used.
func (s *Memory[K, V]) Get(key K) (V, bool) {
	if s.lruList != nil {
		return s.getLRU(key)
	}

	e, ok := s.m.Load(key)
	if !ok {
		var zero V

		return zero, false
	}

	now := s.clock()
	if s.expired(e.expireAt, now) {
		var (
			evicted  V
			didEvict bool
		)

		s.m.Compute(key, func(cur memoryEntry[V], loaded bool) (memoryEntry[V], xsync.ComputeOp) {
			if !loaded || !s.expired(cur.expireAt, now) {
				return cur, xsync.CancelOp
			}

			evicted = cur.val
			didEvict = true

			return cur, xsync.DeleteOp
		})

		if didEvict && s.onEvict != nil {
			s.onEvict(key, evicted)
		}

		var zero V

		return zero, false
	}

	return e.val, true
}

func (s *Memory[K, V]) getLRU(key K) (V, bool) {
	s.lruMu.Lock()

	elem, ok := s.lruMap[key]
	if !ok {
		s.lruMu.Unlock()

		var zero V

		return zero, false
	}

	entry := elem.Value.(lruEntry[K, V])
	if s.expired(entry.expireAt, s.clock()) {
		s.lruList.Remove(elem)
		delete(s.lruMap, key)
		s.lruMu.Unlock()

		if s.onEvict != nil {
			s.onEvict(entry.key, entry.val)
		}

		var zero V

		return zero, false
	}

	s.lruList.MoveToFront(elem)
	s.lruMu.Unlock()

	return entry.val, true
}

// Set stores a value, starting the cache's default TTL now.
// When LRU is enabled, the key becomes most-recently-used and the
// least-recently-used entry is evicted if inserting exceeds maxEntries.
func (s *Memory[K, V]) Set(key K, v V) {
	s.SetWithTTL(key, v, s.ttl)
}

// SetWithTTL stores a value with an explicit per-entry TTL. A ttl of zero or
// less means the entry never expires.
func (s *Memory[K, V]) SetWithTTL(key K, v V, ttl time.Duration) {
	expireAt := s.deadline(ttl)

	if s.lruList != nil {
		s.setLRU(key, v, expireAt)

		return
	}

	s.m.Store(key, memoryEntry[V]{val: v, expireAt: expireAt})
}

func (s *Memory[K, V]) setLRU(key K, v V, expireAt time.Time) {
	var (
		evicted  lruEntry[K, V]
		didEvict bool
	)

	s.lruMu.Lock()

	if elem, ok := s.lruMap[key]; ok {
		elem.Value = lruEntry[K, V]{key: key, val: v, expireAt: expireAt}
		s.lruList.MoveToFront(elem)
		s.lruMu.Unlock()

		return
	}

	elem := s.lruList.PushFront(lruEntry[K, V]{key: key, val: v, expireAt: expireAt})
	s.lruMap[key] = elem

	if s.lruList.Len() > s.maxEntries {
		tail := s.lruList.Back()
		evicted = tail.Value.(lruEntry[K, V])
		s.lruList.Remove(tail)
		delete(s.lruMap, evicted.key)

		didEvict = true
	}

	s.lruMu.Unlock()

	if didEvict && s.onEvict != nil {
		s.onEvict(evicted.key, evicted.val)
	}
}

// Delete removes a key regardless of expiry. Does not invoke onEvict.
func (s *Memory[K, V]) Delete(key K) {
	if s.lruList != nil {
		s.lruMu.Lock()

		if elem, ok := s.lruMap[key]; ok {
			s.lruList.Remove(elem)
			delete(s.lruMap, key)
		}

		s.lruMu.Unlock()

		return
	}

	s.m.Delete(key)
}

// Range visits every live entry. Expired entries are skipped without deleting.
// Iteration does not alter LRU recency order and callbacks may safely call back
// into Memory.
func (s *Memory[K, V]) Range(fn func(key K, v V)) {
	if s.lruList != nil {
		for k, v := range s.snapshotLRU() {
			fn(k, v)
		}

		return
	}

	now := s.clock()

	s.m.Range(func(k K, e memoryEntry[V]) bool {
		if !s.expired(e.expireAt, now) {
			fn(k, e.val)
		}

		return true
	})
}

// All returns an iterator over every live entry, matching Focus.All: a plain
// range statement walks the cache and break or return stops it. Expired
// entries are skipped without deleting. Iteration does not alter LRU recency
// order and the loop body may safely call back into Memory.
func (s *Memory[K, V]) All() iter.Seq2[K, V] {
	if s.lruList != nil {
		return s.snapshotLRU()
	}

	return func(yield func(K, V) bool) {
		now := s.clock()

		for k, e := range s.m.All() {
			if s.expired(e.expireAt, now) {
				continue
			}

			if !yield(k, e.val) {
				return
			}
		}
	}
}

func (s *Memory[K, V]) snapshotLRU() iter.Seq2[K, V] {
	s.lruMu.Lock()

	now := s.clock()
	items := make([]lruEntry[K, V], 0, len(s.lruMap))

	for elem := s.lruList.Front(); elem != nil; elem = elem.Next() {
		entry := elem.Value.(lruEntry[K, V])
		if !s.expired(entry.expireAt, now) {
			items = append(items, entry)
		}
	}

	s.lruMu.Unlock()

	return func(yield func(K, V) bool) {
		for _, item := range items {
			if !yield(item.key, item.val) {
				return
			}
		}
	}
}

// Clear removes every entry and resets capacity. Does not invoke onEvict.
func (s *Memory[K, V]) Clear() {
	if s.lruList != nil {
		s.lruMu.Lock()
		clear(s.lruMap)
		s.lruList.Init()
		s.lruMu.Unlock()

		return
	}

	s.m.Clear()
}

// Len counts entries that are still live.
func (s *Memory[K, V]) Len() int {
	if s.lruList != nil {
		s.lruMu.Lock()

		now := s.clock()
		n := 0

		for elem := s.lruList.Front(); elem != nil; elem = elem.Next() {
			entry := elem.Value.(lruEntry[K, V])
			if !s.expired(entry.expireAt, now) {
				n++
			}
		}

		s.lruMu.Unlock()

		return n
	}

	var n int

	s.Range(func(K, V) { n++ })

	return n
}

func (s *Memory[K, V]) expired(expireAt, now time.Time) bool {
	return !expireAt.IsZero() && now.After(expireAt)
}
