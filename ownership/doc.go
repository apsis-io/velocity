// Package ownership provides concurrency-safe runtime ownership and borrow-state
// checks for Go values.
//
// A value with a configured Drop is backed by the drop net: if every handle to
// it becomes unreachable without a release having run, the net runs the Drop.
// The net is a backstop for a lost release, not a second lifetime — the
// runtime does not guarantee that a cleanup runs before the program exits, so
// nothing may be put off to it that must happen on the way out. See
// NewCloser's doc for the shape and the obligations it adds.
//
// It does not provide Rust's compile-time ownership or deep immutability.
// Reference-bearing values and values returned by projections can still expose
// aliases.
//
// The package does not recover panics or poison state. Scoped borrows (View,
// Mutate, the Span* forms) release their borrow on unwind — a panic or a
// runtime.Goexit inside a callback never wedges the cell — and skip WithMark
// bits on abnormal exit; the panic itself propagates to the caller of the
// synchronous forms, and a Mutate that panicked mid-write leaves *T as it
// was at that point. The async forms recover panics into *traits.Panic and
// report a Goexit as traits.ErrCallbackExit; dedupe does the same.
package ownership
