// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: A friend's remove that races an open or a stat of that file must not
// ABOUTME: put the file back or leave its cache file behind as an orphan.

package filesystem

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// removeOnOpenProvider runs remove once, when OpenEx asks for its first
// stream: OpenEx then holds no lock, between its lookup and its handle
// registration.
type removeOnOpenProvider struct {
	*fillProvider
	once   sync.Once
	remove func()
}

func (p *removeOnOpenProvider) OpenRemoteFile(ctx context.Context, inode uint64, path string) (types.RemoteFileStream, error) {
	p.once.Do(p.remove)
	return p.fillProvider.OpenRemoteFile(ctx, inode, path)
}

// One side deletes a file while the other polls it; on Windows each stat opens
// the file. The friend's remove during an open must leave no cache file that
// the mount shows as this side's.
func TestOpenEx_FriendRemoveDuringOpen_LeavesNoCacheFile(t *testing.T) {
	const size = int64(1 << 20)
	d, saveDir, fill, _ := newFillDir(t, size)
	cache := filepath.Join(saveDir, "big.bin")
	prov := &removeOnOpenProvider{fillProvider: fill, remove: func() {
		// The service's executeRemove for a file with no open handle.
		d.AfmLock.Lock()
		f := d.AllFileMap["/big.bin"]
		require.NotNil(t, f)
		require.Zero(t, f.CountOpenDescriptors(), "the open must not be counted yet")
		delete(d.AllFileMap, "/big.bin")
		d.AfmLock.Unlock()
		d.RemoteFilesLock.Lock()
		delete(d.RemoteFiles, "/big.bin")
		d.RemoteFilesLock.Unlock()
		require.NoError(t, os.Remove(cache), "the open made the cache file before its stream")
		_ = os.Remove(BitmapPath(cache))
	}}
	d.SetStreamProvider(func() types.FileStreamProvider { return prov })

	fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	rc := d.OpenEx("/big.bin", fi)
	if rc == 0 {
		require.Equal(t, 0, d.Release("/big.bin", fi.Fh))
	}

	require.NoFileExists(t, cache, "the open made the removed file's cache file again")
	require.Equal(t, -winfuse.ENOENT, rc, "an open of a file the friend removed must fail")
	d.OpenMapLock.RLock()
	open := len(d.OpenFileHandlers)
	d.OpenMapLock.RUnlock()
	require.Zero(t, open, "a handle stayed for a file that is gone")
}

// removeHalfway runs the friend's remove up to the point between its two map
// deletes: the object is marked and gone from AllFileMap, but still in
// RemoteFiles, and its cache file is still on disk.
func removeHalfway(t *testing.T, d *Dir, path string) *File {
	t.Helper()
	d.RemoteFilesLock.RLock()
	rf := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	require.NotNil(t, rf)
	rf.PeerStoppedSharing.Store(true)
	d.AfmLock.Lock()
	delete(d.AllFileMap, path)
	d.AfmLock.Unlock()
	return rf
}

// A stat between the remove's two map deletes must not adopt the RemoteFiles
// object back into AllFileMap, or the next open makes the cache file again.
func TestGetattr_FriendRemoveHalfway_DoesNotAdoptTheFileBack(t *testing.T) {
	d, saveDir, _, _ := newFillDir(t, 1<<20)
	require.NoError(t, os.WriteFile(filepath.Join(saveDir, "big.bin"), nil, 0o644), "the cache file of an earlier open")
	removeHalfway(t, d, "/big.bin")

	var st winfuse.Stat_t
	require.Equal(t, -winfuse.ENOENT, d.Getattr("/big.bin", &st, ^uint64(0)), "a stat must not see a file the friend removed")
	d.AfmLock.RLock()
	_, back := d.AllFileMap["/big.bin"]
	d.AfmLock.RUnlock()
	require.False(t, back, "the stat adopted the removed file back into the tree")
}

func TestOpenEx_FriendRemoveHalfway_DoesNotAdoptTheFileBack(t *testing.T) {
	d, saveDir, _, _ := newFillDir(t, 1<<20)
	require.NoError(t, os.WriteFile(filepath.Join(saveDir, "big.bin"), nil, 0o644), "the cache file of an earlier open")
	removeHalfway(t, d, "/big.bin")

	fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	rc := d.OpenEx("/big.bin", fi)
	if rc == 0 {
		require.Equal(t, 0, d.Release("/big.bin", fi.Fh))
	}
	require.Equal(t, -winfuse.ENOENT, rc, "an open must not adopt a file the friend removed")
	d.AfmLock.RLock()
	_, back := d.AllFileMap["/big.bin"]
	d.AfmLock.RUnlock()
	require.False(t, back, "the open adopted the removed file back into the tree")
}

// A live check on the fixed build: one bitmap sidecar stayed with no file,
// written in the same millisecond as the friend's remove. The mount hides it,
// and it keeps the folder from going.
func TestFlushSidecar_FriendRemoved_WritesNoSidecar(t *testing.T) {
	d, _, _, _ := newFillDir(t, 1<<20)
	d.RemoteFilesLock.RLock()
	f := d.RemoteFiles["/big.bin"]
	d.RemoteFilesLock.RUnlock()
	require.NotNil(t, f)
	f.metaMu.RLock()
	real, bm := f.RealPathOfFile, f.Bitmap
	f.metaMu.RUnlock()
	require.NotEmpty(t, real)
	require.NotNil(t, bm)
	require.NoError(t, os.WriteFile(real, nil, 0o644))

	f.flushSidecar()
	require.FileExists(t, BitmapPath(real), "the setup must be able to write a sidecar")
	require.NoError(t, os.Remove(BitmapPath(real)))

	f.PeerStoppedSharing.Store(true)
	f.flushSidecar()
	require.NoFileExists(t, BitmapPath(real), "a sidecar was written for a file the friend removed")
}
