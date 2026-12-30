// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadInRootBounded_RegularAndConfinedSymlinks(t *testing.T) {
	outer := t.TempDir()

	hostSecret := filepath.Join(outer, "host-secret")
	if err := os.WriteFile(hostSecret, []byte("HOST_SECRET_DO_NOT_LEAK"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(outer, "rootfs")
	for _, d := range []string{
		filepath.Join(root, "etc"),
		filepath.Join(root, "usr", "etc"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wantPasswd := []byte("root:x:0:0:root:/root:/bin/sh\n")
	if err := os.WriteFile(filepath.Join(root, "usr", "etc", "passwd"), wantPasswd, 0o644); err != nil {
		t.Fatal(err)
	}

	// An absolute symlink inside the image (/usr/etc/passwd) must resolve
	// INSIDE root (RESOLVE_IN_ROOT), not against the host root "/".
	if err := os.Symlink("/usr/etc/passwd", filepath.Join(root, "etc", "passwd")); err != nil {
		t.Fatal(err)
	}

	got, err := ReadInRootBounded(root, "etc/passwd", 4096)
	if err != nil {
		t.Fatalf("ReadInRootBounded(in-root absolute symlink): %v", err)
	}

	if !bytes.Equal(got, wantPasswd) {
		t.Fatalf("got %q, want %q", got, wantPasswd)
	}

	// A relative symlink attempting to climb out of root ("../../../../host-secret")
	// is clamped at root by RESOLVE_IN_ROOT and never reaches outer/host-secret.
	if err := os.Symlink("../../../../host-secret", filepath.Join(root, "etc", "escape")); err != nil {
		t.Fatal(err)
	}

	if data, err := ReadInRootBounded(root, "etc/escape", 4096); err == nil {
		t.Fatalf("ReadInRootBounded followed escape symlink outside root and read %q", data)
	}
}

func TestReadInRootBounded_RefusesFIFOWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}

	fifo := filepath.Join(root, "etc", "passwd")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := ReadInRootBounded(root, "etc/passwd", 4096)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrNotRegularFile) {
			t.Fatalf("ReadInRootBounded(FIFO) = %v, want ErrNotRegularFile", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadInRootBounded blocked on a FIFO — O_PATH + fstat(S_IFREG) must reject before opening for data")
	}
}

func TestReadInRootBounded_EnforcesMaxBytes(t *testing.T) {
	root := t.TempDir()

	p := filepath.Join(root, "big")
	if err := os.WriteFile(p, bytes.Repeat([]byte("a"), 1025), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadInRootBounded(root, "big", 1024); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("ReadInRootBounded(1025B, max=1024) = %v, want ErrFileTooLarge", err)
	}

	got, err := ReadInRootBounded(root, "big", 1025)
	if err != nil || len(got) != 1025 {
		t.Fatalf("ReadInRootBounded(1025B, max=1025) = len %d, err %v", len(got), err)
	}
}

func TestReadRegularFileBoundedAndTail_Safety(t *testing.T) {
	dir := t.TempDir()

	// 1. FIFO is rejected without blocking.
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	if _, err := ReadRegularFileBounded(fifo, 4096); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("ReadRegularFileBounded(fifo) = %v, want ErrNotRegularFile", err)
	}

	if _, err := ReadRegularFileTail(fifo, 4096); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("ReadRegularFileTail(fifo) = %v, want ErrNotRegularFile", err)
	}

	// 2. Leaf symlink is rejected (O_NOFOLLOW).
	realFile := filepath.Join(dir, "real")
	if err := os.WriteFile(realFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(realFile, link); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadRegularFileBounded(link, 4096); err == nil {
		t.Fatal("ReadRegularFileBounded followed a leaf symlink")
	}

	if _, err := ReadRegularFileTail(link, 4096); err == nil {
		t.Fatal("ReadRegularFileTail followed a leaf symlink")
	}

	// 3. ReadRegularFileTail returns the last N bytes of an oversized file.
	big := filepath.Join(dir, "termlog")

	payload := append(bytes.Repeat([]byte("x"), 10000), []byte("TAIL_MARKER")...)
	if err := os.WriteFile(big, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	tail, err := ReadRegularFileTail(big, 11)
	if err != nil {
		t.Fatalf("ReadRegularFileTail: %v", err)
	}

	if string(tail) != "TAIL_MARKER" {
		t.Fatalf("ReadRegularFileTail = %q, want %q", tail, "TAIL_MARKER")
	}
}
