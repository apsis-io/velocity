package mem

import (
	"iter"
	"strings"
)

// Lines returns an iterator over the newline-terminated lines in r, matching
// strings.Lines semantics without allocating.
func Lines(r RO) iter.Seq[RO] {
	return func(yield func(RO) bool) {
		for line := range strings.Lines(r.s) {
			if !yield(RO{s: line}) {
				return
			}
		}
	}
}

// SplitSeq returns an iterator over all sub-views of r separated by sep,
// matching strings.SplitSeq semantics without allocating.
func SplitSeq(r, sep RO) iter.Seq[RO] {
	return func(yield func(RO) bool) {
		for part := range strings.SplitSeq(r.s, sep.s) {
			if !yield(RO{s: part}) {
				return
			}
		}
	}
}

// SplitAfterSeq returns an iterator over sub-views of r split after each
// instance of sep, matching strings.SplitAfterSeq semantics without allocating.
func SplitAfterSeq(r, sep RO) iter.Seq[RO] {
	return func(yield func(RO) bool) {
		for part := range strings.SplitAfterSeq(r.s, sep.s) {
			if !yield(RO{s: part}) {
				return
			}
		}
	}
}

// FieldsSeq returns an iterator over sub-views of r split around runs of
// Unicode white space, matching strings.FieldsSeq semantics without allocating.
func FieldsSeq(r RO) iter.Seq[RO] {
	return func(yield func(RO) bool) {
		for field := range strings.FieldsSeq(r.s) {
			if !yield(RO{s: field}) {
				return
			}
		}
	}
}

// FieldsFuncSeq returns an iterator over sub-views of r split around runs of
// Unicode code points satisfying f, matching strings.FieldsFuncSeq semantics.
func FieldsFuncSeq(r RO, f func(rune) bool) iter.Seq[RO] {
	return func(yield func(RO) bool) {
		for field := range strings.FieldsFuncSeq(r.s, f) {
			if !yield(RO{s: field}) {
				return
			}
		}
	}
}

// Runes returns an iterator over the byte index and UTF-8 rune of each code
// point in r.
func Runes(r RO) iter.Seq2[int, rune] {
	return func(yield func(int, rune) bool) {
		for i, ru := range r.s {
			if !yield(i, ru) {
				return
			}
		}
	}
}

// AppendFields appends the whitespace-delimited fields of r to dst and returns
// the extended slice.
func AppendFields(dst []RO, r RO) []RO {
	for field := range FieldsSeq(r) {
		dst = append(dst, field)
	}

	return dst
}

// AppendFieldsFunc appends the f-delimited fields of r to dst and returns the
// extended slice.
func AppendFieldsFunc(dst []RO, r RO, f func(rune) bool) []RO {
	for field := range FieldsFuncSeq(r, f) {
		dst = append(dst, field)
	}

	return dst
}
