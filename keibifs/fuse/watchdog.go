// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The op watchdog: no file system call keeps its caller waiting forever.
// ABOUTME: Past the abort age the host ends the session, which fails every pending call.

package fuse

import (
	"sync"
	"time"
)

// OpWatchdog bounds how long one file system call may run. The kernel holds the
// calling program until this process answers. On Linux nothing else ends that
// wait, and the limits of macFUSE and WinFsp are long, so one call stuck in this
// process can freeze every program that touches the mount, Finder and Explorer
// included. A call older than the warn age is reported once (onSlow). A call
// older than the abort age calls onAbort once, which must end the session (an
// unmount): the kernel then fails every pending call, on every platform, and no
// program stays frozen on the mount.
type OpWatchdog struct {
	warn, abort time.Duration
	onSlow      func(op string, age time.Duration)
	onAbort     func(op string, age time.Duration)
	now         func() time.Time

	mu       sync.Mutex
	next     uint64
	inflight map[uint64]*watchedCall
	aborted  bool

	stop     chan struct{}
	stopOnce sync.Once
}

type watchedCall struct {
	op     string
	start  time.Time
	warned bool
}

// NewOpWatchdog returns a watchdog for one mount. Give it to the host with
// SetOpWatchdog before Mount. onSlow and onAbort may be nil.
func NewOpWatchdog(warn, abort time.Duration, onSlow, onAbort func(op string, age time.Duration)) *OpWatchdog {
	return &OpWatchdog{
		warn:     warn,
		abort:    abort,
		onSlow:   onSlow,
		onAbort:  onAbort,
		now:      time.Now,
		inflight: make(map[uint64]*watchedCall),
		stop:     make(chan struct{}),
	}
}

// begin records a call and returns the function that ends it. A nil watchdog
// records nothing.
func (w *OpWatchdog) begin(op string) func() {
	if w == nil {
		return func() {}
	}
	w.mu.Lock()
	w.next++
	id := w.next
	w.inflight[id] = &watchedCall{op: op, start: w.now()}
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		delete(w.inflight, id)
		w.mu.Unlock()
	}
}

// check reports the calls past the warn age, once each, and aborts once when a
// call is past the abort age. The callbacks run outside the lock, so an onAbort
// that unmounts cannot deadlock with the calls it ends.
func (w *OpWatchdog) check() {
	now := w.now()
	var slow []watchedCall
	var stuck *watchedCall
	w.mu.Lock()
	for _, c := range w.inflight {
		age := now.Sub(c.start)
		if age >= w.warn && !c.warned {
			c.warned = true
			slow = append(slow, *c)
		}
		if age >= w.abort && !w.aborted {
			w.aborted = true
			cp := *c
			stuck = &cp
		}
	}
	w.mu.Unlock()
	for _, c := range slow {
		if w.onSlow != nil {
			w.onSlow(c.op, now.Sub(c.start))
		}
	}
	if stuck != nil && w.onAbort != nil {
		w.onAbort(stuck.op, now.Sub(stuck.start))
	}
}

// inFlight is the number of calls running now.
func (w *OpWatchdog) inFlight() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.inflight)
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
