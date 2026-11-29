// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import "github.com/KeibiSoft/KeibiDrop/pkg/filesystem"

// SharePath is where the peer's files are readable with FUSE on: the share
// folder in the mount (filesystem.SharePath). "" with FUSE off.
func (kd *KeibiDrop) SharePath() string {
	if !kd.IsFUSE {
		return ""
	}
	return filesystem.SharePath(kd.ToMount)
}
