// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

// ABOUTME: A file deleted and created again here (git checkout, save by replace)
// ABOUTME: announces the version it replaces, so the friend takes it as the next turn.

package filesystem

import (
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// addOf returns the last AddFile announce of path, or false.
func addOf(events []types.FileEvent, path string) (types.FileEvent, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Path == path && events[i].Action == types.AddFile {
			return events[i], true
		}
	}
	return types.FileEvent{}, false
}

// createWriteClose does what git checkout does for each file it replaces,
// after the unlink: create, write, close.
func createWriteClose(t *testing.T, d *Dir, path, content string) {
	t.Helper()
	fi := &winfuse.FileInfo_t{}
	require.Equal(t, 0, d.CreateEx(path, 0o644, fi))
	require.Equal(t, len(content), d.Write(path, []byte(content), 0, fi.Fh))
	require.Equal(t, 0, d.Release(path, fi.Fh))
}

// friendsHeldFile registers the friend's version of path at friendNs, its
// bytes held here: git reads a file (status, diff) before a checkout replaces it.
func friendsHeldFile(t *testing.T, d *Dir, path string, friendNs int64) {
	t.Helper()
	st := &winfuse.Stat_t{Mode: winfuse.S_IFREG | 0o644, Size: 5, Nlink: 1,
		Mtim: winfuse.NewTimespec(time.Unix(0, friendNs))}
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), path, path[1:], st, 0))
	d.RemoteFilesLock.RLock()
	f := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	require.NotNil(t, f)
	holdFriendVersion(f, friendNs)
}

// replaced deletes path and creates it again, as git checkout does for each
// file it replaces, and returns the create's announce.
func replaced(t *testing.T, d *Dir, events func() []types.FileEvent, path string) types.FileEvent {
	t.Helper()
	require.Equal(t, 0, d.Unlink(path))
	createWriteClose(t, d, path, "b2 content")
	var add types.FileEvent
	testkit.Eventually(t, 5*time.Second, 2*time.Millisecond, func() bool {
		var ok bool
		add, ok = addOf(events(), path)
		return ok
	}, "the create's announce")
	return add
}

// git checkout deletes each file it replaces and creates it again. The create
// announced base -1, the "no earlier version" of a brand-new name, so the
// friend that last wrote the file took it for a concurrent create and kept a
// conflict copy: 50 per checkout of 50 files (2026-12-13).
func TestCreate_AfterADeleteHereNamesTheDeletedVersion(t *testing.T) {
	d, events := newConflictTestDir(t)
	friend := time.Now().Add(-time.Minute).UnixNano()
	friendsHeldFile(t, d, "/f1.txt", friend)

	add := replaced(t, d, events, "/f1.txt")
	require.Equal(t, friend, add.BaseMtimeNs,
		"the create names the version it replaces: the friend's, which this side deleted")
}

// With the friend's clock ahead, a create stamped by this side's clock went
// below the version the friend holds, and the friend refused it as older,
// silently: the checkout's bytes never reached it. The create goes above
// every version this side saw of the name, as an edit does.
func TestCreate_AfterADeleteHereStampsAboveTheFriendsVersion(t *testing.T) {
	d, events := newConflictTestDir(t)
	friend := time.Now().Add(time.Hour).UnixNano()
	friendsHeldFile(t, d, "/f1.txt", friend)

	add := replaced(t, d, events, "/f1.txt")
	require.Greater(t, int64(add.Attr.ModificationTime), friend, // #nosec G115 -- Unix nanoseconds fit
		"the create's stamp must go above the friend's version, or the friend refuses it")
}

// A version the friend announced and this side never fetched was not seen by
// the replace: the create keeps the fresh-create base, and the friend keeps
// its edit as a conflict copy, as for a swap-save (ConcurrentSwapSaveCrossing).
// Its stamp still goes above that version, or the friend refuses it as older
// (the friend's clock is an hour ahead here).
func TestCreate_AfterADeleteOfAnUnfetchedVersionStaysConcurrent(t *testing.T) {
	d, events := newConflictTestDir(t)
	friend := time.Now().Add(time.Hour).UnixNano()
	st := &winfuse.Stat_t{Mode: winfuse.S_IFREG | 0o644, Size: 5, Nlink: 1,
		Mtim: winfuse.NewTimespec(time.Unix(0, friend))}
	require.NoError(t, d.AddRemoteFileWithBase(nopLogger(), "/f1.txt", "f1.txt", st, 0))

	add := replaced(t, d, events, "/f1.txt")
	require.Equal(t, int64(-1), add.BaseMtimeNs, "no bytes of the friend's version were held here")
	require.Greater(t, int64(add.Attr.ModificationTime), friend, // #nosec G115 -- Unix nanoseconds fit
		"the create's stamp must go above the friend's version it saw")
}

// A name this side never deleted keeps the fresh-create base: two creates of
// one new name on both sides stay a provable conflict.
func TestCreate_ABrandNewNameKeepsTheFreshCreateBase(t *testing.T) {
	d, events := newConflictTestDir(t)
	createWriteClose(t, d, "/new.txt", "first")

	var add types.FileEvent
	testkit.Eventually(t, 5*time.Second, 2*time.Millisecond, func() bool {
		var ok bool
		add, ok = addOf(events(), "/new.txt")
		return ok
	}, "the create's announce")
	require.Equal(t, int64(-1), add.BaseMtimeNs, "a brand-new name has no earlier version")
}
