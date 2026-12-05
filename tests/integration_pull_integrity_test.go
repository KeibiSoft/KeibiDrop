// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: A no-FUSE pull of a file that shrank after its announce is reported incomplete,
// ABOUTME: keeps its partial and sidecar, and completes byte-exact once shared again.

package tests

import (
	"crypto/md5"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// TestNoFUSE_PullIncompleteWhenSourceShrinks: the shared file shrinks with no
// new announce, so the pull returns ErrIncompleteTransfer and keeps its
// partial. A re-share, stamped by hand to win, completes byte-exact.
func TestNoFUSE_PullIncompleteWhenSourceShrinks(t *testing.T) {
	type shrinkCase struct {
		name  string
		keep  int
		stamp time.Duration // added to the announced stamp before the re-share
		have  int           // chunks the first pull leaves present
	}
	cases := []shrinkCase{
		// 5 MiB: the second frame is short of its chunk. 4 MiB: a clean end
		// with chunks missing. 9 MiB: the last frame is short of the tail.
		{"shrinks to 5 MiB, a frame is short, newer stamp", 5 << 20, time.Hour, 1},
		{"shrinks to 4 MiB, a clean end with chunks missing, newer stamp", 4 << 20, time.Hour, 1},
		{"shrinks to 9 MiB, the last frame is short, newer stamp", 9 << 20, time.Hour, 2},
		{"shrinks to 5 MiB, equal stamp", 5 << 20, 0, 1},
	}
	testkit.RunTable(t, cases, func(tc shrinkCase) string { return tc.name },
		func(t *testing.T, tc shrinkCase) error {
			pullIncompleteWhenSourceShrinks(t, tc.keep, tc.stamp, tc.have)
			return nil
		})
}

func pullIncompleteWhenSourceShrinks(t *testing.T, keep int, stamp time.Duration, have int) {
	tp := SetupPeerPairWithTimeout(t, false, 120*time.Second)
	require := require.New(t)

	size := 10 << 20
	data := testkit.RandBytes(t, size)
	name := "shrinks.bin"
	src := filepath.Join(tp.AliceSaveDir, name)
	require.NoError(os.WriteFile(src, data, 0o644))
	announced := time.Date(2024, 3, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(os.Chtimes(src, announced, announced))
	require.NoError(tp.Alice.AddFile(src))
	WaitForRemoteFile(t, tp.Bob.SyncTracker, name, 5*time.Second)

	// The file shrinks; nothing is announced.
	require.NoError(os.Truncate(src, int64(keep)))
	require.NoError(os.Chtimes(src, announced.Add(stamp), announced.Add(stamp)))

	dst := filepath.Join(tp.BobSaveDir, name)
	err := tp.Bob.PullFile(name, dst)
	require.ErrorIs(err, common.ErrIncompleteTransfer)
	info, statErr := os.Stat(dst)
	require.NoError(statErr, "the partial file stays")
	require.EqualValues(size, info.Size(), "at the announced size")
	bm, loadErr := filesystem.LoadChunkBitmap(filesystem.BitmapPath(dst), int64(size))
	require.NoError(loadErr, "the sidecar stays")
	require.Equal(have, bm.Have())
	require.Greater(bm.Progress(), 0.0)
	require.Less(bm.Progress(), 1.0)
	tp.Bob.SyncTracker.LocalFilesMu.RLock()
	_, saved := tp.Bob.SyncTracker.LocalFiles[name]
	tp.Bob.SyncTracker.LocalFilesMu.RUnlock()
	require.False(saved, "not recorded as a local file")
	require.True(tp.Bob.PartialDownload(dst))

	// Alice shares the shrunk file again; the ADD carries the new size.
	require.NoError(tp.Alice.AddFile(src))
	WaitForCondition(t, 10*time.Second, 20*time.Millisecond, func() bool {
		tp.Bob.SyncTracker.RemoteFilesMu.RLock()
		defer tp.Bob.SyncTracker.RemoteFilesMu.RUnlock()
		rf, ok := tp.Bob.SyncTracker.RemoteFiles[name]
		return ok && rf.Size == uint64(keep)
	}, "waiting for the re-share with the new size")

	require.NoError(tp.Bob.PullFile(name, dst))
	pulled, err := os.ReadFile(dst)
	require.NoError(err)
	require.Equal(keep, len(pulled))
	require.Equal(md5.Sum(data[:keep]), md5.Sum(pulled), "byte-exact after the re-share")
	require.NoFileExists(filesystem.BitmapPath(dst), "no sidecar left")
	require.False(tp.Bob.PartialDownload(dst))
}
