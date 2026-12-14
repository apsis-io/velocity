// Package mem provides zero-copy read-only (RO) and capacity-capped mutable
// (RW) byte views built for Go 1.27.
//
// RO unifies string and []byte behind a 16-byte non-comparable value type with
// zero allocation overhead: callers accept mem.RO once instead of duplicating
// strings.* and bytes.* code paths, and RO hides any backing []byte so readers
// cannot mutate bytes through the view.
//
// RO does not manage lifetime on its own: if backed by a mutable []byte (via B),
// the caller must ensure the backing slice is not mutated concurrently while
// the RO is read. When lifetime enforcement matters (for example a pooled byte
// buffer shared across goroutines), wrap mem.RO in ownership.Frozen[mem.RO] or
// ownership.Owner[mem.RO] — ownership enforces when the backing buffer may be
// reused or dropped, while mem.RO enforces that readers cannot mutate bytes
// inside View.
//
// RW wraps a mutable []byte with its capacity permanently capped to its length
// (3-index slicing), enabling provably disjoint SplitAt and Chunks sub-views
// whose appends can never spill into neighboring regions.
//
// This package imports only the Go standard library.
package mem
