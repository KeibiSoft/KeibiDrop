// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !windows

package filesystem

// logicalDriveInUse is not asked outside Windows: FreeMountPoint changes only
// Windows drives.
func logicalDriveInUse(byte) bool { return false }
