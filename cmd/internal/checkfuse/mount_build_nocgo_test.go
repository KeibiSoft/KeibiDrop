// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !cgo && !windows

package checkfuse

import "testing"

// A build without cgo cannot mount, even with macFUSE or libfuse installed: kd,
// the CLI and kdmcp must then start without a mount instead of failing at the
// first connect.
func TestIsFUSEPresent_NoCgoBuildIsAbsent(t *testing.T) {
	if IsFUSEPresent() {
		t.Fatal("a build without cgo reported FUSE present")
	}
}
