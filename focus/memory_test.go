package focus

import (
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
