// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The op watchdog: no file system call keeps its caller waiting forever.
// ABOUTME: Lock-free, allocation-free slots on the hot path; a once-a-second scan reports.

package fuse

import (
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// OpWatchdog bounds how long one file system call may run. The kernel holds the
// calling program until this process answers. On Linux nothing else ends that
// wait, and the limits of macFUSE and WinFsp are long, so one call stuck in this
// process can freeze every program that touches the mount. A call older than the
// warn age is reported once (onSlow). A call that was reported and is older than
// the abort age calls onAbort once, which releases the mount where that frees
// the callers.
//
// It is the one timer the file system keeps, as a last line of defence: it
// changes no other logic. Every call pays one begin and one end on the hot path:
// a free slot claimed by compare-and-swap and cleared after, with no lock and no
// allocation (BenchmarkOpWatchdog_BeginEnd).
type OpWatchdog struct {
	warn, abort int64 // nanoseconds
	onSlow      func(op string, age time.Duration)
	onAbort     func(op string, age time.Duration)
	now         func() int64 // monotonic nanoseconds; a test sets its own

	slots   [watchSlots]watchSlot
	aborted atomic.Bool

	stop     chan struct{}
	stopOnce sync.Once
}

// watchSlots bounds the calls watched at once; past it a call runs unwatched.
// libfuse, WinFsp and FSKit run far fewer calls in parallel.
const watchSlots = 512

// watchSlot is one call in flight: start is 0 when the slot is free. op holds
// the opCode, and warnedBit once the scan reported this occupancy. Padded to a
// cache line, so calls on different cores never share one.
type watchSlot struct {
	start atomic.Int64
	op    atomic.Uint32
	_     [52]byte
}

const warnedBit = 1 << 16

// opCode names a call without a string on the hot path.
type opCode uint16

// The calls of host.go, then FSKit's wire ops from opFSKit on.
const (
	opUnknown opCode = iota
	opInit
	opDestroy
	opStatfs
	opMknod
	opMkdir
	opUnlink
	opRmdir
	opLink
	opSymlink
	opReadlink
	opRename
	opChmod
	opChown
	opUtimens
	opAccess
	opCreate
	opOpen
	opGetattr
	opTruncate
	opRead
	opWrite
	opFlush
	opRelease
	opFsync
	opOpendir
	opReaddir
	opReleasedir
	opFsyncdir
	opSetxattr
	opGetxattr
	opRemovexattr
	opListxattr
	opChflags
	opSetcrtime
	opSetchgtime
	opGetpath
	opFtruncate
	opFgetattr
	opFSKit opCode = 64 // + the FSKit wire op
)

var opNames = func() (n [opFSKit + 64]string) {
	for i, s := range []string{"unknown", "init", "destroy", "statfs", "mknod", "mkdir", "unlink", "rmdir",
		"link", "symlink", "readlink", "rename", "chmod", "chown", "utimens", "access", "create", "open",
		"getattr", "truncate", "read", "write", "flush", "release", "fsync", "opendir", "readdir",
		"releasedir", "fsyncdir", "setxattr", "getxattr", "removexattr", "listxattr", "chflags",
		"setcrtime", "setchgtime", "getpath", "ftruncate", "fgetattr"} {
		n[i] = s
	}
	for i := range 64 {
		n[int(opFSKit)+i] = "fskit-op-" + strconv.Itoa(i)
	}
	return n
}()

func (o opCode) String() string {
	if int(o) < len(opNames) && opNames[o] != "" {
		return opNames[o]
	}
	return "op-" + strconv.Itoa(int(o))
}

var monoBase = time.Now()

func monoNow() int64 { return int64(time.Since(monoBase)) + 1 } // never 0: 0 marks a free slot

// NewOpWatchdog returns a watchdog for one mount. Give it to the host with
// SetOpWatchdog before Mount. onSlow and onAbort may be nil.
func NewOpWatchdog(warn, abort time.Duration, onSlow, onAbort func(op string, age time.Duration)) *OpWatchdog {
	return &OpWatchdog{
		warn:    int64(warn),
		abort:   int64(abort),
		onSlow:  onSlow,
		onAbort: onAbort,
		now:     monoNow,
		stop:    make(chan struct{}),
	}
}

// begin claims a slot for one call and returns its index for end; -1 when the
// watchdog is nil or every slot is taken. Use it as defer w.end(w.begin(op)).
func (w *OpWatchdog) begin(op opCode) int32 {
	if w == nil {
		return -1
	}
	now := w.now()
	i := rand.Uint32() % watchSlots // a random start keeps the cores apart
	for range watchSlots {
		s := &w.slots[i]
		if s.start.Load() == 0 && s.start.CompareAndSwap(0, now) {
			s.op.Store(uint32(op))
			return int32(i)
		}
		i = (i + 1) % watchSlots
	}
	return -1
}

// end frees the slot begin returned.
func (w *OpWatchdog) end(slot int32) {
	if w == nil || slot < 0 {
		return
	}
	w.slots[slot].start.Store(0)
}

// check reports the calls past the warn age, once each, and aborts once for a
// call that was reported before and is now past the abort age: an occupancy is
// warned first, so a slot freed and taken again in between never counts as old.
// The callbacks run on the checking goroutine, outside any slot.
func (w *OpWatchdog) check() {
	now := w.now()
	for i := range w.slots {
		s := &w.slots[i]
		start := s.start.Load()
		if start == 0 {
			continue
		}
		op := s.op.Load()
		if s.start.Load() != start { // ended and taken again while read
			continue
		}
		age := now - start
		if age < w.warn {
			continue
		}
		if op&warnedBit == 0 {
			if s.op.CompareAndSwap(op, op|warnedBit) && w.onSlow != nil {
				w.onSlow(opCode(op).String(), time.Duration(age))
			}
			continue
		}
		if age >= w.abort && w.aborted.CompareAndSwap(false, true) && w.onAbort != nil {
			w.onAbort(opCode(op&^warnedBit).String(), time.Duration(age))
		}
	}
}

// inFlight is the number of calls running now.
func (w *OpWatchdog) inFlight() int {
	n := 0
	for i := range w.slots {
		if w.slots[i].start.Load() != 0 {
			n++
		}
	}
	return n
}

// run checks every interval until Stop.
func (w *OpWatchdog) run(interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			w.check()
		case <-w.stop:
			return
		}
	}
}

// Stop ends the checks. Safe to call more than once.
func (w *OpWatchdog) Stop() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() { close(w.stop) })
}
