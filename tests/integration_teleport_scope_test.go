// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Whose files Teleport shows. The same friend's stay when the friend
// ABOUTME: leaves; a session with another friend shows, serves and mixes none.

package tests

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/stretchr/testify/require"
)

// scopeWorld is one device with a Teleport mount and the friends it meets.
type scopeWorld struct {
	*pairingWorld
	alice *pairingPeer
	mount string // where the friend's files show
}

func newScopeWorld(t *testing.T) *scopeWorld {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the folder mount in short mode")
	}
	skipIfNoFUSE(t)
	t.Setenv("KEIBIDROP_PREFETCH_ON_OPEN", "0")
	w := &scopeWorld{pairingWorld: newPairingWorld(t, 150*time.Second)}
	w.alice = w.deviceWith("Alice", true)
	w.mount = filesystem.SharePath(w.alice.kd.ToMount)
	return w
}

// meet connects Alice with p, Alice as the creator or as the joiner.
func (w *scopeWorld) meet(p *pairingPeer, aliceCreates bool) {
	t := w.t
	t.Helper()
	require.NoError(t, w.alice.kd.AddPeerFingerprint(p.fp()))
	require.NoError(t, p.kd.AddPeerFingerprint(w.alice.fp()))
	creator, joiner := w.alice, p
	if !aliceCreates {
		creator, joiner = p, w.alice
	}
	w.relay.Clear()
	created := testkit.Go(func() error { return reconnectJoin(creator.kd.CreateRoom) })
	WaitForCondition(t, 10*time.Second, 20*time.Millisecond, func() bool { return w.relay.EntryCount() > 0 }, "waiting for the room")
	joined := testkit.Go(func() error { return reconnectJoin(joiner.kd.JoinRoom) })
	testkit.Run(t, func() error {
		return fp.Steps(
			func() error { return testkit.Within(30*time.Second, "the creator", created) },
			func() error { return testkit.Within(30*time.Second, "the joiner", joined) },
		)
	})
	waitRunning(t, 20*time.Second, w.alice, p)
	waitForFUSEMount(t, w.mount, 15*time.Second)
}

// leaves is a friend that quits, and what the desktop app then runs
// (rust/src/main.rs: KD_PrepareDisconnect, KD_UnmountFilesystem, KD_Disconnect).
func (w *scopeWorld) leaves(p *pairingPeer) {
	t := w.t
	t.Helper()
	p.kd.StopConnectionResilience()
	p.kd.NotifyDisconnect()
	p.kd.Stop()
	w.alice.kd.StopConnectionResilience()
	_ = w.alice.kd.UnmountFilesystem()
	w.alice.kd.NotifyDisconnect()
	w.alice.kd.Stop()
	WaitForCondition(t, 10*time.Second, 50*time.Millisecond, func() bool {
		return !w.alice.kd.IsRunning() && !p.kd.IsRunning()
	}, "waiting for both sessions to end")
}

// shares writes a file with the given bytes and time and lets p share it.
func (w *scopeWorld) shares(p *pairingPeer, name string, content []byte, mtime time.Time) {
	w.t.Helper()
	src := filepath.Join(w.t.TempDir(), name)
	require.NoError(w.t, os.WriteFile(src, content, 0o644))
	require.NoError(w.t, os.Chtimes(src, mtime, mtime))
	require.NoError(w.t, p.kd.AddFile(src))
}

func (w *scopeWorld) listed() []string {
	w.t.Helper()
	entries, err := os.ReadDir(w.mount)
	require.NoError(w.t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// asks requests a file from Alice by its name, as a friend's program can
// without having heard of it, and returns what came.
func (w *scopeWorld) asks(p *pairingPeer, path string) ([]byte, error) {
	w.t.Helper()
	stream, err := p.kd.KDClient.StreamFile(w.ctx, &bindings.StreamFileRequest{Path: path})
	if err != nil {
		return nil, err
	}
	var got []byte
	for {
		m, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return got, err
		}
		got = append(got, m.Data...)
	}
}

// hears waits until Alice has told p about a file.
func (w *scopeWorld) hears(p *pairingPeer, name string) {
	w.t.Helper()
	WaitForCondition(w.t, 20*time.Second, 50*time.Millisecond, func() bool {
		p.kd.SyncTracker.RemoteFilesMu.RLock()
		defer p.kd.SyncTracker.RemoteFilesMu.RUnlock()
		return p.kd.SyncTracker.RemoteFiles[name] != nil || p.kd.SyncTracker.RemoteFiles["/"+name] != nil
	}, "waiting for the friend to hear of "+name)
}

// A program keeps two files open while the friend restarts. What was read
// before reads on, a part never fetched is an error and not zeros, and what the
// program writes meanwhile reaches the friend. The desktop app dropped the open
// files on every disconnect: such a write landed in the save folder only, and
// nobody heard of it.
func TestScope_OpenFilesOutliveTheFriendsRestart(t *testing.T) {
	w := newScopeWorld(t)
	bob := w.device("Bob")
	w.meet(bob, true)

	big, notes := testkit.RandBytes(t, 24<<20), []byte("the friend's first version of the notes\n")
	hourAgo := time.Now().Add(-time.Hour)
	w.shares(bob, "big.bin", big, hourAgo)
	w.shares(bob, "notes.txt", notes, hourAgo)
	WaitForFileOnMount(t, filepath.Join(w.mount, "big.bin"), 15*time.Second)
	WaitForFileOnMount(t, filepath.Join(w.mount, "notes.txt"), 15*time.Second)

	reader, err := os.Open(filepath.Join(w.mount, "big.bin"))
	require.NoError(t, err)
	defer reader.Close()
	buf := make([]byte, 64<<10)
	_, err = reader.ReadAt(buf, 0)
	require.NoError(t, err)
	require.True(t, bytes.Equal(buf, big[:len(buf)]))
	writer, err := os.OpenFile(filepath.Join(w.mount, "notes.txt"), os.O_RDWR, 0)
	require.NoError(t, err)
	got, err := io.ReadAll(writer)
	require.NoError(t, err)
	require.Equal(t, notes, got)

	w.leaves(bob)

	clear(buf)
	_, err = reader.ReadAt(buf, 0)
	require.NoError(t, err, "this part is on the disk")
	require.True(t, bytes.Equal(buf, big[:len(buf)]))
	_, err = reader.ReadAt(buf, 16<<20)
	require.Error(t, err, "this part was never fetched")
	edited := []byte("EDITED WHILE THE FRIEND WAS AWAY, by a program that kept the file open\n")
	_, err = writer.WriteAt(edited, 0)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	w.meet(bob, true)
	dst := filepath.Join(t.TempDir(), "notes.txt")
	WaitForCondition(t, 25*time.Second, 200*time.Millisecond, func() bool {
		_ = os.Remove(dst)
		if bob.kd.PullFile("notes.txt", dst) != nil && bob.kd.PullFile("/notes.txt", dst) != nil {
			return false
		}
		b, err := os.ReadFile(dst)
		return err == nil && bytes.Equal(b, edited)
	}, "waiting for the edit to reach the friend")
	WaitForCondition(t, 20*time.Second, 200*time.Millisecond, func() bool {
		clear(buf)
		_, err := reader.ReadAt(buf, 16<<20)
		return err == nil && bytes.Equal(buf, big[16<<20:16<<20+len(buf)])
	}, "waiting for the open file to read on")
}

// Bob leaves and Carol comes. Her session shows none of his files, a file of
// hers under a name he used has her bytes, and she gets nothing of his by asking
// for its name. Then he is back, and so are his files.
func TestScope_AnotherFriendSeesNothingOfTheLast(t *testing.T) {
	for _, tc := range []struct {
		name         string
		aliceCreates bool
	}{{"Alice opens the room", true}, {"Alice joins the room", false}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newScopeWorld(t)
			bob, carol := w.device("Bob"), w.device("Carol")
			w.meet(bob, tc.aliceCreates)

			now := time.Now()
			bobsReadme, carolsReadme := bytes.Repeat([]byte("Bob's readme\n"), 200), []byte("Carol's readme, shorter and older\n")
			bobsBig := testkit.RandBytes(t, 12<<20)
			w.shares(bob, "only-bob.txt", []byte("never opened by Alice\n"), now.Add(-time.Hour))
			w.shares(bob, "README.md", bobsReadme, now.Add(-time.Hour))
			w.shares(bob, "bobs-film.bin", bobsBig, now.Add(-time.Hour))
			for _, n := range []string{"only-bob.txt", "README.md", "bobs-film.bin"} {
				WaitForFileOnMount(t, filepath.Join(w.mount, n), 15*time.Second)
			}
			got, err := os.ReadFile(filepath.Join(w.mount, "README.md"))
			require.NoError(t, err)
			require.Equal(t, bobsReadme, got)
			film, err := os.Open(filepath.Join(w.mount, "bobs-film.bin"))
			require.NoError(t, err)
			buf := make([]byte, 64<<10)
			_, err = film.ReadAt(buf, 0) // a part of it is on this disk now
			require.NoError(t, err)
			require.NoError(t, film.Close())

			w.leaves(bob)
			require.Contains(t, w.listed(), "only-bob.txt", "the same friend's files stay")

			w.meet(carol, tc.aliceCreates)
			require.Equal(t, "teleport_switched:Teleport now shows Carol's files. Bob's come back when you connect with Bob.",
				w.alice.waitEvent(t, "teleport_switched:", 5*time.Second))
			w.shares(carol, "only-carol.txt", []byte("from Carol\n"), now.Add(-time.Hour))
			w.shares(carol, "README.md", carolsReadme, now.Add(-48*time.Hour))
			WaitForFileOnMount(t, filepath.Join(w.mount, "only-carol.txt"), 15*time.Second)
			names := w.listed()
			require.NotContains(t, names, "only-bob.txt")
			require.NotContains(t, names, "bobs-film.bin", "a part of Bob's file is no file of Carol's session")
			WaitForCondition(t, 10*time.Second, 100*time.Millisecond, func() bool {
				got, err = os.ReadFile(filepath.Join(w.mount, "README.md"))
				return err == nil && bytes.Equal(got, carolsReadme)
			}, "waiting for Carol's README.md to have Carol's bytes")

			_, _ = os.Stat(filepath.Join(w.mount, "bobs-film.bin")) // a program that remembers the path
			for _, path := range []string{"/bobs-film.bin", "bobs-film.bin", "/only-bob.txt"} {
				got, err := w.asks(carol, path)
				require.Error(t, err, "Carol asked Alice for %s and got %d bytes", path, len(got))
			}

			w.leaves(carol)
			require.Equal(t, "Carol", w.alice.kd.TeleportFriend(), "she is away, and her files are still in the folder")
			w.meet(bob, tc.aliceCreates)
			require.Equal(t, "Bob", w.alice.kd.TeleportFriend())
			WaitForFileOnMount(t, filepath.Join(w.mount, "only-bob.txt"), 15*time.Second)
			WaitForCondition(t, 20*time.Second, 200*time.Millisecond, func() bool {
				got, err := os.ReadFile(filepath.Join(w.mount, "bobs-film.bin"))
				return err == nil && bytes.Equal(got, bobsBig)
			}, "waiting for Bob's film to be whole again")
			require.NotContains(t, w.listed(), "only-carol.txt")
		})
	}
}

// Alice's own files in the folder are for the friends she had them in a session
// with. Carol was never offered the contract that Bob has, so its name gets her
// nothing, until Alice saves it in a session with Carol.
func TestScope_AnOwnFileIsServedToTheFriendsItWasOfferedTo(t *testing.T) {
	w := newScopeWorld(t)
	bob, carol := w.device("Bob"), w.device("Carol")
	contract := filepath.Join(w.mount, "contract.txt")
	gets := func(p *pairingPeer, want string) {
		t.Helper()
		w.hears(p, "contract.txt")
		WaitForCondition(t, 20*time.Second, 100*time.Millisecond, func() bool {
			got, err := w.asks(p, "/contract.txt")
			return err == nil && string(got) == want
		}, "waiting for the friend to get: "+want)
	}

	w.meet(bob, true)
	require.NoError(t, os.WriteFile(contract, []byte("for Bob"), 0o644))
	gets(bob, "for Bob")

	w.leaves(bob)
	w.meet(carol, true)
	_, err := os.Stat(contract)
	require.NoError(t, err, "it is Alice's file and stays in her folder")
	for _, path := range []string{"/contract.txt", "contract.txt"} {
		got, err := w.asks(carol, path)
		require.Error(t, err, "Carol asked for %s and got %q", path, got)
	}
	require.NoError(t, os.WriteFile(contract, []byte("for Carol too"), 0o644))
	gets(carol, "for Carol too")

	w.leaves(carol)
	w.meet(bob, true)
	gets(bob, "for Carol too")
}

// A file saved in the moment the friend leaves is still on its way out: the
// folder announces a change after a short quiet time. The friend hears of it when
// it is back.
func TestScope_AFileSavedAsTheFriendLeavesArrivesLater(t *testing.T) {
	w := newScopeWorld(t)
	bob := w.device("Bob")
	w.meet(bob, true)
	require.NoError(t, os.WriteFile(filepath.Join(w.mount, "last-minute.txt"), []byte("saved at the door"), 0o644))
	w.leaves(bob)
	w.meet(bob, true)
	w.hears(bob, "last-minute.txt")
}

// The app quits while a program has a friend's file open and no byte of it came
// yet. The copy on disk has its full size by then: without its sidecar the next
// start takes it for a file of this side, zeros and all.
func TestScope_QuitWithAFileOpenKeepsTheMark(t *testing.T) {
	w := newScopeWorld(t)
	bob := w.device("Bob")
	w.meet(bob, true)
	w.shares(bob, "big.bin", testkit.RandBytes(t, 24<<20), time.Now().Add(-time.Hour))
	WaitForFileOnMount(t, filepath.Join(w.mount, "big.bin"), 15*time.Second)
	f, err := os.Open(filepath.Join(w.mount, "big.bin"))
	require.NoError(t, err)
	defer f.Close()

	w.alice.kd.StopConnectionResilience()
	_ = w.alice.kd.UnmountFilesystem()
	w.alice.kd.ShutdownAndWait(15 * time.Second)
	onDisk := filepath.Join(w.alice.kd.ToSave, "big.bin")
	info, err := os.Stat(onDisk)
	require.NoError(t, err)
	require.EqualValues(t, 24<<20, info.Size())
	require.FileExists(t, filesystem.BitmapPath(onDisk))
}
