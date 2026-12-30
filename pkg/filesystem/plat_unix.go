// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//go:build !windows && !android

package filesystem

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

const platENODATA = syscall.ENODATA

// openFileShared opens a cache file. POSIX lets a rename or delete through
// an open handle, so it is plain os.OpenFile.
func openFileShared(name string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(name, flag, perm) // #nosec G304 -- cache-internal paths
}

// isDirNotEmpty reports an rmdir or rename refused for a directory not empty.
func isDirNotEmpty(err error) bool { return errors.Is(err, syscall.ENOTEMPTY) }

const platDiskModeIsAuthoritative = true

func platTruncate(path string, size int64) error {
	return syscall.Truncate(path, size)
}

func platUnlink(path string) error {
	return syscall.Unlink(path)
}

func platRename(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}

func platOpen(path string, flags int, mode uint32) (int, error) {
	return syscall.Open(path, flags, mode)
}

// platOpendir opens a directory. On Unix, Open accepts O_DIRECTORY.
func platOpendir(path string) (int, error) {
	return syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
}

func platClose(fd int) error {
	return syscall.Close(fd)
}

func platFsync(fd int) error {
	return syscall.Fsync(fd)
}

func platPread(fd int, buf []byte, offset int64) (int, error) {
	return syscall.Pread(fd, buf, offset)
}

func platPwrite(fd int, buf []byte, offset int64) (int, error) {
	return syscall.Pwrite(fd, buf, offset)
}

func platMkdir(path string, mode uint32) error {
	return syscall.Mkdir(path, mode)
}

func platMknod(path string, mode uint32, dev int) error {
	return syscall.Mknod(path, mode, dev)
}

func platChmod(path string, mode uint32) error {
	return syscall.Chmod(path, mode)
}

func platChown(path string, uid int, gid int) error {
	return syscall.Lchown(path, uid, gid)
}

// platLstat returns a winfuse.Stat_t populated via syscall.Lstat.
func platLstat(path string) (winfuse.Stat_t, error) {
	var raw syscall.Stat_t
	if err := syscall.Lstat(path, &raw); err != nil {
		return winfuse.Stat_t{}, err
	}
	var st winfuse.Stat_t
	copyFusestatFromGostat(&st, &raw)
	return st, nil
}

// platStat returns a winfuse.Stat_t populated via syscall.Stat.
func platStat(path string) (winfuse.Stat_t, error) {
	var raw syscall.Stat_t
	if err := syscall.Stat(path, &raw); err != nil {
		return winfuse.Stat_t{}, err
	}
	var st winfuse.Stat_t
	copyFusestatFromGostat(&st, &raw)
	return st, nil
}

// platStatfs returns a winfuse.Statfs_t populated via syscall.Statfs.
func platStatfs(path string) (winfuse.Statfs_t, error) {
	var raw syscall.Statfs_t
	if err := syscallStatfs(path, &raw); err != nil {
		return winfuse.Statfs_t{}, err
	}
	var st winfuse.Statfs_t
	copyFusestatfsFromGostatfs(&st, &raw)
	return st, nil
}

// hasHoles reports that some part of the file was never written. A file system
// that does not keep holes says that there is none.
func hasHoles(real string, size int64) bool {
	f, err := os.Open(real) // #nosec G304 -- a path in the save folder
	if err != nil {
		return false
	}
	defer f.Close()
	at, err := unix.Seek(int(f.Fd()), 0, unix.SEEK_HOLE)
	return err == nil && at < size
}
