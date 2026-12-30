// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: Writes a small file in one step: the settings, the identity, the wallet.
// ABOUTME: On its own, so that a package that saves a file needs no keychain library.

package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// Write writes data with write-then-rename so readers never see a partial file.
// It creates the parent directory with mode 0750 when absent.
func Write(path string, data []byte, mode os.FileMode) error {
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("atomic write: create parent dir %q: %w", dir, err)
	}

	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return fmt.Errorf("atomic write: write tmp file: %w", err)
	}
	// Before the rename: the file is private from the moment it has its name.
	if err := MakePrivate(tmpPath, mode); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("atomic write: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath) // best-effort cleanup
		return fmt.Errorf("atomic write: rename to %q: %w", path, err)
	}

	return nil
}
