//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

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
