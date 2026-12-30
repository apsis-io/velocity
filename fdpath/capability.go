// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	"github.com/apsis-io/velocity/ownership"
)

// ErrSymlinkFollowDisallowed is returned when WithFollowSymlinks is passed to a
// relative capability operation (Subdir / SubdirOwned), which always enforce
// O_NOFOLLOW at every traversed component.
var ErrSymlinkFollowDisallowed = errors.New("fdpath: symlink following is not allowed below a DirFd capability")

// OpenFlags configures open(2)/openat(2) flags structurally without raw unix
// bit constants. Directory and file opens always force O_CLOEXEC; directory
// opens also always force O_DIRECTORY.
type OpenFlags uint32

const (
	// OpenNoFollow rejects symlinks in the target component (O_NOFOLLOW).
	OpenNoFollow OpenFlags = 1 << iota
	// OpenCreate creates the target if it does not exist (O_CREAT).
	OpenCreate
	// OpenTrunc truncates an existing regular file on open (O_TRUNC).
	OpenTrunc
	// OpenAppend opens for append-only writes (O_APPEND).
	OpenAppend
	// OpenWriteOnly opens write-only instead of read-only (O_WRONLY).
	OpenWriteOnly
	// OpenReadWrite opens read-write instead of read-only (O_RDWR).
	OpenReadWrite
	// OpenExclusive fails if OpenCreate target already exists (O_EXCL).
	OpenExclusive
)

func (f OpenFlags) toUnixFlags(always int) int {
	flags := always | unix.O_CLOEXEC

	if f&OpenReadWrite != 0 {
		flags |= unix.O_RDWR
	} else if f&OpenWriteOnly != 0 {
		flags |= unix.O_WRONLY
	} else {
		flags |= unix.O_RDONLY
	}

	if f&OpenNoFollow != 0 {
		flags |= unix.O_NOFOLLOW
	}

	if f&OpenCreate != 0 {
		flags |= unix.O_CREAT
	}

	if f&OpenTrunc != 0 {
		flags |= unix.O_TRUNC
	}

	if f&OpenAppend != 0 {
		flags |= unix.O_APPEND
	}

	if f&OpenExclusive != 0 {
		flags |= unix.O_EXCL
	}

	return flags
}

type openOptions struct {
	create         bool
	mode           os.FileMode
	followSymlinks bool
}

// OpenOption configures OpenDirFd, OpenDirFdOwned, Subdir, and SubdirOwned.
type OpenOption func(*openOptions)

// WithCreate creates missing directories using mode before opening.
func WithCreate(mode os.FileMode) OpenOption {
	return func(o *openOptions) {
		o.create = true
		o.mode = mode
	}
}

// WithNoFollow enforces O_NOFOLLOW when opening the directory. This is the
// default; passing it makes the constraint explicit at call sites.
func WithNoFollow() OpenOption {
	return func(o *openOptions) {
		o.followSymlinks = false
	}
}

// WithFollowSymlinks opts out of O_NOFOLLOW on the top-level OpenDirFd call.
// Relative Subdir operations always enforce O_NOFOLLOW and reject this option
// with ErrSymlinkFollowDisallowed.
func WithFollowSymlinks() OpenOption {
	return func(o *openOptions) {
		o.followSymlinks = true
	}
}

func buildOpenOptions(opts []OpenOption) openOptions {
	var cfg openOptions

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	return cfg
}

// DirFd is a capability-typed handle to a pinned directory. Unlike Dir, every
// path-taking method requires a validated RelPath so leading '/', ".."
// traversal, and NUL bytes are rejected structurally before any syscall runs.
type DirFd struct {
	dir *Dir
}

// OpenDirFd opens path as a directory capability.
//
// O_DIRECTORY | O_CLOEXEC are always enforced. O_NOFOLLOW is enforced by
// default unless WithFollowSymlinks is supplied.
//
//velocity:acquires
func OpenDirFd(path string, opts ...OpenOption) (*DirFd, error) {
	cfg := buildOpenOptions(opts)

	if cfg.create {
		if err := os.MkdirAll(path, cfg.mode); err != nil {
			return nil, err
		}
	}

	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	if !cfg.followSymlinks {
		flags |= unix.O_NOFOLLOW
	}

	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, err
	}

	return &DirFd{dir: &Dir{fd: fd}}, nil
}

// OpenDirFdOwned opens path as a directory capability wrapped in an
// *ownership.Owner[*DirFd].
//
//velocity:acquires
func OpenDirFdOwned(path string, opts ...OpenOption) (*ownership.Owner[*DirFd], error) {
	c, err := OpenDirFd(path, opts...)
	if err != nil {
		return nil, err
	}

	return ownership.NewCloser(c), nil
}

// WrapDirFd wraps an existing *Dir as a capability-typed *DirFd taking
// responsibility for closing d.
func WrapDirFd(d *Dir) *DirFd {
	if d == nil {
		return nil
	}

	return &DirFd{dir: d}
}

// Unwrap returns the underlying *Dir for low-level operations (such as Lchown,
// Chmod, Mknod, Lutimes, Lsetxattr). The *DirFd retains ownership of the fd.
func (c *DirFd) Unwrap() *Dir {
	if c == nil {
		return nil
	}

	return c.dir
}

// Close closes the underlying directory descriptor.
func (c *DirFd) Close() error {
	if c == nil || c.dir == nil {
		return nil
	}

	return c.dir.Close()
}

// Sync fsyncs the pinned directory.
func (c *DirFd) Sync() error {
	return c.dir.Sync()
}

// Subdir opens (and optionally creates) the validated relative directory rel
// beneath c, enforcing O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW at every segment.
//
//velocity:acquires
func (c *DirFd) Subdir(rel RelPath, opts ...OpenOption) (*DirFd, error) {
	cfg := buildOpenOptions(opts)
	if cfg.followSymlinks {
		return nil, ErrSymlinkFollowDisallowed
	}

	sub, err := c.dir.openSegments(rel.rawSegments(), cfg.create, cfg.mode)
	if err != nil {
		return nil, err
	}

	return &DirFd{dir: sub}, nil
}

// SubdirOwned opens (and optionally creates) rel beneath c and wraps the
// resulting capability in an *ownership.Owner[*DirFd].
//
//velocity:acquires
func (c *DirFd) SubdirOwned(rel RelPath, opts ...OpenOption) (*ownership.Owner[*DirFd], error) {
	sub, err := c.Subdir(rel, opts...)
	if err != nil {
		return nil, err
	}

	return ownership.NewCloser(sub), nil
}

// OpenFile opens or creates the file at validated relative path rel using typed
// OpenFlags. O_CLOEXEC and O_NOFOLLOW are always enforced.
//
//velocity:acquires
func (c *DirFd) OpenFile(rel RelPath, flags OpenFlags, mode os.FileMode) (f *os.File, err error) {
	parent, leaf, ok := rel.Parent()
	if !ok {
		return nil, ErrEmptyPath
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	parentDir, err := c.dir.openSegments(parent.rawSegments(), flags&OpenCreate != 0, 0o755)
	if err != nil {
		return nil, err
	}

	if err := ownCloser(scope, parentDir); err != nil {
		return nil, err
	}

	uFlags := flags.toUnixFlags(unix.O_NOFOLLOW)

	fd, err := unix.Openat(parentDir.fd, leaf.name, uFlags, uint32(mode.Perm()))
	if err != nil {
		return nil, err
	}

	return os.NewFile(uintptr(fd), leaf.name), nil //nolint:gosec // G115: fds are small positive ints, bounded by RLIMIT_NOFILE
}

// OpenFileOwned opens or creates the file at rel and wraps it in an
// *ownership.Owner[*os.File].
//
//velocity:acquires
func (c *DirFd) OpenFileOwned(rel RelPath, flags OpenFlags, mode os.FileMode) (*ownership.Owner[*os.File], error) {
	f, err := c.OpenFile(rel, flags, mode)
	if err != nil {
		return nil, err
	}

	return ownership.NewCloser(f), nil
}

// ReadFile reads the entire file at rel.
func (c *DirFd) ReadFile(rel RelPath) ([]byte, error) {
	return c.dir.ReadFile(rel.String())
}

// WriteFile creates or truncates the file at rel and writes data to it.
func (c *DirFd) WriteFile(rel RelPath, data []byte, mode os.FileMode) error {
	return c.dir.WriteFile(rel.String(), data, mode)
}

// MkdirAll ensures rel exists beneath c.
func (c *DirFd) MkdirAll(rel RelPath, mode os.FileMode) error {
	sub, err := c.dir.openSegments(rel.rawSegments(), true, mode)
	if err != nil {
		return err
	}

	return sub.Close()
}

// Rename atomically renames oldRel to newRel within c.
func (c *DirFd) Rename(oldRel, newRel RelPath) error {
	return c.dir.Rename(oldRel.String(), newRel.String())
}

// RemoveFile unlinks the file at rel beneath c.
func (c *DirFd) RemoveFile(rel RelPath) error {
	return c.dir.RemoveFile(rel.String())
}

// RemoveDir removes the empty directory at rel beneath c.
func (c *DirFd) RemoveDir(rel RelPath) error {
	return c.dir.RemoveDir(rel.String())
}

// RemoveAll recursively removes rel beneath c while refusing mount boundaries.
func (c *DirFd) RemoveAll(rel RelPath) error {
	return c.dir.RemoveAll(rel.String())
}

// ReadDir reads directory entries at rel beneath c.
func (c *DirFd) ReadDir(rel RelPath) ([]os.DirEntry, error) {
	return c.dir.ReadDir(rel.String())
}
