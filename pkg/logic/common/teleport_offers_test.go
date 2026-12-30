// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// The store keeps, per friend, the Teleport files offered to them, encrypted at
// rest, and gives back only that friend's entries.
func TestTeleportOffersStore_KeepsEachFriendsOffers(t *testing.T) {
	dir := t.TempDir()
	s := newTeleportOffersStore(dir, []byte("master"))
	a, b := [16]byte{1}, [16]byte{2}
	s.Save(map[[16]byte]map[string]teleportOffer{
		a: {"/x.txt": {Size: 1, ModTime: 10}},
		b: {"/y.txt": {Size: 2, ModTime: 20}},
	})
	raw, err := os.ReadFile(filepath.Join(dir, ".kd_teleport_offers"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "x.txt", "encrypted at rest")

	got := newTeleportOffersStore(dir, []byte("master")).Load()
	require.Equal(t, teleportOffer{Size: 1, ModTime: 10}, got[a]["/x.txt"])
	require.Equal(t, teleportOffer{Size: 2, ModTime: 20}, got[b]["/y.txt"])
	require.Empty(t, newTeleportOffersStore(dir, []byte("other key")).Load(), "another key reads nothing")
	require.Nil(t, newTeleportOffersStore("", []byte("master")), "no config folder, no store")
}

// What the Teleport folder sends to a friend is remembered for that friend:
// an add or edit records the size and stamp, a remove forgets, a rename moves,
// a folder remove or rename takes what is under it.
func TestTeleportOffers_RecordWhatWentOutPerFriend(t *testing.T) {
	var o teleportOffers
	friend := [16]byte{7}
	o.note(friend, []*bindings.NotifyRequest{
		{Type: bindings.NotifyType_ADD_FILE, Path: "/a.txt", Attr: &bindings.Attr{Size: 1, ModificationTime: 10}},
		{Type: bindings.NotifyType_ADD_FILE, Path: "/d/b.txt", Attr: &bindings.Attr{Size: 2, ModificationTime: 20}},
		{Type: bindings.NotifyType_ADD_FILE, Path: "/gone.txt", Attr: &bindings.Attr{Size: 3, ModificationTime: 30}},
		{Type: bindings.NotifyType_ADD_FILE, Path: "/tmp/c.txt", Attr: &bindings.Attr{Size: 4, ModificationTime: 40}},
	})
	o.note(friend, []*bindings.NotifyRequest{
		{Type: bindings.NotifyType_EDIT_FILE, Path: "/a.txt", Attr: &bindings.Attr{Size: 5, ModificationTime: 50}},
		{Type: bindings.NotifyType_REMOVE_FILE, Path: "/gone.txt"},
		{Type: bindings.NotifyType_RENAME_DIR, OldPath: "/d", Path: "/e"},
		{Type: bindings.NotifyType_REMOVE_DIR, Path: "/tmp"},
	})
	require.Equal(t, map[string]teleportOffer{
		"/a.txt":   {Size: 5, ModTime: 50},
		"/e/b.txt": {Size: 2, ModTime: 20},
	}, o.forFriend(friend))
	require.Empty(t, o.forFriend([16]byte{8}), "another friend has nothing")
}

// A new session with the same friend offers again the Teleport files that are
// still fully on this side's disk: not a cache copy of the friend's file (its
// sidecar says so), not a file that is gone, and never to another friend.
func TestReofferTeleport_OffersOnlyFilesFullyHereToTheSameFriend(t *testing.T) {
	save := t.TempDir()
	kd, cli := newScanTestKD(t, save)
	kd.ctx = context.Background()
	kd.IsFUSE = true
	kd.registryKey = []byte("master")
	kd.dlRegistry = newDownloadRegistry("", nil)
	kd.teleportStore = newTeleportOffersStore(t.TempDir(), kd.registryKey)

	writeFile(t, filepath.Join(save, "kept.txt"), []byte("mine"))
	writeFile(t, filepath.Join(save, "theirs.bin"), []byte("cached"))
	writeFile(t, filesystem.BitmapPath(filepath.Join(save, "theirs.bin")), []byte("sidecar"))
	friend := kd.dlRegistry.peerTag("friend-fp", kd.registryKey)
	other := kd.dlRegistry.peerTag("other-fp", kd.registryKey)
	kd.teleportStore.Save(map[[16]byte]map[string]teleportOffer{
		friend: {"/kept.txt": {Size: 4, ModTime: 1}, "/theirs.bin": {Size: 6, ModTime: 2}, "/gone.txt": {Size: 1, ModTime: 3}},
		other:  {"/other-only.txt": {Size: 1, ModTime: 4}},
	})
	writeFile(t, filepath.Join(save, "other-only.txt"), []byte("x"))

	n := kd.reofferTeleport(kd.logger, "friend-fp")
	require.Equal(t, 1, n, "one file is fully here")
	require.Equal(t, []string{"/kept.txt"}, cli.paths())
	cli.mu.Lock()
	req := cli.reqs[0]
	cli.mu.Unlock()
	require.Equal(t, bindings.NotifyType_ADD_FILE, req.Type)
	require.EqualValues(t, 4, req.GetAttr().GetSize(), "the size on disk now")
	require.EqualValues(t, 1, req.BaseMtimeNs, "based on the stamp the friend last heard")
	require.True(t, slices.ContainsFunc(kd.teleportSent.resend(), func(r *bindings.NotifyRequest) bool { return r.Path == "/kept.txt" }),
		"a restart later in the session sends it again too")

	kept := kd.teleportOffers.forFriend(friend)
	require.Contains(t, kept, "/kept.txt")
	require.NotContains(t, kept, "/gone.txt", "a file that is gone is forgotten")
	require.Contains(t, kd.teleportStore.Load()[other], "/other-only.txt", "another friend's offers stay as they are")
}

// The re-offer runs when a session with a friend starts, and only in Teleport
// mode with a persistent identity (the store needs one).
func TestCheckFriendRestart_ANewSessionReoffersTheTeleportFiles(t *testing.T) {
	save := t.TempDir()
	kd, cli := newScanTestKD(t, save)
	kd.ctx = context.Background()
	kd.IsFUSE = true
	kd.registryKey = []byte("master")
	kd.dlRegistry = newDownloadRegistry("", nil)
	kd.teleportStore = newTeleportOffersStore(t.TempDir(), kd.registryKey)
	kd.SyncTracker = synctracker.NewSyncTracker()
	writeFile(t, filepath.Join(save, "earlier.txt"), []byte("made yesterday"))
	friend := kd.dlRegistry.peerTag("test-peer", kd.registryKey)
	kd.teleportStore.Save(map[[16]byte]map[string]teleportOffer{friend: {"/earlier.txt": {Size: 14, ModTime: 5}}})

	require.False(t, kd.checkFriendRestart(kd.logger, true))
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return slices.Contains(cli.paths(), "/earlier.txt") },
		"the friend hears the Teleport file of the earlier session again")
}

// The notify worker's hook records what went out for the session's friend, and
// an incognito session records nothing.
func TestNoteSentLocalChanges_RecordsTheOffersForTheSessionsFriend(t *testing.T) {
	kd, _ := newScanTestKD(t, t.TempDir())
	kd.IsFUSE = true
	kd.registryKey = []byte("master")
	kd.dlRegistry = newDownloadRegistry("", nil)
	kd.teleportStore = newTeleportOffersStore(t.TempDir(), kd.registryKey)
	friend := kd.dlRegistry.peerTag("test-peer", kd.registryKey)
	sent := []*bindings.NotifyRequest{{Type: bindings.NotifyType_ADD_FILE, Path: "/made.txt", Attr: &bindings.Attr{Size: 9, ModificationTime: 90}}}

	kd.Incognito = true
	kd.noteSentLocalChanges(sent)
	require.Empty(t, kd.teleportOffers.forFriend(friend), "an incognito session keeps nothing")

	kd.Incognito = false
	kd.noteSentLocalChanges(sent)
	require.Equal(t, map[string]teleportOffer{"/made.txt": {Size: 9, ModTime: 90}}, kd.teleportOffers.forFriend(friend))
	kd.teleportOffers.saveNow()
	require.Equal(t, teleportOffer{Size: 9, ModTime: 90}, kd.teleportStore.Load()[friend]["/made.txt"], "and it is saved for the next session")
}

// A path the friend announced itself is the friend's file now: it is not
// offered back as this side's, even with a copy on disk and no sidecar.
func TestReofferTeleport_NeverOffersBackAPathTheFriendAnnounced(t *testing.T) {
	save := t.TempDir()
	kd, cli := newScanTestKD(t, save)
	kd.ctx = context.Background()
	kd.IsFUSE = true
	kd.registryKey = []byte("master")
	kd.dlRegistry = newDownloadRegistry("", nil)
	kd.teleportStore = newTeleportOffersStore(t.TempDir(), kd.registryKey)
	writeFile(t, filepath.Join(save, "both.txt"), []byte("same name"))
	friend := kd.dlRegistry.peerTag("friend-fp", kd.registryKey)
	kd.teleportStore.Save(map[[16]byte]map[string]teleportOffer{friend: {"/both.txt": {Size: 9, ModTime: 1}}})
	kd.SyncTracker.RemoteFiles["/both.txt"] = &synctracker.File{Name: "both.txt", RelativePath: "/both.txt"}

	require.Equal(t, 0, kd.reofferTeleport(kd.logger, "friend-fp"))
	require.Empty(t, cli.paths())
}
