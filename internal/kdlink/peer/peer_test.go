// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package peer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/config"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/proto"
)

// newPeer is a peer named name whose mailbox is in shared, the folder that
// KeibiDrop keeps the same on every peer. Here both peers use one folder on
// this disk, which is what each of them sees through its mount.
func newPeer(t *testing.T, shared, name string) *Peer {
	t.Helper()
	cfg := &config.Config{Role: config.RolePeer, Name: name, Shared: shared}
	p := New(cfg)
	if err := p.Box.SetupPeer(); err != nil {
		t.Fatal(err)
	}
	p.Poll = 10 * time.Millisecond
	return p
}

func TestPeer_SendLandsInTheFriendsInbox(t *testing.T) {
	shared := t.TempDir()
	a, b := newPeer(t, shared, "alice"), newPeer(t, shared, "carol")
	ctx := context.Background()

	id, err := a.Send("", "hello across KeibiDrop", "the body")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shared, "carol", mailbox.Inbox, id+".md")); err != nil {
		t.Fatalf("the message is not in the friend's inbox: %v", err)
	}
	if _, err := os.Stat(filepath.Join(shared, "alice", mailbox.Sent, id+".md")); err != nil {
		t.Fatalf("no sent copy: %v", err)
	}

	msgs, err := b.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, "hello across KeibiDrop") || !strings.Contains(msgs[0].Text, "the body") {
		t.Fatalf("the friend read %+v", msgs)
	}
	// Read moves it to the friend's read folder, which the sender sees too.
	if _, err := os.Stat(filepath.Join(shared, "carol", mailbox.Read, id+".md")); err != nil {
		t.Fatalf("a read message is not in read/: %v", err)
	}

	// And back.
	if _, err := b.Send("alice", "answer", ""); err != nil {
		t.Fatal(err)
	}
	paths, err := a.Wait(ctx, time.Second)
	if err != nil || len(paths) != 1 {
		t.Fatalf("wait: %v %v", paths, err)
	}
}

func TestPeer_PicksTheOnlyPeerAndAsksWhenThereAreMore(t *testing.T) {
	shared := t.TempDir()
	a := newPeer(t, shared, "alice")
	if _, err := a.Send("", "nobody yet", ""); proto.CodeOf(err) != proto.NotFound {
		t.Fatalf("with no other peer: %v", err)
	}
	newPeer(t, shared, "carol")
	if _, err := a.Send("", "to the only one", ""); err != nil {
		t.Fatalf("with one peer: %v", err)
	}
	newPeer(t, shared, "bob")
	if _, err := a.Send("", "to whom", ""); proto.CodeOf(err) != proto.Invalid {
		t.Fatalf("with two peers and no --to: %v", err)
	}
	if _, err := a.Send("bob", "to bob", ""); err != nil {
		t.Fatal(err)
	}
}

func TestPeer_RefusesANameThatIsAPath(t *testing.T) {
	shared := t.TempDir()
	a := newPeer(t, shared, "alice")
	newPeer(t, shared, "carol")
	for _, to := range []string{"../carol", "carol/../alice", "/etc", `..\carol`} {
		if _, err := a.Send(to, "escape", ""); err == nil {
			t.Fatalf("sent to %q", to)
		}
	}
}

// A stamp per poll in the shared folder would be a write per second on the
// friend's link.
func TestPeer_WaitingWritesNothingInTheSharedFolder(t *testing.T) {
	shared := t.TempDir()
	a := newPeer(t, shared, "alice")
	newPeer(t, shared, "carol")
	before := tree(t, shared)
	if _, err := a.Wait(context.Background(), 50*time.Millisecond); proto.CodeOf(err) != proto.Timeout {
		t.Fatalf("wait: %v", err)
	}
	if after := tree(t, shared); after != before {
		t.Fatalf("waiting wrote into the shared folder:\nbefore %s\nafter  %s", before, after)
	}
	if w := a.Warnings(); len(w) != 0 {
		t.Fatalf("a peer with its folder in place warns: %v", w)
	}
}

func TestPeer_WarnsWithoutTheFolderOrAnotherPeer(t *testing.T) {
	shared := t.TempDir()
	a := newPeer(t, shared, "alice")
	if w := a.Warnings(); len(w) != 1 || !strings.Contains(w[0], "no other peer") {
		t.Fatalf("a lone peer must say so: %v", w)
	}
	a.Cfg.Shared = filepath.Join(shared, "not-mounted")
	if w := a.Warnings(); len(w) != 1 || !strings.Contains(w[0], "not there") {
		t.Fatalf("no warning for a missing shared folder: %v", w)
	}
}

// tree lists every path under root, so a test can see that nothing was written.
func tree(t *testing.T, root string) string {
	t.Helper()
	var out []string
	_ = filepath.Walk(root, func(p string, _ os.FileInfo, _ error) error {
		out = append(out, p)
		return nil
	})
	return strings.Join(out, " ")
}

// A rename on macOS does not fetch a friend's unread file, so the move into
// read/ can fail. Read reads first: the message comes back anyway and stays to
// be read again.
func TestPeer_ReadReturnsTheMessageWhenTheMoveFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits do not stop a rename on Windows")
	}
	shared := t.TempDir()
	a, b := newPeer(t, shared, "alice"), newPeer(t, shared, "carol")
	if _, err := a.Send("carol", "kept", "body"); err != nil {
		t.Fatal(err)
	}
	readDir := filepath.Join(shared, "carol", mailbox.Read)
	if err := os.Chmod(readDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readDir, 0o700) })

	msgs, err := b.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text, "kept") {
		t.Fatalf("the message was dropped when its move failed: %+v", msgs)
	}
	if left, _ := b.Box.Messages(mailbox.Inbox); len(left) != 1 {
		t.Fatalf("a message whose move failed must stay to be read again: %v", left)
	}
}

// A friend whose inbox/ and read/ have not arrived (a shared folder that brings
// only files): check names the gap, and a send makes both folders and lands
// the message. 2026-12-13: kdlink said "no other peer" here.
func TestPeer_SendMakesTheFriendsMissingFolders(t *testing.T) {
	shared := t.TempDir()
	a := newPeer(t, shared, "alice")
	sent := filepath.Join(shared, "intel", mailbox.Sent)
	if err := os.MkdirAll(sent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sent, "m.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := strings.Join(a.Check(), "\n")
	if !strings.Contains(check, "peer intel: 0 unread") || !strings.Contains(check, "inbox/ and read/ not here yet") {
		t.Fatalf("check must name the missing folders:\n%s", check)
	}
	if strings.Contains(check, "no other peer") {
		t.Fatalf("a peer with sent/ is a peer:\n%s", check)
	}
	id, err := a.Send("intel", "hello", "body")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range mailbox.FriendFolders {
		if st, err := os.Stat(filepath.Join(shared, "intel", f)); err != nil || !st.IsDir() {
			t.Fatalf("%s/ not made: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(shared, "intel", mailbox.Inbox, id+".md")); err != nil {
		t.Fatalf("the message is not in the inbox: %v", err)
	}
	if check := strings.Join(a.Check(), "\n"); strings.Contains(check, "not here yet") {
		t.Fatalf("the gap is closed after the send:\n%s", check)
	}
}
