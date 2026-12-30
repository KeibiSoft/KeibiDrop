// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package service

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

func notifyAll(t *testing.T, svc *KeibidropServiceImpl, reqs ...*bindings.NotifyRequest) {
	t.Helper()
	for _, r := range reqs {
		_, err := svc.Notify(context.Background(), r)
		require.NoError(t, err)
	}
}

func addDir(p string) *bindings.NotifyRequest {
	return &bindings.NotifyRequest{Type: bindings.NotifyType_ADD_DIR, Path: p}
}

func removeDir(p string) *bindings.NotifyRequest {
	return &bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_DIR, Path: p}
}

func gone(p string) bool {
	_, err := os.Lstat(p)
	return os.IsNotExist(err)
}

// shortRemoveBuffers shrinks the friend's remove buffers for one test. The
// folder's stays above the file's.
func shortRemoveBuffers(t *testing.T) {
	t.Helper()
	testkit.Swap(t, removeBufferDelay, 10*time.Millisecond)
	testkit.Swap(t, dirRemoveDelay, 12*time.Millisecond)
}

// folderDecided reports a friend's folder removal once it has run:
// removeFriendDir logs one of these two lines after it acts.
type folderDecided struct{ c chan string }

func (h folderDecided) Enabled(context.Context, slog.Level) bool { return true }
func (h folderDecided) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "Folder kept: it holds this side's files" || r.Message == "Executed buffered folder remove" {
		select {
		case h.c <- r.Message:
		default:
		}
	}
	return nil
}
func (h folderDecided) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h folderDecided) WithGroup(string) slog.Handler      { return h }

// A friend's folder removal removes the folder here too, after its buffer.
func TestRemoveDir_EmptyFriendFolderGoes(t *testing.T) {
	svc, root, tmpDir := newFuseServiceForRemoveTests(t)
	shortRemoveBuffers(t)
	notifyAll(t, svc, addDir("/emptyf"))
	require.DirExists(t, filepath.Join(tmpDir, "emptyf"))
	notifyAll(t, svc, removeDir("/emptyf"))
	testkit.Eventually(t, 5*time.Second, 2*time.Millisecond, func() bool {
		root.Adm.RLock()
		_, listed := root.AllDirMap["/emptyf"]
		root.Adm.RUnlock()
		return gone(filepath.Join(tmpDir, "emptyf")) && !listed
	}, "the friend's empty folder must go, on disk and in the view")
}

// A folder that holds a file of this side's (one the friend never had)
// stays, with the file.
func TestRemoveDir_FolderWithLocalFileStays(t *testing.T) {
	svc, root, tmpDir := newFuseServiceForRemoveTests(t)
	shortRemoveBuffers(t)
	decided := folderDecided{c: make(chan string, 1)}
	svc.Logger = slog.New(decided)
	notifyAll(t, svc, addDir("/mixed"))
	mine := filepath.Join(tmpDir, "mixed", "mine.txt")
	require.NoError(t, os.WriteFile(mine, []byte("only here"), 0o644))
	notifyAll(t, svc, removeDir("/mixed"))
	require.NoError(t, testkit.Within(5*time.Second, "the folder removal runs", func() error {
		<-decided.c
		return nil
	}))
	require.FileExists(t, mine)
	root.Adm.RLock()
	_, listed := root.AllDirMap["/mixed"]
	root.Adm.RUnlock()
	require.True(t, listed, "a kept folder stays in the view")
}

// rm -r on the friend's side: the files first, then the folders, deepest
// first. The tree goes bottom-up, with the files that never sync (a stale
// sidecar, .DS_Store, an AppleDouble file).
func TestRemoveDir_NestedTreeGoesBottomUp(t *testing.T) {
	svc, _, tmpDir := newFuseServiceForRemoveTests(t)
	notifyAll(t, svc, addDir("/a"), addDir("/a/b"), addDir("/a/b/c"))
	notifyAll(t, svc, &bindings.NotifyRequest{
		Type: bindings.NotifyType_ADD_FILE, Path: "/a/b/f.txt", Name: "f.txt",
		Attr: &bindings.Attr{Size: 6, ModificationTime: 1000000, Mode: 0o644},
	})
	friendFile := filepath.Join(tmpDir, "a", "b", "f.txt") // its copy, once it is announced
	require.NoError(t, os.WriteFile(friendFile, []byte("friend"), 0o644))
	for _, p := range []string{"a/b/c/x.bin.kdbitmap", "a/.DS_Store", "a/b/._f.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, p), []byte("os"), 0o644))
	}
	// The copies predate the removes.
	past := time.Now().Add(-time.Hour)
	for _, p := range []string{"a/b/f.txt", "a/b/c/x.bin.kdbitmap", "a/.DS_Store", "a/b/._f.txt"} {
		require.NoError(t, os.Chtimes(filepath.Join(tmpDir, p), past, past))
	}
	notifyAll(t, svc,
		&bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_FILE, Path: "/a/b/f.txt"},
		removeDir("/a/b/c"), removeDir("/a/b"), removeDir("/a"))
	testkit.Eventually(t, 6*time.Second, 25*time.Millisecond, func() bool {
		return gone(filepath.Join(tmpDir, "a"))
	}, "the whole tree must go once its friend file is removed")
}

// The friend removed the folder and made it again inside the buffer (a tool
// replacing a folder): it stays.
func TestRemoveDir_RecreatedFolderStays(t *testing.T) {
	svc, _, tmpDir := newFuseServiceForRemoveTests(t)
	notifyAll(t, svc, addDir("/r"), removeDir("/r"), addDir("/r"))
	// A removal that fires checks that it is still the pending one, so a
	// dropped one never runs.
	svc.pendingRemovesMu.Lock()
	_, pending := svc.pendingDirRemoves["/r"]
	svc.pendingRemovesMu.Unlock()
	require.False(t, pending, "the new ADD_DIR drops the pending removal")
	require.DirExists(t, filepath.Join(tmpDir, "r"))
}
