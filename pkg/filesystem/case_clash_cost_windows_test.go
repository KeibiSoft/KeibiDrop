// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build windows

package filesystem

import (
	"testing"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// On NTFS a lookup of a name that is not there costs one lstat and no
// FindFirstFile: Explorer probes names such as desktop.ini in every folder.
func TestCaseAlias_AMissCostsNoFindFirstFile(t *testing.T) {
	d, _ := newConflictTestDir(t)
	if !ProbeFoldsCase(d.LocalDownloadFolder) {
		t.Skip("this disk keeps case; the check does not run here")
	}
	seedLocalFile(t, d, "/Mine.txt", "mine")

	finds := 0
	orig := findFirstFile
	findFirstFile = func(name *uint16, data *windows.Win32finddata) (windows.Handle, error) {
		finds++
		return orig(name, data)
	}
	t.Cleanup(func() { findFirstFile = orig })

	var st winfuse.Stat_t
	for range 100 {
		require.Equal(t, -winfuse.ENOENT, d.Getattr("/desktop.ini", &st, ^uint64(0)))
	}
	require.Zero(t, finds, "a missing name is answered by one lstat")
	require.Equal(t, -winfuse.ENOENT, d.Getattr("/MINE.TXT", &st, ^uint64(0)), "a folded alias of an entry is still not found")
	require.Equal(t, 0, d.Getattr("/Mine.txt", &st, ^uint64(0)), "the entry itself is found")
}
