// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

// Package fdpath pins directories by file descriptor and performs relative
// openat-style filesystem operations without symlink traversal or mount-boundary
// escapes.
//
// On Linux, Dir, openat2 bounded readers, STATX_MNT_ID mountpoint checks, and
// ownership-wrapped constructors (OpenOwned, OpenOrCreateOwned, OpenFileOwned,
// OpenDirOwned) are available. Mountinfo parsing (SubmountsUnder,
// ParseMountInfoSubmounts, UnescapeMountField) is pure Go and compiles on all
// platforms.
package fdpath
