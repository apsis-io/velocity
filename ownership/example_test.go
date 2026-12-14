package ownership_test

import (
	"fmt"
	"slices"

	"github.com/apsis-io/velocity/mem"
	"github.com/apsis-io/velocity/ownership"
)

func ExampleOwner_View() {
	owner, _ := ownership.New([]int{1, 2, 3})
	defer owner.Release()

	sum, _ := owner.View(func(values []int) (int, error) {
		total := 0
		for _, value := range values {
			total += value
		}

		return total, nil
	})
	fmt.Println(sum)
	// Output: 6
}

func ExampleOwner_Mutate() {
	owner := ownership.Own(3)
	defer owner.Release()

	_ = owner.WithWrite(func(value *int) error {
		*value *= 2
		return nil
	})
	value, _ := owner.View(func(value int) (int, error) { return value, nil })
	fmt.Println(value)
	// Output: 6
}

func ExampleOwner_IntoShared() {
	owner := ownership.Own("velocity")

	shared, _ := owner.IntoShared()
	defer shared.Release()

	clone, _ := shared.Clone()
	defer clone.Release()

	length, _ := clone.View(func(value string) (int, error) { return len(value), nil })
	fmt.Println(length)
	// Output: 8
}

func ExampleOwner_Snapshot() {
	owner, _ := ownership.New(
		[]int{1, 2},
		ownership.WithClone(func(value []int) ([]int, error) { return slices.Clone(value), nil }),
	)
	defer owner.Release()

	snapshot, _ := owner.Snapshot()
	snapshot[0] = 9
	fmt.Println(snapshot)
	// Output: [9 2]
}

func ExampleNewFrozen_memRO() {
	backing := []byte("alpha=1;beta=2")
	recycled := false

	// Frozen[mem.RO] pairs lifetime enforcement (backing is recycled only after
	// every reader releases) with byte immutability (readers cannot write through mem.RO).
	frozen, _ := ownership.NewFrozen(
		mem.B(backing),
		ownership.WithDrop(func(mem.RO) error {
			clear(backing)

			recycled = true

			return nil
		}),
	)

	reader2, _ := frozen.Clone()

	val, _ := frozen.View(func(r mem.RO) (int64, error) {
		_, after, _ := mem.Cut(r, mem.S("beta="))

		return mem.ParseInt(after, 10, 64)
	})
	_ = frozen.Release()

	fmt.Println("val:", val, "recycled-after-first:", recycled)

	_ = reader2.WithRead(func(r mem.RO) error {
		fmt.Println("len:", r.Len())

		return nil
	})
	_ = reader2.Release()

	fmt.Println("recycled-after-last:", recycled)
	// Output:
	// val: 2 recycled-after-first: false
	// len: 14
	// recycled-after-last: true
}
