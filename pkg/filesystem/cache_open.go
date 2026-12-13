//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Opens the local cache copy of a friend's file for reading and
// ABOUTME: writing, also when the friend's mode has no write bit.

package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// openCacheFile opens the cache copy of a friend's file read-write, creating it
// with the friend's mode, so a listing shows that mode. A read-only mode (git
// makes its objects and packs 0444) let the first open fill the copy, and every
// later open of the same copy by this process failed with "permission denied":
// the copy stayed empty or partial, and git read zeros (2026-12-13, a repack on
// one Mac through Teleport). Such an open gets owner write for its own open
// only; the mode is put back at once, and the open descriptor keeps writing.
func openCacheFile(localPath string, mode uint32) (int, error) {
	fd, err := platOpen(localPath, syscall.O_RDWR|syscall.O_CREAT, mode)
	if err == nil || mode&0o200 != 0 || !errors.Is(err, fs.ErrPermission) {
		return fd, err
	}
	if cerr := os.Chmod(localPath, os.FileMode(mode|0o200)); cerr != nil {
		return fd, err
	}
	fd, err = platOpen(localPath, syscall.O_RDWR|syscall.O_CREAT, mode)
	_ = os.Chmod(localPath, os.FileMode(mode))
	return fd, err
}
