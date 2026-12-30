// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: A friend's remove that waited for open handles finishes at the last
// ABOUTME: close: the cache file goes too. A file this side wrote to stays.

package filesystem

import (
	"os"
	"path/filepath"
	"testing"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/stretchr/testify/require"
)

// stoppedSharingFile makes /name with content, closes it, and opens it again;
// the friend's remove then arrives while that handle is open, as the service's
// executeRemove marks it.
func stoppedSharingFile(t *testing.T, d *Dir, name string) (*File, uint64) {
	t.Helper()
	fi := &winfuse.FileInfo_t{}
	require.Equal(t, 0, d.CreateEx("/"+name, 0o644, fi))
	require.Equal(t, 5, d.Write("/"+name, []byte("bytes"), 0, fi.Fh))
	require.Equal(t, 0, d.Release("/"+name, fi.Fh))
	open := &winfuse.FileInfo_t{Flags: os.O_RDWR}
	require.Equal(t, 0, d.OpenEx("/"+name, open))
	d.AfmLock.RLock()
	f := d.AllFileMap["/"+name]
	d.AfmLock.RUnlock()
	require.NotNil(t, f)
	f.PeerStoppedSharing.Store(true)
	return f, open.Fh
}

func TestRelease_FriendRemovedWhileOpen_RemovesTheCacheFile(t *testing.T) {
	d, _ := newConflictTestDir(t)
	_, fh := stoppedSharingFile(t, d, "obj.bin")
	cache := filepath.Join(d.LocalDownloadFolder, "obj.bin")
	require.FileExists(t, cache)

	require.Equal(t, 0, d.Release("/obj.bin", fh))

	d.AfmLock.RLock()
	_, still := d.AllFileMap["/obj.bin"]
	d.AfmLock.RUnlock()
	require.False(t, still, "the map entry stays after the last close")
	require.NoFileExists(t, cache, "the cache file of a file the friend removed stays on disk")
}

func TestRelease_FriendRemovedWhileOpen_KeepsAFileThisSideWrote(t *testing.T) {
	d, _ := newConflictTestDir(t)
	_, fh := stoppedSharingFile(t, d, "doc.txt")
	require.Equal(t, 4, d.Write("/doc.txt", []byte("mine"), 0, fh))

	require.Equal(t, 0, d.Release("/doc.txt", fh))

	require.FileExists(t, filepath.Join(d.LocalDownloadFolder, "doc.txt"), "a file this side wrote to was deleted")
}
