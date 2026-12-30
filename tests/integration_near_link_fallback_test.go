// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: On a near link reads ride TCP; when TCP dies and no reconnect can
// ABOUTME: come, a read of a region never fetched is served over the QUIC lane.

package tests

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// TestNearLink_ReadsFallBackToQUICWhileTCPIsDown: a loopback pair is a near
// link. Alice's TCP legs close with no reconnect, so only QUIC is left. Before,
// a near link read on TCP alone, and the read failed with EIO.
func TestNearLink_ReadsFallBackToQUICWhileTCPIsDown(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the near-link fallback in short mode")
	}
	skipIfNoFUSE(t)
	t.Setenv("KEIBIDROP_PREFETCH_ON_OPEN", "0") // every read below is a fetch
	t.Setenv("KEIBIDROP_READ_AHEAD_WINDOW_MB", "0")
	disableKeyUpdate(t)
	tp := SetupFUSEPeerPair(t, 90*time.Second)
	waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)
	requireResilienceReady(t, tp)
	require.NoError(t, testkit.Poll(30*time.Second, 100*time.Millisecond, func() bool {
		return tp.Alice.QUICControlConnected()
	}, "Alice's QUIC lane to come up"))
	// The pool opens on the route of the measured round trip: near, so TCP first.
	require.NoError(t, testkit.Poll(30*time.Second, 100*time.Millisecond, func() bool {
		rtt := tp.Alice.HealthMonitor.AvgRTT()
		return rtt > 0 && rtt < 15*time.Millisecond
	}, "a measured near round trip"))

	const size = 48 << 20
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i*13+i/8192) | 1
	}
	const name = "near-link.bin"
	src := filepath.Join(tp.BobSaveDir, name)
	require.NoError(t, os.WriteFile(src, content, 0644))
	require.NoError(t, tp.Bob.AddFile(src))
	mp := filepath.Join(tp.AliceMountDir, name)
	WaitForFileOnMount(t, mp, 15*time.Second)

	buf := make([]byte, 256<<10)
	readAt := func(f *os.File, off int64) error {
		n, err := f.ReadAt(buf, off)
		if n != len(buf) {
			return fmt.Errorf("read at %d: %d bytes, %v", off, n, err)
		}
		if !bytes.Equal(buf, content[off:off+int64(n)]) {
			return fmt.Errorf("read at %d: wrong bytes", off)
		}
		return nil
	}
	held, err := os.Open(mp)
	require.NoError(t, err)
	defer held.Close()
	require.NoError(t, readAt(held, 0), "read on TCP")

	// No reconnect may come: QUIC is the only lane left.
	tp.Alice.ReconnectManager.Stop()
	tp.Bob.ReconnectManager.Stop()
	in, out := tp.Alice.KDSvc.Session.BothConns()
	require.NotNil(t, in)
	require.NotNil(t, out)
	_ = in.Close()
	_ = out.Close()

	require.NoError(t, readAt(held, 40<<20), "a read while TCP is down")
	require.True(t, tp.Alice.QUICControlConnected(), "the QUIC lane stayed up")
}
