// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package identity

import (
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// requirePerm checks the Unix permission bits of path. Windows has none: Go
// reports 0666 for a file and 0777 for a directory, and the ACL decides access.
func requirePerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		t.Log("Windows: permission bits not checked, the ACL decides access")
		return
	}
	require.Equal(t, want, info.Mode().Perm())
}
