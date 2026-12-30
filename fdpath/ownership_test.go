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

	"golang.org/x/sys/unix"

	"github.com/apsis-io/velocity/ownership"
)

func TestOpenOwnedAndSubdirLifecycle(t *testing.T) {
	root := t.TempDir()

	owner, err := OpenOwned(root)
	if err != nil {
		t.Fatalf("OpenOwned: %v", err)
	}

	defer owner.Release()

	payload := []byte("owned-fdpath-data")

	subOwner, err := owner.View(func(d *Dir) (*ownership.Owner[*Dir], error) {
		return d.OpenDirOwned("nested/dir", true, 0o755)
	})
	if err != nil {
		t.Fatalf("OpenDirOwned: %v", err)
	}

	defer subOwner.Release()

	if err := subOwner.WithRead(func(d *Dir) error {
		fOwner, err := d.OpenFileOwned("data.txt", unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC, 0o644)
		if err != nil {
			return err
		}

		defer fOwner.Release()

		return fOwner.WithWrite(func(f **os.File) error {
			_, err := (*f).Write(payload)
			return err
		})
	}); err != nil {
		t.Fatalf("OpenFileOwned write: %v", err)
	}

	got, err := subOwner.View(func(d *Dir) ([]byte, error) {
		fOwner, err := d.OpenFileOwned("data.txt", unix.O_RDONLY, 0)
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

	if !bytes.Equal(got, payload) {
		t.Fatalf("read = %q, want %q", got, payload)
	}

	if err := owner.Release(); err != nil {
		t.Fatalf("owner.Release: %v", err)
	}

	if _, err := owner.View(func(d *Dir) (struct{}, error) { return struct{}{}, nil }); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("View after Release = %v, want ErrReleased", err)
	}
}

func TestOpenOrCreateOwned_RejectsReleaseWhileBorrowed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "created")

	owner, err := OpenOrCreateOwned(dir, 0o755)
	if err != nil {
		t.Fatalf("OpenOrCreateOwned: %v", err)
	}

	defer owner.Release()

	borrow, err := owner.Borrow()
	if err != nil {
		t.Fatalf("Borrow: %v", err)
	}

	defer borrow.Release()

	if err := owner.Release(); !errors.Is(err, ownership.ErrConflict) {
		t.Fatalf("Release while borrowed = %v, want ErrConflict", err)
	}

	if err := borrow.Release(); err != nil {
		t.Fatalf("borrow.Release: %v", err)
	}

	if err := owner.Release(); err != nil {
		t.Fatalf("Release after borrow.Release: %v", err)
	}
}

func TestOpenOwned_ScopeUnwindsOnClose(t *testing.T) {
	root := t.TempDir()

	scope := ownership.NewScope()

	a, err := OpenOrCreateOwned(filepath.Join(root, "a"), 0o755)
	if err != nil {
		t.Fatalf("OpenOrCreateOwned a: %v", err)
	}

	if err := scope.Own(a); err != nil {
		_ = a.Release()

		t.Fatalf("scope.Own a: %v", err)
	}

	b, err := OpenOrCreateOwned(filepath.Join(root, "b"), 0o755)
	if err != nil {
		_ = scope.Close()

		t.Fatalf("OpenOrCreateOwned b: %v", err)
	}

	if err := scope.Own(b); err != nil {
		_ = b.Release()
		_ = scope.Close()

		t.Fatalf("scope.Own b: %v", err)
	}

	if err := scope.Close(); err != nil {
		t.Fatalf("scope.Close: %v", err)
	}

	if !a.State().Released || !b.State().Released {
		t.Fatalf("expected both owners released on scope.Close, got a=%+v b=%+v", a.State(), b.State())
	}
}

func TestOpenDirOwned_RejectsEscape(t *testing.T) {
	root := t.TempDir()

	owner, err := OpenOwned(root)
	if err != nil {
		t.Fatalf("OpenOwned: %v", err)
	}

	defer owner.Release()

	if _, err := owner.View(func(d *Dir) (*ownership.Owner[*Dir], error) {
		return d.OpenDirOwned("../escape", false, 0)
	}); err == nil {
		t.Fatal("OpenDirOwned(../escape) succeeded, want error")
	}
}
