// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: Changes of the Teleport folder that meet a link that is down: they
// ABOUTME: wait for it, or for the next session with the same friend.

package common

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// failingClient records what gets through and answers the rest with batch or
// single, the error for a batch and the one for a change sent alone.
type failingClient struct {
	*recordingNotifyClient
	batch, single atomic.Int64 // a codes.Code; 0 lets it through
	asked         atomic.Int64 // batches sent, let through or not
}

func (c *failingClient) BatchNotify(ctx context.Context, r *bindings.BatchNotifyRequest, o ...grpc.CallOption) (*bindings.BatchNotifyResponse, error) {
	c.asked.Add(1)
	if code := c.batch.Load(); code != 0 {
		return nil, status.Error(codes.Code(code), "test") // #nosec G115 -- a small enum
	}
	return c.recordingNotifyClient.BatchNotify(ctx, r, o...)
}

// Notify lets single changes through until one asks for "/stop.txt" with single set.
func (c *failingClient) Notify(ctx context.Context, r *bindings.NotifyRequest, o ...grpc.CallOption) (*bindings.NotifyResponse, error) {
	if code := c.single.Load(); code != 0 && r.Path == "/stop.txt" {
		return nil, status.Error(codes.Code(code), "test") // #nosec G115 -- a small enum
	}
	return c.recordingNotifyClient.Notify(ctx, r, o...)
}

func (c *failingClient) paths() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.sent))
	for _, r := range c.sent {
		out = append(out, r.Path)
	}
	return out
}

// failingWorker is the notify worker over a failingClient, in a session with a
// friend that this device keeps offers for.
func failingWorker(t *testing.T, batch codes.Code) (*KeibiDrop, *failingClient, [16]byte) {
	t.Helper()
	kd := newTestKD(t)
	c := &failingClient{recordingNotifyClient: &recordingNotifyClient{blockingNotifyClient: &blockingNotifyClient{}}}
	c.batch.Store(int64(batch))
	kd.session.GRPCClient = c
	kd.session.SetExpectedPeerFingerprint(codeBob)
	kd.IsFUSE = true
	kd.registryKey = []byte("master")
	kd.dlRegistry = newDownloadRegistry("", nil)
	kd.teleportStore = newTeleportOffersStore(t.TempDir(), kd.registryKey)
	require.NoError(t, kd.setupFilesystem(kd.logger, nil))
	return kd, c, kd.dlRegistry.peerTag(codeBob, kd.registryKey)
}

// While a reconnect is at work nothing is sent over and over, nothing counts as
// sent, and what the person changes twice goes out once. Then everything arrives
// in the order it happened.
func TestNotifyWorker_ChangesWaitForTheLink(t *testing.T) {
	testkit.Swap(t, notifyRetryWait, time.Hour) // only the reconnect ends the wait
	kd, c, _ := failingWorker(t, codes.Unavailable)
	change := kd.FS.OnLocalChange

	change(types.FileEvent{Path: "/new.txt", Action: types.AddFile, Attr: &bindings.Attr{Size: 1}})
	change(types.FileEvent{OldPath: "/a.txt", Path: "/b.txt", Action: types.RenameFile})
	change(types.FileEvent{Path: "/gone.txt", Action: types.RemoveFile})
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return c.asked.Load() > 0 }, "a send on the dead link")
	change(types.FileEvent{Path: "/made", Action: types.AddDir})
	change(types.FileEvent{Path: "/new.txt", Action: types.AddFile, Attr: &bindings.Attr{Size: 2}})
	time.Sleep(500 * time.Millisecond) // five more ticks of the worker
	require.LessOrEqual(t, c.asked.Load(), int64(2), "the link is down: no send at every tick")
	require.Empty(t, c.paths(), "and none one by one")
	require.Empty(t, kd.teleportSent.resend(), "nothing was heard yet")

	c.batch.Store(0)
	kd.laneGen.Add(1) // the reconnect landed
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return len(c.paths()) >= 4 }, "the changes after the reconnect")
	require.ElementsMatch(t, []string{"/new.txt", "/b.txt", "/gone.txt", "/made"}, c.paths())
	c.mu.Lock()
	var immediate []string
	for _, r := range c.sent {
		if r.Path == "/new.txt" {
			require.EqualValues(t, 2, r.GetAttr().GetSize(), "the newer change")
		} else {
			immediate = append(immediate, r.Path)
		}
	}
	c.mu.Unlock()
	require.Equal(t, []string{"/b.txt", "/gone.txt", "/made"}, immediate, "in the order they happened")
	waitForNotifiesDrained(t, kd, 2*time.Second)
}

// A link can come back without a reconnect.
func TestNotifyWorker_ChangesGoAgainOnTheSameLanes(t *testing.T) {
	testkit.Swap(t, notifyRetryWait, time.Millisecond)
	kd, c, _ := failingWorker(t, codes.Unavailable)
	kd.FS.OnLocalChange(types.FileEvent{Path: "/new.txt", Action: types.AddFile})
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return c.asked.Load() > 1 }, "a second send")
	c.batch.Store(0)
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return len(c.paths()) == 1 }, "the change")
}

// A batch that took too long goes one by one. When the link dies in between, the
// part that got through is heard and the rest waits.
func TestNotifyWorker_ABatchThatTookTooLongGoesOneByOne(t *testing.T) {
	testkit.Swap(t, notifyRetryWait, time.Hour)
	kd, c, _ := failingWorker(t, codes.DeadlineExceeded)
	c.single.Store(int64(codes.Unavailable))
	for _, p := range []string{"/one.txt", "/stop.txt", "/three.txt"} {
		kd.FS.OnLocalChange(types.FileEvent{Path: p, Action: types.RemoveFile})
	}
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return len(c.paths()) == 1 }, "the first change")
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, []string{"/one.txt"}, c.paths())
	c.batch.Store(0)
	c.single.Store(0)
	kd.laneGen.Add(1)
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return len(c.paths()) == 3 }, "the rest")
	require.Equal(t, []string{"/one.txt", "/stop.txt", "/three.txt"}, c.paths(), "each one once")
	waitForNotifiesDrained(t, kd, 2*time.Second)
}

// The session ends with changes in every stage: in the quiet time, waiting for
// the link, and made after the end. The next session with this friend offers all.
func TestNotifyWorker_TheEndOfTheSessionKeepsWhatDidNotGoOut(t *testing.T) {
	testkit.Swap(t, notifyRetryWait, time.Hour)
	kd, c, friend := failingWorker(t, codes.Unavailable)
	change := kd.FS.OnLocalChange
	kd.teleportOffers.use(kd.teleportStore)
	kd.teleportOffers.note(friend, []*bindings.NotifyRequest{{Type: bindings.NotifyType_ADD_FILE, Path: "/heard.txt",
		Attr: &bindings.Attr{Size: 3, ModificationTime: 7}}})

	change(types.FileEvent{Path: "/waits.txt", Action: types.AddFile})
	change(types.FileEvent{Path: "/heard.txt", Action: types.RemoveFile})
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return c.asked.Load() > 0 }, "a send on the dead link")
	change(types.FileEvent{Path: "/fresh.txt", Action: types.AddFile})
	change(types.FileEvent{Path: "/.DS_Store", Action: types.AddFile})
	kd.Cancel()

	kinds := func() map[string]uint8 {
		out := map[string]uint8{}
		for p, o := range kd.teleportOffers.forFriend(friend) {
			out[p] = uint8(o.Kind)
		}
		return out
	}
	want := map[string]uint8{"/waits.txt": uint8(offerNew), "/fresh.txt": uint8(offerNew), "/heard.txt": uint8(offerGone)}
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return len(kinds()) == len(want) }, "every change in the store")
	require.Equal(t, want, kinds())

	change(types.FileEvent{Path: "/after.txt", Action: types.AddFile}) // the session is still there, its worker is not
	require.Equal(t, uint8(offerNew), kinds()["/after.txt"])
	require.Empty(t, c.paths())
	waitForNotifiesDrained(t, kd, 2*time.Second)
}

// The app quits right after a save. The store writes itself a while after a
// change, so the note of the last seconds never reached the disk.
func TestShutdown_WritesTheLastOffers(t *testing.T) {
	kd, _, friend := failingWorker(t, codes.Unavailable)
	go kd.Run()
	kd.FS.OnLocalChange(types.FileEvent{Path: "/last.txt", Action: types.AddFile})
	require.True(t, kd.ShutdownAndWait(10*time.Second))
	require.Contains(t, kd.teleportStore.Load()[friend], "/last.txt")
}

// Who may fetch a file of this side by its name.
func TestOfferedOnlyElsewhere(t *testing.T) {
	kd, _, bob := failingWorker(t, 0)
	carol := kd.dlRegistry.peerTag(codeAlice, kd.registryKey)
	kd.teleportOffers.use(kd.teleportStore)
	offer := func(tag [16]byte, path string) {
		kd.teleportOffers.note(tag, []*bindings.NotifyRequest{{Type: bindings.NotifyType_ADD_FILE, Path: path}})
	}
	offer(carol, "/for-carol.txt")
	offer(carol, "/for-both.txt")
	offer(bob, "/for-both.txt")
	offer(bob, "/for-bob.txt")

	require.True(t, kd.offeredOnlyElsewhere("/for-carol.txt"))
	for _, path := range []string{"/for-both.txt", "/for-bob.txt", "/never-offered.txt"} {
		require.False(t, kd.offeredOnlyElsewhere(path), path)
	}

	// From the moment Alice saves it in a session with Bob it is his too: he can
	// ask before the send returns.
	kd.teleportSent.name("/for-carol.txt")
	require.False(t, kd.offeredOnlyElsewhere("/for-carol.txt"))
	kd.teleportSent.forgetNames()
	require.True(t, kd.offeredOnlyElsewhere("/for-carol.txt"), "in the next session it is Carol's again")

	kd.Incognito = true
	require.False(t, kd.offeredOnlyElsewhere("/for-carol.txt"), "an incognito session keeps no offers")
}

// A conflict copy from a session with Carol is not told to Bob: it holds a version
// of a file that only she and this side have.
func TestAnnounceConflictSiblings_OnlyToTheFriendTheyConcern(t *testing.T) {
	kd, c, bob := failingWorker(t, 0)
	kd.KDClient = c
	root := filesystem.NewBareRoot(t.TempDir())
	kd.FS.SetRoot(root)
	kd.teleportOffers.use(kd.teleportStore)
	carol := kd.dlRegistry.peerTag(codeAlice, kd.registryKey)
	for path, tag := range map[string][16]byte{"/with-carol.conflict-1.txt": carol, "/with-bob.conflict-1.txt": bob} {
		real := filepath.Join(root.LocalDownloadFolder, path)
		require.NoError(t, os.WriteFile(real, []byte("a version kept"), 0o600))
		root.AllFileMap[path] = &filesystem.File{RelativePath: path, RealPathOfFile: real, LocalNewer: true, IsLocalPresent: true}
		kd.teleportOffers.note(tag, []*bindings.NotifyRequest{{Type: bindings.NotifyType_ADD_FILE, Path: path}})
	}
	kd.announceLocalConflictSiblings(kd.logger)
	require.Equal(t, []string{"/with-bob.conflict-1.txt"}, c.paths())
}

// A saved file counts as told when the change is queued, not when it is sent.
func TestOnLocalChange_NamesTheFileAtOnce(t *testing.T) {
	kd, c, _ := failingWorker(t, codes.Unavailable)
	for action, path := range map[types.FileAction]string{types.AddFile: "/add", types.EditFile: "/edit", types.RenameFile: "/rename"} {
		kd.FS.OnLocalChange(types.FileEvent{Path: path, OldPath: "/old", Action: action})
		require.True(t, kd.teleportSent.hasNamed(path), path)
	}
	kd.FS.OnLocalChange(types.FileEvent{Path: "/removed", Action: types.RemoveFile})
	require.False(t, kd.teleportSent.hasNamed("/removed"))
	require.Empty(t, c.paths())
}
