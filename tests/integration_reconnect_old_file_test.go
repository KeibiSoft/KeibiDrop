// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A file announced before a reconnect stays readable after it,
// ABOUTME: through a handle that stayed open and through a new open.

package tests

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestReconnect_FileSharedBeforeStaysReadable: Alice reads a file on her
// mount, the session reconnects, and Alice reads a region of the same file
// that was never fetched. Before, the retry opened its pool on the provider
// the file got at its announce; the reconnect had closed its clients, and
// every miss on the file returned EIO for good.
func TestReconnect_FileSharedBeforeStaysReadable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping reconnect old-file read in short mode")
	}
	skipIfNoFUSE(t)
	t.Setenv("KEIBIDROP_PREFETCH_ON_OPEN", "0") // every read below is a fetch
	disableKeyUpdate(t)
	tp := SetupFUSEPeerPair(t, 90*time.Second)
	waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)
	requireResilienceReady(t, tp)
	tp.Alice.HealthMonitor.MaxFailures = 1
	tp.Bob.HealthMonitor.MaxFailures = 1
	watcher := watchReconnect(tp)

	const size = 48 << 20
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i*7+i/4096) | 1
	}
	const name = "shared-before.bin"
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
	require.NoError(t, readAt(held, 0), "read before the reconnect")

	uxlatForcedReconnect(t, tp, watcher)

	require.NoError(t, readAt(held, 40<<20), "the handle held across the reconnect")
	fresh, err := os.Open(mp)
	require.NoError(t, err)
	defer fresh.Close()
	require.NoError(t, readAt(fresh, 24<<20), "a new open after the reconnect")
}
