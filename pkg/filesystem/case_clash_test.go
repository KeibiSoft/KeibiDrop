// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// newFoldingDir is a test tree whose save folder counts as one that folds
// case (Windows, a default macOS disk), on every OS. The clashes it records
// come back from the second function.
func newFoldingDir(t *testing.T) (*Dir, func() []types.FileEvent, func() [][2]string) {
	t.Helper()
	d, snapshot := newConflictTestDir(t)
	d.setCaseFolds(true)
	var mu sync.Mutex
	var clashes [][2]string
	d.SetOnCaseClash(func(path, existing string) {
		mu.Lock()
		clashes = append(clashes, [2]string{path, existing})
		mu.Unlock()
	})
	return d, snapshot, func() [][2]string {
		mu.Lock()
		defer mu.Unlock()
		return append([][2]string(nil), clashes...)
	}
}

func readDisk(t *testing.T, d *Dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.LocalDownloadFolder, name))
	require.NoError(t, err)
	return string(b)
}

func hasEntry(d *Dir, path string) bool {
	d.RemoteFilesLock.RLock()
	defer d.RemoteFilesLock.RUnlock()
	d.Adm.RLock()
	defer d.Adm.RUnlock()
	d.AfmLock.RLock()
	defer d.AfmLock.RUnlock()
	return d.entryExistsLocked(path)
}

// A delete of a name that is not an entry but folds onto one is not found:
// it must not delete the other file on a disk that ignores case.
func TestCaseClash_UnlinkOfAFoldedNameLeavesTheFile(t *testing.T) {
	d, _, _ := newFoldingDir(t)
	seedLocalFile(t, d, "/Mine.txt", "my bytes")
	require.Equal(t, -winfuse.ENOENT, d.Unlink("/MINE.TXT"))
	require.Equal(t, "my bytes", readDisk(t, d, "Mine.txt"))
	require.True(t, hasEntry(d, "/Mine.txt"))
}

// A rename onto a name that folds onto another entry would replace that file
// on such a disk: it is refused.
func TestCaseClash_RenameOntoAFoldedNameIsRefused(t *testing.T) {
	d, _, _ := newFoldingDir(t)
	seedLocalFile(t, d, "/Mine.txt", "my bytes")
	seedLocalFile(t, d, "/x.txt", "x bytes")
	require.Equal(t, -winfuse.EEXIST, d.Rename("/x.txt", "/mine.TXT"))
	require.Equal(t, "my bytes", readDisk(t, d, "Mine.txt"))
	require.Equal(t, "x bytes", readDisk(t, d, "x.txt"))
	require.False(t, hasEntry(d, "/mine.TXT"))
}

// A case-only rename of the same entry keeps working and reaches the friend
// as a rename.
func TestCaseClash_CaseOnlyRenameOfTheSameEntryWorks(t *testing.T) {
	d, snapshot, clashes := newFoldingDir(t)
	seedLocalFile(t, d, "/a.txt", "a bytes")
	n := len(snapshot())
	require.Equal(t, 0, d.Rename("/a.txt", "/A.txt"))
	require.True(t, hasEntry(d, "/A.txt"))
	require.False(t, hasEntry(d, "/a.txt"))
	var renamed bool
	for _, ev := range snapshot()[n:] {
		if ev.Action == types.RenameFile && ev.OldPath == "/a.txt" && ev.Path == "/A.txt" {
			renamed = true
		}
	}
	require.True(t, renamed, "the friend gets the rename")
	require.Empty(t, clashes())
}

// Two friend files that differ only by case: the second does not enter the
// mount, the first keeps its own entry, and the clash is reported.
func TestCaseClash_FriendNamesThatDifferOnlyByCase(t *testing.T) {
	d, _, clashes := newFoldingDir(t)
	now := time.Now()
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/Asd.txt", "Asd.txt", remoteStat(10, now), 0))
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/asd.txt", "asd.txt", remoteStat(20, now), 0))
	require.True(t, hasEntry(d, "/Asd.txt"))
	require.False(t, hasEntry(d, "/asd.txt"))
	require.Equal(t, [][2]string{{"/asd.txt", "/Asd.txt"}}, clashes())

	// The friend's later edit of that name stays out too, and is reported once.
	require.NoError(t, d.EditRemoteFileWithBase(nopLogger(), "/asd.txt", "asd.txt", remoteStat(30, now.Add(time.Second)), 0))
	require.False(t, hasEntry(d, "/asd.txt"))
	require.Len(t, clashes(), 1)
}

// A friend file whose name folds onto this side's own file would have its
// bytes written into that file: it does not enter the mount.
func TestCaseClash_FriendNameFoldingOntoAnOwnFile(t *testing.T) {
	d, _, clashes := newFoldingDir(t)
	seedLocalFile(t, d, "/Mine.txt", "my bytes")
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/mine.txt", "mine.txt", remoteStat(20, time.Now()), 0))
	require.False(t, hasEntry(d, "/mine.txt"))
	require.Equal(t, "my bytes", readDisk(t, d, "Mine.txt"))
	require.Equal(t, [][2]string{{"/mine.txt", "/Mine.txt"}}, clashes())
}

// A friend file under a folder that folds onto another folder stays out:
// the clash is at the parent.
func TestCaseClash_FriendFileUnderAFoldedFolder(t *testing.T) {
	d, _, clashes := newFoldingDir(t)
	require.Equal(t, 0, d.Mkdir("/Docs", 0o755))
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/docs/b.txt", "b.txt", remoteStat(5, time.Now()), 0))
	require.False(t, hasEntry(d, "/docs/b.txt"))
	require.False(t, hasEntry(d, "/docs"))
	require.Equal(t, [][2]string{{"/docs/b.txt", "/Docs"}}, clashes())
}

// A local create, or mkdir, of a name that folds onto an entry is refused.
func TestCaseClash_CreateAndMkdirOfAFoldedNameAreRefused(t *testing.T) {
	d, _, _ := newFoldingDir(t)
	seedLocalFile(t, d, "/Mine.txt", "my bytes")
	fi := &winfuse.FileInfo_t{Flags: os.O_RDWR | os.O_CREATE}
	require.Equal(t, -winfuse.EEXIST, d.CreateEx("/MINE.txt", 0o644, fi))
	require.False(t, hasEntry(d, "/MINE.txt"))
	require.Equal(t, "my bytes", readDisk(t, d, "Mine.txt"))

	require.Equal(t, 0, d.Mkdir("/Docs", 0o755))
	require.Equal(t, -winfuse.EEXIST, d.Mkdir("/docs", 0o755))
	require.False(t, hasEntry(d, "/docs"))
	fi2 := &winfuse.FileInfo_t{Flags: os.O_RDWR | os.O_CREATE}
	require.Equal(t, -winfuse.ENOENT, d.CreateEx("/docs/new.txt", 0o644, fi2), "the folder docs does not exist here")
}

// A lookup or an open of a name that folds onto an entry is not found, so no
// second entry appears on the same disk copy.
func TestCaseClash_LookupAndOpenOfAFoldedNameAreNotFound(t *testing.T) {
	d, _, _ := newFoldingDir(t)
	seedLocalFile(t, d, "/Mine.txt", "my bytes")
	var st winfuse.Stat_t
	require.Equal(t, -winfuse.ENOENT, d.Getattr("/MINE.TXT", &st, ^uint64(0)))
	fi := &winfuse.FileInfo_t{Flags: os.O_RDWR}
	require.Equal(t, -winfuse.ENOENT, d.OpenEx("/mIne.txt", fi))
	require.False(t, hasEntry(d, "/mIne.txt"))
	require.Equal(t, 0, d.Getattr("/Mine.txt", &st, ^uint64(0)), "the entry itself is found")
}

// A name freed by a delete can be taken in another case.
func TestCaseClash_ANameFreedByADeleteCanBeTakenAgain(t *testing.T) {
	d, _, clashes := newFoldingDir(t)
	seedLocalFile(t, d, "/Mine.txt", "my bytes")
	require.Equal(t, 0, d.Unlink("/Mine.txt"))
	fi := &winfuse.FileInfo_t{Flags: os.O_RDWR | os.O_CREATE}
	require.Equal(t, 0, d.CreateEx("/MINE.txt", 0o644, fi))
	require.Equal(t, 0, d.Release("/MINE.txt", fi.Fh))
	require.True(t, hasEntry(d, "/MINE.txt"))
	require.Empty(t, clashes())
}

// On a disk that keeps case both names are entries, as on the friend's side.
func TestCaseClash_OffOnADiskThatKeepsCase(t *testing.T) {
	d, _ := newConflictTestDir(t)
	if ProbeFoldsCase(d.LocalDownloadFolder) {
		t.Skip("this disk ignores case")
	}
	require.False(t, d.caseFolds())
	now := time.Now()
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/Asd.txt", "Asd.txt", remoteStat(10, now), 0))
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/asd.txt", "asd.txt", remoteStat(20, now), 0))
	require.True(t, hasEntry(d, "/Asd.txt"))
	require.True(t, hasEntry(d, "/asd.txt"))
}

// The probe answers for the disk the test runs on.
func TestProbeFoldsCase(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "probe-a")
	require.NoError(t, os.WriteFile(p, nil, 0o644))
	_, err := os.Stat(filepath.Join(dir, "PROBE-A"))
	require.Equal(t, err == nil, ProbeFoldsCase(dir))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "the probe leaves nothing behind")
}
