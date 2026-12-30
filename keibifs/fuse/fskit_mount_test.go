//go:build darwin && cgo
// +build darwin,cgo

/*
 * fskit_mount_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"os"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/keibifs/wire"
)

// testMountOptions picks the backend of the host tests: FSKit on a Mac that
// cannot load FUSE, else FUSE. KEIBIFS_TEST_BACKEND=fskit or fuse forces one,
// so that both backends run the same tests.
func testMountOptions() []string {
	switch os.Getenv("KEIBIFS_TEST_BACKEND") {
	case backendFSKit:
		return []string{"-o", "backend=" + backendFSKit}
	case backendFUSE:
		return nil
	}
	if 0 == c_hostFuseInit() {
		return []string{"-o", "backend=" + backendFSKit}
	}
	return nil
}

// fuseLoadable tells whether this process can load a FUSE library.
func fuseLoadable() bool { return 0 != c_hostFuseInit() }

// -o uid=N,gid=N replace the owner in every attribute reply and keep the mode:
// the kernel checks access on cached attributes, and a root-owned file would be
// read-only for the user.
func TestAttrOf_OwnerOption(t *testing.T) {
	st := Stat_t{Mode: S_IFREG | 0755, Uid: 0, Gid: 0, Nlink: 1, Size: 3}
	var a wire.Attr
	(&bridge{host: &FileSystemHost{}, uid: 501, gid: 20}).attrOf(&a, &st, 5, rootID)
	if a.UID != 501 || a.GID != 20 || a.Mode != 0755 {
		t.Fatalf("with uid=501,gid=20: UID %d GID %d mode %o, want 501 20 755", a.UID, a.GID, a.Mode)
	}
	(&bridge{host: &FileSystemHost{}, uid: -1, gid: -1}).attrOf(&a, &st, 5, rootID)
	if a.UID != 0 || a.GID != 0 {
		t.Fatalf("without the options: UID %d GID %d, want the file system's 0 0", a.UID, a.GID)
	}
}

func TestMountSource(t *testing.T) {
	if got := mountSource("/tmp", "ab12", false); got != "/tmp/keibifs/ab12+bridge" {
		t.Errorf("mountSource without access = %q", got)
	}
	if got := mountSource("/tmp", "ab12", true); got != "/tmp/keibifs/ab12+bridge+access" {
		t.Errorf("mountSource with access = %q", got)
	}
}

// While an FSKit mount is served, Getcontext must give the process's own
// identity: FSKit calls carry none, and a file created through the mount must
// belong to the user who mounted it, not to root.
func TestGetcontext_FSKitMountGivesTheProcessIdentity(t *testing.T) {
	fskitMounts.Add(1)
	defer fskitMounts.Add(-1)
	uid, gid, pid := Getcontext()
	if uid != uint32(os.Getuid()) || gid != uint32(os.Getgid()) || pid != 0 {
		t.Fatalf("Getcontext() = %d, %d, %d; want %d, %d, 0", uid, gid, pid, os.Getuid(), os.Getgid())
	}
}

// Without an FSKit mount, Getcontext keeps the FUSE context when FUSE can be
// loaded, and gives the process identity when it cannot (a Mac without
// macFUSE), instead of ending the process.
func TestBackendContext_FollowsFUSE(t *testing.T) {
	_, _, _, ok := backendContext()
	fuseLoads := 0 != c_hostFuseInit()
	if ok == fuseLoads {
		t.Fatalf("backendContext ok = %v with FUSE loadable = %v; want the opposite", ok, fuseLoads)
	}
}
