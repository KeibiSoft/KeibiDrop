// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"path/filepath"
	"runtime"
)

// ShareFolder is the only folder in the mount's root, so the root never gains
// or loses a name after the mount: FSKit cannot drop what the kernel caches of
// a volume root.
const ShareFolder = "Teleport"

// SharePath is where the shared files are for a mount point: <mount>/Teleport.
// Everything that opens the share uses it; the mount point stays the volume.
func SharePath(mountPoint string) string {
	if mountPoint == "" {
		return ""
	}
	if runtime.GOOS == "windows" && len(mountPoint) == 2 && mountPoint[1] == ':' {
		return mountPoint + `\` + ShareFolder // "K:" alone is the drive's current folder
	}
	return filepath.Join(mountPoint, ShareFolder)
}
