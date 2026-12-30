// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build windows

package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/atomicfile"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// openFolder gives dir an ACL that lets every user in and that its files
// inherit: the case of a config folder made under C:\.
func openFolder(t *testing.T, dir string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;WD)")
	require.NoError(t, err)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
}

// requireOwnerOnly fails unless path has a protected ACL without the
// Everyone, Users or Authenticated Users groups.
func requireOwnerOnly(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	require.NoError(t, err)
	control, _, err := sd.Control()
	require.NoError(t, err)
	require.NotZero(t, control&windows.SE_DACL_PROTECTED, "%s still takes the folder's ACL: %s", path, sd)
	for _, group := range []string{";;;WD)", ";;;BU)", ";;;AU)"} {
		require.False(t, strings.Contains(sd.String(), group), "%s lets a group in: %s", path, sd)
	}
}

func TestWrite_PrivateModeGivesAnOwnerOnlyACL(t *testing.T) {
	dir := t.TempDir()
	openFolder(t, dir)
	shared := filepath.Join(dir, "shared.txt")
	require.NoError(t, atomicfile.Write(shared, []byte("not secret"), 0o644))
	sd, err := windows.GetNamedSecurityInfo(shared, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	require.NoError(t, err)
	require.Contains(t, sd.String(), ";;;WD)", "the test folder must let every user in")

	secret := filepath.Join(dir, "secret.key")
	require.NoError(t, atomicfile.Write(secret, []byte("key"), 0o600))
	requireOwnerOnly(t, secret)
	got, err := os.ReadFile(secret)
	require.NoError(t, err, "the owner must still read its own file")
	require.Equal(t, "key", string(got))
}

// A key that an older version wrote has the folder's ACL. It is written once,
// so the load makes it private.
func TestFileSource_MakesAnOldKeyPrivate(t *testing.T) {
	dir := t.TempDir()
	openFolder(t, dir)
	path := filepath.Join(dir, ".master.key")
	require.NoError(t, os.WriteFile(path, make([]byte, 32), 0o600))

	src := &fileSource{configDir: dir}
	_, err := src.Master()
	require.NoError(t, err)
	requireOwnerOnly(t, path)
}
