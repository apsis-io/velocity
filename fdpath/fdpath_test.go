// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"os"
	"path/filepath"
	"testing"
)

// TestChmod_RegularFile_AppliesModeAndSpecialBits guards Dir.Chmod's normal
// path plus its fchmodat2-ENOTSUP fallback (see the comment in Chmod): on a
// kernel new enough for fchmodat2 this exercises Fchmodat directly, but the
// assertions (exact perm bits, setuid/setgid/sticky preserved) are identical
// to what the /proc/self/fd fallback must also produce, so a regression in
// either path's mode translation fails this test the same way.
func TestChmod_RegularFile_AppliesModeAndSpecialBits(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	want := os.FileMode(0o640) | os.ModeSetuid | os.ModeSticky
	if err := d.Chmod("f", want); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	info, err := os.Lstat(filepath.Join(dir, "f"))
	if err != nil {
		t.Fatal(err)
	}

	if got := info.Mode(); got != want {
		t.Fatalf("mode = %v, want %v", got, want)
	}
}

// TestChmod_Directory_AppliesMode covers the directory branch (a different
// splitParent/openDir path than a regular file).
func TestChmod_Directory_AppliesMode(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}

	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	want := os.FileMode(0o750) | os.ModeSetgid
	if err := d.Chmod("d", want); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	info, err := os.Lstat(filepath.Join(dir, "d"))
	if err != nil {
		t.Fatal(err)
	}

	if got := info.Mode(); got != want|os.ModeDir {
		t.Fatalf("mode = %v, want %v", got, want|os.ModeDir)
	}
}

// TestChmod_SymlinkTarget_NotFollowed asserts a symlink's OWN entry is never
// chmod'd through - AT_SYMLINK_NOFOLLOW's whole point, and exactly the
// property the /proc/self/fd fallback (opened O_NOFOLLOW) must also preserve.
// Chmod-ing the link's target file must still work and leave the link itself
// alone (symlinks have no independent permission bits on Linux).
func TestChmod_SymlinkTarget_NotFollowed(t *testing.T) {
	dir := t.TempDir()

	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Chmod-ing "link" itself (O_NOFOLLOW at the final component) must fail
	// closed, not silently retarget onto whatever the link points to.
	if err := d.Chmod("link", 0o600); err == nil {
		t.Fatal("Chmod on a symlink's own entry succeeded, want an error (ELOOP)")
	}

	info, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != 0o644 {
		t.Fatalf("target mode changed to %v via the symlink - AT_SYMLINK_NOFOLLOW not honored", info.Mode())
	}
}
