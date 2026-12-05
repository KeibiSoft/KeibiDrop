//go:build !darwin || !cgo
// +build !darwin !cgo

/*
 * backend_other.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"fmt"
	"os"
	"syscall"
)

// bridge is an FSKit mount. This platform has none, so host.mnt stays nil.
type bridge struct{}

// mountBackend refuses every backend but FUSE on this platform.
func (host *FileSystemHost) mountBackend(mountpoint string, o mountOptions) bool {
	fmt.Fprintf(os.Stderr, "cgofuse: backend %q is not available on this platform\n", o.backend)
	return false
}

func (host *FileSystemHost) unmountFSKit() bool { return false }

func (host *FileSystemHost) notifyFSKit(path string, action uint32) bool { return false }

func (host *FileSystemHost) notifyFSKitItem(path string, action uint32) bool { return false }

func (host *FileSystemHost) purgeDirsFSKit(dirs []string) {}

// NotifyErrno is Notify with the reason. Only the FSKit backend gives one, so
// on this platform it is always ENOSYS.
func (host *FileSystemHost) NotifyErrno(path string) int {
	return int(syscall.ENOSYS)
}

// backendContext gives no caller identity on this platform: Getcontext uses
// the FUSE context.
func backendContext() (uid uint32, gid uint32, pid int, ok bool) {
	return 0, 0, 0, false
}
