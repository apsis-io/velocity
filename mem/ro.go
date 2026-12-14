package mem

import (
	"cmp"
	"hash/maphash"
	"io"
	"strings"
	"unsafe"
)

// RO is a read-only view of bytes backed by either a string or a []byte.
//
// RO is a 16-byte value type (the same size as a Go string) and is
// deliberately non-comparable so callers cannot accidentally use == or map
// keys over mutable-backed views; use Equal, Compare, Hash, or StringCopy.
//
// The backing storage of an RO created via B must not be mutated concurrently
// while the RO is being read. RO never exposes its internal string to callers
// without copying, so an RO backed by a []byte cannot alias an immutable Go
// string.
type RO struct {
	_ [0]func()
	s string
}

// B returns a zero-copy RO view over b. Mutating b while the returned RO is in
// use is a data race; copy first or manage lifetime with ownership.Frozen[RO].
func B(b []byte) RO {
	if len(b) == 0 {
		return RO{}
	}

	return RO{s: unsafe.String(unsafe.SliceData(b), len(b))}
}

// S returns a zero-copy RO view over s.
func S(s string) RO {
	return RO{s: s}
}

// Len reports the number of bytes in r.
func (r RO) Len() int { return len(r.s) }

// IsEmpty reports whether r has length zero.
func (r RO) IsEmpty() bool { return len(r.s) == 0 }

// At returns the byte at index i. It panics if i is out of bounds.
func (r RO) At(i int) byte { return r.s[i] }

// Slice returns the sub-view r[from:to]. It panics if bounds are invalid.
func (r RO) Slice(from, to int) RO { return RO{s: r.s[from:to]} }

// SliceFrom returns the sub-view r[from:]. It panics if from is out of bounds.
func (r RO) SliceFrom(from int) RO { return RO{s: r.s[from:]} }

// SliceTo returns the sub-view r[:to]. It panics if to is out of bounds.
func (r RO) SliceTo(to int) RO { return RO{s: r.s[:to]} }

// Equal reports whether r and other contain identical bytes.
func (r RO) Equal(other RO) bool { return r.s == other.s }

// EqualBytes reports whether r contains the same bytes as b.
func (r RO) EqualBytes(b []byte) bool { return r.s == B(b).s }

// EqualString reports whether r contains the same bytes as s.
func (r RO) EqualString(s string) bool { return r.s == s }

// EqualFold reports whether r and other are equal under simple Unicode
// case-folding.
func (r RO) EqualFold(other RO) bool { return strings.EqualFold(r.s, other.s) }

// Compare returns an integer comparing r and other lexicographically:
// 0 if r == other, -1 if r < other, and +1 if r > other.
func (r RO) Compare(other RO) int { return cmp.Compare(r.s, other.s) }

// Less reports whether r is lexicographically less than other.
func (r RO) Less(other RO) bool { return r.s < other.s }

// Hash returns the hardware-accelerated maphash of r using seed.
func (r RO) Hash(seed maphash.Seed) uint64 { return maphash.String(seed, r.s) }

// Copy copies bytes from r into dst and returns the number of bytes copied.
func (r RO) Copy(dst []byte) int { return copy(dst, r.s) }

// Append appends the bytes of r to dst and returns the extended slice.
func (r RO) Append(dst []byte) []byte { return append(dst, r.s...) }

// BytesCopy returns a freshly allocated []byte copy of r. An empty RO returns
// nil.
func (r RO) BytesCopy() []byte {
	if len(r.s) == 0 {
		return nil
	}

	out := make([]byte, len(r.s))
	copy(out, r.s)

	return out
}

// StringCopy returns a freshly allocated, safe Go string copy of r that never
// aliases a mutable backing slice.
func (r RO) StringCopy() string {
	if len(r.s) == 0 {
		return ""
	}

	return strings.Clone(r.s)
}

// AppendText implements encoding.TextAppender, appending r's bytes to dst.
func (r RO) AppendText(dst []byte) ([]byte, error) {
	return append(dst, r.s...), nil
}

// MarshalText implements encoding.TextMarshaler, returning a safe copy of r.
func (r RO) MarshalText() ([]byte, error) {
	if len(r.s) == 0 {
		return []byte{}, nil
	}

	return r.BytesCopy(), nil
}

// WriteTo implements io.WriterTo without exposing r's internal backing storage
// to w.
func (r RO) WriteTo(w io.Writer) (int64, error) {
	if len(r.s) == 0 {
		return 0, nil
	}

	const maxChunk = 4096

	buf := make([]byte, min(len(r.s), maxChunk))

	var total int64

	rem := r.s
	for len(rem) > 0 {
		n := copy(buf, rem)

		written, err := w.Write(buf[:n])
		total += int64(written)

		if err != nil {
			return total, err
		}

		if written != n {
			return total, io.ErrShortWrite
		}

		rem = rem[n:]
	}

	return total, nil
}
