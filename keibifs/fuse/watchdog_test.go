// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package fuse

import (
	"sync"
	"testing"
	"time"
)

// fakeClock is a clock the test moves by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() int64 { c.mu.Lock(); defer c.mu.Unlock(); return c.t.UnixNano() }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type watchLog struct {
	mu            sync.Mutex
	slow, aborted []string
}

func (l *watchLog) onSlow(op string, _ time.Duration) {
	l.mu.Lock()
	l.slow = append(l.slow, op)
	l.mu.Unlock()
}
func (l *watchLog) onAbort(op string, _ time.Duration) {
	l.mu.Lock()
	l.aborted = append(l.aborted, op)
	l.mu.Unlock()
}

func newTestWatchdog() (*OpWatchdog, *fakeClock, *watchLog) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	log := &watchLog{}
	w := NewOpWatchdog(10*time.Second, 60*time.Second, log.onSlow, log.onAbort)
	w.now = clk.now
	return w, clk, log
}

// A stuck call is reported once at the warn age and ends the session once at
// the abort age, however many checks run after.
func TestOpWatchdog_AStuckCallAbortsOnce(t *testing.T) {
	w, clk, log := newTestWatchdog()
	slot := w.begin(opRead)
	defer w.end(slot)

	clk.add(9 * time.Second)
	w.check()
	if len(log.slow)+len(log.aborted) != 0 {
		t.Fatalf("before the warn age: slow %v, aborted %v", log.slow, log.aborted)
	}
	clk.add(2 * time.Second)
	w.check()
	w.check()
	if len(log.slow) != 1 || log.slow[0] != "read" || len(log.aborted) != 0 {
		t.Fatalf("past the warn age: slow %v, aborted %v; want one slow read and no abort", log.slow, log.aborted)
	}
	clk.add(50 * time.Second)
	w.check()
	clk.add(time.Minute)
	w.check()
	if len(log.aborted) != 1 || log.aborted[0] != "read" {
		t.Fatalf("past the abort age: aborted %v, want exactly one abort for the read", log.aborted)
	}
}

// Calls that end in time leave nothing behind, so a busy mount never trips the
// failsafe.
func TestOpWatchdog_CallsThatEndInTimeNeverAbort(t *testing.T) {
	w, clk, log := newTestWatchdog()
	for range 1000 {
		slot := w.begin(opGetattr)
		clk.add(5 * time.Second)
		w.end(slot)
		w.check()
	}
	if w.inFlight() != 0 {
		t.Fatalf("%d calls still tracked after they ended", w.inFlight())
	}
	if len(log.slow)+len(log.aborted) != 0 {
		t.Fatalf("calls that ended in time were reported: slow %v, aborted %v", log.slow, log.aborted)
	}
}

// A nil watchdog, as on a host without one, costs nothing and records nothing.
func TestOpWatchdog_NilIsANoOp(t *testing.T) {
	var w *OpWatchdog
	w.end(w.begin(opRead))
	w.Stop()
}

// The loop calls check until Stop, and Stop is safe twice.
func TestOpWatchdog_RunStopsOnStop(t *testing.T) {
	w, _, _ := newTestWatchdog()
	ended := make(chan struct{})
	go func() { w.run(time.Millisecond); close(ended) }()
	w.Stop()
	w.Stop()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not end after Stop")
	}
}
