// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

// ABOUTME: macOS reads ahead of programs by itself. A big file of the friend's
// ABOUTME: goes without that while it loads over a slow line; any other has it.

package filesystem

import (
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/KeibiSoft/KeibiDrop/internal/seam"
)

// kernelAheadLimit is the size up to which a friend's file keeps the kernel's
// read-ahead while it loads. Our own window starts only past it
// (streamProvenLocked).
const kernelAheadLimit = ReadAheadBlock / 2

// gigabitFetch is what one fetch gets on a gigabit line that it shares with a
// second one, a little less (linkRate). From here on a loading file keeps the
// kernel's read-ahead: 192 MB take under 2 s, and the 24 MB that a film still has
// when macOS asks for them last longer. Below, a program that reads 4 KB at a
// time loses nothing: it takes 65 to 85 MB/s without the kernel's help.
const gigabitFetch = 48 << 20

// kernelAhead is what one file has asked of the kernel.
type kernelAhead struct {
	off  atomic.Bool // no read-ahead, while a program has the file open
	mu   sync.Mutex  // one switch at a time
	path string      // on the volume, from the last switch
}

// switchKernel is kernelReadAhead; a test replaces it.
var switchKernel = seam.New(kernelReadAhead)

// paceKernel stops macOS reading ahead of f while it loads over a slow line.
// macOS reads twice as far ahead each time, up to 192 MB, and macFUSE fetches that
// inside the program's own read: a film over 20 Mbit/s stood still for up to 28 s
// (2026-12-30). Our own window (maybeReadAhead) reads ahead and holds no read up.
// Every other file keeps the kernel's read-ahead: a program that reads 4 KB at a
// time (SQLite, zip) is up to ten times slower without it. Each open that finds
// the file closed asks again, because macFUSE forgets with the last close
// (forgetKernelAhead); the first fetch of a mount asks too, it tells the line.
func (d *Dir) paceKernel(f *File, path string) {
	root := d.rateRoot()
	rate := root.linkRate.Load()
	if root.mountedAt == "" || rate == 0 || rate >= gigabitFetch {
		return
	}
	f.metaMu.RLock()
	loads := writeNeedsFillLocked(f) && f.Bitmap.FileSize() > kernelAheadLimit
	f.metaMu.RUnlock()
	if loads && f.kernelAhead.off.CompareAndSwap(false, true) {
		go f.switchKernelAhead(filepath.Join(root.mountedAt, path), false)
	}
}

// resumeKernelAhead gives the kernel's read-ahead back to the programs that have
// f open, once no part is missing.
func (f *File) resumeKernelAhead() {
	if !f.kernelAhead.off.CompareAndSwap(true, false) {
		return
	}
	go func() {
		f.kernelAhead.mu.Lock()
		path := f.kernelAhead.path
		f.kernelAhead.mu.Unlock()
		f.switchKernelAhead(path, true)
	}()
}

// forgetKernelAhead follows the last close of f: macFUSE starts the next open
// with its read-ahead on.
func (f *File) forgetKernelAhead() { f.kernelAhead.off.Store(false) }

// switchKernelAhead turns the kernel's read-ahead of f on or off, unless f wants the
// other by now or nobody has it open any more. It opens the file on the volume, so it
// runs on its own goroutine and with no lock of the file system held: the open that
// asks for it has to return first.
func (f *File) switchKernelAhead(path string, on bool) {
	k := &f.kernelAhead
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.off.Load() == on || f.CountOpenDescriptors() == 0 {
		return
	}
	k.path = path
	if err := switchKernel.Load()(path, on); err != nil && !on {
		k.off.Store(false) // the next fetch or open tries again
	}
}
