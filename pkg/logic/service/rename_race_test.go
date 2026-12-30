// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package service

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// A file moves between two names quickly on both sides, as a mail client moves
// a message out of its inbox. No side loses the bytes and no moved name comes
// back.

func isRemoteEntry(root *filesystem.Dir, path string) bool {
	root.RemoteFilesLock.RLock()
	defer root.RemoteFilesLock.RUnlock()
	_, ok := root.RemoteFiles[path]
	return ok
}

func stampOf(t *testing.T, root *filesystem.Dir, path string) (int64, int64) {
	t.Helper()
	var st winfuse.Stat_t
	require.Equal(t, 0, root.Getattr(path, &st, ^uint64(0)))
	return st.Mtim.Sec*1e9 + st.Mtim.Nsec, st.Size
}

func readThroughMount(t *testing.T, root *filesystem.Dir, path string) string {
	t.Helper()
	var st winfuse.Stat_t
	require.Equal(t, 0, root.Getattr(path, &st, ^uint64(0)), "the kernel looks a name up before it opens it")
	fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	require.Equal(t, 0, root.OpenEx(path, fi))
	defer root.Release(path, fi.Fh)
	buf := make([]byte, 256)
	n := root.Read(path, buf, 0, fi.Fh)
	require.GreaterOrEqual(t, n, 0)
	return string(buf[:n])
}

// The friend moves a file of ours. Our bytes move on disk and stay ours: the
// file must not become one the friend holds, or a read would fetch it from a
// friend that does not have it.
func TestFriendRenameOfOurFile_TheFileStaysOurs(t *testing.T) {
	svc, root, tmpDir := newFuseServiceForRemoveTests(t)
	require.Equal(t, 0, root.Mkdir("/inbox", 0o755))
	require.Equal(t, 0, root.Mkdir("/read", 0o755))
	seedOwnFile(t, root, "/inbox/msg.md", "the message")
	ns, size := stampOf(t, root, "/inbox/msg.md")

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_RENAME_FILE, OldPath: "/inbox/msg.md", Path: "/read/msg.md",
		Attr: &bindings.Attr{Size: size, ModificationTime: uint64(ns), Mode: 0o644},
	})
	require.NoError(t, err)

	b, err := os.ReadFile(filepath.Join(tmpDir, "read", "msg.md"))
	require.NoError(t, err)
	require.Equal(t, "the message", string(b))
	require.False(t, isRemoteEntry(root, "/read/msg.md"), "the file stays ours: there is nothing to fetch")
	require.Equal(t, "the message", readThroughMount(t, root, "/read/msg.md"))
}

// The friend moves an older version of our file (we saved again before its
// rename reached us). Our newer version goes out under the new name, on the
// version the friend holds, so both sides end with our bytes.
func TestFriendRenameOfAnOlderVersionOfOurFile_AnnouncesOursUnderTheNewName(t *testing.T) {
	svc, root, _ := newFuseServiceForRemoveTests(t)
	var mu sync.Mutex
	var events []types.FileEvent
	root.SetOnLocalChange(func(ev types.FileEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	require.Equal(t, 0, root.Mkdir("/inbox", 0o755))
	require.Equal(t, 0, root.Mkdir("/read", 0o755))
	seedOwnFile(t, root, "/inbox/msg.md", "our second version")
	ours, size := stampOf(t, root, "/inbox/msg.md")
	friends := ours - 1e9

	mu.Lock()
	events = nil
	mu.Unlock()
	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_RENAME_FILE, OldPath: "/inbox/msg.md", Path: "/read/msg.md",
		Attr: &bindings.Attr{Size: size, ModificationTime: uint64(friends), Mode: 0o644},
	})
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	var got *types.FileEvent
	for i := range events {
		if events[i].Path == "/read/msg.md" && events[i].Action == types.EditFile {
			got = &events[i]
		}
	}
	require.NotNil(t, got, "our newer version is announced under the new name: %+v", events)
	require.Equal(t, friends, got.BaseMtimeNs, "on the version the friend holds")
	require.NotNil(t, got.Attr)
	require.Equal(t, uint64(ours), got.Attr.ModificationTime)
}

// receiveAndMove gives this side the friend's file at /inbox/msg.md and moves
// it to /read/msg.md here. It returns the friend's stamp of the file.
func receiveAndMove(t *testing.T, svc *KeibidropServiceImpl, root *filesystem.Dir) uint64 {
	t.Helper()
	const stamp = uint64(1795788000000000000)
	root.SetStreamProvider(func() types.FileStreamProvider { return &sliceProvider{data: []byte("the message")} })
	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{Type: bindings.NotifyType_ADD_DIR, Path: "/inbox"})
	require.NoError(t, err)
	_, err = svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_ADD_FILE, Path: "/inbox/msg.md", Name: "msg.md",
		Attr: &bindings.Attr{Size: 11, ModificationTime: stamp, Mode: 0o644}, BaseMtimeNs: -1,
	})
	require.NoError(t, err)
	// Read it first, as a mail client does before it moves the message.
	require.Equal(t, "the message", readThroughMount(t, root, "/inbox/msg.md"))
	require.Equal(t, 0, root.Mkdir("/read", 0o755))
	require.Equal(t, 0, root.Rename("/inbox/msg.md", "/read/msg.md"))
	return stamp
}

// The friend's announce of the version we moved, sent before our rename reached
// it, must not bring the old name back: that version is here under the new
// name.
func TestFriendsLateAnnounceOfANameWeMovedAway_DoesNotBringItBack(t *testing.T) {
	for _, kind := range []bindings.NotifyType{bindings.NotifyType_ADD_FILE, bindings.NotifyType_EDIT_FILE} {
		t.Run(kind.String(), func(t *testing.T) {
			svc, root, _ := newFuseServiceForRemoveTests(t)
			stamp := receiveAndMove(t, svc, root)

			_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
				Type: kind, Path: "/inbox/msg.md", Name: "msg.md",
				Attr: &bindings.Attr{Size: 11, ModificationTime: stamp, Mode: 0o644}, BaseMtimeNs: -1,
			})
			require.NoError(t, err)
			require.False(t, entryOf(root, "/inbox/msg.md"), "the moved name stays gone")
			require.True(t, entryOf(root, "/read/msg.md"))
		})
	}
}

// The friend's edit of exactly the version we moved lands on the new name.
func TestFriendsEditOfTheVersionWeMovedAway_LandsOnTheNewName(t *testing.T) {
	svc, root, _ := newFuseServiceForRemoveTests(t)
	stamp := receiveAndMove(t, svc, root)
	edited := stamp + 5e9

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_EDIT_FILE, Path: "/inbox/msg.md", Name: "msg.md",
		Attr: &bindings.Attr{Size: 13, ModificationTime: edited, Mode: 0o644}, BaseMtimeNs: int64(stamp),
	})
	require.NoError(t, err)
	require.False(t, entryOf(root, "/inbox/msg.md"), "the moved name stays gone")
	ns, size := stampOf(t, root, "/read/msg.md")
	require.Equal(t, int64(13), size, "the new name carries the friend's edit")
	require.Equal(t, int64(edited), ns)
}

// A new file the friend makes at the old name still arrives.
func TestFriendsNewFileAtANameWeMovedAway_StillArrives(t *testing.T) {
	svc, root, _ := newFuseServiceForRemoveTests(t)
	stamp := receiveAndMove(t, svc, root)

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_ADD_FILE, Path: "/inbox/msg.md", Name: "msg.md",
		Attr: &bindings.Attr{Size: 5, ModificationTime: stamp + 9e9, Mode: 0o644}, BaseMtimeNs: -1,
	})
	require.NoError(t, err)
	require.True(t, entryOf(root, "/inbox/msg.md"), "a new file at the old name comes in")
	_, size := stampOf(t, root, "/read/msg.md")
	require.Equal(t, int64(11), size, "the moved file is unchanged")
}
