package ownership_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/apsis-io/velocity/ownership"
)

func BenchmarkShardsSingleMutate(b *testing.B) {
	shards := ownership.NewShards(make([]int, 16)...)
	defer func() { _ = shards.Release() }()

	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := shards.Mutate(ctx, 0, func(v *int) (int, error) {
			*v++
			return *v, nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkShardsSpanMut2(b *testing.B) {
	shards := ownership.NewShards(make([]int, 16)...)
	defer func() { _ = shards.Release() }()

	ctx := context.Background()
	indices := []int{0, 1}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := shards.SpanMut(ctx, indices, func(ptrs []*int) (int, error) {
			*ptrs[0]--
			*ptrs[1]++

			return 0, nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkShardsSpanMut8(b *testing.B) {
	shards := ownership.NewShards(make([]int, 16)...)
	defer func() { _ = shards.Release() }()

	ctx := context.Background()
	indices := []int{0, 1, 2, 3, 4, 5, 6, 7}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := shards.SpanMut(ctx, indices, func(ptrs []*int) (int, error) {
			for _, p := range ptrs {
				*p++
			}

			return 0, nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkShardsParallelMixedWithSpans(b *testing.B) {
	const numShards = 16

	shards := ownership.NewShards(make([]int, numShards)...)
	defer func() { _ = shards.Release() }()

	ctx := context.Background()

	var counter atomic.Uint64

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		id := counter.Add(1)
		n := uint64(0)

		for pb.Next() {
			n++
			if n%64 == 0 {
				a := int((id + n) % numShards)

				c := (a + 1) % numShards
				if _, err := shards.SpanMut(ctx, []int{a, c}, func(ptrs []*int) (int, error) {
					*ptrs[0]--
					*ptrs[1]++

					return 0, nil
				}, ownership.WithBackfill(2)); err != nil {
					b.Error(err)
					return
				}

				continue
			}

			idx := int((id + n) % numShards)
			if _, err := shards.Mutate(ctx, idx, func(v *int) (int, error) {
				*v++
				return *v, nil
			}); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
