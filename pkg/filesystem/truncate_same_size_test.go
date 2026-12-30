// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/stretchr/testify/require"
)

// sameSizeTruncateDir gives a local file announced an hour ago and still this
// side's authority, as a file this side wrote and the friend has not edited.
func sameSizeTruncateDir(t *testing.T, content string) (*Dir, *File, time.Time) {
	t.Helper()
	d, snapshot := newConflictTestDir(t)
	f := seedLocalFile(t, d, "/db", content)
	require.Eventually(t, func() bool { return len(eventsAfter(snapshot(), 0, "/db")) > 0 },
		5*time.Second, 10*time.Millisecond, "the new file is announced")
	past := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(d.LocalDownloadFolder, "db"), past, past))
	f.metaMu.Lock()
	f.stat.Mtim = winfuse.NewTimespec(past)
	f.LastAnnouncedMtimeNs, f.LocalNewer = past.UnixNano(), true
	f.metaMu.Unlock()
	return d, f, past
}

// A program can truncate a file to the size it has whenever it opens it, even
// to read it: pijul's store does. No byte changes, so the file keeps its
// identity, and an edit the friend made after this side's version is taken.
// Before, the truncate moved the identity to the present: a reader that polled
// made its copy newer than every edit the friend sent.
func TestTruncate_ToTheSizeItHasKeepsTheIdentity(t *testing.T) {
	const content = "a store of a fixed size"
	d, f, past := sameSizeTruncateDir(t, content)

	fi := &winfuse.FileInfo_t{Flags: os.O_RDWR}
	require.Equal(t, 0, d.OpenEx("/db", fi))
	require.Equal(t, 0, d.Truncate("/db", int64(len(content)), fi.Fh))
	require.Equal(t, 0, d.Release("/db", fi.Fh))
	require.Equal(t, past.UnixNano(), localIdentity(f), "no byte changed, so neither did the identity")
	require.Equal(t, past.UnixNano(), diskMtime(t, d, "db"), "nor the copy on disk")

	st := remoteStat(int64(len(content)), past.Add(time.Minute))
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/db", "db", st, past.UnixNano()))
	f.metaMu.Lock()
	fetches := f.NotLocalSynced
	f.metaMu.Unlock()
	require.True(t, fetches, "the friend's later edit is taken: the next read fetches it")
}

// The size this file system records can trail the disk: a write that reached
// the disk without a handle does not update it. A truncate to the recorded
// size then still cuts the disk.
func TestTruncate_AStaleRecordedSizeStillCutsTheDisk(t *testing.T) {
	const content = "a store of a fixed size"
	d, f, _ := sameSizeTruncateDir(t, content)
	longer := filepath.Join(d.LocalDownloadFolder, "db")
	require.NoError(t, os.WriteFile(longer, []byte(content+" and more"), 0o644))

	fi := &winfuse.FileInfo_t{Flags: os.O_RDWR}
	require.Equal(t, 0, d.OpenEx("/db", fi))
	f.metaMu.Lock()
	f.stat.Size = int64(len(content)) // the record trails the disk
	f.metaMu.Unlock()
	require.Equal(t, 0, d.Truncate("/db", int64(len(content)), fi.Fh))
	require.Equal(t, 0, d.Release("/db", fi.Fh))
	got, err := os.ReadFile(longer)
	require.NoError(t, err)
	require.Equal(t, content, string(got), "the disk is cut to the size asked for")
}

// The copy on disk can be shorter than the file: a friend's file only partly
// fetched. A truncate to the disk's size then shrinks the file, so the
// recorded size follows it.
func TestTruncate_ToTheDisksSizeStillShrinksALongerFile(t *testing.T) {
	const content = "a store of a fixed size"
	d, f, _ := sameSizeTruncateDir(t, content)
	fi := &winfuse.FileInfo_t{Flags: os.O_RDWR}
	require.Equal(t, 0, d.OpenEx("/db", fi))
	f.metaMu.Lock()
	f.stat.Size = int64(len(content)) + 10 // the file is longer than its copy
	f.metaMu.Unlock()
	require.Equal(t, 0, d.Truncate("/db", int64(len(content)), fi.Fh))
	require.Equal(t, 0, d.Release("/db", fi.Fh))
	f.metaMu.Lock()
	recorded := f.stat.Size
	f.metaMu.Unlock()
	require.EqualValues(t, len(content), recorded, "the file shrank to the size asked for")
}
