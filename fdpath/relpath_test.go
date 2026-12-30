// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

package fdpath

import (
	"errors"
	"slices"
	"testing"
)

func TestParseSegment(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr error
	}{
		{"valid", "config.json", nil},
		{"empty", "", ErrInvalidSegment},
		{"dot", ".", ErrInvalidSegment},
		{"dotdot", "..", ErrTraversal},
		{"slash", "a/b", ErrInvalidSegment},
		{"nul", "a\x00b", ErrNulByte},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seg, err := ParseSegment(tc.in)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ParseSegment(%q) err = %v, want %v", tc.in, err, tc.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("ParseSegment(%q) unexpected err: %v", tc.in, err)
			}

			if seg.String() != tc.in {
				t.Fatalf("seg.String() = %q, want %q", seg.String(), tc.in)
			}
		})
	}
}

func TestParseRelPath(t *testing.T) {
	if p, err := ParseRelPath(""); err != nil || !p.IsRoot() || p.String() != "." {
		t.Fatalf("ParseRelPath('') = (%q, %v), want root", p.String(), err)
	}

	if p, err := ParseRelPath("./a//b/"); err != nil || p.String() != "a/b" || p.Len() != 2 {
		t.Fatalf("ParseRelPath('./a//b/') = (%q, len=%d, %v), want a/b", p.String(), p.Len(), err)
	}

	bad := []struct {
		in      string
		wantErr error
	}{
		{"/etc/passwd", ErrAbsolutePath},
		{"../escape", ErrTraversal},
		{"a/../b", ErrTraversal},
		{"a/b/..", ErrTraversal},
		{"a/\x00b", ErrNulByte},
	}

	for _, tc := range bad {
		if _, err := ParseRelPath(tc.in); !errors.Is(err, tc.wantErr) {
			t.Fatalf("ParseRelPath(%q) err = %v, want %v", tc.in, err, tc.wantErr)
		}
	}

	p := MustRelPath("a/b/c")
	parent, leaf, ok := p.Parent()

	if !ok || parent.String() != "a/b" || leaf.String() != "c" {
		t.Fatalf("Parent() = (%q, %q, %v), want (a/b, c, true)", parent.String(), leaf.String(), ok)
	}

	segs := p.Segments()
	segs[0] = Segment{}

	if !slices.Equal([]string{p.Segments()[0].String(), p.Segments()[1].String(), p.Segments()[2].String()}, []string{"a", "b", "c"}) {
		t.Fatal("mutating Segments() slice affected RelPath")
	}
}
