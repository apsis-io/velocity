// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package fdpath

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestRemoveAll_RefusesThroughBindMount is the regression for the catastrophic
// host-/etc deletion: a pod bind-mounted host /etc into its rootfs
// (<rootfs>/host-etc), and when the pod workspace dir was reaped WITHOUT the
// bind being unmounted first, RemoveAll walked through the bind and unlinked
// the mounted-from files at their source. RemoveAll must instead refuse to
// recurse through the mount boundary (ErrMountBoundary), leaving the source
// untouched.
//
// Uses a SAME-filesystem bind (source and mountpoint under the same tmp tree,
// hence the same st_dev) to prove the guard catches what a device-number check
// cannot - which is exactly the real incident (host /etc and the pod dir both
// live on the one root btrfs).
func TestRemoveAll_RefusesThroughBindMount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a bind mount")
	}

	root := t.TempDir()

	// The "host" data we must NOT lose (stand-in for host /etc).
	source := filepath.Join(root, "source-etc")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}

	precious := filepath.Join(source, "passwd")
	if err := os.WriteFile(precious, []byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The pod workspace whose teardown reaps everything under it.
	workspace := filepath.Join(root, "pod", "containers", "c.rootfs")

	bindTarget := filepath.Join(workspace, "host-etc")
	if err := os.MkdirAll(bindTarget, 0o755); err != nil {
		t.Fatal(err)
	}

	// Bind-mount the source onto the pod's host-etc, same filesystem as the
	// workspace (the case a device-number guard would miss).
	if err := unix.Mount(source, bindTarget, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind mount: %v", err)
	}
	defer func() {
		if err := unix.Unmount(bindTarget, unix.MNT_DETACH); err != nil {
			t.Logf("cleanup unmount: %v", err)
		}
	}()

	// Reap the pod dir WITHOUT unmounting first - the exact bug trigger.
	err := RemoveAll(filepath.Join(root, "pod"))
	if !errors.Is(err, ErrMountBoundary) {
		t.Fatalf("RemoveAll returned %v, want ErrMountBoundary (it must refuse to delete through the bind)", err)
	}

	// The mounted-from data must be intact - the whole point.
	if _, err := os.Stat(precious); err != nil {
		t.Fatalf("source file was deleted through the bind mount: %v", err)
	}
}

// bindMount binds source onto target (same filesystem) and registers a lazy
// unmount for cleanup. Fails the test if the bind can't be made.
func bindMount(t *testing.T, source, target string) {
	t.Helper()

	if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind mount %s -> %s: %v", source, target, err)
	}

	t.Cleanup(func() { _ = unix.Unmount(target, unix.MNT_DETACH) })
}

// writeHostFile creates dir/name with content and returns the full path.
func writeHostFile(t *testing.T, dir, name, content string) string {
	t.Helper()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	return p
}

// TestRemoveAll_RefusesThroughNestedBind is the deeper variant: the bind is
// several directories down inside the workspace (host-PID rootfs binds live at
// <pod>/containers/<c>.rootfs/host-etc). RemoveAll must still refuse before it
// ever reaches the bind, with the source intact.
func TestRemoveAll_RefusesThroughNestedBind(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a bind mount")
	}

	root := t.TempDir()
	source := filepath.Join(root, "source-etc")
	precious := writeHostFile(t, source, "shadow", "root:!:19000::::::\n")

	bindTarget := filepath.Join(root, "pod", "containers", "c.rootfs", "host-etc")
	if err := os.MkdirAll(bindTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	// A sibling file next to the deep bind, to prove ordinary contents are still
	// reaped up to the boundary.
	writeHostFile(t, filepath.Join(root, "pod", "containers", "c.rootfs"), "config.json", "{}")
	bindMount(t, source, bindTarget)

	if err := RemoveAll(filepath.Join(root, "pod")); !errors.Is(err, ErrMountBoundary) {
		t.Fatalf("RemoveAll = %v, want ErrMountBoundary", err)
	}

	if _, err := os.Stat(precious); err != nil {
		t.Fatalf("source deleted through nested bind: %v", err)
	}
}

// TestRemoveAll_RefusesWithMultipleBinds proves the guard holds when a pod has
// more than one host bind (a real pod can mount host /etc AND, say, host
// /var/run) - neither source may be touched.
func TestRemoveAll_RefusesWithMultipleBinds(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a bind mount")
	}

	root := t.TempDir()
	srcA := filepath.Join(root, "src-etc")
	srcB := filepath.Join(root, "src-run")
	pA := writeHostFile(t, srcA, "passwd", "root:x:0:0::/root:/bin/sh\n")
	pB := writeHostFile(t, srcB, "utmp", "session-data\n")

	base := filepath.Join(root, "pod", "containers", "c.rootfs")
	tA := filepath.Join(base, "host-etc")

	tB := filepath.Join(base, "host-run")
	for _, d := range []string{tA, tB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	bindMount(t, srcA, tA)
	bindMount(t, srcB, tB)

	if err := RemoveAll(filepath.Join(root, "pod")); !errors.Is(err, ErrMountBoundary) {
		t.Fatalf("RemoveAll = %v, want ErrMountBoundary", err)
	}

	for _, p := range []string{pA, pB} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("a bind source was deleted: %s: %v", p, err)
		}
	}
}

// TestRemoveAll_RefusesTargetThatIsItselfAMount closes the top-level gap: when
// RemoveAll is called directly ON a path that is itself a bind mount, the
// target's own children share its mount id, so the per-child guard alone can't
// see it. RemoveAll must still refuse (crossesMountBoundary on the target) and
// leave the mounted-from source whole.
func TestRemoveAll_RefusesTargetThatIsItselfAMount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a bind mount")
	}

	root := t.TempDir()
	source := filepath.Join(root, "source-etc")
	precious := writeHostFile(t, source, "hostname", "engix99\n")

	target := filepath.Join(root, "bind-of-etc")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	bindMount(t, source, target)

	if err := RemoveAll(target); !errors.Is(err, ErrMountBoundary) {
		t.Fatalf("RemoveAll(mount target) = %v, want ErrMountBoundary", err)
	}

	if _, err := os.Stat(precious); err != nil {
		t.Fatalf("source deleted when the mount was the RemoveAll target: %v", err)
	}
}

// TestRemoveAll_DeletesNormalTreeAfterUnmount confirms the guard does not
// regress ordinary teardown: once the submount is gone, RemoveAll reaps the
// whole tree as before.
func TestRemoveAll_DeletesNormalTreeAfterUnmount(t *testing.T) {
	root := t.TempDir()

	tree := filepath.Join(root, "pod", "containers", "c.rootfs", "sub")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(tree, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RemoveAll(filepath.Join(root, "pod")); err != nil {
		t.Fatalf("RemoveAll of an unmounted tree failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(root, "pod")); !os.IsNotExist(err) {
		t.Fatalf("pod dir survived RemoveAll: stat err = %v", err)
	}
}
