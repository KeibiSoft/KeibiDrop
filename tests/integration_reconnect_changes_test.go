// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: What a person changes in Teleport while the line is down reaches the
// ABOUTME: friend when the line is back, in the same session.

package tests

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// The folder's changes go out within a third of a second. While a reconnect is
// at work that send fails, and nothing sent the change again: a file saved during
// a blip never reached the friend for the rest of the session.
func TestReconnect_ChangesMadeWhileTheLineWasDownArrive(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the folder mount in short mode")
	}
	skipIfNoFUSE(t)
	t.Setenv("KEIBIDROP_NO_QUIC", "1") // a blip takes every lane
	tp := SetupFUSEPeerPair(t, 120*time.Second)
	waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)
	requireResilienceReady(t, tp)
	at := func(name string) string { return filepath.Join(tp.AliceMountDir, name) }
	entry := func(name string) *synctracker.File {
		tp.Bob.SyncTracker.RemoteFilesMu.RLock()
		defer tp.Bob.SyncTracker.RemoteFilesMu.RUnlock()
		if f := tp.Bob.SyncTracker.RemoteFiles["/"+name]; f != nil {
			c := *f
			return &c
		}
		return nil
	}
	for _, name := range []string{"known.txt", "old-name.txt", "deleted.txt"} {
		require.NoError(t, os.WriteFile(at(name), []byte("before the blip"), 0o644))
		WaitForRemoteFile(t, tp.Bob.SyncTracker, "/"+name, 15*time.Second)
	}

	tp.Alice.ReconnectManager.Backoff = []time.Duration{1500 * time.Millisecond}
	tp.Bob.ReconnectManager.Backoff = []time.Duration{1500 * time.Millisecond}
	watcher := watchReconnect(tp)
	in, out := tp.Alice.KDSvc.Session.BothConns()
	_ = in.Close()
	_ = out.Close()

	require.NoError(t, os.WriteFile(at("new.txt"), []byte("made during the blip"), 0o644))
	require.NoError(t, os.WriteFile(at("known.txt"), []byte("edited during the blip"), 0o644))
	require.NoError(t, os.Rename(at("old-name.txt"), at("new-name.txt")))
	require.NoError(t, os.Remove(at("deleted.txt")))

	watcher.awaitBoth(t, tp, 60*time.Second)
	WaitForCondition(t, 20*time.Second, 100*time.Millisecond, func() bool { return entry("new.txt") != nil }, "the new file")
	WaitForCondition(t, 20*time.Second, 100*time.Millisecond, func() bool {
		f := entry("known.txt")
		return f != nil && f.Size == uint64(len("edited during the blip"))
	}, "the edit")
	WaitForCondition(t, 20*time.Second, 100*time.Millisecond, func() bool {
		return entry("new-name.txt") != nil && entry("old-name.txt") == nil
	}, "the rename")
	WaitForCondition(t, 20*time.Second, 100*time.Millisecond, func() bool { return entry("deleted.txt") == nil }, "the delete")
}
