// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !windows && !android

package filesystem

import (
	"os"
	"testing"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/stretchr/testify/require"
)

// On a disk that ignores case (macOS by default), a lookup of a name that is
// not there must not read its folder: Finder looks up a "._" name for every
// file it lists, so a folder read per miss would make a large folder slow.
func TestCaseAlias_AMissCostsNoFolderRead(t *testing.T) {
	dir := t.TempDir()
	if !ProbeFoldsCase(dir) {
		t.Skip("this disk keeps case; the check does not run here")
	}
	d, _ := newConflictTestDir(t)
	d.LocalDownloadFolder = dir
	seedLocalFile(t, d, "/Mine.txt", "mine")

	reads := 0
	orig := readCaseDir
	readCaseDir = func(name string) ([]os.DirEntry, error) { reads++; return orig(name) }
	t.Cleanup(func() { readCaseDir = orig })

	var st winfuse.Stat_t
	for range 100 {
		require.Equal(t, -winfuse.ENOENT, d.Getattr("/._Mine.txt", &st, ^uint64(0)))
	}
	require.Zero(t, reads, "a missing name is answered by one lstat, not a folder read")
	require.Equal(t, -winfuse.ENOENT, d.Getattr("/MINE.TXT", &st, ^uint64(0)), "a folded alias of an entry is still not found")
	require.Equal(t, 0, d.Getattr("/Mine.txt", &st, ^uint64(0)), "the entry itself is found")
}
