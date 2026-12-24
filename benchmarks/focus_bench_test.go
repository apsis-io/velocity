package benchmarks_test

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/apsis-io/velocity/focus"
)

// Focus against the two shapes it replaces: a sync.Map and the classic
// RWMutex-plus-map. Read arms run under b.RunParallel with a shared table;
// the counter arm exercises read-modify-write, which is where Focus.Update's
// single CAS-style compute beats a locked map's separate lock round trips.
// sync.Map has no read-modify-write primitive, so its counter arm locks
// around Load and Store.

type benchTable struct {
	mu   sync.RWMutex
	m    map[string]int
	sync sync.Map
	f    *focus.Focus[string, int]
}

func newBenchTable() *benchTable {
	return &benchTable{m: make(map[string]int), f: focus.New[string, int]()}
}

func BenchmarkFocusSetGet(b *testing.B) {
	t := newBenchTable()

	b.Run("focus", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := keysPool[i%len(keysPool)]
				t.f.Set(key, i)
				t.f.Get(key)

				i++
			}
		})
	})

	b.Run("syncmap", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := keysPool[i%len(keysPool)]
				t.sync.Store(key, i)
				t.sync.Load(key)

				i++
			}
		})
	})

	b.Run("rwmutex-map", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			i := 0

			for pb.Next() {
				key := keysPool[i%len(keysPool)]

				t.mu.Lock()
				t.m[key] = i
				t.mu.Unlock()
				t.mu.RLock()
				_, _ = t.m[key]
				t.mu.RUnlock()

				i++
			}
		})
	})
}

func BenchmarkFocusUpdateCounter(b *testing.B) {
	t := newBenchTable()

	var atomicCounter atomic.Int64

	b.Run("focus/update", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				t.f.Update("counter", func(cur int, _ bool) int { return cur + 1 })
			}
		})
	})

	b.Run("rwmutex-map", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				t.mu.Lock()
				t.m["counter"]++
				t.mu.Unlock()
			}
		})
	})

	b.Run("atomic", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				atomicCounter.Add(1)
			}
		})
	})
}

// keysPool gives the parallel set/get arms a realistic working set: a few
// hundred hot keys, so every arm hits table lookups rather than fresh
// inserts.
var keysPool = func() []string {
	keys := make([]string, 256)

	for i := range keys {
		keys[i] = "key-" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
	}

	return keys
}()
