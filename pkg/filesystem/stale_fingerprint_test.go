// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A local write drops the fingerprints of the chunks it touches
// ABOUTME: (MarkStale): presence stays, Hash proves nothing, a restart forgets them.

package filesystem

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMarkStale_PresenceStaysFingerprintGoes(t *testing.T) {
	size := int64(8 * ChunkSize)
	bm := NewChunkBitmap(size)
	for c := 0; c < bm.Total(); c++ {
		bm.Set(c)
		bm.SetHash(c, uint64(100+c))
	}

	// A write of 10 bytes across the boundary of chunks 2 and 3.
	bm.MarkStale(3*int64(ChunkSize)-5, 10)
	for c := 0; c < bm.Total(); c++ {
		require.True(t, bm.Has(c), "chunk %d must stay present: the fill must not overwrite the write", c)
		h, ok := bm.Hash(c)
		if c == 2 || c == 3 {
			require.False(t, ok, "chunk %d: a rewritten chunk proves nothing", c)
			require.True(t, bm.Stale(c))
			continue
		}
		require.True(t, ok)
		require.EqualValues(t, 100+c, h)
	}

	// A fresh fingerprint describes the disk again.
	bm.SetHash(2, 7)
	h, ok := bm.Hash(2)
	require.True(t, ok)
	require.EqualValues(t, 7, h)
	require.False(t, bm.Stale(2))

	// Clear forgets the stale mark with the chunk.
	bm.Clear(3)
	require.False(t, bm.Stale(3))

	// Without fingerprints there is nothing to distrust.
	plain := NewChunkBitmap(size)
	plain.Set(0)
	plain.MarkStale(0, 1)
	require.False(t, plain.Stale(0))
}

// A stale fingerprint must not outlive a restart: the sidecar stores 0 for it,
// which matches no peer hash, so the reconcile fetches the chunk.
func TestSaveSidecar_StaleFingerprintIsNotKept(t *testing.T) {
	size := int64(4 * ChunkSize)
	bm := NewChunkBitmap(size)
	for c := 0; c < bm.Total(); c++ {
		bm.Set(c)
		bm.SetHash(c, uint64(100+c))
	}
	bm.MarkStale(int64(ChunkSize), 1) // chunk 1

	path := filepath.Join(t.TempDir(), "f.kdbitmap")
	require.NoError(t, SaveSidecar(path, bm, nil))
	got, _, err := LoadSidecar(path, size)
	require.NoError(t, err)
	for c := 0; c < got.Total(); c++ {
		h, ok := got.Hash(c)
		require.True(t, ok)
		if c == 1 {
			require.Zero(t, h, "the stale fingerprint must not come back")
			continue
		}
		require.EqualValues(t, 100+c, h)
	}
}
