package mem

import "iter"

// RW is a bounded mutable byte view whose capacity is always capped to its
// length (3-index slicing). Capping capacity guarantees that any append on a
// sub-view allocates a fresh backing array instead of spilling into adjacent
// sub-views, making SplitAt and Chunks safe for concurrent parallel mutation.
type RW struct {
	b []byte
}

// NewRW wraps b as a capacity-capped RW view (b[:len(b):len(b)]).
func NewRW(b []byte) RW {
	if len(b) == 0 {
		return RW{}
	}

	return RW{b: b[:len(b):len(b)]}
}

// AllocRW allocates a zeroed RW view of length n. It panics if n < 0.
func AllocRW(n int) RW {
	if n == 0 {
		return RW{}
	}

	return NewRW(make([]byte, n))
}

// Len reports the number of bytes in r.
func (r RW) Len() int { return len(r.b) }

// IsEmpty reports whether r has length zero.
func (r RW) IsEmpty() bool { return len(r.b) == 0 }

// At returns the byte at index i.
func (r RW) At(i int) byte { return r.b[i] }

// Set writes v at index i.
func (r RW) Set(i int, v byte) { r.b[i] = v }

// Bytes returns the underlying capacity-capped byte slice (cap == len).
func (r RW) Bytes() []byte { return r.b }

// RO returns a zero-copy read-only view over the same bytes.
func (r RW) RO() RO { return B(r.b) }

// Slice returns the capacity-capped sub-view r[from:to:to].
func (r RW) Slice(from, to int) RW {
	if from == to {
		// Validate bounds identically to slicing before returning empty.
		_ = r.b[from:to]
		return RW{}
	}

	return RW{b: r.b[from:to:to]}
}

// SliceFrom returns the capacity-capped sub-view r[from:len:len].
func (r RW) SliceFrom(from int) RW { return r.Slice(from, len(r.b)) }

// SliceTo returns the capacity-capped sub-view r[0:to:to].
func (r RW) SliceTo(to int) RW { return r.Slice(0, to) }

// SplitAt splits r at mid into two provably disjoint, capacity-capped RW
// views: left = r[0:mid:mid] and right = r[mid:len:len]. Concurrent goroutines
// may mutate left and right simultaneously without synchronization.
func (r RW) SplitAt(mid int) (left, right RW) {
	return r.Slice(0, mid), r.Slice(mid, len(r.b))
}

// Chunks returns an iterator yielding disjoint, capacity-capped RW sub-views
// of at most size bytes each. It panics if size <= 0.
func (r RW) Chunks(size int) iter.Seq[RW] {
	if size <= 0 {
		panic("mem.RW.Chunks: size must be positive")
	}

	return func(yield func(RW) bool) {
		for off := 0; off < len(r.b); off += size {
			end := min(off+size, len(r.b))
			if !yield(RW{b: r.b[off:end:end]}) {
				return
			}
		}
	}
}

// CopyFrom copies bytes from src into r and returns the number of bytes
// copied.
func (r RW) CopyFrom(src RO) int { return copy(r.b, src.s) }

// CopyFromBytes copies bytes from src into r and returns the number of bytes
// copied.
func (r RW) CopyFromBytes(src []byte) int { return copy(r.b, src) }

// CopyTo copies bytes from r into dst and returns the number of bytes copied.
func (r RW) CopyTo(dst []byte) int { return copy(dst, r.b) }

// Fill sets every byte in r to v.
func (r RW) Fill(v byte) {
	for i := range r.b {
		r.b[i] = v
	}
}

// Clear zeroes every byte in r.
func (r RW) Clear() { clear(r.b) }
