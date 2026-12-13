// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin && cgo

package main

import (
	"os"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// TestHeadOfLine_HeldReadDoesNotStallTheVolume: a read that waits in the file
// system (in KeibiDrop, a friend's file on a slow link or a friend that stopped
// answering) must not stall the rest of the volume. Measured on macOS 27.2.1
// before the fix: one held read let no second read in, and a stat, a listing
// and a save each waited the whole hold (F1, 2026-12-13). It mounts through
// FSKit, so it runs only with KEIBIFS_FSKIT_TESTS=1 on a Mac whose KeibiFS
// module is registered.
func TestHeadOfLine_HeldReadDoesNotStallTheVolume(t *testing.T) {
	if os.Getenv("KEIBIFS_FSKIT_TESTS") == "" {
		t.Skip("mounts through FSKit: set KEIBIFS_FSKIT_TESTS=1 on a Mac with the KeibiFS module registered")
	}
	src, mnt := t.TempDir(), t.TempDir()
	pt := &passthrough{root: src, gate: &gate{open: make(chan struct{})}}
	host := fuse.NewFileSystemHost(pt)
	done := make(chan bool, 1)
	go func() { done <- host.Mount(mnt, []string{"-o", "backend=fskit"}) }()
	for i := 0; i < 100 && !mounted(mnt); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !mounted(mnt) {
		t.Fatalf("%s did not mount through FSKit", mnt)
	}
	defer func() {
		host.Unmount()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("unmount: no return within 5 s")
		}
	}()
	r := headOfLine(pt, src, mnt, 5*time.Second)
	t.Logf("%+v", r)
	if r.HeldReads < 2 {
		t.Errorf("held reads inside at once = %d, want 2: one held read keeps the next one out", r.HeldReads)
	}
	for what, d := range map[string]time.Duration{"save": r.Save, "stat": r.Stat, "list": r.List} {
		if d > time.Second {
			t.Errorf("%s took %s while reads were held, want under 1 s", what, d)
		}
	}
	if r.Stuck != 0 {
		t.Errorf("%d of save, stat and list still waited when the gate opened", r.Stuck)
	}
}
