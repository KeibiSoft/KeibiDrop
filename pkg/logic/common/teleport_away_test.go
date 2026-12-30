// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

// ABOUTME: A change made in the Teleport folder while the friend is away reaches
// ABOUTME: it at the next session: new files, folders, removes and renames.

package common

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/service"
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
	was := steps[len(steps)-1].want
	and := func(path string, o teleportOffer) map[string]teleportOffer {
		out := maps.Clone(was)
		out[path] = o
		return out
	}
	steps = append(steps,
		step{"an edit of the friend's file keeps the version the friend holds",
			&bindings.NotifyRequest{Type: bindings.NotifyType_ADD_FILE, Path: "/doc.txt", BaseMtimeNs: 30, Attr: file(6, 100)},
			and("/doc.txt", teleportOffer{Size: 6, ModTime: 30, Kind: offerEdited})},
		step{"edited once more, the friend still holds that version",
			&bindings.NotifyRequest{Type: bindings.NotifyType_ADD_FILE, Path: "/doc.txt", BaseMtimeNs: 100, Attr: file(7, 110)},
			and("/doc.txt", teleportOffer{Size: 6, ModTime: 30, Kind: offerEdited})},
		step{"removed after the edit: a remove of the version the friend holds",
			&bindings.NotifyRequest{Type: bindings.NotifyType_REMOVE_FILE, Path: "/doc.txt"},
			and("/doc.txt", teleportOffer{Size: 6, ModTime: 30, Kind: offerGone})},
	)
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

// The friend's file, edited here while the friend was away, goes out as an edit
// of the version the friend holds. Its sidecar marks it as a copy of the
// friend's, which left it out: the edit never reached the friend. A newer
// version of the friend's that took its place since is not sent back.
func TestReofferTeleport_AnEditOfTheFriendsFile(t *testing.T) {
	save := t.TempDir()
	kd, cli := newScanTestKD(t, save)
	kd.ctx = context.Background()
	teleportReady(t, kd)
	fs := filesystem.NewFS(kd.logger)
	root := filesystem.NewBareRoot(save)
	fs.SetRoot(root)
	kd.FS = fs

	const edited = "edited while the friend was away"
	for _, name := range []string{"mine.txt", "replaced.txt"} {
		writeFile(t, filepath.Join(save, name), []byte(edited))
		bm := filesystem.NewChunkBitmap(int64(len(edited)))
		bm.Set(0)
		require.NoError(t, filesystem.SaveSidecar(filesystem.BitmapPath(filepath.Join(save, name)), bm, nil))
	}
	friend := kd.dlRegistry.peerTag("friend-fp", kd.registryKey)
	kd.teleportStore.Save(map[[16]byte]map[string]teleportOffer{friend: {
		"/mine.txt":     {Size: 9, ModTime: 30, Kind: offerEdited},
		"/replaced.txt": {Size: 9, ModTime: 30, Kind: offerEdited},
	}})
	root.AllFileMap["/replaced.txt"] = &filesystem.File{IsLocalPresent: true} // the friend's newer version, accepted

	require.Equal(t, 1, kd.reofferTeleport(kd.logger, "friend-fp"))
	cli.mu.Lock()
	defer cli.mu.Unlock()
	require.Len(t, cli.reqs, 1)
	require.Equal(t, "/mine.txt", cli.reqs[0].Path)
	require.Equal(t, int64(30), cli.reqs[0].BaseMtimeNs, "an edit of the version the friend holds, not a new file")
	require.Equal(t, int64(len(edited)), cli.reqs[0].Attr.Size)
}

// Whose file an edit made while away is decides what the next session sends: an
// edit of the version the friend holds, or this side's own file.
func TestNoteWhileAway_WhoseFileTheEditIsOf(t *testing.T) {
	kd, _ := newWorkerKD(t)
	teleportReady(t, kd)
	kd.lastFriend.Store("friend-fp")
	root := filesystem.NewBareRoot(t.TempDir())
	root.RemoteFiles["/theirs.txt"] = &filesystem.File{}
	kd.FS.SetRoot(root)
	friend := kd.dlRegistry.peerTag("friend-fp", kd.registryKey)
	kd.teleportStore.Save(map[[16]byte]map[string]teleportOffer{friend: {"/mine.txt": {Size: 1, ModTime: 10}}})
	kd.mu.Lock()
	kd.session = nil // the friend is away
	kd.mu.Unlock()

	attr := &bindings.Attr{Mode: syscall.S_IFREG | 0o644, Size: 40, ModificationTime: 1000}
	for _, p := range []string{"/theirs.txt", "/mine.txt", "/new.txt"} {
		kd.FS.OnLocalChange(types.FileEvent{Path: p, Action: types.EditFile, BaseMtimeNs: 30, Attr: attr})
	}
	require.Equal(t, map[string]teleportOffer{
		"/theirs.txt": {Size: 40, ModTime: 30, Kind: offerEdited},
		"/mine.txt":   {Size: 1, ModTime: 10},
		"/new.txt":    {Size: 40, ModTime: 1000, Kind: offerNew},
	}, kd.teleportOffers.forFriend(friend))
}

// A restart, or a session with somebody else, keeps the bytes of an edit and
// forgets that it is one. It is marked again before the friend's first announce,
// which would put the friend's own newer version in its place.
func TestRestoreAwayEdits_BeforeTheFirstAnnounce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(kd *KeibiDrop, fs *filesystem.FS)
	}{
		{"the folder is there when the friend connects", func(kd *KeibiDrop, fs *filesystem.FS) { kd.scopeTeleportToFriend(fs) }},
		{"the folder mounts after the friend connected", func(_ *KeibiDrop, fs *filesystem.FS) { fs.OnRootReady() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			save := t.TempDir()
			kd, _ := newScanTestKD(t, save)
			teleportReady(t, kd)
			fs := filesystem.NewFS(kd.logger)
			root := filesystem.NewBareRoot(save)
			fs.SetRoot(root)
			kd.wireFS(fs)
			kd.FS = fs
			for _, name := range []string{"edited.txt", "mine.txt"} {
				writeFile(t, filepath.Join(save, name), []byte("bytes"))
			}
			friend := kd.dlRegistry.peerTag(kd.session.PeerFingerprint(), kd.registryKey)
			kd.teleportStore.Save(map[[16]byte]map[string]teleportOffer{friend: {
				"/edited.txt": {Size: 9, ModTime: 30, Kind: offerEdited},
				"/mine.txt":   {Size: 5, ModTime: 40},
			}})

			tc.start(kd, fs)
			known, edited := root.LocalAuthority("/edited.txt")
			require.True(t, known && edited, "the friend's own version may not replace it")
			known, _ = root.LocalAuthority("/mine.txt")
			require.False(t, known, "an ordinary offer is left as it was")
		})
	}
}

func TestTeleportSwitchedText(t *testing.T) {
	bob, browser := folderFriend{"Bob", true}, folderFriend{"Firefox on Linux", false}
	require.Equal(t, "Teleport now shows Firefox on Linux's files. Bob's come back when you connect with Bob.", teleportSwitchedText(browser, bob))
	require.Equal(t, "Teleport now shows Bob's files.", teleportSwitchedText(bob, browser), "a browser never comes back as the same friend")
}

// A copy of Bob's file in the save folder is no file of this side: a scan in
// Carol's session does not offer it to her.
func TestScanAndShareSaveDir_LeavesAnotherFriendsCopies(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "mine.txt"), []byte("alpha"))
	writeFile(t, filepath.Join(dir, "sub", "bobs.txt"), []byte("beta"))
	bm := filesystem.NewChunkBitmap(4)
	bm.Set(0)
	require.NoError(t, filesystem.SaveSidecar(filesystem.BitmapPath(filepath.Join(dir, "sub", "bobs.txt")), bm,
		&filesystem.SidecarMeta{HeldStamp: 5, Friend: filesystem.FriendTag{1}}))

	kd, cli := newScanTestKD(t, dir)
	kd.FS = filesystem.NewFS(kd.logger)
	kd.FS.SetRoot(filesystem.NewBareRoot(dir))
	kd.FS.EnsurePeerScope("carol", filesystem.FriendTag{9})
	n, err := kd.ScanAndShareSaveDir(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Len(t, cli.reqs, 1)
	require.Equal(t, "mine.txt", cli.reqs[0].Path)
}

// An announce that comes before the folder is mounted keeps the base it declared:
// the friend's edit of this side's file takes its place, and a file the friend
// made without a look leaves this side's as a conflict copy.
func TestBackfill_KeepsTheDeclaredBase(t *testing.T) {
	for _, tc := range []struct {
		name string
		base func(mine int64) int64
		kept int
	}{
		{"an edit of the version here", func(mine int64) int64 { return mine }, 0},
		{"made without a look", func(int64) int64 { return -1 }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			save := t.TempDir()
			kd, _ := newScanTestKD(t, save)
			svc := &service.KeibidropServiceImpl{Logger: kd.logger, SyncTracker: kd.SyncTracker}
			mine := filepath.Join(save, "doc.txt")
			writeFile(t, mine, []byte("written here"))
			info, err := os.Stat(mine)
			require.NoError(t, err)
			_, err = svc.Notify(context.Background(), &bindings.NotifyRequest{
				Type: bindings.NotifyType_ADD_FILE, Path: "/doc.txt", Name: "doc.txt", BaseMtimeNs: tc.base(info.ModTime().UnixNano()),
				Attr: &bindings.Attr{Mode: 0o644, Size: 7, ModificationTime: uint64(info.ModTime().Add(time.Hour).UnixNano())}, // #nosec G115 -- a test stamp
			})
			require.NoError(t, err)
			kd.FS = filesystem.NewFS(kd.logger)
			kd.FS.SetRoot(filesystem.NewBareRoot(save))
			kd.BackfillRemoteFilesIntoFS()
			copies, err := filepath.Glob(filepath.Join(save, "doc.conflict-*.txt"))
			require.NoError(t, err)
			require.Len(t, copies, tc.kept)
		})
	}
}
