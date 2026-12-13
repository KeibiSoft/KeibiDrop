// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"slices"
	"strconv"
	"testing"
)

// Every macFUSE mount bounds a call in the kernel: without daemon_timeout a call
// stuck in this process froze its caller (TestStuckCallReleasesTheMount).
func TestMountOptions_BoundEveryCallInTheKernel(t *testing.T) {
	want := "daemon_timeout=" + strconv.Itoa(macDaemonTimeoutSeconds)
	if !slices.Contains(getMountOptions(false), want) {
		t.Fatalf("mount options %v lack %s", getMountOptions(false), want)
	}
}
