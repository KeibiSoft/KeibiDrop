// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Regression test for issue #122 — verifies handleNotifyDisconnect
// ABOUTME: waits the grace window before cancelling, so the in-flight
// ABOUTME: DISCONNECT RPC response flushes before grpcServer.Stop().

package common

import (
	"context"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestHandleNotifyDisconnectHonorsGraceDelay verifies that the post-DISCONNECT
// teardown waits grpcDisconnectGraceDelay before invoking cancelContext. Issue
// #122: cancelling earlier races the in-flight DISCONNECT RPC response write
// and either crashes the gRPC server or leaks Serve()/ClientConn goroutines.
func TestHandleNotifyDisconnectHonorsGraceDelay(t *testing.T) {
	testkit.Swap(t, grpcDisconnectGraceDelay, 50*time.Millisecond)

	kd := newBareKD()
	var cancelAt atomic.Int64
	kd.Cancel = func() { cancelAt.Store(time.Now().UnixNano()) }

	start := time.Now()
	kd.handleNotifyDisconnect()

	got := cancelAt.Load()
	require.NotZero(t, got, "Cancel was never invoked by handleNotifyDisconnect")

	elapsed := time.Unix(0, got).Sub(start)
	require.GreaterOrEqual(t, elapsed, grpcDisconnectGraceDelay.Load(),
		"Cancel fired too early (in-flight RPC response would race teardown)")
}

// The front end ends the session as well when the friend says goodbye, and the
// next one can start before the grace is over. The late cancel met that one: it
// stayed connected, and nothing this side changed went out (2026-12-30).
func TestHandleNotifyDisconnect_EndsOnlyItsOwnSession(t *testing.T) {
	testkit.Swap(t, grpcDisconnectGraceDelay, 50*time.Millisecond)
	first, endFirst := context.WithCancel(t.Context())
	next, endNext := context.WithCancel(t.Context())
	defer endNext()
	kd := newBareKD()
	kd.ctx, kd.Cancel = first, endFirst

	goodbye := testkit.Go(func() error { kd.handleNotifyDisconnect(); return nil })
	testkit.Eventually(t, 5*time.Second, time.Millisecond, kd.peerLeaving.Load, "the goodbye")
	kd.mu.Lock()
	kd.ctx, kd.Cancel = next, endNext
	kd.mu.Unlock()
	require.NoError(t, goodbye())
	require.Error(t, first.Err(), "its own session ends")
	require.NoError(t, next.Err(), "the next one goes on")
}
