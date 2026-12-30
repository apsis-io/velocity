// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// ErrNoMountID is returned when the kernel does not report mount IDs
// (STATX_MNT_ID is Linux 5.8+).
//
// Returned rather than silently answering "not a mountpoint", because the
// callers that ask this question use the answer to decide whether to MOUNT
// something. A false negative there does not skip a check, it stacks a bind -
// and a caller that keeps stacking one per reconcile builds a mount table until
// the machine crawls. Let the caller decide what an unknown answer means.
var ErrNoMountID = errors.New("fdpath: kernel does not report mount IDs (needs Linux 5.8+)")

// IsMountpoint reports whether path is the root of a mount distinct from its
// parent directory's.
//
// COMPARES MOUNT IDS, NOT DEVICE NUMBERS. The st_dev test that suggests itself -
// st_dev(path) != st_dev(parent) - detects a different FILESYSTEM mounted on a
// directory and is blind to a bind mount within one filesystem, which has an
// identical st_dev to its parent.
//
// That blindness is not theoretical. internal/tidal's raw-view bind used the
// st_dev test as its idempotence guard; because a bind of one directory onto
// another on the same btrfs subvolume shares st_dev, the guard could never fire,
// and a single Pending pod stacked 1683 identical binds - a 3494-entry, 1.1 MB
// mount table that made every mount-table reader on the machine (file managers
// watching /proc/self/mountinfo) burn 75 ms of system time per change.
//
// The mount-boundary guard in this package already knew this; the tidal guard
// simply did not use it. That is why this is exported.
func IsMountpoint(path string) (bool, error) {
	self, err := mountIDOf(path)
	if err != nil {
		return false, err
	}

	parent, err := mountIDOf(filepath.Dir(path))
	if err != nil {
		return false, err
	}

	return self != parent, nil
}

// mountIDOf is mountID for an absolute path.
func mountIDOf(path string) (uint64, error) {
	var stx unix.Statx_t
	if err := unix.Statx(
		unix.AT_FDCWD, path,
		unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT,
		unix.STATX_MNT_ID,
		&stx,
	); err != nil {
		return 0, err
	}

	if stx.Mask&unix.STATX_MNT_ID == 0 {
		return 0, ErrNoMountID
	}

	return stx.Mnt_id, nil
}
