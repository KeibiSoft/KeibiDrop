//go:build !windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

// readSidecarFile reads a sidecar. A rename replaces the name atomically here.
func readSidecarFile(path string) ([]byte, error) {
	return readShared(path)
}
