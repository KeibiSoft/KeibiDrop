// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// After a daemon restart the kernel's lookup sees a partial cache copy first.
// It must come out bitmap-gated, so a missing chunk comes from the friend,
// never as zeros.
func TestSidecar_LookupBeforeOpenAdoptsTheCacheCopy(t *testing.T) {
	d := newTestDir(t.TempDir())
	d.SetCtx(context.Background())
	content := makePattern(ReadAheadBlock + ChunkSize)
	prov := &countingProvider{content: content}
	d.SetStreamProvider(func() types.FileStreamProvider { return prov })

	// The copy from an earlier session: full size, sparse, chunk 0 present.
	cache := filepath.Join(d.LocalDownloadFolder, "clip.bin")
	require.NoError(t, os.WriteFile(cache, nil, 0o644))
	require.NoError(t, os.Truncate(cache, int64(len(content))))
	cf, err := os.OpenFile(cache, os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = cf.WriteAt(content[:ChunkSize], 0)
	require.NoError(t, err)
	require.NoError(t, cf.Close())
	bm := NewChunkBitmap(int64(len(content)))
	bm.Set(0)
	require.NoError(t, bm.Save(BitmapPath(cache)))

	var st winfuse.Stat_t
	require.Equal(t, 0, d.Getattr("/clip.bin", &st, ^uint64(0)), "the lookup the kernel makes first")
	require.EqualValues(t, len(content), st.Size)

	fi := &winfuse.FileInfo_t{}
	fi.Flags = os.O_RDONLY
	require.Equal(t, 0, d.OpenEx("/clip.bin", fi))
	defer d.Release("/clip.bin", fi.Fh)
	d.OpenMapLock.RLock()
	f := d.OpenFileHandlers[fi.Fh].File
	d.OpenMapLock.RUnlock()
	require.NotNil(t, f.Bitmap, "the lookup adopted the sidecar")
	require.True(t, f.NotLocalSynced, "a partial copy is not a local file")

	buf := make([]byte, 4096)
	off := int64(ReadAheadBlock)
	require.Equal(t, len(buf), d.Read("/clip.bin", buf, off, fi.Fh))
	require.Equal(t, content[off:off+4096], buf, "a missing chunk comes from the friend, never zeros")
	require.EqualValues(t, 1, prov.reads.Load())
	waitFor(t, 3*time.Second, func() bool { return inflightEmpty(f) })
}

// A file with no sidecar is still a file this side holds after the lookup.
func TestSidecar_LookupOfAPlainFileKeepsItHeld(t *testing.T) {
	d := newTestDir(t.TempDir())
	plain := filepath.Join(d.LocalDownloadFolder, "notes.txt")
	require.NoError(t, os.WriteFile(plain, []byte("mine"), 0o644))

	var st winfuse.Stat_t
	require.Equal(t, 0, d.Getattr("/notes.txt", &st, ^uint64(0)))
	d.AfmLock.RLock()
	f := d.AllFileMap["/notes.txt"]
	d.AfmLock.RUnlock()
	require.NotNil(t, f)
	require.Nil(t, f.Bitmap)
	require.Equal(t, st.Mtim.Sec*1e9+st.Mtim.Nsec, f.HeldMtimeNs, "bytes this side holds")
}
