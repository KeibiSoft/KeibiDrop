// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

// ABOUTME: The failsafe for a stuck file system call: past the abort age the mount
// ABOUTME: is released in the kernel first, so no program stays frozen on it.

package filesystem

import (
	"bytes"
	"runtime/pprof"
	"sync/atomic"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// fuseOpWarn and fuseOpAbort bound one file system call. Every read already ends
// in data or EIO well inside fuseOpAbort; a call that reaches it is a bug, and
// the failsafe then trades the mount for the programs waiting on it. Seams for
// tests.
var (
	fuseOpWarn  atomic.Int64 // nanoseconds
	fuseOpAbort atomic.Int64
)

func init() {
	fuseOpWarn.Store(int64(10 * time.Second))
	fuseOpAbort.Store(int64(60 * time.Second))
}

// newOpWatchdog is the watchdog for one mount of fs.
func (fs *FS) newOpWatchdog() *winfuse.OpWatchdog {
	return winfuse.NewOpWatchdog(time.Duration(fuseOpWarn.Load()), time.Duration(fuseOpAbort.Load()),
		func(op string, age time.Duration) {
			fs.logger.Warn("File system call is slow", "op", op, "age", age.Round(time.Millisecond))
		},
		fs.abortStuckMount)
}

// abortStuckMount releases the mount because one call has run past fuseOpAbort.
// It first frees the kernel side, which takes no lock a stuck call can hold:
// the kernel then fails every pending call and the programs waiting on the mount
// go on (abortKernelSide). The goroutine dump names the call that stuck. The
// regular unmount runs after, on its own, because it waits on locks.
func (fs *FS) abortStuckMount(op string, age time.Duration) {
	var dump bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&dump, 1)
	fs.logger.Error("File system call stuck; releasing the mount so no program stays frozen",
		"op", op, "age", age.Round(time.Millisecond), "mountPoint", fs.mountPoint, "goroutines", dump.String())
	mp := fs.mountPoint
	if !abortReleasesCallers {
		return // this OS frees a stuck caller another way, or not yet (see abortReleasesCallers)
	}
	go func() {
		if err := abortKernelSide(mp); err != nil {
			fs.logger.Warn("Kernel-side release of the mount failed", "mountPoint", mp, "error", err)
		}
		fs.Unmount()
	}()
}
