// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package tests

import "testing"

// TestMain removes, when the run ends, what the run built once for all of its
// tests: the testpeer binary.
func TestMain(m *testing.M) {
	defer removeTestPeerBuild()
	m.Run()
}
