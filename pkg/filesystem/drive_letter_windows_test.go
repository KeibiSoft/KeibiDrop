// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// The drive Windows runs from is always in use.
func TestLogicalDriveInUse_TheSystemDriveIsInUse(t *testing.T) {
	sys := os.Getenv("SystemDrive")
	require.NotEmpty(t, sys)
	require.True(t, logicalDriveInUse(sys[0]&^0x20), "system drive %s", sys)
}
