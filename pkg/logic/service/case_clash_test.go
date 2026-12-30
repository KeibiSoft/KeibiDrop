// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// seedOwnFile makes a file of this side through the mount surface.
func seedOwnFile(t *testing.T, root *filesystem.Dir, path, content string) {
	t.Helper()
	fi := &winfuse.FileInfo_t{Flags: os.O_RDWR | os.O_CREATE}
	require.Equal(t, 0, root.CreateEx(path, 0o644, fi))
	require.Equal(t, len(content), root.Write(path, []byte(content), 0, fi.Fh))
	require.Equal(t, 0, root.Release(path, fi.Fh))
}

func entryOf(root *filesystem.Dir, path string) bool {
	root.RemoteFilesLock.RLock()
	_, r := root.RemoteFiles[path]
	root.RemoteFilesLock.RUnlock()
	root.AfmLock.RLock()
	_, f := root.AllFileMap[path]
	root.AfmLock.RUnlock()
	return r || f
}

// On a save folder that ignores case, the friend's delete of a name that is
// not an entry here but folds onto one (this side's Asd.txt) must not delete
// that file: its disk path is the same.
func TestCaseClash_FriendRemoveOfAFoldedNameLeavesTheOtherFile(t *testing.T) {
	svc, root, tmpDir := newFuseServiceForRemoveTests(t)
	shortRemoveBuffers(t)
	root.SetCaseFolds(true)
	seedOwnFile(t, root, "/Asd.txt", "my bytes")
	// The friend's announce of the folded name left it in the tracker, as
	// Notify does. The buffered remove drops it last.
	tracked := func() bool {
		svc.SyncTracker.RemoteFilesMu.RLock()
		defer svc.SyncTracker.RemoteFilesMu.RUnlock()
		_, ok := svc.SyncTracker.RemoteFiles["/asd.txt"]
		return ok
	}
	svc.SyncTracker.RemoteFilesMu.Lock()
	svc.SyncTracker.RemoteFiles["/asd.txt"] = &synctracker.File{Name: "asd.txt", RelativePath: "/asd.txt"}
	svc.SyncTracker.RemoteFilesMu.Unlock()

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_FILE, Path: "/asd.txt"})
	require.NoError(t, err)
	testkit.Eventually(t, 5*time.Second, time.Millisecond, func() bool { return !tracked() },
		"the buffered remove has run")

	b, err := os.ReadFile(filepath.Join(tmpDir, "Asd.txt"))
	require.NoError(t, err, "this side's file is still there")
	require.Equal(t, "my bytes", string(b))
	require.True(t, entryOf(root, "/Asd.txt"))
}

// A friend's rename onto a name that folds onto this side's file stays out, and
// both keep their bytes. A friend's rename of a name that never entered the
// mount brings its file in under the new name.
func TestCaseClash_FriendRenameOfAndOntoFoldedNames(t *testing.T) {
	svc, root, tmpDir := newFuseServiceForRemoveTests(t)
	root.SetCaseFolds(true)
	seedOwnFile(t, root, "/Mine.txt", "my bytes")
	seedOwnFile(t, root, "/x.txt", "x bytes")
	attr := &bindings.Attr{Size: 7, ModificationTime: uint64(time.Now().UnixNano()), Mode: 0o644}

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_RENAME_FILE, OldPath: "/x.txt", Path: "/mine.TXT", Attr: attr,
	})
	require.NoError(t, err)
	b, err := os.ReadFile(filepath.Join(tmpDir, "Mine.txt"))
	require.NoError(t, err)
	require.Equal(t, "my bytes", string(b), "the rename did not replace this side's file")
	b, err = os.ReadFile(filepath.Join(tmpDir, "x.txt"))
	require.NoError(t, err)
	require.Equal(t, "x bytes", string(b))
	require.False(t, entryOf(root, "/mine.TXT"))

	_, err = svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_RENAME_FILE, OldPath: "/mINE.txt", Path: "/free.txt", Attr: attr,
	})
	require.NoError(t, err)
	b, err = os.ReadFile(filepath.Join(tmpDir, "Mine.txt"))
	require.NoError(t, err, "this side's file was not moved")
	require.Equal(t, "my bytes", string(b))
	require.True(t, entryOf(root, "/Mine.txt"))
	require.True(t, entryOf(root, "/free.txt"), "the friend's file comes in under its new name")
}
