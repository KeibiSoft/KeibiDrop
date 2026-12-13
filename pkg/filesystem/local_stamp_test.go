// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// For a version this side wrote, the mount, the friend and the disk show one
// stamp, and the access time stays.

// sameOnDisk reports whether a disk time keeps stamp, to the disk's grain:
// NTFS keeps 100 ns ticks, macOS and Linux keep nanoseconds.
func sameOnDisk(stamp, disk int64) bool {
	return stamp-stamp%aheadGrain == disk-disk%aheadGrain
}

func diskMtime(t *testing.T, d *Dir, rel string) int64 {
	t.Helper()
	st, err := os.Stat(filepath.Join(d.LocalDownloadFolder, rel))
	require.NoError(t, err)
	return st.ModTime().UnixNano()
}

func mountMtime(t *testing.T, d *Dir, path string) int64 {
	t.Helper()
	var st winfuse.Stat_t
	require.Equal(t, 0, d.Getattr(path, &st, ^uint64(0)))
	return st.Mtim.Sec*1e9 + st.Mtim.Nsec
}

func lastEvent(t *testing.T, evs []types.FileEvent, path string, action types.FileAction) types.FileEvent {
	t.Helper()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Path == path && evs[i].Action == action {
			return evs[i]
		}
	}
	t.Fatalf("no %v event for %s", action, path)
	return types.FileEvent{}
}

func TestLocalStamp_ASaveGivesTheDiskTheAnnouncedStamp(t *testing.T) {
	d, snapshot := newConflictTestDir(t)
	seedLocalFile(t, d, "/doc.txt", "v1")
	fi := &winfuse.FileInfo_t{Flags: os.O_WRONLY}
	require.Equal(t, 0, d.OpenEx("/doc.txt", fi))
	require.Equal(t, 2, d.Write("/doc.txt", []byte("v2"), 0, fi.Fh))
	before := diskAtime(t, filepath.Join(d.LocalDownloadFolder, "doc.txt"))
	require.Equal(t, 0, d.Release("/doc.txt", fi.Fh))

	announced := int64(lastEvent(t, snapshot(), "/doc.txt", types.AddFile).Attr.ModificationTime)
	require.True(t, sameOnDisk(announced, diskMtime(t, d, "doc.txt")), "the disk carries the announced stamp")
	require.Equal(t, announced, mountMtime(t, d, "/doc.txt"), "the mount shows the announced stamp")
	require.Equal(t, before, diskAtime(t, filepath.Join(d.LocalDownloadFolder, "doc.txt")), "the access time is left alone")
}

// A save through a temp file and a rename (most editors).
func TestLocalStamp_ASwapSaveGivesTheDiskTheRenameStamp(t *testing.T) {
	d, snapshot := newConflictTestDir(t)
	seedLocalFile(t, d, "/doc.txt", "v1")
	seedLocalFile(t, d, "/.doc.txt.swp", "v2 from the editor")
	require.Equal(t, 0, d.Rename("/.doc.txt.swp", "/doc.txt"))

	ev := lastEvent(t, snapshot(), "/doc.txt", types.RenameFile)
	require.NotNil(t, ev.Attr)
	stamp := int64(ev.Attr.ModificationTime)
	require.True(t, sameOnDisk(stamp, diskMtime(t, d, "doc.txt")), "the disk carries the rename's stamp")
	require.Equal(t, stamp, mountMtime(t, d, "/doc.txt"), "the mount shows the rename's stamp")
}

// A bare truncate on a clock that runs behind the friend's: the size change
// is announced above the friend's version, and the disk carries that stamp.
func TestLocalStamp_ATruncateGivesTheDiskItsStamp(t *testing.T) {
	d, snapshot := newConflictTestDir(t)
	f := seedLocalFile(t, d, "/doc.txt", "the friend's version")
	friend := time.Now().Add(time.Minute).UnixNano()
	holdFriendVersion(f, friend)
	fi := &winfuse.FileInfo_t{Flags: os.O_WRONLY}
	require.Equal(t, 0, d.OpenEx("/doc.txt", fi))
	require.Equal(t, 0, d.Truncate("/doc.txt", 3, fi.Fh))

	stamp := int64(lastEvent(t, snapshot(), "/doc.txt", types.EditFile).Attr.ModificationTime)
	require.Greater(t, stamp, friend)
	require.Equal(t, stamp, diskMtime(t, d, "doc.txt"), "the disk carries the truncate's stamp (ahead of the clock: rounded, so exact)")
	require.Equal(t, stamp, mountMtime(t, d, "/doc.txt"), "the mount shows the truncate's stamp")
	require.Equal(t, 0, d.Release("/doc.txt", fi.Fh))
}

// A copy into the mount that keeps its original date (Finder, cp -p) over no
// known version keeps that date; stampCopyIn raises it only above a known
// version, and the identity follows.
func TestStampCopyIn_KeepsAFreshCopysDateAndRaisesOverAKnownVersion(t *testing.T) {
	old := time.Date(2019, 5, 1, 12, 0, 0, 0, time.UTC)
	fresh := &File{stat: remoteStat(3, old)}
	st := remoteStat(3, old)
	fresh.metaMu.Lock()
	stampCopyIn(fresh, st)
	fresh.metaMu.Unlock()
	require.Equal(t, old.UnixNano(), st.Mtim.Sec*1e9+st.Mtim.Nsec, "a fresh copy keeps its date")

	friend := time.Now().UnixNano()
	known := &File{stat: remoteStat(3, old), RemoteMtimeNs: friend}
	st2 := remoteStat(3, old)
	known.metaMu.Lock()
	stampCopyIn(known, st2)
	known.metaMu.Unlock()
	got := st2.Mtim.Sec*1e9 + st2.Mtim.Nsec
	require.Equal(t, friend+1, got, "a copy over a known version goes above it")
	require.Equal(t, got, known.stat.Mtim.Sec*1e9+known.stat.Mtim.Nsec, "and the identity follows")
}
