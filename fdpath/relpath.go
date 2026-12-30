// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

package fdpath

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	// ErrAbsolutePath is returned when a relative path begins with '/'.
	ErrAbsolutePath = errors.New("fdpath: absolute path is not allowed")

	// ErrTraversal is returned when a path contains a ".." segment.
	ErrTraversal = errors.New("fdpath: parent directory traversal is not allowed")

	// ErrInvalidSegment is returned when a path segment is empty, ".", "..", or contains '/'.
	ErrInvalidSegment = errors.New("fdpath: invalid path segment")

	// ErrNulByte is returned when a path or segment contains a NUL byte.
	ErrNulByte = errors.New("fdpath: path contains NUL byte")

	// ErrEmptyPath is returned when a file-level operation is given the root path ".".
	ErrEmptyPath = errors.New("fdpath: file path required")
)

// Segment is a single validated relative path component: non-empty, not ".",
// not "..", and containing neither '/' nor '\x00'.
//
// Its zero value is invalid; construct values through ParseSegment.
type Segment struct {
	name string
}

// ParseSegment validates a single path component.
func ParseSegment(raw string) (Segment, error) {
	if raw == "" {
		return Segment{}, fmt.Errorf("%w: empty segment", ErrInvalidSegment)
	}

	if strings.IndexByte(raw, 0) >= 0 {
		return Segment{}, fmt.Errorf("%w: %q", ErrNulByte, raw)
	}

	if raw == "." {
		return Segment{}, fmt.Errorf("%w: %q", ErrInvalidSegment, raw)
	}

	if raw == ".." {
		return Segment{}, fmt.Errorf("%w: %q", ErrTraversal, raw)
	}

	if strings.IndexByte(raw, '/') >= 0 {
		return Segment{}, fmt.Errorf("%w: %q contains '/'", ErrInvalidSegment, raw)
	}

	return Segment{name: raw}, nil
}

// String returns the validated segment text.
func (s Segment) String() string {
	return s.name
}

// IsZero reports whether s is the zero (unvalidated) Segment.
func (s Segment) IsZero() bool {
	return s.name == ""
}

// RelPath is a validated sequence of relative path segments with no leading '/'
// and no ".." traversal anywhere in the path.
//
// Its zero value represents the pinned root directory itself (".").
type RelPath struct {
	segs []Segment
}

// ParseRelPath validates a relative path string into immutable segments.
//
// Leading '/' is rejected (ErrAbsolutePath), any ".." segment anywhere in the
// path is rejected (ErrTraversal) — even when balanced by a preceding segment,
// because symlink resolution order can still escape — and NUL bytes are
// rejected (ErrNulByte). Empty strings, ".", and redundant slashes normalize to
// the minimal segment sequence.
func ParseRelPath(raw string) (RelPath, error) {
	if raw == "" || raw == "." {
		return RelPath{}, nil
	}

	if strings.IndexByte(raw, 0) >= 0 {
		return RelPath{}, fmt.Errorf("%w: %q", ErrNulByte, raw)
	}

	if strings.HasPrefix(raw, "/") {
		return RelPath{}, fmt.Errorf("%w: %q", ErrAbsolutePath, raw)
	}

	var segs []Segment

	for part := range strings.SplitSeq(raw, "/") {
		if part == "" || part == "." {
			continue
		}

		seg, err := ParseSegment(part)
		if err != nil {
			return RelPath{}, err
		}

		segs = append(segs, seg)
	}

	return RelPath{segs: segs}, nil
}

// MustRelPath parses raw and panics if invalid. Intended for static constants
// and tests.
func MustRelPath(raw string) RelPath {
	p, err := ParseRelPath(raw)
	if err != nil {
		panic(err)
	}

	return p
}

// JoinSegments builds a RelPath from already-validated segments, skipping zero
// segments.
func JoinSegments(segs ...Segment) RelPath {
	out := make([]Segment, 0, len(segs))

	for _, s := range segs {
		if !s.IsZero() {
			out = append(out, s)
		}
	}

	return RelPath{segs: out}
}

// Join appends seg to p and returns the new RelPath without mutating p.
func (p RelPath) Join(seg Segment) RelPath {
	if seg.IsZero() {
		return p
	}

	out := make([]Segment, len(p.segs)+1)
	copy(out, p.segs)
	out[len(p.segs)] = seg

	return RelPath{segs: out}
}

// Parent splits p into its parent RelPath and final Segment. Returns ok == false
// when p represents the root directory itself.
func (p RelPath) Parent() (parent RelPath, leaf Segment, ok bool) {
	n := len(p.segs)
	if n == 0 {
		return RelPath{}, Segment{}, false
	}

	if n == 1 {
		return RelPath{}, p.segs[0], true
	}

	return RelPath{segs: slices.Clone(p.segs[:n-1])}, p.segs[n-1], true
}

// Segments returns a copy of p's validated segments.
func (p RelPath) Segments() []Segment {
	return slices.Clone(p.segs)
}

// Len returns the number of segments in p.
func (p RelPath) Len() int {
	return len(p.segs)
}

// IsRoot reports whether p represents the pinned root directory (".").
func (p RelPath) IsRoot() bool {
	return len(p.segs) == 0
}

// String renders p using '/' separators, or "." when p is the root.
func (p RelPath) String() string {
	if len(p.segs) == 0 {
		return "."
	}

	var b strings.Builder

	for i, s := range p.segs {
		if i > 0 {
			b.WriteByte('/')
		}

		b.WriteString(s.name)
	}

	return b.String()
}

func (p RelPath) rawSegments() []string {
	if len(p.segs) == 0 {
		return nil
	}

	out := make([]string, len(p.segs))
	for i, s := range p.segs {
		out[i] = s.name
	}

	return out
}
