// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// A shared file goes out with its disk mtime, unless it changed and that mtime
// is not above both our previous announce and the friend's version: then with
// the next disk grain above the higher one.
func TestShareAnnounceStamp(t *testing.T) {
	type stampCase struct {
		name                string
		disk, prev, remote  int64
		wantStamp, wantBase int64
		wantRaised          bool
	}
	cases := []stampCase{
		{"unchanged since the announce", 1000, 1000, 0, 1000, 1000, false},
		{"unchanged, the disk keeps the announce to its grain", 1000, 1042, 0, 1042, 1042, false},
		{"edited with the clock ahead", 2000, 1000, 0, 2000, 1000, false},
		{"edited with the clock behind", 900, 1050, 0, 1100, 1050, true},
		{"behind an announce on the grain", 900, 1000, 0, 1100, 1000, true},
		{"never announced", 900, 0, 0, 900, 0, false},
		{"the friend's version landed here", 5000, 1000, 5000, 5000, 5000, false},
		{"the friend's version, kept to the disk grain", 5000, 1000, 5042, 5042, 5042, false},
		{"edited behind the friend's version, not pulled", 3000, 1000, 5042, 5100, 1000, true},
		{"edited ahead of the friend's version", 6000, 1000, 5042, 6000, 1000, false},
	}
	testkit.RunTable(t, cases, func(tc stampCase) string { return tc.name },
		func(t *testing.T, tc stampCase) error {
			got := shareAnnounceStamp(tc.disk, tc.prev, tc.remote)
			require.Equal(t, shareAnnounce{stamp: tc.wantStamp, base: tc.wantBase, raised: tc.wantRaised}, got, tc.name)
			if tc.wantRaised {
				require.Greater(t, got.stamp, max(tc.prev, tc.remote), tc.name)
				require.Zero(t, got.stamp%shareStampGrain, "%s: on the disk grain", tc.name)
			}
			return nil
		})
}

// friendStampInTracker records the friend's announce of rel at ns, under the
// key form the friend's paths can take.
func friendStampInTracker(st *synctracker.SyncTracker, key string, ns int64) {
	st.RemoteFilesMu.Lock()
	defer st.RemoteFilesMu.Unlock()
	st.RemoteFiles[key] = &synctracker.File{Name: filepath.Base(key), RelativePath: key, LastEditTime: uint64(ns)}
}

// The friend edited a shared file on a clock ahead of ours. An edit here below
// the friend's version goes out above it with our base, so the friend keeps
// both.
func TestReannounce_AnEditBehindTheFriendsVersionGoesOutAboveIt(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.bin")
	writeFile(t, p, make([]byte, 4096))
	announced := time.Now().Add(-time.Hour).UnixNano()
	friendNs := time.Now().Add(10*time.Minute).UnixNano() + 42
	st := synctracker.NewSyncTracker()
	st.LocalFiles["a.bin"] = &synctracker.File{Name: "a.bin", RelativePath: "a.bin", RealPathOfFile: p, Size: 4096, LastEditTime: uint64(announced)}
	friendStampInTracker(st, "/a.bin", friendNs)
	seen := map[string]shareStamp{"a.bin": {size: 4096, mtime: announced}}

	edit := time.Now()
	writeFile(t, p, make([]byte, 5000))
	require.NoError(t, os.Chtimes(p, edit, edit))

	todo := collectReannounces(st, seen, "", statShareStamp)
	require.Len(t, todo, 1)
	r := todo[0]
	require.Equal(t, announced, r.req.BaseMtimeNs, "the base is still our last announce")
	stamp := int64(r.req.Attr.ModificationTime)
	require.Greater(t, stamp, friendNs, "above the friend's version")
	require.LessOrEqual(t, stamp, friendNs+shareStampGrain, "the next disk grain, no more")
	require.Equal(t, stamp, diskMtimeNs(t, p), "the disk carries the announced stamp")
	require.Empty(t, collectReannounces(st, seen, "", statShareStamp), "the settled mtime is not another edit")
}

// The friend's version landed here with its stamp. It goes out as the friend's
// own version, base included, so the friend makes no conflict copy of its own
// bytes.
func TestReannounce_TheFriendsVersionHereGoesOutAsItIs(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.bin")
	writeFile(t, p, make([]byte, 4096))
	announced := time.Now().Add(-time.Hour).UnixNano()
	friendNs := time.Now().Add(10*time.Minute).UnixNano()/shareStampGrain*shareStampGrain + 42
	st := synctracker.NewSyncTracker()
	st.LocalFiles["a.bin"] = &synctracker.File{Name: "a.bin", RelativePath: "a.bin", RealPathOfFile: p, Size: 4096, LastEditTime: uint64(announced)}
	friendStampInTracker(st, "a.bin", friendNs)
	seen := map[string]shareStamp{"a.bin": {size: 4096, mtime: announced}}

	writeFile(t, p, make([]byte, 5000))
	landed := time.Unix(0, friendNs)
	require.NoError(t, os.Chtimes(p, landed, landed))
	diskBefore := diskMtimeNs(t, p)
	require.True(t, diskKeeps(diskBefore, friendNs), "the disk keeps the friend's stamp to its grain")

	todo := collectReannounces(st, seen, "", statShareStamp)
	require.Len(t, todo, 1)
	r := todo[0]
	require.Equal(t, uint64(friendNs), r.req.Attr.ModificationTime, "the friend's own stamp")
	require.Equal(t, friendNs, r.req.BaseMtimeNs, "the friend's own version as the base")
	require.Equal(t, diskBefore, diskMtimeNs(t, p), "the disk is not touched")
	require.Equal(t, uint64(friendNs), st.LocalFiles["a.bin"].LastEditTime, "the watermark is the friend's version")
	require.Empty(t, collectReannounces(st, seen, "", statShareStamp), "no loop on the grain")
}

// After a restart before the watcher stored a pull, the stored watermark is
// still our old announce while the disk holds the friend's version. The
// re-announce sends the friend's own version, not a new version above it.
func TestNotifyRestoredFiles_TheFriendsVersionHereGoesOutAsItIs(t *testing.T) {
	dir := t.TempDir()
	kd, cli := newScanTestKD(t, dir)
	withSharedStore(t, kd)
	kd.KDClient = cli
	kd.ctx = context.Background()
	p := filepath.Join(dir, "notes.txt")
	writeFile(t, p, []byte("the friend's version"))
	friendNs := time.Now().Add(10*time.Minute).UnixNano()/shareStampGrain*shareStampGrain + 42
	landed := time.Unix(0, friendNs)
	require.NoError(t, os.Chtimes(p, landed, landed))
	watermark := time.Now().Add(-time.Hour).UnixNano()
	kd.updateSharedEntries(kd.session, []*synctracker.File{{RelativePath: "notes.txt", RealPathOfFile: p, Size: 4, LastEditTime: uint64(watermark)}})
	restoreShared(t, kd)
	friendStampInTracker(kd.SyncTracker, "/notes.txt", friendNs)
	diskBefore := diskMtimeNs(t, p)

	kd.notifyRestoredFiles(kd.logger)
	require.Len(t, cli.reqs, 1)
	r := cli.reqs[0]
	require.Equal(t, uint64(friendNs), r.Attr.ModificationTime, "the friend's own stamp")
	require.Equal(t, friendNs, r.BaseMtimeNs, "the friend's own version as the base")
	require.Equal(t, diskBefore, diskMtimeNs(t, p), "the disk is not touched")
	require.Equal(t, uint64(friendNs), storedModTime(t, kd, p), "the store moved to the friend's version")
}

// restoreShared restores kd's stored shares and their announce watermarks, as
// resilience.go does at the start of a session with the same friend.
func restoreShared(t *testing.T, kd *KeibiDrop) {
	t.Helper()
	tag := kd.dlRegistry.peerTag(kd.session.ExpectedPeerFingerprint, kd.registryKey)
	kd.SyncTracker.LocalFilesMu.Lock()
	defer kd.SyncTracker.LocalFilesMu.Unlock()
	clear(kd.SyncTracker.LocalFiles)
	for _, e := range kd.sharedStore.Load() {
		if e.PeerTag != tag {
			continue
		}
		info, err := os.Stat(e.Path)
		require.NoError(t, err)
		kd.SyncTracker.LocalFiles[e.Rel] = &synctracker.File{
			Name: filepath.Base(e.Path), RelativePath: e.Rel, RealPathOfFile: e.Path,
			Size: uint64(info.Size()), LastEditTime: e.ModTime,
		}
	}
}

func storedModTime(t *testing.T, kd *KeibiDrop, path string) uint64 {
	t.Helper()
	for _, e := range kd.sharedStore.Load() {
		if e.Path == path {
			return e.ModTime
		}
	}
	t.Fatalf("no stored share for %s", path)
	return 0
}

func diskMtimeNs(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	require.NoError(t, err)
	return fi.ModTime().UnixNano()
}

// A file edited while kd was down, on a clock behind the friend's, goes out
// above the last announce, which carried the friend's clock. After a restart
// the file reads as unchanged.
func TestNotifyRestoredFiles_AnOfflineEditBehindTheFriendsClockGoesOutAboveTheLastAnnounce(t *testing.T) {
	dir := t.TempDir()
	kd, cli := newScanTestKD(t, dir)
	withSharedStore(t, kd)
	kd.KDClient = cli
	kd.ctx = context.Background()
	p := filepath.Join(dir, "notes.txt")
	writeFile(t, p, []byte("edited while kd was down"))
	edit := time.Now().Add(-time.Second)
	require.NoError(t, os.Chtimes(p, edit, edit))
	watermark := time.Now().Add(10 * time.Minute).UnixNano()
	kd.updateSharedEntries(kd.session, []*synctracker.File{{RelativePath: "notes.txt", RealPathOfFile: p, Size: 4, LastEditTime: uint64(watermark)}})
	restoreShared(t, kd)

	kd.notifyRestoredFiles(kd.logger)
	require.Len(t, cli.reqs, 1)
	r := cli.reqs[0]
	require.Equal(t, watermark, r.BaseMtimeNs, "the base is still the last announce")
	stamp := int64(r.Attr.ModificationTime)
	require.Greater(t, stamp, watermark, "the edit goes out above the last announce")
	require.LessOrEqual(t, stamp, watermark+shareStampGrain, "the next disk grain, no more")
	require.Equal(t, stamp, diskMtimeNs(t, p), "the disk carries the announced stamp")
	require.Equal(t, uint64(stamp), kd.SyncTracker.LocalFiles["notes.txt"].LastEditTime, "the tracker moved to it")
	require.Equal(t, uint64(stamp), storedModTime(t, kd, p), "the store moved to it")

	// Restart: restored from the store, the file reads as unchanged.
	cli.reqs = nil
	restoreShared(t, kd)
	kd.notifyRestoredFiles(kd.logger)
	require.Len(t, cli.reqs, 1)
	require.Equal(t, uint64(stamp), cli.reqs[0].Attr.ModificationTime, "no new version without an edit")
	require.Equal(t, stamp, cli.reqs[0].BaseMtimeNs)
	require.Equal(t, stamp, diskMtimeNs(t, p))
}

// With clocks in step an offline edit is above the last announce already: it
// goes out with its own mtime, and the disk is not touched.
func TestNotifyRestoredFiles_AnOfflineEditWithClocksInStepKeepsItsMtime(t *testing.T) {
	dir := t.TempDir()
	kd, cli := newScanTestKD(t, dir)
	withSharedStore(t, kd)
	kd.KDClient = cli
	kd.ctx = context.Background()
	p := filepath.Join(dir, "notes.txt")
	writeFile(t, p, []byte("edited while kd was down"))
	edit := time.Now().Add(-time.Second)
	require.NoError(t, os.Chtimes(p, edit, edit))
	watermark := edit.Add(-time.Hour).UnixNano()
	kd.updateSharedEntries(kd.session, []*synctracker.File{{RelativePath: "notes.txt", RealPathOfFile: p, Size: 4, LastEditTime: uint64(watermark)}})
	restoreShared(t, kd)
	diskBefore := diskMtimeNs(t, p)

	kd.notifyRestoredFiles(kd.logger)
	require.Len(t, cli.reqs, 1)
	require.Equal(t, uint64(diskBefore), cli.reqs[0].Attr.ModificationTime)
	require.Equal(t, watermark, cli.reqs[0].BaseMtimeNs)
	require.Equal(t, diskBefore, diskMtimeNs(t, p), "the disk keeps the OS's mtime")
}

// An edit after a stamped announce, on the same slow clock, goes out above that
// announce too, or the friend would refuse it as older.
func TestReannounce_AnEditBehindTheLastAnnounceGoesOutAboveIt(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.bin")
	writeFile(t, p, make([]byte, 4096))
	announced := time.Now().Add(10*time.Minute).UnixNano() / shareStampGrain * shareStampGrain
	st := synctracker.NewSyncTracker()
	st.LocalFiles["a.bin"] = &synctracker.File{Name: "a.bin", RelativePath: "a.bin", RealPathOfFile: p, Size: 4096, LastEditTime: uint64(announced)}
	seen := map[string]shareStamp{"a.bin": {size: 4096, mtime: announced}}

	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.Write(make([]byte, 100))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	edit := time.Now()
	require.NoError(t, os.Chtimes(p, edit, edit))

	todo := collectReannounces(st, seen, "", statShareStamp)
	require.Len(t, todo, 1)
	r := todo[0]
	require.Equal(t, announced, r.req.BaseMtimeNs)
	stamp := int64(r.req.Attr.ModificationTime)
	require.Greater(t, stamp, announced, "the edit goes out above the last announce")
	require.Equal(t, stamp, diskMtimeNs(t, p), "the disk carries the announced stamp")
	require.Equal(t, uint64(stamp), st.LocalFiles["a.bin"].LastEditTime)
	require.Empty(t, collectReannounces(st, seen, "", statShareStamp), "the settled mtime is not another edit")
}
