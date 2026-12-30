// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// receiveAndRemove gives this side the friend's file at /results/answer.json,
// reads it, and removes it here. It returns the friend's stamp of the file.
// byRename makes the file arrive as the wild case did: the friend wrote a
// temporary name and renamed it, and this side never saw the temporary name.
func receiveAndRemove(t *testing.T, svc *KeibidropServiceImpl, root *filesystem.Dir, byRename bool) uint64 {
	t.Helper()
	const stamp = uint64(1795788000000000000)
	root.SetStreamProvider(func() types.FileStreamProvider { return &sliceProvider{data: []byte("the answer")} })
	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{Type: bindings.NotifyType_ADD_DIR, Path: "/results"})
	require.NoError(t, err)
	attr := &bindings.Attr{Size: 10, ModificationTime: stamp, Mode: 0o644}
	if byRename {
		_, err = svc.Notify(context.Background(), &bindings.NotifyRequest{
			Type: bindings.NotifyType_RENAME_FILE, OldPath: "/results/.answer.json.tmp", Path: "/results/answer.json",
			Name: "answer.json", Attr: attr, BaseMtimeNs: -1,
		})
	} else {
		_, err = svc.Notify(context.Background(), &bindings.NotifyRequest{
			Type: bindings.NotifyType_ADD_FILE, Path: "/results/answer.json", Name: "answer.json", Attr: attr, BaseMtimeNs: -1,
		})
	}
	require.NoError(t, err)
	require.Equal(t, "the answer", readThroughMount(t, root, "/results/answer.json"))
	require.Equal(t, 0, root.Unlink("/results/answer.json"))
	require.False(t, entryOf(root, "/results/answer.json"), "the file is gone here after the remove")
	return stamp
}

// The friend announces a new file about 0.2 s after it wrote it. A remove of
// that file here, inside that time, crosses the announce. The announce of the
// version we removed must not bring the name back: the friend removes its copy
// on our word, and a name left here would be a file that is nowhere.
// Seen on 2026-12-07 with kd mcpfs: every answer file a caller removed came
// back on the caller's side.
func TestFriendsLateAnnounceOfAFileWeRemoved_DoesNotBringItBack(t *testing.T) {
	for _, byRename := range []bool{false, true} {
		for _, kind := range []bindings.NotifyType{bindings.NotifyType_ADD_FILE, bindings.NotifyType_EDIT_FILE} {
			name := kind.String() + " after an ADD"
			if byRename {
				name = kind.String() + " after a rename from a name never seen here"
			}
			t.Run(name, func(t *testing.T) {
				svc, root, _ := newFuseServiceForRemoveTests(t)
				stamp := receiveAndRemove(t, svc, root, byRename)

				_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
					Type: kind, Path: "/results/answer.json", Name: "answer.json",
					Attr: &bindings.Attr{Size: 10, ModificationTime: stamp, Mode: 0o644}, BaseMtimeNs: -1,
				})
				require.NoError(t, err)
				require.False(t, entryOf(root, "/results/answer.json"), "the removed name stays gone")
			})
		}
	}
}

// A new file the friend makes at the removed name still arrives.
func TestFriendsNewFileAtANameWeRemoved_StillArrives(t *testing.T) {
	svc, root, _ := newFuseServiceForRemoveTests(t)
	stamp := receiveAndRemove(t, svc, root, false)

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_ADD_FILE, Path: "/results/answer.json", Name: "answer.json",
		Attr: &bindings.Attr{Size: 5, ModificationTime: stamp + 9e9, Mode: 0o644}, BaseMtimeNs: -1,
	})
	require.NoError(t, err)
	require.True(t, entryOf(root, "/results/answer.json"), "a new file at the removed name arrives")
	ns, size := stampOf(t, root, "/results/answer.json")
	require.Equal(t, int64(5), size)
	require.Equal(t, int64(stamp+9e9), ns)
}

// The friend's edit of the version we removed is a newer version: it arrives.
// An edit wins over a remove that did not know of it.
func TestFriendsEditOfTheVersionWeRemoved_Arrives(t *testing.T) {
	svc, root, _ := newFuseServiceForRemoveTests(t)
	stamp := receiveAndRemove(t, svc, root, false)
	edited := stamp + 5e9

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_EDIT_FILE, Path: "/results/answer.json", Name: "answer.json",
		Attr: &bindings.Attr{Size: 13, ModificationTime: edited, Mode: 0o644}, BaseMtimeNs: int64(stamp),
	})
	require.NoError(t, err)
	require.True(t, entryOf(root, "/results/answer.json"), "the friend's newer version is here")
	ns, size := stampOf(t, root, "/results/answer.json")
	require.Equal(t, int64(13), size)
	require.Equal(t, int64(edited), ns)
}

// A file with the removed version's stamp and another size is another file
// (an unpacked archive keeps old stamps): it arrives.
func TestFriendsFileOfAnotherSizeAtANameWeRemoved_Arrives(t *testing.T) {
	svc, root, _ := newFuseServiceForRemoveTests(t)
	stamp := receiveAndRemove(t, svc, root, false)

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_ADD_FILE, Path: "/results/answer.json", Name: "answer.json",
		Attr: &bindings.Attr{Size: 4, ModificationTime: stamp, Mode: 0o644}, BaseMtimeNs: -1,
	})
	require.NoError(t, err)
	require.True(t, entryOf(root, "/results/answer.json"), "the same stamp with another size is a new file")
}

// A remove that fails leaves no record: the file is still there, and a
// friend's announce of it must not be taken as late.
func TestRemoveThatFails_LeavesNoRecord(t *testing.T) {
	_, root, tmpDir := newFuseServiceForRemoveTests(t)
	seedOwnFile(t, root, "/note.txt", "the note")
	// The disk copy goes behind the mount's back, so the unlink fails.
	require.NoError(t, os.Remove(filepath.Join(tmpDir, "note.txt")))
	require.NotEqual(t, 0, root.Unlink("/note.txt"), "the unlink reports the failure")
	_, _, remembered := root.RemovedHere("/note.txt")
	require.False(t, remembered)
}
