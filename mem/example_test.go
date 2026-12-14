package mem_test

import (
	"context"
	"fmt"

	"github.com/apsis-io/velocity/async"
	"github.com/apsis-io/velocity/mem"
	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/pool"
)

func ExampleRO() {
	raw := []byte("host=api.example.com;port=8443")

	for pair := range mem.SplitSeq(mem.B(raw), mem.S(";")) {
		k, v, ok := mem.Cut(pair, mem.S("="))
		if !ok {
			continue
		}

		if k.EqualString("port") {
			port, _ := mem.ParseUint(v, 10, 16)
			fmt.Printf("%s=%d\n", k.StringCopy(), port)
		} else {
			fmt.Printf("%s=%s\n", k.StringCopy(), v.StringCopy())
		}
	}
	// Output:
	// host=api.example.com
	// port=8443
}

func ExampleRW_SplitAt() {
	buf := mem.AllocRW(8)
	left, right := buf.SplitAt(4)

	left.CopyFrom(mem.S("head"))
	right.CopyFrom(mem.S("tail"))

	fmt.Println(buf.RO().StringCopy())
	// Output:
	// headtail
}

func ExampleRW_Chunks() {
	ctx := context.Background()

	bufPool := pool.Must(pool.New(pool.Config[[]byte]{
		New: func(context.Context) ([]byte, error) { return make([]byte, 12), nil },
		Max: 2,
	}))
	defer bufPool.Close()

	// Scope unwinds the pool checkout on any early failure; Disarm transfers
	// responsibility to Frozen's Drop once publishing succeeds.
	scope := ownership.NewScope()
	defer scope.Close()

	// Checkout a pooled buffer, split it into capacity-capped disjoint chunks
	// via mem.RW.Chunks, and fill them concurrently with async.Runner.
	checkout, err := bufPool.Get(ctx)
	if err != nil {
		return
	}

	if err := scope.OwnCloser(checkout); err != nil {
		_ = checkout.Release()
		return
	}

	raw, err := checkout.Value()
	if err != nil {
		return
	}

	var chunks []mem.RW
	for chunk := range mem.NewRW(raw).Chunks(4) {
		chunks = append(chunks, chunk)
	}

	type work struct {
		dst mem.RW
		tag string
	}

	items := []work{
		{dst: chunks[0], tag: "A=1;"},
		{dst: chunks[1], tag: "B=2;"},
		{dst: chunks[2], tag: "C=3;"},
	}

	run := async.Must(async.New(async.Limited(3)))
	if err := run.ForEach(ctx, items, func(_ context.Context, w work) error {
		w.dst.CopyFrom(mem.S(w.tag))

		return nil
	}); err != nil {
		return
	}

	// Freeze the filled bytes as Frozen[mem.RO]: readers cannot mutate the buffer,
	// and Drop returns the checkout to bufPool once the last reader releases.
	published, err := ownership.NewFrozen(
		mem.B(raw),
		ownership.WithDrop(func(mem.RO) error { return checkout.Release() }),
	)
	if err != nil {
		return
	}

	scope.Disarm()

	defer published.Release()

	_ = published.WithRead(func(r mem.RO) error {
		fmt.Println("payload:", r.StringCopy())

		return nil
	})
	// Output:
	// payload: A=1;B=2;C=3;
}
