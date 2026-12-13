// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// socketPath returns the daemon's Unix socket path; KD_SOCKET wins. Else it is
// in a folder only this user can open, so no other user can take the path
// first: $XDG_RUNTIME_DIR/keibidrop, or a 0700 keibidrop-<uid> temp folder.
func socketPath() (string, error) {
	if s := os.Getenv("KD_SOCKET"); s != "" {
		return s, nil
	}
	if !sharedTempDir() {
		return filepath.Join(os.TempDir(), "kd.sock"), nil
	}
	dir := filepath.Join(os.TempDir(), fmt.Sprintf("keibidrop-%d", os.Getuid()))
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		dir = filepath.Join(xdg, "keibidrop")
	}
	if err := ensurePrivateDir(dir); err != nil {
		return "", fmt.Errorf("socket folder %s: %w (set KD_SOCKET to choose another path)", dir, err)
	}
	return filepath.Join(dir, "kd.sock"), nil
}

// sharedTempDir reports an OS whose temp directory every user shares.
func sharedTempDir() bool { return runtime.GOOS != "darwin" && runtime.GOOS != "windows" }
