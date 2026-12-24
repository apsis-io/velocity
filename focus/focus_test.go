package focus_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/apsis-io/velocity/async"
	"github.com/apsis-io/velocity/focus"
)

func TestFocus_SetGetDeleteTakeLen(t *testing.T) {
	f := focus.New[string, int]()
	if _, ok := f.Get("missing"); ok {
		t.Fatal("Get on empty returned ok=true")
	}

	f.Set("a", 1)

	if v, ok := f.Get("a"); !ok || v != 1 {
		t.Fatalf("Get a = %d,%v want 1,true", v, ok)
	}

	if f.Len() != 1 {
		t.Fatalf("Len = %d want 1", f.Len())
	}

	f.Delete("a")

	if _, ok := f.Get("a"); ok {
		t.Fatal("Get after Delete returned ok=true")
	}

	f.Set("b", 5)

	if v, ok := f.Take("b"); !ok || v != 5 {
		t.Fatalf("Take b = %d,%v want 5,true", v, ok)
	}

	if _, ok := f.Get("b"); ok {
		t.Fatal("Take did not remove the key")
	}
}

func TestFocus_UpdateAtomic(t *testing.T) {
	f := focus.New[string, int]()

	const goroutines, perG = 16, 500

	var g async.Group
	for range goroutines {
		if err := g.Go(func() {
			for range perG {
				f.Update("counter", func(cur int, _ bool) int { return cur + 1 })
			}
		}); err != nil {
			t.Fatalf("group go: %v", err)
		}
	}

	g.Wait()

	if v, _ := f.Get("counter"); v != goroutines*perG {
		t.Fatalf("counter = %d want %d (lost updates)", v, goroutines*perG)
	}
}

func TestFocus_UpdateReportsLoaded(t *testing.T) {
	f := focus.New[string, int]()

	var firstOK, secondOK bool

	f.Update("k", func(_ int, ok bool) int {
		firstOK = ok

		return 10
	})

	f.Update("k", func(cur int, ok bool) int {
		secondOK = ok

		return cur + 1
	})

	if firstOK {
		t.Fatal("first Update saw ok=true for missing key")
	}

	if !secondOK {
		t.Fatal("second Update saw ok=false for present key")
	}
}

func TestFocus_Range(t *testing.T) {
	f := focus.New[string, string]()
	for i := range 10 {
		f.Set(fmt.Sprintf("k%d", i), "v")
	}

	n := 0

	f.Range(func(_ string, _ string) { n++ })

	if n != 10 {
		t.Fatalf("Range visited %d want 10", n)
	}
}

func TestFocus_UpdateAppendSliceNoDrop(t *testing.T) {
	f := focus.New[string, []int]()

	for i := range 8 {
		n := i

		f.Update("k", func(cur []int, _ bool) []int { return append(cur, n) })
	}

	got, ok := f.Take("k")
	if !ok || len(got) != 8 {
		t.Fatalf("got %v (len %d) ok=%v, want [0..7] len 8", got, len(got), ok)
	}

	for i, v := range got {
		if v != i {
			t.Fatalf("got[%d]=%d, want %d (lost appends after growth)", i, v, i)
		}
	}
}

func TestFocus_UpdateNoopReStoresStable(t *testing.T) {
	type bag map[string]int

	f := focus.New[string, bag]()
	f.Set("k", bag{"n": 1})

	got := f.Update("k", func(cur bag, _ bool) bag {
		return cur
	})
	if got["n"] != 1 {
		t.Fatalf("Update noop returned %+v", got)
	}

	if v, ok := f.Get("k"); !ok || v["n"] != 1 {
		t.Fatalf("Get after noop = %+v ok=%v", v, ok)
	}
}

func TestFocus_UpdateConcurrentAppendsNoDrop(t *testing.T) {
	f := focus.New[string, []int]()

	const G, P = 16, 50

	var g async.Group
	for gIdx := range G {
		if err := g.Go(func() {
			for p := range P {
				v := gIdx*P + p

				f.Update("k", func(cur []int, _ bool) []int { return append(cur, v) })
			}
		}); err != nil {
			t.Fatalf("group go: %v", err)
		}
	}

	g.Wait()

	got, _ := f.Take("k")
	if len(got) != G*P {
		t.Fatalf("concurrent appends dropped: stored len %d want %d", len(got), G*P)
	}
}

func TestFocus_Mutate(t *testing.T) {
	f := focus.New[string, map[string]bool]()
	f.Set("k", map[string]bool{"a": true, "b": true})

	f.Mutate("k", func(_ map[string]bool, ok bool) (map[string]bool, bool) {
		if !ok {
			t.Fatal("Mutate saw ok=false for a present key")
		}

		return map[string]bool{"b": true}, true
	})

	if v, ok := f.Get("k"); !ok || len(v) != 1 || !v["b"] {
		t.Fatalf("after keep=true: got %v ok=%v, want {b:true}", v, ok)
	}

	f.Mutate("k", func(map[string]bool, bool) (map[string]bool, bool) {
		return nil, false
	})

	if _, ok := f.Get("k"); ok {
		t.Error("keep=false must delete the key")
	}

	if f.Len() != 0 {
		t.Errorf("Len = %d after delete, want 0", f.Len())
	}

	f.Mutate("absent", func(cur map[string]bool, ok bool) (map[string]bool, bool) {
		if ok {
			t.Error("Mutate saw ok=true for an absent key")
		}

		return cur, false
	})

	if _, ok := f.Get("absent"); ok {
		t.Error("keep=false on an absent key must stay absent")
	}
}

// Mutate hands the removed value back, so an eviction can release a resource
// after the bucket lock is gone instead of inside fn.
func TestFocus_MutateReturnsRemovedValue(t *testing.T) {
	f := focus.New[string, []int]()
	f.Set("k", []int{1})

	got, ok := f.Mutate("k", func(cur []int, _ bool) ([]int, bool) { return append(cur, 2), true })
	if !ok || !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("keep=true returned %v ok=%v, want [1 2] true", got, ok)
	}

	if v, _ := f.Get("k"); !slices.Equal(v, []int{1, 2}) {
		t.Fatalf("stored value = %v, want [1 2]", v)
	}

	old, ok := f.Mutate("k", func([]int, bool) ([]int, bool) { return nil, false })
	if ok || !slices.Equal(old, []int{1, 2}) {
		t.Fatalf("delete returned %v ok=%v, want removed [1 2] false", old, ok)
	}

	if _, still := f.Get("k"); still {
		t.Fatal("delete did not remove the key")
	}

	old, ok = f.Mutate("absent", func(cur []int, _ bool) ([]int, bool) { return cur, false })
	if ok || old != nil {
		t.Fatalf("delete of an absent key returned %v ok=%v, want nil false", old, ok)
	}
}

// All is the range-over-func form of Range: break and return stop it.
func TestFocus_AllStopsOnBreak(t *testing.T) {
	f := focus.New[string, int]()

	for i := range 10 {
		f.Set(fmt.Sprintf("k%d", i), i)
	}

	// Iteration order is hash-dependent, so break unconditionally on the
	// first entry and count.
	visited := 0

	for range f.All() {
		visited++

		break
	}

	if visited != 1 {
		t.Fatalf("All visited %d entries after break, want 1", visited)
	}

	total := 0

	for _, v := range f.All() {
		total += v
	}

	if total != 45 {
		t.Fatalf("full walk summed %d, want 45", total)
	}
}

func TestFocus_ClearAndNewWithCap(t *testing.T) {
	f := focus.NewWithCap[string, int](1024)

	for i := range 100 {
		f.Set(fmt.Sprintf("k%d", i), i)
	}

	if f.Len() != 100 {
		t.Fatalf("Len = %d, want 100", f.Len())
	}

	f.Clear()

	if f.Len() != 0 {
		t.Fatalf("Len after Clear = %d, want 0", f.Len())
	}

	f.Set("a", 1)

	if v, ok := f.Get("a"); !ok || v != 1 {
		t.Fatalf("Get after Clear = %d,%v, want 1,true", v, ok)
	}
}

func TestMemory_AllClearAndCap(t *testing.T) {
	m := focus.NewMemoryWithCap[string, int](time.Hour, 64)

	for i := range 5 {
		m.Set(fmt.Sprintf("k%d", i), i)
	}

	total := 0

	for _, v := range m.All() {
		total += v
	}

	if total != 10 {
		t.Fatalf("All summed %d, want 10", total)
	}

	m.SetClock(func() time.Time { return time.Now().Add(2 * time.Hour) })

	visited := 0

	for range m.All() {
		visited++
	}

	if visited != 0 {
		t.Fatalf("All visited %d live entries after expiry, want 0", visited)
	}

	m.Clear()

	if m.Len() != 0 {
		t.Fatalf("Len after Clear = %d, want 0", m.Len())
	}
}

// Keys are any comparable type: ints ride xsync's detected-int hash path,
// and struct keys hash through maphash with value equality. The package was
// promoted string-keyed from an internal ancestor; this pins the widening.
func TestFocusNonStringKeys(t *testing.T) {
	f := focus.New[int, string]()
	f.Set(7, "seven")

	if v, ok := f.Get(7); !ok || v != "seven" {
		t.Fatalf("int key Get = %q,%v", v, ok)
	}

	type route struct{ Host, Path string }

	tab := focus.New[route, int]()
	tab.Set(route{"example.com", "/a"}, 1)

	if v, ok := tab.Get(route{"example.com", "/a"}); !ok || v != 1 {
		t.Fatalf("struct key Get = %d,%v, want 1,true", v, ok)
	}

	if _, ok := tab.Get(route{"example.com", "/b"}); ok {
		t.Fatal("a value-equal but distinct struct key matched")
	}

	if old, loaded := tab.Swap(route{"example.com", "/a"}, 2); !loaded || old != 1 {
		t.Fatalf("struct-key Swap = %d,%v", old, loaded)
	}
}
