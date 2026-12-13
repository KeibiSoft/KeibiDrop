//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// The cache copy of a friend's read-only file (git's 0444 objects) opens again
// for filling after the first open closed, and keeps the friend's mode.
func TestOpenCacheFile_AReadOnlyCopyOpensAgainForFilling(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root opens a 0444 file for writing anyway")
	}
	p := filepath.Join(t.TempDir(), "pack-1.idx")
	fd, err := openCacheFile(p, 0o444)
	require.NoError(t, err, "the first open creates the copy")
	require.NoError(t, platClose(fd))

	fd, err = openCacheFile(p, 0o444)
	require.NoError(t, err, "a later open of the same read-only copy must work")
	f := os.NewFile(uintptr(fd), p)
	_, err = f.Write([]byte("filled"))
	require.NoError(t, err, "the descriptor writes")
	require.NoError(t, f.Close())

	got, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Equal(t, "filled", string(got))
	st, err := os.Stat(p)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o444), st.Mode().Perm(), "the friend's mode is kept")
	}
}

// The second open of a download (the persistent cache FD, write-only) and the
// read path's lazy cache fd open a copy that already has the friend's 0444
// mode. A bare platOpen is refused there; openCacheFD opens it, the bytes land
// and the copy keeps 0444 (2026-12-13: EIO on the friend's packs after git gc).
func TestOpenCacheFD_AWriteOnlyOpenOfAReadOnlyCopy(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root opens a 0444 file for writing anyway")
	}
	p := filepath.Join(t.TempDir(), "pack-1.pack")
	fd, err := openCacheFile(p, 0o444) // the first open, as OpenEx does
	require.NoError(t, err)
	require.NoError(t, platClose(fd))

	_, err = platOpen(p, syscall.O_CREAT|syscall.O_WRONLY, 0o600)
	require.Error(t, err, "a bare write-only open of the 0444 copy is refused: the bug")

	fd, err = openCacheFD(p, syscall.O_CREAT|syscall.O_WRONLY, 0o600)
	require.NoError(t, err, "the cache FD of the download opens")
	f := os.NewFile(uintptr(fd), p)
	_, err = f.WriteAt([]byte("chunk"), 0)
	require.NoError(t, err, "the chunks land")
	require.NoError(t, f.Close())

	got, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Equal(t, "chunk", string(got))
	st, err := os.Stat(p)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o444), st.Mode().Perm(), "the friend's mode is kept")
	}
}

// Through OpenEx: the first open of a friend's 0444 file creates the cache
// copy with that mode, then opens the copy again as the download's cache FD.
// That second open was a bare platOpen and answered EIO, so git on this side
// could read no object of the friend's pack (2026-12-13, after a git gc).
func TestOpenEx_AFriendsReadOnlyFileOpens(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root opens a 0444 file for writing anyway")
	}
	save := t.TempDir()
	d := newTestDir(save)
	d.SetStreamProvider(func() types.FileStreamProvider { return &plainProvider{} })
	st := &winfuse.Stat_t{Mode: winfuse.S_IFREG | 0o444, Size: 4096, Nlink: 1,
		Mtim: winfuse.NewTimespec(time.Now())}
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/pack-1.pack", "pack-1.pack", st, 0))

	// The kernel looks the name up before it opens it.
	var gst winfuse.Stat_t
	require.Equal(t, 0, d.Getattr("/pack-1.pack", &gst, ^uint64(0)))
	fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	require.Equal(t, 0, d.OpenEx("/pack-1.pack", fi), "the friend's read-only file opens")
	require.Equal(t, 0, d.Release("/pack-1.pack", fi.Fh))

	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(save, "pack-1.pack"))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o444), info.Mode().Perm(), "the cache copy keeps the friend's mode")
	}
}
