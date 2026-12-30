package focus

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixedClock(t time.Time) func() time.Time { return func() time.Time { return t } }

func TestMemory_EntrySurvivesUntilItsDeadline(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	m := NewMemory[string, string](time.Minute)
	m.SetClock(fixedClock(base))
	m.Set("k", "v")

	m.SetClock(fixedClock(base.Add(59 * time.Second)))

	if got, ok := m.Get("k"); !ok || got != "v" {
		t.Errorf("entry expired early: got %q ok=%v", got, ok)
	}
}

func TestMemory_EntryIsGoneAfterItsDeadline(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	m := NewMemory[string, string](time.Minute)
	m.SetClock(fixedClock(base))
	m.Set("k", "v")

	m.SetClock(fixedClock(base.Add(61 * time.Second)))

	if _, ok := m.Get("k"); ok {
		t.Error("entry outlived its TTL")
	}
}

func TestMemory_ExpiredEntryIsDeletedOnRead(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	m := NewMemory[string, string](time.Minute)
	m.SetClock(fixedClock(base))
	m.Set("k", "v")

	m.SetClock(fixedClock(base.Add(2 * time.Minute)))
	_, _ = m.Get("k")

	m.SetClock(fixedClock(base.Add(2 * time.Minute)))

	if n := m.Len(); n != 0 {
		t.Errorf("Len = %d after reading an expired key, want 0", n)
	}
}

func TestMemory_LenCountsOnlyLiveEntries(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	m := NewMemory[string, int](time.Minute)
	m.SetClock(fixedClock(base))
	m.Set("old", 1)

	m.SetClock(fixedClock(base.Add(90 * time.Second)))
	m.Set("new", 2)

	if n := m.Len(); n != 1 {
		t.Errorf("Len = %d, want 1", n)
	}
}

func TestMemory_ZeroTTLNeverExpires(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	m := NewMemory[string, string](0)
	m.SetClock(fixedClock(base))
	m.Set("k", "v")

	m.SetClock(fixedClock(base.Add(1000 * time.Hour)))

	if _, ok := m.Get("k"); !ok {
		t.Error("a zero TTL expired an entry")
	}
}

func TestMemory_RangeSkipsExpired(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	m := NewMemory[string, int](time.Minute)
	m.SetClock(fixedClock(base))
	m.Set("old", 1)
	m.SetClock(fixedClock(base.Add(90 * time.Second)))
	m.Set("new", 2)

	seen := map[string]int{}

	m.Range(func(k string, v int) { seen[k] = v })

	if _, ok := seen["old"]; ok {
		t.Error("Range yielded an expired entry")
	}

	if seen["new"] != 2 {
		t.Errorf("Range missed the live entry: %+v", seen)
	}
}

func TestMemory_LRUEvictsLeastRecentlyUsed(t *testing.T) {
	m := NewMemory[string, int](0, WithLRU(2))
	m.Set("a", 1)
	m.Set("b", 2)

	// Touch "a" so "b" becomes least-recently-used.
	if v, ok := m.Get("a"); !ok || v != 1 {
		t.Fatalf("Get(a) = %d, %v, want 1, true", v, ok)
	}

	m.Set("c", 3)

	if _, ok := m.Get("b"); ok {
		t.Error("expected LRU key b to be evicted")
	}

	if v, ok := m.Get("a"); !ok || v != 1 {
		t.Errorf("Get(a) = %d, %v, want 1, true", v, ok)
	}

	if v, ok := m.Get("c"); !ok || v != 3 {
		t.Errorf("Get(c) = %d, %v, want 3, true", v, ok)
	}
}

func TestMemory_LRUOverwritePromotesWithoutEvicting(t *testing.T) {
	var evicted []string

	m := NewMemory[string, int](0, WithLRU(2), WithSizeHint(16))
	m.SetOnEvict(func(k string, _ int) { evicted = append(evicted, k) })

	m.Set("a", 1)
	m.Set("b", 2)
	m.Set("a", 10) // promote "a" without increasing Len or firing onEvict
	m.Set("c", 3)

	if len(evicted) != 1 || evicted[0] != "b" {
		t.Fatalf("evicted = %v, want [b]", evicted)
	}

	if v, ok := m.Get("a"); !ok || v != 10 {
		t.Errorf("Get(a) = %d, %v, want 10, true", v, ok)
	}
}

func TestMemory_LRUAndTTLCombined(t *testing.T) {
	base := time.Unix(1_000_000, 0)

	var evicted []string

	m := NewMemory[string, int](time.Minute, WithLRU(3))
	m.SetClock(fixedClock(base))
	m.SetOnEvict(func(k string, _ int) { evicted = append(evicted, k) })

	m.Set("a", 1)
	m.Set("b", 2)

	m.SetClock(fixedClock(base.Add(30 * time.Second)))
	m.Set("c", 3)

	// "a" and "b" expire; "c" is still live.
	m.SetClock(fixedClock(base.Add(61 * time.Second)))

	if _, ok := m.Get("a"); ok {
		t.Error("expected a to be expired")
	}

	if n := m.Len(); n != 1 {
		t.Errorf("Len = %d, want 1 live entry", n)
	}

	if got, ok := m.Get("c"); !ok || got != 3 {
		t.Errorf("Get(c) = %d, %v, want 3, true", got, ok)
	}

	if len(evicted) != 1 || evicted[0] != "a" {
		t.Errorf("evicted = %v, want [a]", evicted)
	}
}

func TestMemory_SetWithTTLOverridesDefault(t *testing.T) {
	base := time.Unix(1_000_000, 0)

	for _, tc := range []struct {
		name string
		opts []MemoryOption
	}{
		{name: "unbounded"},
		{name: "lru", opts: []MemoryOption{WithLRU(4)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMemory[string, string](time.Hour, tc.opts...)
			m.SetClock(fixedClock(base))
			m.SetWithTTL("short", "s", 10*time.Second)
			m.SetWithTTL("never", "n", 0)
			m.Set("default", "d")

			m.SetClock(fixedClock(base.Add(11 * time.Second)))

			if _, ok := m.Get("short"); ok {
				t.Error("short TTL entry should have expired")
			}

			if _, ok := m.Get("default"); !ok {
				t.Error("default TTL entry should still be live")
			}

			m.SetClock(fixedClock(base.Add(2 * time.Hour)))

			if _, ok := m.Get("default"); ok {
				t.Error("default TTL entry should have expired")
			}

			if v, ok := m.Get("never"); !ok || v != "n" {
				t.Errorf("never-expiring entry missing: %q %v", v, ok)
			}
		})
	}
}

func TestMemory_LRUCapOneAndDeleteClearNoEvict(t *testing.T) {
	var evicted []string

	m := NewMemory[string, int](0, WithLRU(1))
	m.SetOnEvict(func(k string, _ int) { evicted = append(evicted, k) })

	m.Set("a", 1)
	m.Set("b", 2)
	m.Delete("b")
	m.Set("c", 3)
	m.Clear()

	if n := m.Len(); n != 0 {
		t.Errorf("Len after Clear = %d, want 0", n)
	}

	if len(evicted) != 1 || evicted[0] != "a" {
		t.Errorf("evicted = %v, want [a] (Delete and Clear must not fire onEvict)", evicted)
	}

	m.Set("d", 4)

	if v, ok := m.Get("d"); !ok || v != 4 {
		t.Errorf("Get(d) after Clear = %d, %v, want 4, true", v, ok)
	}
}

func TestMemory_LRUOnEvictRunsOutsideLockAndRangeAllReentrant(t *testing.T) {
	m := NewMemory[string, int](0, WithLRU(2))
	m.SetOnEvict(func(_ string, _ int) {
		// Re-entering Memory would deadlock if the lock were still held.
		_ = m.Len()
	})

	m.Set("a", 1)
	m.Set("b", 2)
	m.Set("c", 3) // triggers onEvict

	seen := map[string]int{}

	m.Range(func(k string, v int) {
		seen[k] = v
		_, _ = m.Get(k)
	})

	if len(seen) != 2 || seen["b"] != 2 || seen["c"] != 3 {
		t.Errorf("Range seen = %v, want b=2,c=3", seen)
	}

	count := 0

	for k := range m.All() {
		count++

		m.Delete(k)
	}

	if count != 2 || m.Len() != 0 {
		t.Errorf("All count=%d Len=%d, want 2 and 0", count, m.Len())
	}
}

func TestMemory_LRURangeSkipsExpired(t *testing.T) {
	base := time.Unix(1_000_000, 0)
	m := NewMemory[string, int](time.Minute, WithLRU(4))
	m.SetClock(fixedClock(base))
	m.Set("old", 1)
	m.SetClock(fixedClock(base.Add(90 * time.Second)))
	m.Set("new", 2)

	seen := map[string]int{}

	m.Range(func(k string, v int) { seen[k] = v })

	if _, ok := seen["old"]; ok {
		t.Error("Range yielded an expired entry")
	}

	if seen["new"] != 2 {
		t.Errorf("Range missed live entry: %+v", seen)
	}
}

func TestMemory_UnboundedOnEvictFiresOnceConcurrently(t *testing.T) {
	base := time.Unix(1_000_000, 0)

	var evictions atomic.Int64

	m := NewMemory[string, int](time.Minute)
	m.SetClock(fixedClock(base))
	m.SetOnEvict(func(_ string, _ int) { evictions.Add(1) })
	m.Set("k", 42)

	m.SetClock(fixedClock(base.Add(2 * time.Minute)))

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_, _ = m.Get("k")
		})
	}

	wg.Wait()

	if got := evictions.Load(); got != 1 {
		t.Errorf("onEvict called %d times, want 1", got)
	}
}

func TestMemory_LRUConcurrentStress(t *testing.T) {
	m := NewMemory[string, int](50*time.Millisecond, WithLRU(32))

	var evicted atomic.Int64

	m.SetOnEvict(func(_ string, _ int) { evicted.Add(1) })

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				k := fmt.Sprintf("k-%d", (g*17+i)%64)
				m.Set(k, i)
				_, _ = m.Get(k)

				if i%10 == 0 {
					m.Delete(k)
				}

				if i%25 == 0 {
					_ = m.Len()
				}
			}
		})
	}

	wg.Wait()

	if n := m.Len(); n > 32 {
		t.Errorf("Len = %d exceeds LRU maxEntries 32", n)
	}
}
