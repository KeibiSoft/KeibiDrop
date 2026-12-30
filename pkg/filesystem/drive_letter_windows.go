// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import "golang.org/x/sys/windows"

// logicalDriveInUse reports a drive that Windows has in this session: a disk,
// a network drive, a subst drive, or a mount such as one of KeibiDrop's own.
func logicalDriveInUse(letter byte) bool {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return false
	}
	return mask&(1<<(letter-'A')) != 0
}
