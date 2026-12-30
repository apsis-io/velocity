// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

package fdpath

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestParseMountInfoSubmounts(t *testing.T) {
	t.Parallel()

	const stateDir = "/var/lib/apsis/perigeos/pawns/node/pods/uid-1/volumes"

	const sample = "" +
		"40 1 0:34 / / rw,relatime shared:1 - btrfs /dev/vda3 rw\n" +
		"100 40 0:34 /a " + stateDir + "/configmap rw,relatime - btrfs /dev/vda3 rw\n" +
		"101 100 0:34 /b " + stateDir + "/configmap/config/derp ro,relatime shared:1 - btrfs /dev/vda3 rw\n" +
		"102 101 0:34 /b " + stateDir + "/configmap/config/derp ro,relatime shared:1 - btrfs /dev/vda3 rw\n" +
		"103 40 0:34 /c " + stateDir + "/emptydir/data-dir/config.json ro,relatime shared:1 - btrfs /dev/vda3 rw\n" +
		"104 40 0:34 /d " + stateDir + "/csi/pv-1/mount rw,relatime - ext4 /dev/sdb rw\n" +
		"105 40 0:34 /e " + stateDir + "-other/configmap rw,relatime - btrfs /dev/vda3 rw\n" +
		"106 40 0:34 /f " + stateDir + "/emptydir/my\\040vol rw,relatime - tmpfs tmpfs rw\n"

	got, err := ParseMountInfoSubmounts(strings.NewReader(sample), stateDir, stateDir+"/csi")
	if err != nil {
		t.Fatalf("ParseMountInfoSubmounts() unexpected error: %v", err)
	}

	want := []string{
		stateDir + "/emptydir/data-dir/config.json",
		stateDir + "/configmap/config/derp",
		stateDir + "/configmap/config/derp",
		stateDir + "/emptydir/my vol",
		stateDir + "/configmap",
	}

	if !slices.Equal(got, want) {
		t.Fatalf("ParseMountInfoSubmounts() =\n  %q\nwant:\n  %q", got, want)
	}
}

func TestParseMountInfoSubmounts_PropagatesReadError(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("mountinfo read failed")

	if _, err := ParseMountInfoSubmounts(iotest.ErrReader(wantErr), "/var/lib"); !errors.Is(err, wantErr) {
		t.Fatalf("ParseMountInfoSubmounts() err = %v, want %v", err, wantErr)
	}
}
