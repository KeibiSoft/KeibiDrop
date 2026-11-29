// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// drivesInUse makes the given letters the drives in use, for one test.
func drivesInUse(t *testing.T, letters string) {
	t.Helper()
	prev := driveInUse
	t.Cleanup(func() { driveInUse = prev })
	driveInUse = func(l byte) bool { return strings.IndexByte(letters, l) >= 0 }
}

func TestFreeMountPoint_AFreeDriveStays(t *testing.T) {
	drivesInUse(t, "C")
	require.Equal(t, `T:\`, FreeMountPoint("windows", `T:\`))
	require.Equal(t, "t:", FreeMountPoint("windows", "t:"))
}

func TestFreeMountPoint_ADriveInUseMovesToTheNextFreeOne(t *testing.T) {
	drivesInUse(t, "CT")
	require.Equal(t, `U:\`, FreeMountPoint("windows", `T:\`))
	drivesInUse(t, "CTUV")
	require.Equal(t, "W:", FreeMountPoint("windows", "t:"), "the letter comes back upper case, the rest as given")
	require.Equal(t, "W:.", FreeMountPoint("windows", "T:."))
}

func TestFreeMountPoint_AfterZItGoesOnFromDNeverABOrC(t *testing.T) {
	drivesInUse(t, "CTUVWXYZ")
	require.Equal(t, `D:\`, FreeMountPoint("windows", `T:\`))
	drivesInUse(t, "CDZ")
	require.Equal(t, `E:\`, FreeMountPoint("windows", `Z:\`))
}

func TestFreeMountPoint_NoFreeDriveLeavesItAsItWas(t *testing.T) {
	drivesInUse(t, "DEFGHIJKLMNOPQRSTUVWXYZ")
	require.Equal(t, `T:\`, FreeMountPoint("windows", `T:\`))
}

func TestFreeMountPoint_FoldersAndOtherSystemsStay(t *testing.T) {
	drivesInUse(t, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	require.Equal(t, `C:\Users\me\KeibiDrop\Mount`, FreeMountPoint("windows", `C:\Users\me\KeibiDrop\Mount`))
	require.Equal(t, `T:\x`, FreeMountPoint("windows", `T:\x`))
	require.Equal(t, `T:\`, FreeMountPoint("darwin", `T:\`))
	require.Equal(t, "/home/me/KeibiDrop/Mount", FreeMountPoint("linux", "/home/me/KeibiDrop/Mount"))
}
