// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A new install mounts the drive on Windows and a folder in home elsewhere.
func TestDefaultMountPath_TheDriveOnWindowsAFolderElsewhere(t *testing.T) {
	home := filepath.Join("home", "me")
	require.Equal(t, `T:\`, defaultMountPath("windows", home))
	require.Equal(t, filepath.Join(home, "KeibiDrop", "Mount"), defaultMountPath("darwin", home))
	require.Equal(t, filepath.Join(home, "KeibiDrop", "Mount"), defaultMountPath("linux", home))
}

// Only the folder that older versions wrote as the Windows default moves to the
// drive. A value the person chose stays, and nothing moves on other systems.
func TestSavedMountPath_OnlyTheOldWindowsDefaultMoves(t *testing.T) {
	home := filepath.Join("home", "me")
	old := filepath.Join(home, "KeibiDrop", "Mount")
	require.Equal(t, `T:\`, savedMountPath("windows", old, home))
	require.Equal(t, `T:\`, savedMountPath("windows", strings.ToUpper(old), home), "Windows paths ignore case")
	require.Equal(t, `T:\`, savedMountPath("windows", old+string(filepath.Separator), home))
	chosen := filepath.Join(home, "Teleport")
	require.Equal(t, chosen, savedMountPath("windows", chosen, home))
	require.Equal(t, "K:", savedMountPath("windows", "K:", home))
	require.Equal(t, "", savedMountPath("windows", "", home), "an empty value takes the default later in Load")
	require.Equal(t, old, savedMountPath("darwin", old, home))
	require.Equal(t, old, savedMountPath("linux", old, home))
}

// Load applies the move to the value in the config file: the old Windows
// default folder becomes the drive (on Windows only), a chosen folder stays.
func TestLoad_TheOldWindowsDefaultFolderMovesToTheDrive(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("KEIBIDROP_CONFIG_DIR", dir)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TO_MOUNT_PATH", "")
	t.Setenv("KD_MOUNT_PATH", "")
	write := func(mount string) {
		t.Helper()
		body := fmt.Sprintf("mount_path = %q\n", mount)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600))
	}

	old := filepath.Join(home, "KeibiDrop", "Mount")
	write(old)
	got, err := Load()
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		require.Equal(t, `T:\`, got.MountPath)
	} else {
		require.Equal(t, old, got.MountPath)
	}

	chosen := filepath.Join(home, "Elsewhere")
	write(chosen)
	got, err = Load()
	require.NoError(t, err)
	require.Equal(t, chosen, got.MountPath)
}
