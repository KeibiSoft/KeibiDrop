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
	return openCacheFD(localPath, syscall.O_RDWR|syscall.O_CREAT, mode)
}

// openCacheFD is openCacheFile for any flags: every open of a cache copy that
// writes goes through it. A copy that already exists keeps the friend's mode,
// so the mode put back is the copy's own, read again, and mode is only the mode
// a new copy is created with. The persistent cache FD of a download and the
// lazy one of a read opened the copy with a bare platOpen, so a friend's 0444
// pack refused them: the open answered EIO and git called the repo broken
// (2026-12-13: "bad tree object" for 5 minutes after the friend's git gc).
func openCacheFD(localPath string, flags int, mode uint32) (int, error) {
	fd, err := platOpen(localPath, flags, mode)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return fd, err
	}
	st, serr := os.Stat(localPath)
	if serr != nil || st.Mode().Perm()&0o200 != 0 {
		return fd, err // not the read-only copy: another cause
	}
	keep := st.Mode().Perm()
	if cerr := os.Chmod(localPath, keep|0o200); cerr != nil {
		return fd, err
	}
	fd, err = platOpen(localPath, flags, mode)
	_ = os.Chmod(localPath, keep)
	return fd, err
}
