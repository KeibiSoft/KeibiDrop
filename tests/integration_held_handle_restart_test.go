// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A file kept open on the mount while the node restarts and the
// ABOUTME: desktop app clears its view gives right bytes or an error, never zeros.

package tests

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// TestHeldHandle_NodeRestartsUnderTheDesktopApp runs the disconnect the
// desktop app runs (rust/src/main.rs, KD_UnmountFilesystem then
// KD_Disconnect), twice, with one file open the whole time. kd keeps its
// handle table there; the app clears it, and the kernel keeps the handle.
func TestHeldHandle_NodeRestartsUnderTheDesktopApp(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the node restart in short mode")
	}
	skipIfNoFUSE(t)
	t.Setenv("KEIBIDROP_PREFETCH_ON_OPEN", "0") // every read below is a fetch
	t.Setenv("KD_TEST_READAHEAD_MB", "64")      // of 2 MiB, not of a 16 MiB block
	tp := SetupFUSEPeerPair(t, 120*time.Second)
	waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)

	const (
		size = 80 << 20
		step = 4 << 20 // past what one read fetches
	)
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i*7+i/4096) | 1
	}
	const name = "recording.bin"
	src := filepath.Join(tp.BobSaveDir, name)
	require.NoError(t, os.WriteFile(src, content, 0644))
	require.NoError(t, tp.Bob.AddFile(src))
	mp := filepath.Join(tp.AliceMountDir, name)
	WaitForFileOnMount(t, mp, 15*time.Second)

	// Each read takes a part that was never fetched: next moves on after a
	// read that brought one.
	next := int64(0)
	read := func(f *os.File) string {
		t.Helper()
		off := next
		require.LessOrEqual(t, off+step, int64(size), "the file is too small for this many reads")
		buf := make([]byte, 64<<10)
		n, err := f.ReadAt(buf, off)
		switch {
		case n == len(buf) && bytes.Equal(buf, content[off:off+int64(n)]):
			next += step
			return "right"
		case n == 0 && err != nil && !errors.Is(err, io.EOF):
			return "error"
		case !bytes.ContainsFunc(buf[:n], func(r rune) bool { return r != 0 }):
			t.Errorf("read at %d: %d zero bytes, err %v", off, n, err)
			return "ZEROS"
		}
		t.Errorf("read at %d: %d bytes, err %v, not the file's", off, n, err)
		return "WRONG"
	}

	held, err := os.Open(mp)
	require.NoError(t, err)
	defer held.Close()
	require.Equal(t, "right", read(held))

	for round := 1; round <= 2; round++ {
		// The node goes; the app's cleanup follows.
		tp.Bob.StopConnectionResilience()
		tp.Bob.NotifyDisconnect()
		tp.Bob.Stop()
		tp.Alice.StopConnectionResilience()
		require.NoError(t, tp.Alice.UnmountFilesystem())
		require.Equal(t, "error", read(held), "round %d, between the clear and the stop", round)
		tp.Alice.NotifyDisconnect()
		tp.Alice.Stop()
		WaitForCondition(t, 10*time.Second, 50*time.Millisecond, func() bool {
			return !tp.Alice.IsRunning() && !tp.Bob.IsRunning()
		}, "waiting for both sessions to end")
		// The goodbye ends Alice's session a second time after a grace delay
		// (handleNotifyDisconnect). A node takes longer than that to restart.
		time.Sleep(time.Second)

		require.Equal(t, "error", read(held), "round %d, held handle, node away", round)
		if gap, openErr := os.Open(mp); openErr == nil {
			require.Equal(t, "error", read(gap), "round %d, new open, node away", round)
			require.NoError(t, gap.Close())
		}

		// The node is back and has not listed its files yet.
		tp.Bob.SyncTracker.LocalFilesMu.Lock()
		delete(tp.Bob.SyncTracker.LocalFiles, name)
		tp.Bob.SyncTracker.LocalFilesMu.Unlock()
		aliceFp, err := tp.Alice.ExportFingerprint()
		require.NoError(t, err)
		bobFp, err := tp.Bob.ExportFingerprint()
		require.NoError(t, err)
		require.NoError(t, tp.Alice.AddPeerFingerprint(bobFp))
		require.NoError(t, tp.Bob.AddPeerFingerprint(aliceFp))
		tp.Relay.Clear()
		aliceReady := testkit.Go(func() error { return reconnectJoin(tp.Alice.CreateRoom) })
		WaitForCondition(t, 10*time.Second, 50*time.Millisecond, func() bool {
			return tp.Relay.EntryCount() > 0
		}, "waiting for Alice to register again")
		bobReady := testkit.Go(func() error { return reconnectJoin(tp.Bob.JoinRoom) })
		testkit.Run(t, func() error {
			return fp.Steps(
				func() error { return testkit.Within(20*time.Second, "Alice CreateRoom", aliceReady) },
				func() error { return testkit.Within(20*time.Second, "Bob JoinRoom", bobReady) },
			)
		})
		WaitForCondition(t, 10*time.Second, 20*time.Millisecond, func() bool {
			return tp.Alice.IsRunning() && tp.Bob.IsRunning()
		}, "waiting for both sessions to run")
		require.Equal(t, "error", read(held), "round %d, connected, the node has not listed the file", round)

		require.NoError(t, tp.Bob.AddFile(src))
		WaitForCondition(t, 20*time.Second, 200*time.Millisecond, func() bool {
			return read(held) == "right"
		}, "waiting for the held handle to read again")
		fresh, err := os.Open(mp)
		require.NoError(t, err)
		require.Equal(t, "right", read(fresh), "round %d, new open", round)
		require.NoError(t, fresh.Close())
		require.Equal(t, "right", read(held), "round %d, held handle after another one closed", round)
	}
}
