// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"os"

	"github.com/apsis-io/velocity/ownership"
)

// OpenOwned pins an existing directory by file descriptor under an
// *ownership.Owner[*Dir].
//
// Using the owned handle prevents close-while-in-use (fd reuse) races when
// callers borrow via View/WithRead or retire with Seal/Drained before Release,
// integrates with ownership.Scope, enables explicit Move/IntoShared handoff,
// and backs Close with the ownership drop net.
//
//velocity:acquires
func OpenOwned(path string) (*ownership.Owner[*Dir], error) {
	d, err := Open(path)
	if err != nil {
		return nil, err
	}

	return ownership.NewCloser(d), nil
}

// OpenOrCreateOwned ensures path exists and pins it under an
// *ownership.Owner[*Dir].
//
//velocity:acquires
func OpenOrCreateOwned(path string, mode os.FileMode) (*ownership.Owner[*Dir], error) {
	d, err := OpenOrCreate(path, mode)
	if err != nil {
		return nil, err
	}

	return ownership.NewCloser(d), nil
}

// OpenDirOwned opens (and optionally creates) a subdirectory at rel relative to
// d without following symlinks and returns it under an *ownership.Owner[*Dir].
//
//velocity:acquires
func (d *Dir) OpenDirOwned(rel string, create bool, mode os.FileMode) (*ownership.Owner[*Dir], error) {
	sub, err := d.openDir(rel, create, mode)
	if err != nil {
		return nil, err
	}

	return ownership.NewCloser(sub), nil
}

// OpenFileOwned opens or creates a file at rel relative to d without following
// symlinks and returns it under an *ownership.Owner[*os.File].
//
//velocity:acquires
func (d *Dir) OpenFileOwned(rel string, flags int, mode os.FileMode) (*ownership.Owner[*os.File], error) {
	f, err := d.OpenFile(rel, flags, mode)
	if err != nil {
		return nil, err
	}

	return ownership.NewCloser(f), nil
}
