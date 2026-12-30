//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"strings"
	"testing"
)

// A Mac that mounts through FSKit and fails must be told about our module's
// switch, not about the macFUSE driver it does not use (and the other way).
func TestFuseMountHintFollowsTheBackend(t *testing.T) {
	// The shapes backendMountOptions makes on macOS (backend_options_darwin_test.go
	// pins that it makes them).
	fskitOpts := []string{"-o", "backend=fskit,uid=501,gid=20", "-o", "volname=KeibiDrop"}
	macFUSEOpts := []string{"-o", "volname=KeibiDrop", "-o", "defer_permissions"}
	if !mountsThroughFSKit(fskitOpts) {
		t.Fatalf("FSKit options not seen as FSKit: %v", fskitOpts)
	}
	if mountsThroughFSKit(macFUSEOpts) {
		t.Fatalf("macFUSE options seen as FSKit: %v", macFUSEOpts)
	}
	fskit := fuseMountHint("darwin", true)
	if !strings.Contains(fskit, "File System Extensions") || strings.Contains(fskit, "macFUSE") {
		t.Errorf("FSKit hint = %q, want the module switch and no macFUSE", fskit)
	}
	macFUSE := fuseMountHint("darwin", false)
	if !strings.Contains(macFUSE, "macFUSE") {
		t.Errorf("macFUSE hint = %q, want the macFUSE driver", macFUSE)
	}
	if got := fuseMountHint("linux", true); !strings.Contains(got, "user_allow_other") {
		t.Errorf("Linux hint = %q, want user_allow_other", got)
	}
}
