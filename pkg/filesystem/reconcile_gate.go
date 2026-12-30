// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"context"
	"time"
)

// reconcileWaitMax bounds how long a missing read waits for the background
// reconcile of a remote edit before it fetches. The job is one round trip and a
// local hash; a read that does not wait can move a block the job keeps.
var reconcileWaitMax = 2 * time.Second

// reconcileWaitHook, when a test sets it, runs as a read starts to wait.
var reconcileWaitHook func()

// beginReconcile opens the file's reconcile gate and returns it; the job that
// owns it closes it with endReconcile.
func (f *File) beginReconcile() chan struct{} {
	gate := make(chan struct{})
	f.reconcileMu.Lock()
	f.reconcileGate = gate
	f.reconcileMu.Unlock()
	return gate
}

// endReconcile closes gate and clears it unless a newer edit opened another.
func (f *File) endReconcile(gate chan struct{}) {
	close(gate)
	f.reconcileMu.Lock()
	if f.reconcileGate == gate {
		f.reconcileGate = nil
	}
	f.reconcileMu.Unlock()
}

// waitReconcile waits, at most max, for a reconcile in flight on f. It reports
// whether there was one, so the caller looks at the bitmap again.
func (f *File) waitReconcile(ctx context.Context, max time.Duration) bool {
	f.reconcileMu.Lock()
	gate := f.reconcileGate
	f.reconcileMu.Unlock()
	if gate == nil {
		return false
	}
	if reconcileWaitHook != nil {
		reconcileWaitHook()
	}
	t := time.NewTimer(max)
	defer t.Stop()
	select {
	case <-gate:
	case <-t.C:
	case <-ctx.Done():
	}
	return true
}
