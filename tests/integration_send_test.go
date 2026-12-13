// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: Send: one offer for a set of files, pulled
// ABOUTME: into the inbox, resumable, with the origin's times, no overwrite.

package tests

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// writeSendFiles makes n files of the given sizes in dir with distinct
// content and old modification times, and returns their paths.
func writeSendFiles(t *testing.T, dir string, sizes map[string]int) map[string]string {
	t.Helper()
	paths := make(map[string]string, len(sizes))
	i := 0
	for name, size := range sizes {
		data := testkit.RandBytes(t, size)
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, data, 0o644))
		mtime := time.Date(2024, 3, 1+i, 10, 0, 0, 0, time.UTC)
		require.NoError(t, os.Chtimes(p, mtime, mtime))
		paths[name] = p
		i++
	}
	return paths
}

func sameBytes(t *testing.T, a, b string) {
	t.Helper()
	da, err := os.ReadFile(a)
	require.NoError(t, err)
	db, err := os.ReadFile(b)
	require.NoError(t, err)
	require.Equal(t, len(da), len(db), "%s and %s differ in size", a, b)
	require.True(t, string(da) == string(db), "%s and %s differ", a, b)
}

// TestSend_OfferLandsInInbox: Alice sends three files to Bob, not connected.
// Bob accepts the transfer_offer; the files land in his inbox byte for byte
// with the origin's times, and a cut pull resumes on the next AcceptOffer.
func TestSend_OfferLandsInInbox(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	t.Run("teleport off", func(t *testing.T) { sendOfferLandsInInbox(t, false) })
	t.Run("teleport on", func(t *testing.T) {
		if !isFUSEPresent() {
			t.Skip("no FUSE driver on this machine")
		}
		sendOfferLandsInInbox(t, true)
	})
}

// sendOfferLandsInInbox is the body, with the receiver's Teleport folder
// mounted or not: the list, the pull and the events arrive either way.
func sendOfferLandsInInbox(t *testing.T, receiverFUSE bool) {
	w := newPairingWorld(t, 240*time.Second)
	alice := w.device("Alice")
	bob := w.deviceWith("Bob", receiverFUSE)
	require.NoError(t, alice.kd.AddressBook.Add("Bob", bob.fp()))
	require.NoError(t, alice.kd.AddressBook.Save())
	require.NoError(t, bob.kd.AddressBook.Add("Alice", alice.fp()))
	require.NoError(t, bob.kd.AddressBook.Save())
	inbox := filepath.Join(t.TempDir(), "Downloads", "KeibiDrop")
	bob.kd.Inbox = inbox

	old := common.PresenceHeartbeatInterval
	common.PresenceHeartbeatInterval = 2 * time.Second
	t.Cleanup(func() { common.PresenceHeartbeatInterval = old })
	go bob.kd.StartPresenceHeartbeat(w.ctx)

	// A big one, so a cancel lands mid-pull, and two small ones.
	sizes := map[string]int{"big.bin": 100 << 20, "notes.txt": 3 * 1024, "photo.jpg": 700 * 1024}
	paths := writeSendFiles(t, t.TempDir(), sizes)
	sendDone := testkit.Go(func() error {
		return alice.kd.Send("bob", []string{paths["big.bin"], paths["notes.txt"], paths["photo.jpg"]}, "from the trip")
	})

	// The knock announces the send before any session exists.
	e := bob.waitEvent(t, "transfer_offer:", 30*time.Second)
	parts := strings.Split(e, ":")
	require.Equal(t, alice.fp(), parts[1])
	require.Equal(t, "3", parts[2])
	reqs := bob.kd.Requests()
	require.Len(t, reqs, 1)
	require.Equal(t, common.IntentSend, reqs[0].Intent)
	require.NotNil(t, reqs[0].Files)
	require.Equal(t, 3, reqs[0].Files.Count)
	require.Equal(t, "from the trip", reqs[0].Files.Note)
	total := int64(sizes["big.bin"] + sizes["notes.txt"] + sizes["photo.jpg"])
	require.Equal(t, total, reqs[0].Files.Bytes)

	// Cut the big pull mid-way, then accept again: it resumes from the bitmap.
	// The cut is armed before the accept, as a loopback pull can end in under
	// 0.2 s.
	cut := make(chan error, 1)
	stop, exited := make(chan struct{}), make(chan struct{})
	// Cleanups run last in, first out: this one stops the watcher before the
	// world's cleanup shuts the peers down.
	t.Cleanup(func() { close(stop); <-exited })
	go func() {
		defer close(exited)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		deadline := time.After(60 * time.Second)
		for {
			select {
			case <-stop:
				cut <- context.Canceled
				return
			case <-deadline:
				cut <- context.DeadlineExceeded
				return
			case <-tick.C:
				if p := bob.kd.GetDownloadProgress("big.bin"); p > 0.05 && p < 0.9 {
					cut <- bob.kd.CancelDownload("big.bin")
					return
				}
			}
		}
	}()

	// Bob accepts the send: the connect runs, the offer arrives, the pull
	// starts by itself.
	require.NoError(t, bob.kd.AcceptRequest(alice.fp()))
	waitRunning(t, 60*time.Second, alice, bob)
	require.NoError(t, sendDone())
	require.NoError(t, <-cut, "the big pull seen mid-way, then cancelled")
	WaitForCondition(t, 60*time.Second, 50*time.Millisecond, func() bool {
		o := bob.kd.Offer()
		return o != nil && o.Failed["big.bin"] != ""
	}, "waiting for the cut pull to be recorded")
	bigPath := filepath.Join(inbox, "big.bin")
	bm, err := filesystem.LoadChunkBitmap(filesystem.BitmapPath(bigPath), int64(sizes["big.bin"]))
	require.NoError(t, err)
	require.True(t, bm.Have() > 0 && !bm.IsComplete(), "a partial pull with its bitmap")
	WaitForCondition(t, 30*time.Second, 50*time.Millisecond, func() bool {
		o := bob.kd.Offer()
		return o != nil && len(o.Saved) >= 3 // the two small ones landed, the big one has its path
	}, "waiting for the small pulls")

	require.NoError(t, bob.kd.AcceptOffer())
	bob.waitEvent(t, "transfer_done:3", 120*time.Second)
	offer := bob.kd.Offer()
	require.True(t, offer.Done)
	require.Empty(t, offer.Failed)
	require.NoFileExists(t, filesystem.BitmapPath(bigPath), "the bitmap is gone once the pull completes")

	for name, src := range paths {
		dst := filepath.Join(inbox, name)
		require.Equal(t, dst, offer.Saved[name])
		sameBytes(t, src, dst)
		si, _ := os.Stat(src)
		di, err := os.Stat(dst)
		require.NoError(t, err)
		require.Equal(t, si.ModTime().UTC(), di.ModTime().UTC(), "%s keeps the origin's modification time", name)
	}
	require.ElementsMatch(t, []string{"big.bin", "notes.txt", "photo.jpg"}, bob.kd.InboxEntries())
	require.Equal(t, "from the trip", offer.Note)
	require.Equal(t, "Alice", offer.FromName)
	if receiverFUSE {
		require.True(t, bob.kd.SessionState().MountReady, "the Teleport folder is mounted while the inbox filled")
		require.FileExists(t, filepath.Join(bob.kd.SharePath(), "notes.txt"), "and the files show in it too")
	}
}

// caseInsensitiveDisk reports whether dir ignores case (Windows, default
// macOS).
func caseInsensitiveDisk(t *testing.T, dir string) bool {
	t.Helper()
	p := filepath.Join(dir, "kd-case-probe")
	require.NoError(t, os.WriteFile(p, []byte("x"), 0o644))
	defer os.Remove(p)
	_, err := os.Stat(filepath.Join(dir, "KD-CASE-PROBE"))
	return err == nil
}

// TestSend_CaseOnlyNames: three names that differ only by case land byte-exact
// under distinct names on a disk that ignores case, under their own elsewhere,
// never overwritten. Teleport off and, with a driver, on.
func TestSend_CaseOnlyNames(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	run := func(t *testing.T, receiverFUSE bool) {
		require := require.New(t)
		inbox := filepath.Join(t.TempDir(), "inbox")
		events := make(chan string, 64)
		// Persistent identities before the connect (enabling one replaces
		// the session), then the codes again, then Bob's view of Alice: a
		// friend, so the offer prompts.
		pre := func(alice, bob *common.KeibiDrop, _, _ string) {
			require.NoError(alice.EnablePersistentIdentity(t.TempDir(), common.EnableOpts{}))
			require.NoError(bob.EnablePersistentIdentity(t.TempDir(), common.EnableOpts{}))
			aliceFP, _ := alice.ExportFingerprint()
			bobFP, _ := bob.ExportFingerprint()
			require.NoError(alice.AddPeerFingerprint(bobFP))
			require.NoError(bob.AddPeerFingerprint(aliceFP))
			require.NoError(bob.AddressBook.AddContact(identity.Contact{Name: "Alice", Fingerprint: aliceFP, Trust: identity.TrustFriend}))
			bob.Inbox = inbox
			bob.OnEvent = func(e string) {
				select {
				case events <- e:
				default:
				}
			}
		}
		tp := setupPeerPairImpl(t, false, receiverFUSE, 90*time.Second, pre)
		aliceFP, _ := tp.Alice.ExportFingerprint()

		// Three different files announced under names that differ only by case.
		names := []string{"MacBest.txt", "Macbest.txt", "macbest.txt"}
		local := map[string]string{}
		items := make([]common.LocalAs, 0, 3)
		for i, n := range names {
			p := filepath.Join(tp.AliceSaveDir, "src"+string(rune('a'+i))+".txt")
			require.NoError(os.WriteFile(p, []byte("content of "+n+"\n"), 0o644))
			local[n] = p
			items = append(items, common.LocalAs{Local: p, Remote: n})
		}
		n, err := tp.Alice.AddFilesAs(items)
		require.NoError(err)
		require.Equal(3, n)
		for _, name := range names {
			WaitForRemoteFile(t, tp.Bob.SyncTracker, name, 10*time.Second)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err = tp.Alice.KDClient.TransferOffer(ctx, &bindings.TransferOfferRequest{Id: "case", Count: 3, Bytes: 60, Names: names})
		require.NoError(err)

		// The connect raised connect_status events first; the offer's is next.
		var got string
		require.NoError(testkit.Within(10*time.Second, "a transfer_offer event", func() error {
			for got == "" {
				if e := <-events; strings.HasPrefix(e, "transfer_offer:") {
					got = e
				}
			}
			return nil
		}))
		require.True(strings.HasPrefix(got, "transfer_offer:"+aliceFP+":3:"), got)
		require.NoError(tp.Bob.AcceptOffer())
		require.NoError(testkit.Within(60*time.Second, "the offer to finish", func() error {
			for e := <-events; e != "transfer_done:3"; e = <-events {
			}
			return nil
		}))
		offer := tp.Bob.Offer()
		require.Empty(offer.Failed)
		entries, err := os.ReadDir(inbox)
		require.NoError(err)
		require.Len(entries, 3, "three files, never one overwriting another")
		if caseInsensitiveDisk(t, inbox) {
			require.Equal(filepath.Join(inbox, "MacBest.txt"), offer.Saved["MacBest.txt"])
			require.Equal(filepath.Join(inbox, "Macbest (2).txt"), offer.Saved["Macbest.txt"])
			require.Equal(filepath.Join(inbox, "macbest (3).txt"), offer.Saved["macbest.txt"])
		} else {
			for _, name := range names {
				require.Equal(filepath.Join(inbox, name), offer.Saved[name])
			}
		}
		for _, name := range names {
			sameBytes(t, local[name], offer.Saved[name])
		}
	}
	t.Run("teleport off", func(t *testing.T) { run(t, false) })
	t.Run("teleport on", func(t *testing.T) {
		if !isFUSEPresent() {
			t.Skip("no FUSE driver on this machine")
		}
		run(t, true)
	})
}
