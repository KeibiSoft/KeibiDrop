//go:build !cgo && (linux || darwin)

// SPDX-License-Identifier: MIT

package fuse

import (
	"errors"
	"testing"
)

// A build without cgo on Linux and macOS has no FUSE: the host never mounts,
// and every call that needs a mount answers no, so the program goes on without
// one.
func TestNoCgoHost_NeverMounts(t *testing.T) {
	host := NewFileSystemHost(&FileSystemBase{})
	host.SetCapReaddirPlus(true)
	host.SetUseIno(true)
	if host.Mount(t.TempDir(), nil) {
		t.Fatal("a build without cgo mounted")
	}
	if host.Unmount() || host.Notify("/a", NOTIFY_CREATE) || host.NotifyItem("/a", NOTIFY_CREATE) {
		t.Fatal("unmount or notify reported success with nothing mounted")
	}
	if uid, gid, pid := Getcontext(); uid != 0 || gid != 0 || pid != 0 {
		t.Fatalf("Getcontext = %d, %d, %d; want no caller", uid, gid, pid)
	}
	if _, err := OptParse([]string{"-o", "ro"}, "ro"); !errors.Is(err, errNoCgo) {
		t.Fatalf("OptParse error = %v; want errNoCgo", err)
	}
}
