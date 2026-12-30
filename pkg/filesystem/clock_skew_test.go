// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// holdFriendVersion makes f a friend's version accepted and held here, stamped
// at friendNs by the friend's clock.
func holdFriendVersion(f *File, friendNs int64) {
	f.metaMu.Lock()
	defer f.metaMu.Unlock()
	f.RemoteMtimeNs, f.HeldMtimeNs, f.LastAnnouncedMtimeNs, f.EditBaseMtimeNs = friendNs, friendNs, 0, 0
	f.LocalNewer, f.NotRemoteSynced, f.HadEdits = false, false, false
	f.stat.Mtim = winfuse.NewTimespec(time.Unix(0, friendNs))
}

// eventsAfter returns the events for path recorded after the first n.
func eventsAfter(all []types.FileEvent, n int, path string) []types.FileEvent {
	var out []types.FileEvent
	for _, ev := range all[n:] {
		if ev.Path == path {
			out = append(out, ev)
		}
	}
	return out
}

// The friend's clock runs a minute ahead, and this side edits the friend's
// version two seconds later by its own clock. The edit must go out above its
// base, or the friend refuses it.
func TestEdit_BehindClockStampsAboveTheVersionItEdits(t *testing.T) {
	d, snapshot := newConflictTestDir(t)
	f := seedLocalFile(t, d, "/doc.txt", "the friend's version")
	friend := time.Now().Add(time.Minute).UnixNano()
	holdFriendVersion(f, friend)
	n := len(snapshot())

	fi := &winfuse.FileInfo_t{Flags: os.O_WRONLY}
	require.Equal(t, 0, d.OpenEx("/doc.txt", fi))
	require.Equal(t, 2, d.Write("/doc.txt", []byte("v2"), 0, fi.Fh))
	require.Greater(t, localIdentity(f), friend, "the in-memory identity is above the friend's version")
	require.Equal(t, 0, d.Release("/doc.txt", fi.Fh))

	evs := eventsAfter(snapshot(), n, "/doc.txt")
	require.NotEmpty(t, evs)
	last := evs[len(evs)-1]
	require.Equal(t, types.AddFile, last.Action)
	require.Greater(t, int64(last.Attr.ModificationTime), friend, "the edit is announced above the friend's version")
	require.Equal(t, friend, last.BaseMtimeNs, "the base names the version the edit was made from")
}

// The same through a truncate and a write (an in-place save): each announce
// goes above the one before, so the friend never sees one stamp twice.
func TestEdit_BehindClockTruncateThenWriteStampsInOrder(t *testing.T) {
	d, snapshot := newConflictTestDir(t)
	f := seedLocalFile(t, d, "/doc.txt", "the friend's version")
	friend := time.Now().Add(time.Minute).UnixNano()
	holdFriendVersion(f, friend)
	n := len(snapshot())

	fi := &winfuse.FileInfo_t{Flags: os.O_WRONLY}
	require.Equal(t, 0, d.OpenEx("/doc.txt", fi))
	require.Equal(t, 0, d.Truncate("/doc.txt", 0, fi.Fh))
	require.Equal(t, 3, d.Write("/doc.txt", []byte("new"), 0, fi.Fh))
	require.Equal(t, 0, d.Release("/doc.txt", fi.Fh))

	evs := eventsAfter(snapshot(), n, "/doc.txt")
	require.Len(t, evs, 2, "the truncate's EDIT, then the close's ADD")
	require.Equal(t, types.EditFile, evs[0].Action)
	require.Equal(t, types.AddFile, evs[1].Action)
	trunc, save := int64(evs[0].Attr.ModificationTime), int64(evs[1].Attr.ModificationTime)
	require.Greater(t, trunc, friend, "the truncate is announced above the friend's version")
	require.Greater(t, save, trunc, "the save is announced above the truncate")
}

// The friend's side of the same story: an edit stamped just above its own
// version, with that version as its base, is accepted with no conflict copy.
func TestEdit_StampJustAboveTheBaseIsAccepted(t *testing.T) {
	d, _ := newConflictTestDir(t)
	f := seedLocalFile(t, d, "/doc.txt", "v1")
	identity := localIdentity(f)

	require.NoError(t, d.EditRemoteFileWithBase(nopLogger(), "/doc.txt", "doc.txt", remoteStat(2, time.Unix(0, identity+1)), identity))
	require.Empty(t, conflictSiblings(t, d.LocalDownloadFolder))
	f.metaMu.Lock()
	accepted := f.RemoteMtimeNs
	f.metaMu.Unlock()
	require.Equal(t, identity+1, accepted)
}

// With clocks in step the clock is already above every version, and the
// stamp is the clock's.
func TestStampAbove(t *testing.T) {
	require.Equal(t, int64(100), stampAbove(100, 50))
	require.Equal(t, int64(51), stampAbove(50, 50))
	require.Equal(t, int64(51), stampAbove(10, 50))
	require.Equal(t, int64(7), stampAbove(7, 0))
}

// newConflictTestDirAt is newConflictTestDir over an existing save folder: a
// daemon that starts again on the same disk.
func newConflictTestDirAt(t *testing.T, dir string) (*Dir, func() []types.FileEvent) {
	t.Helper()
	d := newTestDir(dir)
	var events []types.FileEvent
	d.SetOnLocalChange(func(ev types.FileEvent) { events = append(events, ev) })
	d.SetStreamProvider(func() types.FileStreamProvider { return nil })
	return d, func() []types.FileEvent { return append([]types.FileEvent(nil), events...) }
}

// A complete file keeps no sidecar, so after a restart its floor is its disk
// time. The stamp a behind clock announced must be on the disk, or the first
// edit after the restart is stamped below the version the friend holds.
func TestEdit_BehindClockStampSurvivesARestart(t *testing.T) {
	d, snapshot := newConflictTestDir(t)
	f := seedLocalFile(t, d, "/doc.txt", "the friend's version")
	friend := time.Now().Add(time.Minute).UnixNano()
	holdFriendVersion(f, friend)
	n := len(snapshot())
	fi := &winfuse.FileInfo_t{Flags: os.O_WRONLY}
	require.Equal(t, 0, d.OpenEx("/doc.txt", fi))
	require.Equal(t, 2, d.Write("/doc.txt", []byte("v2"), 0, fi.Fh))
	disk := filepath.Join(d.LocalDownloadFolder, "doc.txt")
	before := diskAtime(t, disk)
	require.Equal(t, 0, d.Release("/doc.txt", fi.Fh))
	require.Equal(t, before, diskAtime(t, disk), "keeping the stamp on disk leaves the access time as it is")
	evs := eventsAfter(snapshot(), n, "/doc.txt")
	require.NotEmpty(t, evs)
	announced := int64(evs[len(evs)-1].Attr.ModificationTime)
	require.Greater(t, announced, friend)

	st, err := os.Stat(disk)
	require.NoError(t, err)
	require.Equal(t, announced, st.ModTime().UnixNano(), "the disk keeps the announced stamp")

	// The restart: a new tree over the same folder adopts the file from disk.
	d2, snapshot2 := newConflictTestDirAt(t, d.LocalDownloadFolder)
	var stat winfuse.Stat_t
	require.Equal(t, 0, d2.Getattr("/doc.txt", &stat, ^uint64(0)))
	fi2 := &winfuse.FileInfo_t{Flags: os.O_WRONLY}
	require.Equal(t, 0, d2.OpenEx("/doc.txt", fi2))
	require.Equal(t, 2, d2.Write("/doc.txt", []byte("v3"), 0, fi2.Fh))
	require.Equal(t, 0, d2.Release("/doc.txt", fi2.Fh))
	evs2 := eventsAfter(snapshot2(), 0, "/doc.txt")
	require.NotEmpty(t, evs2)
	require.Greater(t, int64(evs2[len(evs2)-1].Attr.ModificationTime), announced,
		"the first edit after the restart is stamped above the version the friend holds")
}

func TestKeepAheadStamp(t *testing.T) {
	past := time.Now().Add(-time.Second).UnixNano()
	got, ahead := keepAheadStamp(past)
	require.False(t, ahead)
	require.Equal(t, past, got, "a stamp the clock reached is left alone")

	future := time.Now().Add(time.Minute).UnixNano() + 1
	got, ahead = keepAheadStamp(future)
	require.True(t, ahead)
	require.GreaterOrEqual(t, got, future)
	require.Less(t, got-future, int64(aheadGrain))
	require.Zero(t, got%aheadGrain, "rounded so NTFS keeps it exactly")
}
