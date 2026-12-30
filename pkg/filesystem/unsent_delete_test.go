// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// mark is what one event says the friend can know of its file.
type mark struct {
	action      types.FileAction
	fresh       bool
	unannounced bool
}

func marksOf(events []types.FileEvent, path string) []mark {
	var out []mark
	for _, ev := range events {
		if ev.Path == path {
			out = append(out, mark{ev.Action, ev.Fresh, ev.Unannounced})
		}
	}
	return out
}

func writeAndClose(t *testing.T, d *Dir, path string, fi *winfuse.FileInfo_t, data string) {
	t.Helper()
	require.Equal(t, len(data), d.Write(path, []byte(data), 0, fi.Fh))
	require.Equal(t, 0, d.Release(path, fi.Fh))
}

// A file created here from nothing: its first announce and its delete say the
// friend cannot know it; a second announce does not (the first may have left
// the notify worker already).
func TestUnsentFile_CreateEditDeleteMarksFresh(t *testing.T) {
	d, events := newConflictTestDir(t)
	fi := &winfuse.FileInfo_t{}
	require.Equal(t, 0, d.CreateEx("/tmp.txt", 0o644, fi))
	writeAndClose(t, d, "/tmp.txt", fi, "draft")
	again := &winfuse.FileInfo_t{Flags: syscall.O_RDWR}
	require.Equal(t, 0, d.OpenEx("/tmp.txt", again))
	writeAndClose(t, d, "/tmp.txt", again, "draft 2")
	require.Equal(t, 0, d.Unlink("/tmp.txt"))

	require.Equal(t, []mark{
		{types.AddFile, true, false},
		{types.AddFile, false, false},
		{types.RemoveFile, true, false},
	}, marksOf(events(), "/tmp.txt"))
}

// Deleted while still open, before any announce: the delete says no announce
// was ever queued, and the close after it announces nothing.
func TestUnsentFile_DeleteBeforeAnyAnnounce(t *testing.T) {
	d, events := newConflictTestDir(t)
	fi := &winfuse.FileInfo_t{}
	require.Equal(t, 0, d.CreateEx("/scratch.bin", 0o644, fi))
	require.Equal(t, 4, d.Write("/scratch.bin", []byte("temp"), 0, fi.Fh))
	require.Equal(t, 0, d.Unlink("/scratch.bin"))
	require.Equal(t, 0, d.Release("/scratch.bin", fi.Fh))

	require.Equal(t, []mark{{types.RemoveFile, true, true}}, marksOf(events(), "/scratch.bin"))
}

// A name the friend can know is never fresh: a file already on disk under it,
// a friend's file, or a file renamed onto it.
func TestUnsentFile_KnownNamesAreNotFresh(t *testing.T) {
	t.Run("a file already on disk", func(t *testing.T) {
		d, events := newConflictTestDir(t)
		require.NoError(t, os.WriteFile(filepath.Join(d.LocalDownloadFolder, "old.txt"), []byte("old"), 0o644))
		fi := &winfuse.FileInfo_t{}
		require.Equal(t, 0, d.CreateEx("/old.txt", 0o644, fi))
		writeAndClose(t, d, "/old.txt", fi, "new")
		require.Equal(t, 0, d.Unlink("/old.txt"))
		require.Equal(t, []mark{{types.AddFile, false, false}, {types.RemoveFile, false, false}},
			marksOf(events(), "/old.txt"))
	})
	t.Run("a friend's file", func(t *testing.T) {
		d, events := newConflictTestDir(t)
		d.RemoteFiles["/theirs.txt"] = &File{RelativePath: "/theirs.txt", Name: "theirs.txt"}
		fi := &winfuse.FileInfo_t{}
		require.Equal(t, 0, d.CreateEx("/theirs.txt", 0o644, fi))
		writeAndClose(t, d, "/theirs.txt", fi, "mine")
		require.Equal(t, 0, d.Unlink("/theirs.txt"))
		require.Equal(t, []mark{{types.AddFile, false, false}, {types.RemoveFile, false, false}},
			marksOf(events(), "/theirs.txt"))
	})
	t.Run("renamed onto a name", func(t *testing.T) {
		d, events := newConflictTestDir(t)
		fi := &winfuse.FileInfo_t{}
		require.Equal(t, 0, d.CreateEx("/a.tmp", 0o644, fi))
		writeAndClose(t, d, "/a.tmp", fi, "swap")
		require.Equal(t, 0, d.Rename("/a.tmp", "/a.txt"))
		require.Equal(t, 0, d.Unlink("/a.txt"))
		require.Equal(t, []mark{{types.AddFile, true, false}}, marksOf(events(), "/a.tmp"))
		require.Equal(t, []mark{{types.RenameFile, false, false}, {types.RemoveFile, false, false}},
			marksOf(events(), "/a.txt"))
	})
}

// Every folder removed through the mount is announced, made here or first seen
// by Getattr. A folder made here carries the fresh mark on both its notifies; a
// friend's removal is not echoed.
func TestRmdir_AnnouncesEveryFolder(t *testing.T) {
	t.Run("made here", func(t *testing.T) {
		d, events := newConflictTestDir(t)
		require.Equal(t, 0, d.Mkdir("/made", 0o755))
		require.Equal(t, 0, d.Rmdir("/made"))
		require.Equal(t, []mark{{types.AddDir, true, false}, {types.RemoveDir, true, false}},
			marksOf(events(), "/made"))
	})
	t.Run("first seen by Getattr", func(t *testing.T) {
		d, events := newConflictTestDir(t)
		require.NoError(t, os.Mkdir(filepath.Join(d.LocalDownloadFolder, "seen"), 0o755))
		var st winfuse.Stat_t
		require.Equal(t, 0, d.Getattr("/seen", &st, ^uint64(0)))
		require.Equal(t, 0, d.Rmdir("/seen"))
		require.Equal(t, []mark{{types.RemoveDir, false, false}}, marksOf(events(), "/seen"))
	})
	t.Run("a friend's removal", func(t *testing.T) {
		d, events := newConflictTestDir(t)
		require.Equal(t, 0, d.MkdirFromPeer("/theirs", 0o755))
		require.Equal(t, 0, d.RmdirFromPeer("/theirs"))
		require.Empty(t, marksOf(events(), "/theirs"))
	})
	t.Run("made over a friend's folder", func(t *testing.T) {
		d, events := newConflictTestDir(t)
		require.Equal(t, 0, d.MkdirFromPeer("/shared", 0o755))
		require.Equal(t, 0, d.Mkdir("/shared", 0o755)) // EEXIST: not made from nothing
		require.Equal(t, 0, d.Rmdir("/shared"))
		require.Equal(t, []mark{{types.AddDir, false, false}, {types.RemoveDir, false, false}},
			marksOf(events(), "/shared"))
	})
}
