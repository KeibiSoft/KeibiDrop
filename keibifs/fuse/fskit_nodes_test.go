//go:build darwin && cgo
// +build darwin,cgo

/*
 * fskit_nodes_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import "testing"

// Two names are two items whatever inode number their file system reports:
// FSKit never expires an item's cached attributes and pages.
func TestNodes_TwoNamesAreTwoItems(t *testing.T) {
	n := newNodes()
	tmp := n.enter(rootID, "tmp_idx_1", false)
	pack := n.enter(rootID, "pack-1.idx", false)
	local := n.enter(rootID, "local-file", false)
	remote := n.enter(rootID, "remote-file", false)
	if tmp == pack || local == remote || tmp == local {
		t.Fatalf("items %d %d %d %d: two names share an item", tmp, pack, local, remote)
	}
	if again := n.enter(rootID, "pack-1.idx", false); again != pack {
		t.Fatalf("a second lookup of pack-1.idx gave item %d, want %d", again, pack)
	}
}
