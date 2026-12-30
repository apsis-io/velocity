// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"errors"

	"golang.org/x/sys/unix"
)

// ErrMountBoundary is returned by RemoveAll when it reaches a subdirectory that
// is itself the root of a mount. RemoveAll REFUSES to descend, because doing so
// would recurse INTO the mounted filesystem and unlink its contents at the
// SOURCE — the CVE-2017-1002101 class of teardown data-loss.
//
// The concrete incident this guards against: a pod bind-mounts host /etc into
// its rootfs (e.g. a "fix-sysctls" container at <rootfs>/host-etc). If that
// bind is not unmounted before the pod's workspace dir is reaped, a naive
// recursive delete walks through the still-attached bind and deletes host /etc.
// O_NOFOLLOW (which fdpath already uses everywhere) stops a SYMLINK escape but
// does nothing against a bind mount — the kernel descends into a bind exactly
// like any real directory.
//
// A well-behaved teardown unmounts every submount first, so this error never
// fires in normal operation; when it DOES fire it means an unmount was missed
// or raced, and failing loud (leaking the dir, which a reboot clears) is
// strictly safer than deleting the mounted-from data. The sentinel is distinct
// so a caller can tell "still mounted" apart from an ordinary I/O error.
var ErrMountBoundary = errors.New("fdpath: refusing to RemoveAll through a mount boundary")

// mountID returns the mount ID of the entry named base relative to dirfd, and
// whether the running kernel reported one. It is used to detect a mount
// boundary by comparing a directory's mount ID to its parent's: a bind mount
// has a DISTINCT mount ID even when it shares the parent's st_dev (host /etc
// bound under a pod dir on the same root filesystem), so a mnt_id comparison
// catches same-device binds that a device-number check would miss.
//
// STATX_MNT_ID is Linux 5.8+; on an older kernel that does not populate it, ok
// is false and the caller skips the boundary check (falling back to the prior
// behavior rather than erroring). Symlinks in base are not followed, and
// AT_NO_AUTOMOUNT avoids triggering an automount just to stat it.
func mountID(dirfd int, base string) (id uint64, ok bool, err error) {
	flags := unix.AT_SYMLINK_NOFOLLOW | unix.AT_NO_AUTOMOUNT
	if base == "" {
		// Stat dirfd itself. Without AT_EMPTY_PATH an empty pathname is ENOENT.
		flags |= unix.AT_EMPTY_PATH
	}

	var stx unix.Statx_t
	if err := unix.Statx(
		dirfd, base,
		flags,
		unix.STATX_MNT_ID,
		&stx,
	); err != nil {
		return 0, false, err
	}

	if stx.Mask&unix.STATX_MNT_ID == 0 {
		return 0, false, nil // kernel didn't populate it (pre-5.8)
	}

	return stx.Mnt_id, true, nil
}

// crossesMountBoundary reports whether the entry named base (relative to
// parentFD) is the root of a mount distinct from parentFD's own mount - i.e.
// descending into base leaves parentFD's filesystem. This is the single check
// behind every RemoveAll mount guard: removeChildren calls it per subdir to
// avoid recursing THROUGH a bind, and package RemoveAll calls it on the
// top-level target itself (whose children share its mount id, so the per-child
// check would never catch a target that IS a mount - e.g. RemoveAll on a bind
// of host /etc). A kernel that does not report mount IDs (pre-5.8) yields false
// (no guard, prior behavior). base "" checks parentFD itself.
func crossesMountBoundary(parentFD int, base string) (bool, error) {
	parentMnt, okParent, err := mountID(parentFD, "")
	if err != nil || !okParent {
		return false, err
	}

	childMnt, okChild, err := mountID(parentFD, base)
	if err != nil {
		return false, err
	}

	return okChild && childMnt != parentMnt, nil
}
