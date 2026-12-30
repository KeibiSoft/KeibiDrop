//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: What the friend of this session can do to a name that another
// ABOUTME: friend's copy holds here: nothing. The copy is not served and stays.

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

// carolsSession is this device in a session with Carol, with a whole copy of
// Bob's /bobs.txt in its folder.
func carolsSession(t *testing.T) (kd *KeibidropServiceImpl, root *filesystem.Dir, copyPath string) {
	t.Helper()
	save := t.TempDir()
	copyPath = filepath.Join(save, "bobs.txt")
	require.NoError(t, os.WriteFile(copyPath, []byte("Bob's bytes"), 0o600))
	bm := filesystem.NewChunkBitmap(11)
	bm.Set(0)
	require.NoError(t, filesystem.SaveSidecar(filesystem.BitmapPath(copyPath), bm,
		&filesystem.SidecarMeta{HeldStamp: 5, Friend: filesystem.FriendTag{1}}))
	root = filesystem.NewBareRoot(save)
	root.SetCtx(t.Context())
	fs := filesystem.NewFS(testkit.DiscardLogger())
	fs.SetRoot(root)
	fs.EnsurePeerScope("carol", filesystem.FriendTag{9})
	var st winfuse.Stat_t
	require.Equal(t, -winfuse.ENOENT, root.Getattr("/bobs.txt", &st, 0)) // a lookup makes the copy known
	kd = &KeibidropServiceImpl{Logger: testkit.DiscardLogger()}
	kd.SetFS(fs)
	return kd, root, copyPath
}

func TestFriendScope_AnotherFriendsCopyIsNotServed(t *testing.T) {
	kd, _, _ := carolsSession(t)
	require.Empty(t, kd.resolveFUSEPath("/bobs.txt"))
	require.Empty(t, kd.resolveFUSEPath("bobs.txt"))
}

// An own file that only other friends were offered is not served by its name. The
// same name shared with this friend is.
func TestFriendScope_AnOwnFileOfferedToOthersIsNotServed(t *testing.T) {
	kd, root, _ := carolsSession(t)
	own := filepath.Join(root.LocalDownloadFolder, "contract.txt")
	require.NoError(t, os.WriteFile(own, []byte("for Bob"), 0o600))
	root.AllFileMap["/contract.txt"] = &filesystem.File{RelativePath: "/contract.txt", RealPathOfFile: own}
	require.Equal(t, own, kd.resolveFUSEPath("/contract.txt"), "nobody says otherwise")

	kd.OthersOnly = func(path string) bool { return path == "/contract.txt" }
	require.Empty(t, kd.resolveFUSEPath("/contract.txt"))
	require.Empty(t, kd.resolveFUSEPath("contract.txt"))

	kd.SyncTracker = synctracker.NewSyncTracker()
	kd.SyncTracker.LocalFiles["contract.txt"] = &synctracker.File{RelativePath: "contract.txt", RealPathOfFile: "/shared/contract.txt"}
	require.Equal(t, "/shared/contract.txt", kd.resolveFUSEPath("/contract.txt"))
}

func TestFriendScope_ARemoveLeavesAnotherFriendsCopy(t *testing.T) {
	kd, _, copyPath := carolsSession(t)
	for _, name := range []string{"bobs.txt", "/bobs.txt"} {
		kd.executeRemove(name, 0, kd.Logger, time.Time{})
	}
	require.FileExists(t, copyPath)
	require.FileExists(t, filesystem.BitmapPath(copyPath))
}

func TestFriendScope_ARenameLeavesAnotherFriendsCopy(t *testing.T) {
	attr := &bindings.Attr{Mode: 0o100644, Size: 4, ModificationTime: uint64(time.Now().UnixNano())} // #nosec G115 -- a test stamp
	t.Run("from its name", func(t *testing.T) {
		kd, root, copyPath := carolsSession(t)
		_, err := kd.Notify(context.Background(), &bindings.NotifyRequest{Type: bindings.NotifyType_RENAME_FILE,
			OldPath: "/bobs.txt", Path: "/carols.txt", Attr: attr})
		require.NoError(t, err)
		got, err := os.ReadFile(copyPath)
		require.NoError(t, err)
		require.Equal(t, "Bob's bytes", string(got))
		require.True(t, root.FriendAnnounced("/carols.txt"), "Carol's file comes in under its new name")
	})
	t.Run("onto its name", func(t *testing.T) {
		kd, root, copyPath := carolsSession(t)
		require.NoError(t, root.AddRemoteFile(kd.Logger, "/draft.txt", "draft.txt", &winfuse.Stat_t{Mode: 0o100644, Size: 4}))
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(copyPath), "draft.txt"), []byte("read"), 0o600)) // read here: the rename moves this copy
		_, err := kd.Notify(context.Background(), &bindings.NotifyRequest{Type: bindings.NotifyType_RENAME_FILE,
			OldPath: "/draft.txt", Path: "/bobs.txt", Attr: attr})
		require.NoError(t, err)
		require.True(t, root.FriendAnnounced("/bobs.txt"))
		kept, err := filepath.Glob(filepath.Join(filepath.Dir(copyPath), "bobs.conflict-*.txt"))
		require.NoError(t, err)
		require.Len(t, kept, 1, "Bob's whole copy is still on the disk")
		got, err := os.ReadFile(kept[0])
		require.NoError(t, err)
		require.Equal(t, "Bob's bytes", string(got))
	})
}

// The person's own file from before a restart, which this friend never heard of:
// a remove or a rename of the friend's under its name does not lose it.
func TestOwnFile_SurvivesARemoveAndARenameByAFriendWhoNeverSawIt(t *testing.T) {
	attr := &bindings.Attr{Mode: 0o100644, Size: 4, ModificationTime: uint64(time.Now().Add(time.Hour).UnixNano())} // #nosec G115 -- a test stamp
	for _, tc := range []struct {
		name string
		do   func(kd *KeibidropServiceImpl, root *filesystem.Dir, save string)
	}{
		{"remove", func(kd *KeibidropServiceImpl, _ *filesystem.Dir, _ string) {
			kd.executeRemove("/mine.txt", 0, kd.Logger, time.Time{})
		}},
		{"rename onto it", func(kd *KeibidropServiceImpl, root *filesystem.Dir, save string) {
			require.NoError(t, root.AddRemoteFile(kd.Logger, "/draft.txt", "draft.txt", &winfuse.Stat_t{Mode: 0o100644, Size: 4}))
			require.NoError(t, os.WriteFile(filepath.Join(save, "draft.txt"), []byte("read"), 0o600))
			_, err := kd.Notify(context.Background(), &bindings.NotifyRequest{Type: bindings.NotifyType_RENAME_FILE,
				OldPath: "/draft.txt", Path: "/mine.txt", Attr: attr, BaseMtimeNs: -1})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kd, root, copyPath := carolsSession(t)
			save := filepath.Dir(copyPath)
			require.NoError(t, os.WriteFile(filepath.Join(save, "mine.txt"), []byte("my own bytes"), 0o600))
			tc.do(kd, root, save)
			kept, err := filepath.Glob(filepath.Join(save, "mine*.txt"))
			require.NoError(t, err)
			var found bool
			for _, p := range kept {
				b, err := os.ReadFile(p) //nolint:gosec // a test's own file
				require.NoError(t, err)
				found = found || string(b) == "my own bytes"
			}
			require.True(t, found, "my own bytes are gone; left: %v", kept)
		})
	}
}
