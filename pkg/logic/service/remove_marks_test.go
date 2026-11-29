// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The friend's remove marks the file object before the maps change, so
// ABOUTME: a racing stat or open cannot adopt it back into the tree.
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
	"github.com/stretchr/testify/require"
)

func TestRemoveFile_MarksTheFriendsObject(t *testing.T) {
	svc, root, tmpDir := newFuseServiceForRemoveTests(t)
	shortRemoveBuffers(t)
	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_ADD_FILE, Path: "/gone.bin", Name: "gone.bin",
		Attr: &bindings.Attr{Size: 1, ModificationTime: 1000000, Mode: 0o644},
	})
	require.NoError(t, err)
	var st winfuse.Stat_t
	require.Equal(t, 0, root.Getattr("/gone.bin", &st, ^uint64(0)), "the stat adopts the friend's entry")
	root.RemoteFilesLock.RLock()
	obj := root.RemoteFiles["/gone.bin"]
	root.RemoteFilesLock.RUnlock()
	require.NotNil(t, obj)
	disk := filepath.Join(tmpDir, "gone.bin")
	require.NoError(t, os.WriteFile(disk, nil, 0o644))
	past := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(disk, past, past)) // the copy predates the remove

	_, err = svc.Notify(context.Background(), &bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_FILE, Path: "/gone.bin"})
	require.NoError(t, err)
	testkit.Eventually(t, 5*time.Second, 2*time.Millisecond, func() bool {
		root.AfmLock.RLock()
		_, inAfm := root.AllFileMap["/gone.bin"]
		root.AfmLock.RUnlock()
		return !inAfm
	}, "the remove clears the entry")
	require.True(t, obj.PeerStoppedSharing.Load(), "the removed object must carry the mark that Getattr and OpenEx check")
}
