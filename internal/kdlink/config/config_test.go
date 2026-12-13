// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
)

// A folder of files people leave for each other in the shared folder is not a
// peer: only a folder with a mailbox counts.
func TestPeers_OnlyFoldersWithAMailbox(t *testing.T) {
	shared := t.TempDir()
	for _, name := range []string{"alice", "bob"} {
		if err := (mailbox.Box{Root: filepath.Join(shared, name)}).SetupPeer(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(shared, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "files", "patch.diff"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Config{Role: RolePeer, Name: "alice", Shared: shared}
	got := c.Peers()
	if len(got) != 1 || got[0] != "bob" {
		t.Fatalf("peers = %v, want [bob]", got)
	}
	if p, err := c.Peer(""); err != nil || p != "bob" {
		t.Fatalf("the only peer: %q %v (a files folder must not make it ambiguous)", p, err)
	}
}

// A peer whose empty inbox/ has not arrived is still a peer: a shared folder
// that brings only files showed the Intel Mac's sent/ without its inbox/ on
// 2026-12-13, and kdlink said "no other peer" for a peer that had written.
func TestPeers_AMailboxWithOnlySentIsAPeer(t *testing.T) {
	shared := t.TempDir()
	if err := (mailbox.Box{Root: filepath.Join(shared, "alice")}).SetupPeer(); err != nil {
		t.Fatal(err)
	}
	sent := filepath.Join(shared, "intel", mailbox.Sent)
	if err := os.MkdirAll(sent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sent, "m.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Config{Role: RolePeer, Name: "alice", Shared: shared}
	if p, err := c.Peer(""); err != nil || p != "intel" {
		t.Fatalf("the peer with only sent/: %q %v", p, err)
	}
}
