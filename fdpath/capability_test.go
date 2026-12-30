// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/apsis-io/velocity/ownership"
)

func TestOpenDirFd_OptionsAndSymlinkPolicy(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	linkDir := filepath.Join(base, "link")

	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	// Default enforces O_NOFOLLOW.
	if _, err := OpenDirFd(linkDir); err == nil {
		t.Fatal("OpenDirFd(symlink) succeeded with default O_NOFOLLOW")
	}

	// Explicit WithNoFollow also rejects symlink.
	if _, err := OpenDirFd(linkDir, WithNoFollow()); err == nil {
		t.Fatal("OpenDirFd(symlink, WithNoFollow) succeeded")
	}

	// Explicit opt-out allows following top-level symlink.
	followed, err := OpenDirFd(linkDir, WithFollowSymlinks())
	if err != nil {
		t.Fatalf("OpenDirFd(symlink, WithFollowSymlinks): %v", err)
	}

	defer followed.Close()

	// Subdir always rejects WithFollowSymlinks.
	if _, err := followed.Subdir(MustRelPath("sub"), WithFollowSymlinks()); !errors.Is(err, ErrSymlinkFollowDisallowed) {
		t.Fatalf("Subdir(WithFollowSymlinks) err = %v, want ErrSymlinkFollowDisallowed", err)
	}
}

func TestDirFd_CapabilityOperationsAndOwnership(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cap")

	owner, err := OpenDirFdOwned(root, WithCreate(0o755), WithNoFollow())
	if err != nil {
		t.Fatalf("OpenDirFdOwned: %v", err)
	}

	defer owner.Release()

	subPath := MustRelPath("alpha/beta")
	filePath := MustRelPath("note.txt")
	want := []byte("capability-payload")

	subOwner, err := owner.View(func(c *DirFd) (*ownership.Owner[*DirFd], error) {
		return c.SubdirOwned(subPath, WithCreate(0o755))
	})
	if err != nil {
		t.Fatalf("SubdirOwned: %v", err)
	}

	defer subOwner.Release()

	err = subOwner.WithRead(func(c *DirFd) error {
		fOwner, err := c.OpenFileOwned(filePath, OpenWriteOnly|OpenCreate|OpenTrunc|OpenNoFollow, 0o644)
		if err != nil {
			return err
		}

		defer fOwner.Release()

		return fOwner.WithWrite(func(f **os.File) error {
			_, err := (*f).Write(want)
			return err
		})
	})
	if err != nil {
		t.Fatalf("OpenFileOwned write: %v", err)
	}

	got, err := subOwner.View(func(c *DirFd) ([]byte, error) {
		fOwner, err := c.OpenFileOwned(filePath, OpenNoFollow, 0)
		if err != nil {
			return nil, err
		}

		defer fOwner.Release()

		return fOwner.View(func(f *os.File) ([]byte, error) {
			return io.ReadAll(f)
		})
	})
	if err != nil {
		t.Fatalf("OpenFileOwned read: %v", err)
	}

	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Root RelPath rejected by OpenFile.
	if err := owner.WithRead(func(c *DirFd) error {
		f, err := c.OpenFile(RelPath{}, OpenNoFollow, 0)
		if err != nil {
			return err
		}

		return f.Close()
	}); !errors.Is(err, ErrEmptyPath) {
		t.Fatalf("OpenFile(root) err = %v, want ErrEmptyPath", err)
	}

	// Symlink inside capability root must not be followed by Subdir.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}

	if err := owner.WithRead(func(c *DirFd) error {
		sub, err := c.Subdir(MustRelPath("escape"))
		if err != nil {
			return err
		}

		return sub.Close()
	}); err == nil {
		t.Fatal("Subdir followed symlink inside capability root")
	}
}
