package spanend

import (
	"context"
	"errors"

	"github.com/apsis-io/velocity/xray"
)

var cond bool

var tracer *xray.Tracer

func helper(*xray.Span) {}

func ender(*xray.Span) {}

// The shape the whole package exists for: the span is dropped on the early
// return that sits between the start and the deferred end.
func earlyReturn(ctx context.Context) error {
	_, sp := tracer.Start(ctx, "op") // want "span returned by xray.Tracer.Start is not ended on all paths"
	if err := do(ctx); err != nil {
		return err // want "this return statement may be reached without ending the span started on line [0-9]+"
	}
	defer sp.End()

	return nil
}

// The fix: defer first, branch second.
func deferFirst(ctx context.Context) error {
	_, sp := tracer.Start(ctx, "op")
	defer sp.End()

	if err := do(ctx); err != nil {
		return err
	}

	return nil
}

// End on every branch is fine.
func endedOnBothBranches(ctx context.Context) error {
	_, sp := tracer.Start(ctx, "op")

	if cond {
		sp.End()

		return nil
	}

	sp.End()

	return do(ctx)
}

// One branch ends, the other returns without ending.
func endedOnOneBranch(ctx context.Context) error {
	_, sp := tracer.Start(ctx, "op") // want "span returned by xray.Tracer.Start is not ended on all paths"

	if cond {
		sp.End()

		return nil
	}

	return do(ctx) // want "this return statement may be reached without ending the span started on line [0-9]+"
}

// A dropped span is the documented fire-and-forget shape.
func droppedSpan(ctx context.Context) {
	_, _ = tracer.Start(ctx, "op")
}

// Passing the span to a helper may be its ending: responsibility moved with
// it, so the conservative check stays quiet.
func spanPassedOn(ctx context.Context) {
	_, sp := tracer.Start(ctx, "op")
	helper(sp)
}

// A span returned from a named result is also a moved responsibility.
func spanReturned(ctx context.Context) (context.Context, *xray.Span) {
	return tracer.Start(ctx, "op")
}

// Context, SetError, and AddAttrs use the span without ending it.
func onlyConfigured(ctx context.Context) error {
	_, sp := tracer.Start(ctx, "op") // want "span returned by xray.Tracer.Start is not ended on all paths"
	sp.SetError(errors.New("boom"))
	sp.AddAttrs(xray.Attr{Key: "k", Value: "v"})
	_ = sp.Context()

	return do(ctx) // want "this return statement may be reached without ending the span started on line [0-9]+"
}

// End inside a loop that provably runs at least once covers every path.
func endedInCountedLoop(ctx context.Context) {
	_, sp := tracer.Start(ctx, "op")

	for range 3 {
		sp.End()
	}
}

// A loop whose iteration count depends on a value at runtime may run zero
// times, so the span can still reach the function's end unended — the
// synthetic return at the closing brace is that path.
func endedInRuntimeLoop(ctx context.Context, n int) {
	_, sp := tracer.Start(ctx, "op") // want "span returned by xray.Tracer.Start is not ended on all paths"

	for range n {
		sp.End()
	}
} // want "this return statement may be reached without ending the span started on line [0-9]+"

// Ending from a spawned goroutine is a mention: the walk descends into the
// closure when counting uses, even though the closure is analyzed on its own.
func endedInClosure(ctx context.Context) {
	_, sp := tracer.Start(ctx, "op")

	go func() {
		sp.End()
	}()
}

// A span started inside a closure is that closure's obligation.
func startedInClosure(ctx context.Context) {
	func() {
		_, sp := tracer.Start(ctx, "op") // want "span returned by xray.Tracer.Start is not ended on all paths"

		if cond {
			return // want "this return statement may be reached without ending the span started on line [0-9]+"
		}

		sp.End()
	}()
}

// A method named Start on some other type is not a span acquisition.
func otherStart(ctx context.Context) {
	o := &xray.Other{}
	_, sp := o.Start(ctx, "op")
	_ = sp
}

// A leak inside a nested closure is reported where it happens: the closure's
// own early return never ends the inner span, while its fall-through hands
// the span to a helper and so discharges it.
func withHelper(ctx context.Context) {
	_, sp := tracer.Start(ctx, "op")
	defer sp.End()

	func() {
		_, inner := tracer.Start(ctx, "inner") // want "span returned by xray.Tracer.Start is not ended on all paths"
		_ = inner.Context()

		if cond {
			return // want "this return statement may be reached without ending the span started on line [0-9]+"
		}

		helper(inner)
	}()

	ender(sp)
}

func do(context.Context) error { return nil }
