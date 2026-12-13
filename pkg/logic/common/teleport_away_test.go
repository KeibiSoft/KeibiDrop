// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

// ABOUTME: A change made in the Teleport folder while the friend is away reaches
// ABOUTME: it at the next session: new files, folders, removes and renames.

package common

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// teleportReady gives kd what keeping offers needs: Teleport mode and a store.
func teleportReady(t *testing.T, kd *KeibiDrop) {
	t.Helper()
	kd.IsFUSE = true
	kd.registryKey = []byte("master")
	kd.dlRegistry = newDownloadRegistry("", nil)
	kd.teleportStore = newTeleportOffersStore(t.TempDir(), kd.registryKey)
}

// Seen 2026-12-13: a file and an empty folder made while the friend's daemon
// was down never reached it; the change was dropped with no session to carry
// it. The change is kept for the friend of the last session.
func TestNoteWhileAway_AChangeWithNoSessionIsKeptForTheLastFriend(t *testing.T) {
	kd, _ := newWorkerKD(t)
	teleportReady(t, kd)
	kd.lastFriend.Store("friend-fp")
	kd.mu.Lock()
	kd.session = nil // the friend is away
	kd.mu.Unlock()

	kd.FS.OnLocalChange(types.FileEvent{Path: "/w1", Action: types.AddDir})
	kd.FS.OnLocalChange(types.FileEvent{Path: "/w1/new-file.txt", Action: types.AddFile,
		Attr: &bindings.Attr{Mode: syscall.S_IFREG | 0o644, Size: 40, ModificationTime: 1000}})

	got := kd.teleportOffers.forFriend(kd.dlRegistry.peerTag("friend-fp", kd.registryKey))
	require.Equal(t, teleportOffer{Kind: offerDir}, got["/w1"])
	require.Equal(t, teleportOffer{Size: 40, ModTime: 1000, Kind: offerNew}, got["/w1/new-file.txt"])
}

// The next session sends the removes made while away first, with the version
// the friend holds, then the folders and files; a file the friend never heard
// of goes as a fresh create. The remove also guards against the friend's own
// offer of the removed version in the same moment.
func TestReofferTeleport_SendsTheChangesMadeWhileAway(t *testing.T) {
	save := t.TempDir()
	kd, cli := newScanTestKD(t, save)
	kd.ctx = context.Background()
	teleportReady(t, kd)
	fs := filesystem.NewFS(kd.logger)
	root := filesystem.NewBareRoot(save)
	fs.SetRoot(root)
	kd.FS = fs

	writeFile(t, filepath.Join(save, "kept.txt"), []byte("mine"))
	writeFile(t, filepath.Join(save, "w1", "new-file.txt"), []byte("made while away"))
	require.NoError(t, os.MkdirAll(filepath.Join(save, "w1", "empty-folder"), 0o755))
	friend := kd.dlRegistry.peerTag("friend-fp", kd.registryKey)
	kd.teleportStore.Save(map[[16]byte]map[string]teleportOffer{friend: {
		"/kept.txt":           {Size: 4, ModTime: 1},
		"/w1/new-file.txt":    {Size: 15, ModTime: 2, Kind: offerNew},
		"/w1/empty-folder":    {Kind: offerDir},
		"/old.txt":            {Size: 3, ModTime: 7, Kind: offerGone},
		"/old-folder":         {Kind: offerGoneDir},
		"/missing-folder-now": {Kind: offerDir},
	}})

	n := kd.reofferTeleport(kd.logger, "friend-fp")
	require.Equal(t, 5, n)
	cli.mu.Lock()
	reqs := append([]*bindings.NotifyRequest(nil), cli.reqs...)
	cli.mu.Unlock()
	type sent struct {
		Type bindings.NotifyType
		Path string
		Base int64
	}
	var got []sent
	for _, r := range reqs {
		got = append(got, sent{r.Type, r.Path, r.BaseMtimeNs})
	}
	require.Equal(t, []sent{
		{bindings.NotifyType_REMOVE_DIR, "/old-folder", 0},
		{bindings.NotifyType_REMOVE_FILE, "/old.txt", 7},
		{bindings.NotifyType_ADD_FILE, "/kept.txt", 1},
		{bindings.NotifyType_ADD_DIR, "/w1/empty-folder", 0},
		{bindings.NotifyType_ADD_FILE, "/w1/new-file.txt", -1},
	}, got, "removes first, then folders and files; a file the friend never heard of is a fresh create")

	gone, size, ok := root.RemovedHere("/old.txt")
	require.True(t, ok, "the friend's offer of the removed version stays out")
	require.Equal(t, int64(7), gone[0])
	require.Equal(t, int64(3), size)

	kept := kd.teleportOffers.forFriend(friend)
	require.NotContains(t, kept, "/old.txt", "a remove the friend heard is forgotten")
	require.NotContains(t, kept, "/old-folder")
	require.NotContains(t, kept, "/missing-folder-now", "a folder that is gone is forgotten")
	require.Equal(t, offerFile, kept["/w1/new-file.txt"].Kind, "heard now: an ordinary offer")
}

// What each change made while away becomes.
func TestNoteAway_EachChange(t *testing.T) {
	friend := [16]byte{9}
	file := func(size, mtime int64) *bindings.Attr {
		return &bindings.Attr{Mode: syscall.S_IFREG | 0o644, Size: size, ModificationTime: uint64(mtime)} // #nosec G115 -- test stamps
	}
	type step struct {
		name string
		req  *bindings.NotifyRequest
		want map[string]teleportOffer
	}
	steps := []step{
		{"a new file is one the friend never heard of",
			&bindings.NotifyRequest{Type: bindings.NotifyType_ADD_FILE, Path: "/n.txt", Attr: file(5, 50)},
			map[string]teleportOffer{"/heard.txt": {Size: 1, ModTime: 10}, "/n.txt": {Size: 5, ModTime: 50, Kind: offerNew}}},
		{"removing it again leaves nothing to tell",
			&bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_FILE, Path: "/n.txt"},
			map[string]teleportOffer{"/heard.txt": {Size: 1, ModTime: 10}}},
		{"an edit of a file the friend heard keeps the stamp it heard",
			&bindings.NotifyRequest{Type: bindings.NotifyType_EDIT_FILE, Path: "/heard.txt", Attr: file(2, 60)},
			map[string]teleportOffer{"/heard.txt": {Size: 1, ModTime: 10}}},
		{"removing a file the friend heard is a remove to send",
			&bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_FILE, Path: "/heard.txt"},
			map[string]teleportOffer{"/heard.txt": {Size: 1, ModTime: 10, Kind: offerGone}}},
		{"made again, it replaces the version the friend holds",
			&bindings.NotifyRequest{Type: bindings.NotifyType_ADD_FILE, Path: "/heard.txt", Attr: file(3, 70)},
			map[string]teleportOffer{"/heard.txt": {Size: 1, ModTime: 10}}},
		{"removing the friend's file sends a remove of the version it holds",
			&bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_FILE, Path: "/theirs.txt", BaseMtimeNs: 20, Attr: &bindings.Attr{Size: 4}},
			map[string]teleportOffer{"/heard.txt": {Size: 1, ModTime: 10}, "/theirs.txt": {Size: 4, ModTime: 20, Kind: offerGone}}},
		{"renaming a file of this side: a remove of the old name and a new file",
			&bindings.NotifyRequest{Type: bindings.NotifyType_RENAME_FILE, OldPath: "/heard.txt", Path: "/moved.txt", Attr: file(1, 80)},
			map[string]teleportOffer{"/heard.txt": {Size: 1, ModTime: 10, Kind: offerGone}, "/theirs.txt": {Size: 4, ModTime: 20, Kind: offerGone},
				"/moved.txt": {Size: 1, ModTime: 80, Kind: offerNew}}},
		{"renaming a file of the friend's is not carried",
			&bindings.NotifyRequest{Type: bindings.NotifyType_RENAME_FILE, OldPath: "/friends.txt", Path: "/mine-now.txt", Attr: file(1, 90)},
			map[string]teleportOffer{"/heard.txt": {Size: 1, ModTime: 10, Kind: offerGone}, "/theirs.txt": {Size: 4, ModTime: 20, Kind: offerGone},
				"/moved.txt": {Size: 1, ModTime: 80, Kind: offerNew}}},
	}
	var o teleportOffers
	o.note(friend, []*bindings.NotifyRequest{{Type: bindings.NotifyType_ADD_FILE, Path: "/heard.txt", Attr: &bindings.Attr{Size: 1, ModificationTime: 10}}})
	for _, s := range steps {
		o.noteAway(friend, s.req)
		require.Equal(t, s.want, o.forFriend(friend), s.name)
	}
}

// A folder of this side renamed while away: the friend hears a remove of the
// old folder and of what it held, and the new folder with its files.
func TestNoteAway_AFolderRename(t *testing.T) {
	friend := [16]byte{9}
	var o teleportOffers
	o.note(friend, []*bindings.NotifyRequest{
		{Type: bindings.NotifyType_ADD_DIR, Path: "/box"},
		{Type: bindings.NotifyType_ADD_FILE, Path: "/box/a.txt", Attr: &bindings.Attr{Size: 1, ModificationTime: 10}},
	})
	o.noteAway(friend, &bindings.NotifyRequest{Type: bindings.NotifyType_RENAME_FILE, OldPath: "/box", Path: "/crate",
		Attr: &bindings.Attr{Mode: syscall.S_IFDIR | 0o755}})
	require.Equal(t, map[string]teleportOffer{
		"/box":         {Kind: offerGoneDir},
		"/box/a.txt":   {Size: 1, ModTime: 10, Kind: offerGone},
		"/crate":       {Kind: offerDir},
		"/crate/a.txt": {Size: 1, ModTime: 10, Kind: offerNew},
	}, o.forFriend(friend))
}

// The kinds survive a restart of the daemon.
func TestTeleportOffersStore_KeepsTheKinds(t *testing.T) {
	dir := t.TempDir()
	s := newTeleportOffersStore(dir, []byte("master"))
	a := [16]byte{1}
	want := map[string]teleportOffer{
		"/d": {Kind: offerDir}, "/n.txt": {Size: 1, ModTime: 2, Kind: offerNew},
		"/g.txt": {Size: 3, ModTime: 4, Kind: offerGone}, "/gd": {Kind: offerGoneDir}, "/f.txt": {Size: 5, ModTime: 6},
	}
	s.Save(map[[16]byte]map[string]teleportOffer{a: want})
	require.Equal(t, want, newTeleportOffersStore(dir, []byte("master")).Load()[a])
}

// With no session yet, the device this one connects to by itself is the
// friend a change is kept for.
func TestAwayFriend_TheLastFriendElseTheArmedDevice(t *testing.T) {
	kd := newAutoConnectTestKD(t)
	require.Equal(t, "", kd.awayFriend())
	kd.AutoConnectPeer = "dataset-box"
	require.Equal(t, peerCodeN(1), kd.awayFriend())
	kd.lastFriend.Store("friend-fp")
	require.Equal(t, "friend-fp", kd.awayFriend())
}

// The friend of a session is the one a change made after it ends is kept for.
func TestCheckFriendRestart_RemembersTheFriendForChangesMadeWhileAway(t *testing.T) {
	kd, _ := newScanTestKD(t, t.TempDir())
	kd.ctx = context.Background()
	kd.checkFriendRestart(kd.logger, true)
	require.Equal(t, "test-peer", kd.awayFriend())
}
