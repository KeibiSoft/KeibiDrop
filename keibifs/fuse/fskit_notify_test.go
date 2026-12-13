//go:build darwin && cgo
// +build darwin,cgo

/*
 * fskit_notify_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"reflect"
	"testing"
	"time"
)

// A call identical to one still queued returns at once and adds nothing, so a
// burst of new names revokes the folder once. Once the module takes it, the
// next one queues again.
func TestNotifyID_IdenticalQueuedCallCoalesces(t *testing.T) {
	b := &bridge{inval: newInvalidations()}
	q := b.inval
	revoke := packArgs(coherencyActionRevoke)
	first := make(chan int, 1)
	go func() { first <- b.notifyID(7, revoke) }()
	for i := 0; ; i++ {
		q.mu.Lock()
		_, ok := q.queued[invKey{7, revoke}]
		q.mu.Unlock()
		if ok {
			break
		}
		if i > 2000 {
			t.Fatal("the first call never queued")
		}
		time.Sleep(time.Millisecond)
	}
	if rc := b.notifyID(7, revoke); rc != 0 {
		t.Fatalf("an identical queued call returned %d, want 0", rc)
	}
	if n := len(q.queue); n != 1 {
		t.Fatalf("the queue holds %d calls, want 1", n)
	}
	inv := <-q.queue // the module takes it
	q.mu.Lock()
	delete(q.queued, invKey{inv.id, inv.args})
	q.mu.Unlock()
	inv.result <- 0
	if rc := <-first; rc != 0 {
		t.Fatalf("the first call returned %d, want 0", rc)
	}
	other := make(chan int, 1)
	go func() { other <- b.notifyID(7, packArgs(coherencyActionInvalidate)) }()
	for len(q.queue) == 0 {
		time.Sleep(time.Millisecond)
	}
	q.close() // answers the queued call ECANCELED
	if rc := <-other; rc == 0 {
		t.Fatal("a different call was merged into a finished one")
	}
}

// The coherency rule on both macOS generations: on 27.2 a folder gets Revoke
// only when it is gone, as Invalidate purges its names there. On 27.0 only
// Revoke purges names.
func TestNotifyCalls_Rule(t *testing.T) {
	inval, revoke := packArgs(coherencyActionInvalidate), packArgs(coherencyActionRevoke)
	both := []uint32{inval, revoke}
	for _, c := range []struct {
		what  string
		isDir bool
		mode  notifyMode
		on272 []uint32
		on270 []uint32
	}{
		{"a changed file", false, modeChange, both, both},
		{"a changed directory", true, modeChange, []uint32{inval}, []uint32{inval}},
		{"a gone file", false, modeRevoke, []uint32{revoke}, []uint32{revoke}},
		{"a gone directory", true, modeRevoke, []uint32{revoke}, []uint32{revoke}},
		{"a file under a new name", false, modeNewName, []uint32{revoke}, []uint32{revoke}},
		{"a directory under a new name", true, modeNewName, []uint32{inval}, []uint32{revoke}},
		{"a directory whose names changed", true, modePurge, []uint32{inval}, both},
	} {
		if got := notifyCalls(c.isDir, c.mode, 0, true); !reflect.DeepEqual(got, c.on272) {
			t.Errorf("27.2, %s: %#x, want %#x", c.what, got, c.on272)
		}
		if got := notifyCalls(c.isDir, c.mode, 0, false); !reflect.DeepEqual(got, c.on270) {
			t.Errorf("27.0, %s: %#x, want %#x", c.what, got, c.on270)
		}
	}
	if inval&0xff != 2 || revoke&0xff != 4 || inval>>8&0xff != 1 || inval>>16&0xff != 1 {
		t.Fatalf("packed arguments %#x %#x do not hold Invalidate/Revoke with ReadCache and ReadWithCache", inval, revoke)
	}
}

// KEIBIFS_INVALIDATE replaces the rule with one call, for experiments only;
// anything that does not parse keeps the rule.
func TestOverrideArgs(t *testing.T) {
	for _, c := range []struct {
		in   string
		want uint32
	}{
		{"", 0}, {"4,1,1", 4 | 1<<8 | 1<<16}, {"3, 0, 0", 3}, {"2,1", 0}, {"x,1,1", 0}, {"2,1,1,1", 0},
	} {
		if got := overrideArgs(c.in); got != c.want {
			t.Errorf("overrideArgs(%q) = %#x, want %#x", c.in, got, c.want)
		}
	}
	if got := notifyCalls(false, modeChange, 3, true); !reflect.DeepEqual(got, []uint32{3}) {
		t.Fatalf("notifyCalls with an override = %#x, want [0x3]", got)
	}
}

// Invalidate purges a directory's names from macOS 27.2 on; a version that
// cannot be read takes the 27.2 rule (the milder failure).
func TestInvalidatePurgesOn(t *testing.T) {
	for v, want := range map[string]bool{
		"27.2.1": true, "27.2": true, "27.10": true, "28.0": true,
		"27.0.1": false, "27.1": false, "26.4": false, "": true, "x.y": true,
	} {
		if got := invalidatePurgesOn(v); got != want {
			t.Errorf("invalidatePurgesOn(%q) = %v, want %v", v, got, want)
		}
	}
}
