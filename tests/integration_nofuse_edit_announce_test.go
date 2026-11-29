// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package tests

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// remoteStamp returns the size and modification time the friend holds for name.
func remoteStamp(tp *TestPair, name string) (size uint64, mtime uint64, ok bool) {
	st := tp.Bob.SyncTracker
	st.RemoteFilesMu.RLock()
	defer st.RemoteFilesMu.RUnlock()
	f, ok := st.RemoteFiles[name]
	if !ok || f == nil {
		return 0, 0, false
	}
	return f.Size, f.LastEditTime, true
}

// TestNoFUSE_EditInPlaceAnnounced: a no-FUSE sharer edits a shared file in
// place, then appends, with no second AddFile. The friend sees each change
// within 5 s, and a pull gives the edited bytes.
func TestNoFUSE_EditInPlaceAnnounced(t *testing.T) {
	tp := SetupPeerPair(t, false)
	require := require.New(t)

	const name = "edited.bin"
	content := testkit.RandBytes(t, 4<<20)
	path := filepath.Join(tp.AliceSaveDir, name)
	require.NoError(os.WriteFile(path, content, 0o644))
	require.NoError(tp.Alice.AddFile(path))
	WaitForRemoteFile(t, tp.Bob.SyncTracker, name, 5*time.Second)
	size0, mtime0, _ := remoteStamp(tp, name)
	require.Equal(uint64(len(content)), size0)

	// 1. Same-size edit in place: 64 KiB at 1 MiB. Only the mtime moves.
	patch := testkit.RandBytes(t, 64<<10)
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoError(err)
	_, err = f.WriteAt(patch, 1<<20)
	require.NoError(err)
	require.NoError(f.Sync())
	require.NoError(f.Close())
	// Make the mtime move even on a file system with a coarse clock.
	later := time.Unix(0, int64(mtime0)).Add(2 * time.Second)
	require.NoError(os.Chtimes(path, later, later))
	copy(content[1<<20:], patch)
	WaitForCondition(t, 5*time.Second, 100*time.Millisecond, func() bool {
		s, m, ok := remoteStamp(tp, name)
		return ok && s == size0 && m != mtime0
	}, "friend sees the same-size edit")

	// 2. Append 1 MiB. The size moves.
	tail := testkit.RandBytes(t, 1<<20)
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(err)
	_, err = f.Write(tail)
	require.NoError(err)
	require.NoError(f.Sync())
	require.NoError(f.Close())
	content = append(content, tail...)
	WaitForCondition(t, 5*time.Second, 100*time.Millisecond, func() bool {
		s, _, ok := remoteStamp(tp, name)
		return ok && s == uint64(len(content))
	}, "friend sees the append")

	// 3. The friend pulls, and the bytes equal the edited file.
	dest := filepath.Join(tp.BobSaveDir, name)
	require.NoError(tp.Bob.PullFile(name, dest))
	got, err := os.ReadFile(dest)
	require.NoError(err)
	want := sha256.Sum256(content)
	have := sha256.Sum256(got)
	require.True(bytes.Equal(want[:], have[:]), "pulled sha256 %x, want %x", have, want)
}
