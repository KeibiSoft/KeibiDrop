// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// A file made in Alice's Teleport folder in one session is offered again to the
// same friend in the next session, as explicit shares are.
func TestTeleportReoffer_AFileFromAnEarlierSessionReturnsForTheSameFriend(t *testing.T) {
	skipIfNoFUSE(t)
	if testing.Short() {
		t.Skip("FUSE session test skipped in short mode")
	}
	tp := SetupFUSEPeerPairPreConnect(t, 120*time.Second, func(alice, bob *common.KeibiDrop, _, _ string) {
		// The offers are kept per friend, so both need a persistent identity to
		// stay the same friend after a stop. It gives both new keys, so they
		// exchange codes again.
		require.NoError(t, alice.EnablePersistentIdentity(t.TempDir(), common.EnableOpts{}))
		require.NoError(t, bob.EnablePersistentIdentity(t.TempDir(), common.EnableOpts{}))
		require.NoError(t, alice.AddPeerFingerprint(testkit.Must(bob.ExportFingerprint())))
		require.NoError(t, bob.AddPeerFingerprint(testkit.Must(alice.ExportFingerprint())))
	})
	waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)

	bobSees := func(name string) bool {
		tp.Bob.SyncTracker.RemoteFilesMu.RLock()
		defer tp.Bob.SyncTracker.RemoteFilesMu.RUnlock()
		for k := range tp.Bob.SyncTracker.RemoteFiles {
			if strings.HasSuffix(k, name) {
				return true
			}
		}
		return false
	}

	// Session one: Alice makes a file in Teleport; Bob hears of it.
	require.NoError(t, os.WriteFile(filepath.Join(tp.AliceMountDir, "earlier.txt"), []byte("made in session one"), 0o644))
	testkit.Eventually(t, 15*time.Second, 100*time.Millisecond, func() bool { return bobSees("earlier.txt") },
		"Bob hears of Alice's Teleport file in session one")

	// The session ends; a new one starts (both sides connect fresh).
	tp.Bob.NotifyDisconnect()
	tp.Bob.Stop()
	testkit.Eventually(t, 10*time.Second, 200*time.Millisecond, func() bool { return !tp.Alice.IsRunning() }, "Alice stops")
	require.NoError(t, tp.Alice.AddPeerFingerprint(testkit.Must(tp.Bob.ExportFingerprint())))
	require.NoError(t, tp.Bob.AddPeerFingerprint(testkit.Must(tp.Alice.ExportFingerprint())))
	tp.Relay.Clear()
	aliceReady := testkit.Go(func() error { return tp.Alice.CreateRoom() })
	testkit.Eventually(t, 10*time.Second, 50*time.Millisecond, func() bool { return tp.Relay.EntryCount() > 0 }, "Alice registers again")
	bobReady := testkit.Go(func() error { return tp.Bob.JoinRoom() })
	testkit.Run(t, func() error {
		return fp.Steps(
			func() error { return testkit.Within(20*time.Second, "Alice CreateRoom, session two", aliceReady) },
			func() error { return testkit.Within(20*time.Second, "Bob JoinRoom, session two", bobReady) },
		)
	})
	waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)

	// Session two: Bob hears of the file again without Alice touching it.
	testkit.Eventually(t, 15*time.Second, 100*time.Millisecond, func() bool { return bobSees("earlier.txt") },
		"Bob hears of Alice's earlier Teleport file again in session two")
}
