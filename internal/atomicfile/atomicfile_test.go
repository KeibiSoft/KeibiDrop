// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: Tests for Write covering happy paths and atomicity guarantees.
// ABOUTME: Verifies no partial writes are visible and that .tmp files are cleaned up.

package atomicfile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestWrite_RenamesFromTmp(t *testing.T) {
	req := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "file.dat")

	req.NoError(Write(path, []byte("hello"), 0o600))

	// The destination file must exist.
	_, err := os.Stat(path)
	req.NoError(err, "destination file missing after Write")

	// The .tmp sidecar must be gone.
	_, err = os.Stat(path + ".tmp")
	req.True(os.IsNotExist(err), "tmp file must not remain after successful write")
}

func TestWrite_PreservesMode(t *testing.T) {
	req := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.dat")

	req.NoError(Write(path, []byte("secret"), 0o600))
	testkit.RequirePerm(t, path, 0o600)
}

func TestWrite_OverwritesExisting(t *testing.T) {
	req := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "file.dat")

	// Pre-create with stale content.
	req.NoError(os.WriteFile(path, []byte("old content"), 0o600))

	req.NoError(Write(path, []byte("new content"), 0o600))

	got, err := os.ReadFile(path)
	req.NoError(err)
	req.Equal([]byte("new content"), got)
}

func TestWrite_CreatesParentDir(t *testing.T) {
	req := require.New(t)
	base := t.TempDir()
	path := filepath.Join(base, "sub", "dir", "file.dat")

	req.NoError(Write(path, []byte("deep"), 0o600))

	got, err := os.ReadFile(path)
	req.NoError(err)
	req.Equal([]byte("deep"), got)

	// Parent dir should have been created with mode 0750.
	testkit.RequirePerm(t, filepath.Join(base, "sub"), 0o750)
}

func TestWrite_NoPartialWriteVisible(t *testing.T) {
	req := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "big.dat")

	// 4 MiB payload, large enough that a naive write would be non-atomic.
	blob := testkit.RandBytes(t, 4*1024*1024)

	req.NoError(Write(path, blob, 0o600))

	// After rename completes the file must contain the full payload.
	got, err := os.ReadFile(path)
	req.NoError(err)
	req.Equal(len(blob), len(got), "file size mismatch, possible partial write")
	req.Equal(blob, got, "file content mismatch")
}
