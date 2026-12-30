// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A no-FUSE sharer whose clock runs behind its FUSE friend: an edit made
// ABOUTME: behind the friend's version keeps both, and the friend's own version sent back keeps one.

package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// skewPair is Bob (no-FUSE) sharing doc.txt, last announced an hour ago, and
// Alice (FUSE) holding its bytes and then editing it through her mount. It
// returns the stamp of Alice's edit as Bob's tracker holds it.
func skewPair(t *testing.T, aliceEdit string) (tp *TestPair, aliceDoc, bobDoc string, friendNs int64) {
	t.Helper()
	require := require.New(t)
	const seed = "v1-seed-content"
	tp = SetupFUSEPeerPairPreConnect(t, 180*time.Second,
		func(alice, bob *common.KeibiDrop, aliceSave, bobSave string) {
			p := filepath.Join(bobSave, "doc.txt")
			require.NoError(os.WriteFile(p, []byte(seed), 0o644))
			hourAgo := time.Now().Add(-time.Hour)
			require.NoError(os.Chtimes(p, hourAgo, hourAgo))
			bob.ScanSharedOnStart = true
		})
	waitForFUSEMount(t, tp.AliceMountDir, 15*time.Second)
	aliceDoc = filepath.Join(tp.AliceMountDir, "doc.txt")
	bobDoc = filepath.Join(tp.BobSaveDir, "doc.txt")
	WaitForFileOnMount(t, aliceDoc, 30*time.Second)
	got, err := os.ReadFile(aliceDoc)
	require.NoError(err)
	require.Equal(seed, string(got))

	require.NoError(os.WriteFile(aliceDoc, []byte(aliceEdit), 0o644))
	WaitForCondition(t, 30*time.Second, 100*time.Millisecond, func() bool {
		friendNs = heldStamp(tp.Bob.SyncTracker)
		return friendNs > time.Now().Add(-30*time.Minute).UnixNano()
	}, "Alice's edit reaches Bob's tracker")
	return tp, aliceDoc, bobDoc, friendNs
}

// heldStamp is the stamp of the friend's newest announce of doc.txt in st, or
// 0. Tracker keys may carry a leading slash.
func heldStamp(st *synctracker.SyncTracker) int64 {
	st.RemoteFilesMu.RLock()
	defer st.RemoteFilesMu.RUnlock()
	for _, k := range []string{"doc.txt", "/doc.txt"} {
		if f, ok := st.RemoteFiles[k]; ok && f != nil {
			return int64(f.LastEditTime)
		}
	}
	return 0
}

// conflictSibling is the name of a doc.txt conflict copy on Alice's mount, or
// "".
func conflictSibling(t *testing.T, mount string) string {
	t.Helper()
	entries, err := os.ReadDir(mount)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "doc.conflict-") {
			return e.Name()
		}
	}
	return ""
}

// Bob's clock runs behind Alice's. Bob edits his shared file below Alice's
// unpulled version; his announce goes out above it with his base, so Alice
// keeps both, hers as a conflict copy.
func TestNoFUSEShare_AnEditBehindTheFriendsVersionKeepsBothOnTheFriend(t *testing.T) {
	skipIfNoFUSE(t)
	if testing.Short() {
		t.Skip("FUSE pair test skipped in short mode")
	}
	require := require.New(t)
	const aliceEdit = "alice-edit-on-the-fast-clock"
	const bobEdit = "bob-edit-behind-the-friends-version"
	tp, aliceDoc, bobDoc, friendNs := skewPair(t, aliceEdit)

	require.NoError(os.WriteFile(bobDoc, []byte(bobEdit), 0o644))
	behind := time.Unix(0, friendNs).Add(-10 * time.Second)
	require.NoError(os.Chtimes(bobDoc, behind, behind))

	WaitForCondition(t, 60*time.Second, 250*time.Millisecond, func() bool {
		b, err := os.ReadFile(aliceDoc)
		return err == nil && string(b) == bobEdit
	}, "Bob's edit reaches Alice's file")
	var sibling string
	WaitForCondition(t, 30*time.Second, 250*time.Millisecond, func() bool {
		sibling = conflictSibling(t, tp.AliceMountDir)
		return sibling != ""
	}, "Alice keeps her version as a conflict copy")
	kept, err := os.ReadFile(filepath.Join(tp.AliceMountDir, sibling))
	require.NoError(err)
	require.Equal(aliceEdit, string(kept), "the conflict copy holds Alice's bytes")
}

// Alice's version lands in Bob's shared file with its stamp while his watermark
// is still his old announce. Bob's watcher sends it back as her own version, so
// she makes no conflict copy of her bytes.
func TestNoFUSEShare_TheFriendsVersionSentBackMakesNoConflictCopy(t *testing.T) {
	skipIfNoFUSE(t)
	if testing.Short() {
		t.Skip("FUSE pair test skipped in short mode")
	}
	require := require.New(t)
	const aliceEdit = "alice-edit-on-the-fast-clock"
	tp, _, bobDoc, friendNs := skewPair(t, aliceEdit)
	tp.Alice.FS.SetTieBreakPeerWins(true)
	require.NotEqual(friendNs, heldStamp(tp.Alice.SyncTracker), "Alice holds Bob's old announce")

	require.NoError(os.WriteFile(bobDoc, []byte(aliceEdit), 0o644))
	landed := time.Unix(0, friendNs)
	require.NoError(os.Chtimes(bobDoc, landed, landed))

	WaitForCondition(t, 15*time.Second, 100*time.Millisecond, func() bool {
		tp.Bob.SyncTracker.LocalFilesMu.RLock()
		defer tp.Bob.SyncTracker.LocalFilesMu.RUnlock()
		f, ok := tp.Bob.SyncTracker.LocalFiles["doc.txt"]
		return ok && f != nil && int64(f.LastEditTime) == friendNs
	}, "Bob's watcher sends Alice's version back as hers")
	// Alice's notify handler decides on a conflict copy before her tracker
	// takes the announce.
	WaitForCondition(t, 15*time.Second, 50*time.Millisecond, func() bool {
		return heldStamp(tp.Alice.SyncTracker) == friendNs
	}, "Alice took the version Bob sent back")
	require.Empty(conflictSibling(t, tp.AliceMountDir), "Alice made a conflict copy of her own bytes")
}
