// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

// ABOUTME: A friend's file renamed or deleted on this side must stay renamed or
// ABOUTME: deleted when a new session or a remount refills the tree from the tracker.

package common

import (
	"syscall"
	"testing"
	"time"

	keibidrop "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// friendsFile puts a file the friend announced into the tracker, under the
// key the friend's announce gives it.
func friendsFile(kd *KeibiDrop, key string) {
	kd.SyncTracker.RemoteFilesMu.Lock()
	kd.SyncTracker.RemoteFiles[key] = &synctracker.File{
		Name: "m.md", RelativePath: key, Size: 1032,
		LastEditTime: uint64(time.Now().UnixNano()),
	}
	kd.SyncTracker.RemoteFilesMu.Unlock()
}

// refill does what a new session over a mount, or a remount, does: the tree
// takes every file the tracker knows.
func refill(t *testing.T, kd *KeibiDrop) *filesystem.Dir {
	t.Helper()
	root := filesystem.NewBareRoot(t.TempDir())
	kd.FS.SetRoot(root)
	kd.BackfillRemoteFilesIntoFS()
	return root
}

func exists(root *filesystem.Dir, p string) bool {
	var st winfuse.Stat_t
	return root.Getattr(p, &st, ^uint64(0)) == 0
}

// Seen 2026-12-13: kdlink moved 12 of the friend's messages
// from inbox/ to read/, and after the next reconnect and the next remount
// they were back in inbox/ as empty files. The mount re-keyed its own maps on
// the rename, the tracker kept the old names, and the refill put them back.
func TestLocalMove_AFriendsFileRenamedHereStaysRenamed(t *testing.T) {
	// The friend's announce names the path with a leading slash or without.
	keys := []string{"/kdlink/m1/inbox/m.md", "kdlink/m1/inbox/m.md"}
	testkit.RunTable(t, keys, func(key string) string { return "key " + key },
		func(t *testing.T, key string) error {
			kd, _ := newWorkerKD(t)
			friendsFile(kd, key)

			kd.FS.OnLocalChange(types.FileEvent{
				Path: "/kdlink/m1/read/m.md", OldPath: "/kdlink/m1/inbox/m.md",
				Action: types.RenameFile, Attr: &keibidrop.Attr{Mode: syscall.S_IFREG | 0o644, Size: 1032},
			})

			root := refill(t, kd)
			require.False(t, exists(root, "/kdlink/m1/inbox/m.md"), "the old name must not come back")
			require.True(t, exists(root, "/kdlink/m1/read/m.md"), "the file stays under its new name")
			return nil
		})
}

// The same for a folder of the friend's files renamed here: its files follow it.
func TestLocalMove_AFolderOfFriendsFilesRenamedHereStaysRenamed(t *testing.T) {
	kd, _ := newWorkerKD(t)
	friendsFile(kd, "/box/m.md")
	friendsFile(kd, "box/sub/n.md")

	kd.FS.OnLocalChange(types.FileEvent{
		Path: "/old-box", OldPath: "/box",
		Action: types.RenameFile, Attr: &keibidrop.Attr{Mode: syscall.S_IFDIR | 0o755},
	})

	root := refill(t, kd)
	require.False(t, exists(root, "/box/m.md"), "the old folder's files must not come back")
	require.False(t, exists(root, "/box/sub/n.md"), "nor the files of its subfolders")
	require.True(t, exists(root, "/old-box/m.md"))
	require.True(t, exists(root, "/old-box/sub/n.md"))
}

// A friend's file deleted here is gone for both sides: it must not come back.
func TestLocalMove_AFriendsFileDeletedHereStaysDeleted(t *testing.T) {
	kd, _ := newWorkerKD(t)
	friendsFile(kd, "/kdlink/m1/inbox/m.md")
	friendsFile(kd, "/kdlink/m1/inbox/kept.md")

	kd.FS.OnLocalChange(types.FileEvent{Path: "/kdlink/m1/inbox/m.md", Action: types.RemoveFile})

	root := refill(t, kd)
	require.False(t, exists(root, "/kdlink/m1/inbox/m.md"), "a file deleted here must not come back")
	require.True(t, exists(root, "/kdlink/m1/inbox/kept.md"), "the friend's other files stay")
}
