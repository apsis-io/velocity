package ownership

import (
	"context"
	"testing"
)

func TestOwnSpanDropIsOptIn(t *testing.T) {
	t.Parallel()

	c0 := Own(1)
	c1 := Own(2)

	// Without WithDrop: no Drop and no drop net armed.
	owned, err := OwnSpanMut(context.Background(), []*Owner[int]{c0, c1})
	if err != nil {
		t.Fatalf("OwnSpanMut: %v", err)
	}

	if owned.c.drop != nil || owned.c.netArg != nil {
		t.Fatal("OwnSpanMut without WithDrop must not install Drop or arm drop net")
	}

	// Map without WithDrop preserves no-Drop / no-net AND still transfers span teardown.
	mapped, err := owned.Map(func(ptrs []*int) (int, error) {
		*ptrs[0] += 10
		return *ptrs[0] + *ptrs[1], nil
	})
	if err != nil {
		t.Fatalf("Map: %v", err)
	}

	if mapped.c.drop != nil || mapped.c.netArg != nil {
		t.Fatal("Map of no-Drop OwnSpanMut without WithDrop must not install Drop or arm drop net")
	}

	if err := mapped.Close(); err != nil {
		t.Fatalf("mapped.Close: %v", err)
	}

	// Underlying cells were released by mapped.Close().
	if err := c0.WithWrite(func(v *int) error { *v += 1; return nil }); err != nil {
		t.Fatalf("c0 still locked after mapped.Close: %v", err)
	}

	// Opt-in WithDrop via OwnSpan DOES install Drop and arm the drop net.
	span := NewSpan()
	_ = SpanWriteOwner(span, c0)
	_ = SpanWriteOwner(span, c1)

	withDrop, err := OwnSpan(context.Background(), span, func() (struct{}, error) {
		return struct{}{}, nil
	}, WithDrop(func(struct{}) error {
		return nil
	}))
	if err != nil {
		t.Fatalf("OwnSpan(WithDrop): %v", err)
	}

	if withDrop.c.drop == nil || withDrop.c.netArg == nil {
		t.Fatal("OwnSpan with WithDrop must install Drop and arm drop net")
	}

	if err := withDrop.Close(); err != nil {
		t.Fatalf("withDrop.Close: %v", err)
	}
}
