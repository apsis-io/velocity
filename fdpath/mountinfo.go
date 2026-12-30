// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

package fdpath

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/apsis-io/velocity/ownership"
)

// SubmountsUnder returns every mountpoint in /proc/self/mountinfo at or below
// dir, sorted deepest-first so children are unmounted before their ancestors.
// Stacked mounts at the same path appear once per mountinfo entry so callers
// iterating the slice detach every layer. Any mountpoint equal to or beneath a
// path in skipPrefixes is excluded (e.g. a pod's csi/ subtree managed by CSI).
func SubmountsUnder(dir string, skipPrefixes ...string) (mps []string, err error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	if err := ownCloser(scope, f); err != nil {
		return nil, err
	}

	return ParseMountInfoSubmounts(f, dir, skipPrefixes...)
}

// ParseMountInfoSubmounts extracts mountpoints at or beneath dir from a
// /proc/self/mountinfo stream, excluding any path at or beneath skipPrefixes,
// sorted deepest-first. Pure (no /proc dependency) so callers and tests can
// verify mount selection without root.
func ParseMountInfoSubmounts(r io.Reader, dir string, skipPrefixes ...string) ([]string, error) {
	cleanDir := filepath.Clean(dir)
	if cleanDir == "" || cleanDir == "." {
		return nil, nil
	}

	prefix := strings.TrimRight(cleanDir, "/") + "/"

	cleanSkips := make([]string, 0, len(skipPrefixes))
	skipDirs := make([]string, 0, len(skipPrefixes))

	for _, s := range skipPrefixes {
		if s == "" {
			continue
		}

		cs := filepath.Clean(s)
		cleanSkips = append(cleanSkips, cs)
		skipDirs = append(skipDirs, strings.TrimRight(cs, "/")+"/")
	}

	var mps []string

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for sc.Scan() {
		// mountinfo: id parent maj:min root MOUNTPOINT opts... - fstype src sopts.
		// Field 5 (0-based index 4) is the mountpoint, octal-escaped.
		fields := strings.SplitN(sc.Text(), " ", 6)
		if len(fields) < 5 {
			continue
		}

		mp := UnescapeMountField(fields[4])
		if mp != cleanDir && !strings.HasPrefix(mp, prefix) {
			continue
		}

		skipped := false

		for i, cs := range cleanSkips {
			if mp == cs || strings.HasPrefix(mp, skipDirs[i]) {
				skipped = true
				break
			}
		}

		if skipped {
			continue
		}

		mps = append(mps, mp)
	}

	if err := sc.Err(); err != nil {
		return nil, err
	}

	sort.Slice(mps, func(i, j int) bool { return len(mps[i]) > len(mps[j]) })

	return mps, nil
}

// UnescapeMountField decodes the octal escapes the kernel emits in
// /proc/self/mountinfo path fields (\040 space, \011 tab, \012 newline, \134
// backslash). Anything else is passed through verbatim.
func UnescapeMountField(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) &&
			s[i+1] >= '0' && s[i+1] <= '7' &&
			s[i+2] >= '0' && s[i+2] <= '7' &&
			s[i+3] >= '0' && s[i+3] <= '7' {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3

			continue
		}

		b.WriteByte(s[i])
	}

	return b.String()
}
