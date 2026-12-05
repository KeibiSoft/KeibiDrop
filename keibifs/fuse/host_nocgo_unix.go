//go:build !cgo && (linux || darwin)

// SPDX-License-Identifier: MIT
//
// FileSystemHost for a build without cgo on Linux and macOS: FUSE needs cgo
// there, so Mount reports false with the reason and kd runs in no-FUSE mode.
// The API keeps host.go's shape for CGO_ENABLED=0 builds.

package fuse

import (
	"errors"
	"fmt"
	"os"
)

// FileSystemHost is used to host a file system.
type FileSystemHost struct {
	fsop FileSystemInterface
}

// errNoCgo is the answer of every call that needs FUSE in this build.
var errNoCgo = errors.New("cgofuse: built without cgo, FUSE is not available")

// NewFileSystemHost creates a file system host.
func NewFileSystemHost(fsop FileSystemInterface) *FileSystemHost {
	return &FileSystemHost{fsop: fsop}
}

// SetCapCaseInsensitive does nothing in this build.
func (host *FileSystemHost) SetCapCaseInsensitive(value bool) {}

// SetCapReaddirPlus does nothing in this build.
func (host *FileSystemHost) SetCapReaddirPlus(value bool) {}

// SetCapDeleteAccess does nothing in this build.
func (host *FileSystemHost) SetCapDeleteAccess(value bool) {}

// SetCapOpenTrunc does nothing in this build.
func (host *FileSystemHost) SetCapOpenTrunc(value bool) {}

// SetDirectIO does nothing in this build.
func (host *FileSystemHost) SetDirectIO(value bool) {}

// SetUseIno does nothing in this build.
func (host *FileSystemHost) SetUseIno(value bool) {}

// SetOpWatchdog keeps the cgo host's API; this host never mounts, so it has no
// call to watch.
func (host *FileSystemHost) SetOpWatchdog(w *OpWatchdog) {}

// Mount reports false: this build has no FUSE. It says why on stderr, as the
// cgo host does for a backend the platform lacks.
func (host *FileSystemHost) Mount(mountpoint string, opts []string) bool {
	fmt.Fprintf(os.Stderr, "%v: cannot mount %s (run without a mount, e.g. KD_NO_FUSE=1)\n", errNoCgo, mountpoint)
	return false
}

// Unmount reports false: nothing is mounted.
func (host *FileSystemHost) Unmount() bool { return false }

// Notify reports false: nothing is mounted.
func (host *FileSystemHost) Notify(path string, action uint32) bool { return false }

// NotifyItem reports false: nothing is mounted.
func (host *FileSystemHost) NotifyItem(path string, action uint32) bool { return false }

// PurgeDirs does nothing: nothing is mounted.
func (host *FileSystemHost) PurgeDirs(dirs []string) {}

// Getcontext gives no caller: there is no FUSE call in this build.
func Getcontext() (uid uint32, gid uint32, pid int) {
	if uid, gid, pid, ok := backendContext(); ok {
		return uid, gid, pid
	}
	return 0, 0, 0
}

// OptParse needs the FUSE option parser, which this build lacks.
func OptParse(args []string, format string, vals ...interface{}) (outargs []string, err error) {
	return args, errNoCgo
}
