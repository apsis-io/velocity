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
	"time"

	"golang.org/x/sys/unix"

	"github.com/apsis-io/velocity/ownership"
)

func ownFD(scope *ownership.Scope, fd int) error {
	if err := scope.OnRelease(func() error { return unix.Close(fd) }); err != nil {
		return errors.Join(err, unix.Close(fd))
	}

	return nil
}

func (d *Dir) withParent(rel string, create bool, mode os.FileMode, fn func(parent *Dir, base string) error) (err error) {
	parentRel, base, err := splitParent(rel)
	if err != nil {
		return err
	}

	parent, err := d.openDir(parentRel, create, mode)
	if err != nil {
		return err
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	if err := ownCloser(scope, parent); err != nil {
		return err
	}

	return fn(parent, base)
}

// Dir pins a filesystem directory by file descriptor. Methods operate on
// relative paths using openat-style syscalls and reject absolute paths and "..".
type Dir struct {
	fd int
}

// Open pins an existing directory by file descriptor.
//
//velocity:acquires
func Open(path string) (*Dir, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	return &Dir{fd: fd}, nil
}

// OpenOrCreate ensures path exists and pins it by file descriptor.
//
//velocity:acquires
func OpenOrCreate(path string, mode os.FileMode) (*Dir, error) {
	if err := os.MkdirAll(path, mode); err != nil {
		return nil, err
	}

	return Open(path)
}

func RemoveAll(path string) (err error) {
	parentPath := filepath.Dir(path)
	base := filepath.Base(path)

	parent, err := Open(parentPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	if err := ownCloser(scope, parent); err != nil {
		return err
	}

	// The target itself may be the root of a mount (a bind of a host dir like
	// /etc). Its children share its mount id, so removeChildren's per-child guard
	// can't recognise it - refuse here so RemoveAll never deletes a mounted-from
	// source even when the mount IS the top-level target.
	if crosses, cErr := crossesMountBoundary(parent.fd, base); cErr == nil && crosses {
		return fmt.Errorf("%w: %s", ErrMountBoundary, path)
	} else if cErr != nil && !errors.Is(cErr, os.ErrNotExist) {
		return cErr
	}

	if err := parent.RemoveAll(base); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

func (d *Dir) Close() error {
	if d == nil || d.fd < 0 {
		return nil
	}

	err := unix.Close(d.fd)
	d.fd = -1

	return err
}

// Sync fsyncs the directory itself, durably committing metadata changes made
// through this handle (e.g. a Rename) so they survive an unclean shutdown -
// the standard companion to fsyncing a file before renaming it into place.
func (d *Dir) Sync() error {
	return unix.Fsync(d.fd)
}

func (d *Dir) MkdirAll(rel string, mode os.FileMode) error {
	dir, err := d.openDir(rel, true, mode)
	if err != nil {
		return err
	}

	return dir.Close()
}

func (d *Dir) ReadFile(rel string) (data []byte, err error) {
	f, err := d.OpenFile(rel, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	if err := ownCloser(scope, f); err != nil {
		return nil, err
	}

	return io.ReadAll(f)
}

func (d *Dir) WriteFile(rel string, data []byte, mode os.FileMode) error {
	f, err := d.OpenFile(rel, unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC, mode)
	if err != nil {
		return err
	}

	_, writeErr := f.Write(data)
	closeErr := f.Close()

	if writeErr != nil {
		return writeErr
	}

	return closeErr
}

func (d *Dir) TruncateWrite(rel string, data []byte, mode os.FileMode) error {
	return d.WriteFile(rel, data, mode)
}

func (d *Dir) AppendFile(rel string, data []byte, mode os.FileMode) error {
	f, err := d.OpenFile(rel, unix.O_WRONLY|unix.O_CREAT|unix.O_APPEND, mode)
	if err != nil {
		return err
	}

	_, writeErr := f.Write(data)
	closeErr := f.Close()

	if writeErr != nil {
		return writeErr
	}

	return closeErr
}

// OpenFile opens or creates a file at rel relative to d without following
// symlinks in any directory component or the leaf.
//
//velocity:acquires
func (d *Dir) OpenFile(rel string, flags int, mode os.FileMode) (f *os.File, err error) {
	err = d.withParent(rel, flags&unix.O_CREAT != 0, 0o755, func(parent *Dir, base string) error {
		fd, openErr := unix.Openat(parent.fd, base, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW, uint32(mode.Perm()))
		if openErr != nil {
			return openErr
		}

		f = os.NewFile(uintptr(fd), base) //nolint:gosec // G115: fds are small positive ints, bounded by RLIMIT_NOFILE

		return nil
	})
	if err != nil {
		if f != nil {
			return nil, errors.Join(err, f.Close())
		}

		return nil, err
	}

	return f, nil
}

func (d *Dir) Rename(oldRel, newRel string) (err error) {
	oldParentRel, oldBase, err := splitParent(oldRel)
	if err != nil {
		return err
	}

	newParentRel, newBase, err := splitParent(newRel)
	if err != nil {
		return err
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	oldParent, err := d.openDir(oldParentRel, false, 0)
	if err != nil {
		return err
	}

	if err := ownCloser(scope, oldParent); err != nil {
		return err
	}

	newParent, err := d.openDir(newParentRel, true, 0o755)
	if err != nil {
		return err
	}

	if err := ownCloser(scope, newParent); err != nil {
		return err
	}

	return unix.Renameat(oldParent.fd, oldBase, newParent.fd, newBase)
}

func (d *Dir) RemoveFile(rel string) error {
	return d.withParent(rel, false, 0, func(parent *Dir, base string) error {
		return unix.Unlinkat(parent.fd, base, 0)
	})
}

func (d *Dir) RemoveDir(rel string) error {
	return d.withParent(rel, false, 0, func(parent *Dir, base string) error {
		return unix.Unlinkat(parent.fd, base, unix.AT_REMOVEDIR)
	})
}

func (d *Dir) Symlink(target, rel string) error {
	return d.withParent(rel, true, 0o755, func(parent *Dir, base string) error {
		return unix.Symlinkat(target, parent.fd, base)
	})
}

// Readlink returns the target of the symlink at rel (relative to d). It does not
// follow the link; a non-symlink or missing entry returns an error.
func (d *Dir) Readlink(rel string) (target string, err error) {
	err = d.withParent(rel, false, 0, func(parent *Dir, base string) error {
		buf := make([]byte, unix.PathMax)

		n, rlErr := unix.Readlinkat(parent.fd, base, buf)
		if rlErr != nil {
			return rlErr
		}

		target = string(buf[:n])

		return nil
	})
	if err != nil {
		return "", err
	}

	return target, nil
}

func (d *Dir) Link(oldRel, newRel string) error {
	oldClean, err := Clean(oldRel)
	if err != nil {
		return err
	}

	return d.withParent(newRel, true, 0o755, func(newParent *Dir, newBase string) error {
		return unix.Linkat(d.fd, oldClean, newParent.fd, newBase, 0)
	})
}

func (d *Dir) ReadDir(rel string) (entries []os.DirEntry, err error) {
	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	dir, err := d.openDir(rel, false, 0)
	if err != nil {
		return nil, err
	}

	if err := ownCloser(scope, dir); err != nil {
		return nil, err
	}

	dup, err := unix.Dup(dir.fd)
	if err != nil {
		return nil, err
	}

	f := os.NewFile(uintptr(dup), rel) //nolint:gosec // G115: fds are small positive ints, bounded by RLIMIT_NOFILE
	if err := ownCloser(scope, f); err != nil {
		return nil, err
	}

	return f.ReadDir(-1)
}

func (d *Dir) RemoveAll(rel string) error {
	clean, err := Clean(rel)
	if err != nil {
		return err
	}

	if clean == "." {
		return d.removeChildren(".")
	}

	if err := d.removeChildren(clean); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := d.RemoveDir(clean); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

func (d *Dir) removeChildren(rel string) (err error) {
	// Open rel by fd once, so both the mount-boundary check and every child
	// operation are anchored to the same directory (no re-resolution races) and
	// the parent's own mount ID is available to compare children against.
	dir, err := d.openDir(rel, false, 0)
	if err != nil {
		return err
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	if err := ownCloser(scope, dir); err != nil {
		return err
	}

	entries, err := dir.ReadDir(".")
	if err != nil {
		return err
	}

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			// Refuse to recurse THROUGH a mount boundary. A subdir that is the
			// root of a mount (a pod's rootfs overlay, or a host-/etc bind under
			// it) would, if descended into, let us unlink the mounted-from data
			// at its source (ErrMountBoundary). A well-behaved teardown unmounts
			// first, so this only fires when an unmount was missed/raced - fail
			// loud rather than follow the bind.
			crosses, mErr := crossesMountBoundary(dir.fd, name)
			if mErr != nil {
				if errors.Is(mErr, os.ErrNotExist) {
					continue // vanished between ReadDir and stat
				}

				return mErr
			}

			if crosses {
				return fmt.Errorf("%w: %s", ErrMountBoundary, filepath.Join(rel, name))
			}

			if err := dir.RemoveAll(name); err != nil {
				return err
			}

			continue
		}

		if err := dir.RemoveFile(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	return nil
}

// Lchown changes the ownership of the file named by rel without following
// symlinks in the final component (uses AT_SYMLINK_NOFOLLOW).
func (d *Dir) Lchown(rel string, uid, gid int) error {
	return d.withParent(rel, false, 0, func(parent *Dir, base string) error {
		return unix.Fchownat(parent.fd, base, uid, gid, unix.AT_SYMLINK_NOFOLLOW)
	})
}

// Chmod changes the mode of the file named by rel, preserving the setuid,
// setgid and sticky bits (os.FileMode.Perm() alone would drop them - e.g. the
// sticky bit on /tmp or a setgid dir). Symlinks in the final component are not
// followed (uses AT_SYMLINK_NOFOLLOW).
func (d *Dir) Chmod(rel string, mode os.FileMode) error {
	return d.withParent(rel, false, 0, func(parent *Dir, base string) (err error) {
		err = unix.Fchmodat(parent.fd, base, sysMode(mode), unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.EOPNOTSUPP) {
			// x/sys/unix.Fchmodat backs AT_SYMLINK_NOFOLLOW with the fchmodat2
			// syscall, added in Linux 6.6; on an older kernel (e.g. Raspberry Pi
			// OS's stock 6.1) fchmodat2 is ENOSYS and Fchmodat reports EOPNOTSUPP
			// instead of falling back - every non-symlink chmod during layer
			// extraction fails outright. Race-free equivalent that works on any
			// kernel: open the entry with O_NOFOLLOW (fails closed with ELOOP if
			// a symlink was swapped in after openDir) and chmod it through
			// /proc/self/fd, the standard pre-fchmodat2 "lchmod" trick.
			fd, oerr := unix.Openat(parent.fd, base, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if oerr != nil {
				return oerr
			}

			scope := ownership.NewScope()
			defer func() { err = errors.Join(err, scope.Close()) }()

			if sErr := ownFD(scope, fd); sErr != nil {
				return sErr
			}

			err = unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), sysMode(mode))
		}

		return err
	})
}

// sysMode maps an os.FileMode's permission and special bits to the raw mode bits
// the *at syscalls expect (os.FileMode encodes setuid/setgid/sticky in separate,
// non-syscall bit positions).
func sysMode(mode os.FileMode) uint32 {
	bits := uint32(mode.Perm())
	if mode&os.ModeSetuid != 0 {
		bits |= unix.S_ISUID
	}

	if mode&os.ModeSetgid != 0 {
		bits |= unix.S_ISGID
	}

	if mode&os.ModeSticky != 0 {
		bits |= unix.S_ISVTX
	}

	return bits
}

// Mknod creates a device special file at rel with the given mode and device
// number. The caller is responsible for including the file type bits (e.g.
// unix.S_IFCHR|0o600) in mode.
func (d *Dir) Mknod(rel string, mode uint32, dev int) error {
	return d.withParent(rel, true, 0o755, func(parent *Dir, base string) error {
		return unix.Mknodat(parent.fd, base, mode, dev)
	})
}

// Lutimes sets the access and modification times of the file named by rel
// without following a symlink in the final component
// (uses AT_SYMLINK_NOFOLLOW).
func (d *Dir) Lutimes(rel string, atime, mtime time.Time) error {
	return d.withParent(rel, false, 0, func(parent *Dir, base string) error {
		ts := []unix.Timespec{
			unix.NsecToTimespec(atime.UnixNano()),
			unix.NsecToTimespec(mtime.UnixNano()),
		}

		return unix.UtimesNanoAt(parent.fd, base, ts, unix.AT_SYMLINK_NOFOLLOW)
	})
}

// Lsetxattr sets an extended attribute on the file named by rel without
// following a symlink in the final component. Because Linux lacks a true
// setxattrat(2), this opens the path with O_PATH|O_NOFOLLOW to obtain an
// fd-rooted /proc/self/fd/<n> path that the kernel resolves without symlink
// traversal.
func (d *Dir) Lsetxattr(rel string, attr string, data []byte, flags int) error {
	return d.withParent(rel, false, 0, func(parent *Dir, base string) (err error) {
		// O_PATH opens the inode without following a symlink in base.
		fd, err := unix.Openat(parent.fd, base, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}

		scope := ownership.NewScope()
		defer func() { err = errors.Join(err, scope.Close()) }()

		if err := ownFD(scope, fd); err != nil {
			return err
		}

		// /proc/self/fd/<n> is an fd-relative path the kernel resolves directly to
		// the inode, so Setxattr here is equivalent to setxattrat with NOFOLLOW.
		return unix.Setxattr("/proc/self/fd/"+strconv.Itoa(fd), attr, data, flags)
	})
}

func (d *Dir) openDir(rel string, create bool, mode os.FileMode) (*Dir, error) {
	segs, err := parts(rel)
	if err != nil {
		return nil, err
	}

	return d.openSegments(segs, create, mode)
}

func (d *Dir) openSegments(segs []string, create bool, mode os.FileMode) (dir *Dir, err error) {
	if len(segs) == 0 {
		fd, err := unix.Dup(d.fd)
		if err != nil {
			return nil, err
		}

		return &Dir{fd: fd}, nil
	}

	scope := ownership.NewScope()
	defer func() { err = errors.Join(err, scope.Close()) }()

	cur := d.fd

	for i, part := range segs {
		next, openErr := unix.Openat(cur, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil && create && errors.Is(openErr, unix.ENOENT) {
			if mkErr := unix.Mkdirat(cur, part, uint32(mode.Perm())); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				return nil, mkErr
			}

			next, openErr = unix.Openat(cur, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}

		if openErr != nil {
			return nil, openErr
		}

		if i == len(segs)-1 {
			return &Dir{fd: next}, nil
		}

		if err := ownFD(scope, next); err != nil {
			return nil, err
		}

		cur = next
	}

	return nil, unix.ENOENT
}

func Clean(rel string) (string, error) {
	if rel == "" {
		return ".", nil
	}

	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("absolute path %q is not allowed", rel)
	}

	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %q escapes root", rel)
	}

	return clean, nil
}

func splitParent(rel string) (string, string, error) {
	clean, err := Clean(rel)
	if err != nil {
		return "", "", err
	}

	if clean == "." {
		return "", "", fmt.Errorf("file path required")
	}

	base := filepath.Base(clean)
	if base == "." || base == string(os.PathSeparator) {
		return "", "", fmt.Errorf("file path required")
	}

	return filepath.Dir(clean), base, nil
}

func parts(rel string) ([]string, error) {
	clean, err := Clean(rel)
	if err != nil {
		return nil, err
	}

	if clean == "." {
		return nil, nil
	}

	return strings.Split(clean, string(os.PathSeparator)), nil
}
