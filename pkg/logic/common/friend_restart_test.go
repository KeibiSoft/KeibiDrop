// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// Only the same friend coming back with a different per-start id is a restart.
// A fresh connect records the id and never counts as one; a friend that sends
// no id is never read as restarted.
func TestFriendBoot_ARestartIsANewIDFromTheSameFriend(t *testing.T) {
	var f friendBootState
	require.False(t, f.note("fp1", "aaaa", true), "a fresh connect only records")
	require.False(t, f.note("fp1", "aaaa", false), "a blip: the same id")
	require.True(t, f.note("fp1", "bbbb", false), "the same friend with a new id restarted")
	require.False(t, f.note("fp1", "bbbb", false), "and it counts once")
	require.False(t, f.note("fp1", "", false), "a friend that sends no id is never read as restarted")
	require.True(t, f.note("fp1", "cccc", false), "the last id it did send still counts")
	require.False(t, f.note("fp2", "dddd", false), "another friend is not a restart")
	require.False(t, f.note("fp2", "eeee", true), "a fresh connect never re-sends by this rule")
}

// The record of the Teleport folder's announces follows what the friend last
// heard: an edit replaces, a remove drops, a rename moves, and a resend puts
// folders first, each file with the base it last went out with.
func TestTeleportAnnounces_KeepWhatTheFriendLastHeard(t *testing.T) {
	var ta teleportAnnounces
	attr := func(size int64, mt uint64) *bindings.Attr {
		return &bindings.Attr{Size: size, ModificationTime: mt, Mode: 0o100644}
	}
	ta.note([]*bindings.NotifyRequest{
		{Type: bindings.NotifyType_ADD_DIR, Path: "/docs", Attr: &bindings.Attr{Mode: 0o40755}},
		{Type: bindings.NotifyType_ADD_FILE, Path: "/docs/a.txt", BaseMtimeNs: -1, Attr: attr(1, 10)},
		{Type: bindings.NotifyType_ADD_FILE, Path: "/b.txt", BaseMtimeNs: -1, Attr: attr(2, 20)},
		{Type: bindings.NotifyType_ADD_FILE, Path: "/gone.txt", BaseMtimeNs: -1, Attr: attr(3, 30)},
		{Type: bindings.NotifyType_ADD_DIR, Path: "/tmp", Attr: &bindings.Attr{Mode: 0o40755}},
		{Type: bindings.NotifyType_ADD_FILE, Path: "/tmp/x.bin", BaseMtimeNs: -1, Attr: attr(4, 40)},
	})
	ta.note([]*bindings.NotifyRequest{
		{Type: bindings.NotifyType_EDIT_FILE, Path: "/b.txt", BaseMtimeNs: 20, Attr: attr(5, 50)},
		{Type: bindings.NotifyType_REMOVE_FILE, Path: "/gone.txt"},
		{Type: bindings.NotifyType_REMOVE_DIR, Path: "/tmp"},
		{Type: bindings.NotifyType_RENAME_DIR, OldPath: "/docs", Path: "/papers"},
		{Type: bindings.NotifyType_RENAME_FILE, OldPath: "/b.txt", Path: "/c.txt"},
	})

	var lines []string
	for _, r := range ta.resend() {
		lines = append(lines, fmt.Sprintf("%s %s base=%d size=%d", r.Type, r.Path, r.BaseMtimeNs, r.GetAttr().GetSize()))
	}
	require.Equal(t, []string{
		"ADD_DIR /papers base=0 size=0",
		"ADD_FILE /c.txt base=20 size=5",
		"ADD_FILE /papers/a.txt base=-1 size=1",
	}, lines)

	ta.reset()
	require.Empty(t, ta.resend(), "a new session starts with nothing heard")
}

// A friend that restarted during the session hears again what it had heard:
// the shared files and the Teleport folder's announces. A blip (the same id)
// sends nothing, so a flaky link is never flooded.
func TestCheckFriendRestart_ResendsWhatTheFriendHadHeard(t *testing.T) {
	dir := t.TempDir()
	kd, cli := newScanTestKD(t, dir)
	kd.ctx = context.Background()
	kd.KDClient = cli
	shared := filepath.Join(dir, "shared.txt")
	writeFile(t, shared, []byte("mine"))
	kd.SyncTracker.LocalFiles["shared.txt"] = &synctracker.File{
		Name: "shared.txt", RelativePath: "shared.txt", RealPathOfFile: shared, Size: 4, LastEditTime: 1,
	}

	kd.session.SetPeerBoot(session.NewBootID())
	require.False(t, kd.checkFriendRestart(kd.logger, true), "the first connect records the friend's id")
	kd.noteSentLocalChanges([]*bindings.NotifyRequest{
		{Type: bindings.NotifyType_ADD_FILE, Path: "/teleported.txt", BaseMtimeNs: -1, Attr: &bindings.Attr{Size: 3}},
	})

	require.False(t, kd.checkFriendRestart(kd.logger, false), "a blip: the same id")
	require.Empty(t, cli.paths(), "a blip sends nothing again")

	kd.session.SetPeerBoot(session.NewBootID())
	require.True(t, kd.checkFriendRestart(kd.logger, false), "the friend came back with a new id")
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool {
		p := cli.paths()
		return slices.Contains(p, "/teleported.txt") && slices.Contains(p, "shared.txt")
	}, "the restarted friend hears the Teleport file and the shared file again")
}

// Through the real notify worker: what the Teleport folder sent is recorded,
// and a friend that comes back with a new id hears the file again, once.
func TestNotifyWorker_ARestartedFriendHearsTheTeleportFolderAgain(t *testing.T) {
	kd, rec := newWorkerKD(t)
	if kd.session.PeerFingerprint() == "" {
		kd.session.SetExpectedPeerFingerprint("friend")
	}
	kd.session.SetPeerBoot(session.NewBootID())
	require.False(t, kd.checkFriendRestart(kd.logger, true), "the session starts")

	kd.FS.OnLocalChange(types.FileEvent{Path: "/made-here.txt", Action: types.AddFile, Fresh: true})
	testkit.Eventually(t, 3*time.Second, 10*time.Millisecond, func() bool { return len(rec.typesFor("/made-here.txt")) == 1 },
		"the Teleport file goes out once")

	kd.session.SetPeerBoot(session.NewBootID())
	require.True(t, kd.checkFriendRestart(kd.logger, false), "the friend restarted")
	testkit.Eventually(t, 3*time.Second, 10*time.Millisecond, func() bool { return len(rec.typesFor("/made-here.txt")) == 2 },
		"the restarted friend hears the Teleport file again")
	require.Equal(t, []bindings.NotifyType{bindings.NotifyType_ADD_FILE, bindings.NotifyType_ADD_FILE}, rec.typesFor("/made-here.txt"))
}
