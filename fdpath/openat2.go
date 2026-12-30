// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/apsis-io/velocity/ownership"
)

var (
	// ErrNotRegularFile is returned when an untrusted path resolves to a FIFO,
	// socket, device node, directory, or symlink rather than S_IFREG.
	ErrNotRegularFile = errors.New("fdpath: target is not a regular file")

	// ErrFileTooLarge is returned when a bounded read exceeds maxBytes.
	ErrFileTooLarge = errors.New("fdpath: file exceeds maximum allowed size")
)

// ReadInRootBounded reads a regular file at relPath confined inside rootDir
// using openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS) and a two-step
// O_PATH -> fstat(S_IFREG) -> /proc/self/fd/<n> reopen with O_NONBLOCK|O_NOCTTY.
//
// Security properties (ported from getkern/kern's openat2 reader):
//  1. Every intermediate and leaf symlink is resolved strictly with rootDir as
//     "/" (RESOLVE_IN_ROOT), so an image layer containing `etc/passwd -> /etc/shadow`
//     or `../../../../etc/shadow` stays confined inside rootDir and can never
//     escape to the host filesystem.
//  2. Magic procfs links are rejected (RESOLVE_NO_MAGICLINKS).
//  3. The initial lookup uses O_PATH, which never invokes a driver open() or
//     blocks on a named pipe (FIFO). fstat on the O_PATH fd rejects anything
//     that is not S_IFREG before the file is reopened for reading.
//  4. At most maxBytes are read into memory; a larger file fails with
//     ErrFileTooLarge without allocating the file's full size.
func ReadInRootBounded(rootDir, relPath string, maxBytes int64) (data []byte, err error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("fdpath: negative maxBytes %d", maxBytes)
	}

	rel := strings.TrimLeft(relPath, "/")
	if rel == "" || rel == "." {
		return nil, ErrNotRegularFile
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	rootFD, err := unix.Open(rootDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	if err := ownFD(scope, rootFD); err != nil {
		return nil, err
	}

	how := &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	}

	pathFD, err := unix.Openat2(rootFD, rel, how)
	if errors.Is(err, unix.ENOSYS) {
		pathFD, err = openInRootFallback(rootFD, rel)
	}

	if err != nil {
		return nil, err
	}

	if err := ownFD(scope, pathFD); err != nil {
		return nil, err
	}

	f, _, err := reopenRegular(pathFD)
	if err != nil {
		return nil, err
	}

	if err := ownCloser(scope, f); err != nil {
		return nil, err
	}

	return readCapped(f, maxBytes)
}

// ReadRegularFileBounded reads an untrusted host path (such as a container-writable
// status file) without following a leaf symlink, blocking on a FIFO, opening a
// device node, or allocating more than maxBytes.
func ReadRegularFileBounded(path string, maxBytes int64) (data []byte, err error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("fdpath: negative maxBytes %d", maxBytes)
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	pathFD, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}

	if err := ownFD(scope, pathFD); err != nil {
		return nil, err
	}

	f, _, err := reopenRegular(pathFD)
	if err != nil {
		return nil, err
	}

	if err := ownCloser(scope, f); err != nil {
		return nil, err
	}

	return readCapped(f, maxBytes)
}

// ReadRegularFileTail reads at most the last maxTailBytes of an untrusted
// regular file at path without following a leaf symlink, blocking on a FIFO, or
// reading an oversized file into memory.
func ReadRegularFileTail(path string, maxTailBytes int64) (data []byte, err error) {
	if maxTailBytes <= 0 {
		return nil, fmt.Errorf("fdpath: non-positive maxTailBytes %d", maxTailBytes)
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	pathFD, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}

	if err := ownFD(scope, pathFD); err != nil {
		return nil, err
	}

	f, st, err := reopenRegular(pathFD)
	if err != nil {
		return nil, err
	}

	if err := ownCloser(scope, f); err != nil {
		return nil, err
	}

	if st.Size > maxTailBytes {
		if _, err := f.Seek(st.Size-maxTailBytes, io.SeekStart); err != nil {
			return nil, err
		}
	}

	return io.ReadAll(io.LimitReader(f, maxTailBytes))
}

// reopenRegular verifies that pathFD (opened with O_PATH) is a regular file
// (S_IFREG) and reopens it via /proc/self/fd/<n> with O_RDONLY|O_CLOEXEC|
// O_NONBLOCK|O_NOCTTY, confirming the reopened descriptor still refers to the
// same regular inode.
func reopenRegular(pathFD int) (*os.File, unix.Stat_t, error) {
	var st unix.Stat_t
	if err := unix.Fstat(pathFD, &st); err != nil {
		return nil, unix.Stat_t{}, err
	}

	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, unix.Stat_t{}, ErrNotRegularFile
	}

	procPath := "/proc/self/fd/" + strconv.Itoa(pathFD)

	fd, err := unix.Open(procPath, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, unix.Stat_t{}, err
	}

	var st2 unix.Stat_t
	if err := unix.Fstat(fd, &st2); err != nil {
		_ = unix.Close(fd)
		return nil, unix.Stat_t{}, err
	}

	if st2.Mode&unix.S_IFMT != unix.S_IFREG || st2.Dev != st.Dev || st2.Ino != st.Ino {
		_ = unix.Close(fd)
		return nil, unix.Stat_t{}, ErrNotRegularFile
	}

	return os.NewFile(uintptr(fd), procPath), st2, nil //nolint:gosec // G115: fds are small non-negative ints
}

func readCapped(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}

	if int64(len(data)) > maxBytes {
		return nil, ErrFileTooLarge
	}

	return data, nil
}

// openInRootFallback is used only if a pre-5.6 kernel lacks openat2(2). It walks
// rel relative to rootFD with O_NOFOLLOW at every component.
func openInRootFallback(rootFD int, rel string) (fd int, err error) {
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return -1, unix.EXDEV
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	segs := strings.Split(clean, "/")
	cur := rootFD

	for i, seg := range segs {
		if i == len(segs)-1 {
			return unix.Openat(cur, seg, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}

		next, openErr := unix.Openat(cur, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			return -1, openErr
		}

		if err := ownFD(scope, next); err != nil {
			return -1, err
		}

		cur = next
	}

	return -1, unix.ENOENT
}
