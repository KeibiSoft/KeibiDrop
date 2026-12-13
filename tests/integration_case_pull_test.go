// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package tests

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// TestPull_CaseOnlyNamesIntoOneFolder: three files whose names differ only by
// case are pulled into one folder. On a disk that ignores case each lands in
// its own file, byte-exact; on one that keeps case each keeps its name.
func TestPull_CaseOnlyNamesIntoOneFolder(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	require := require.New(t)
	tp := setupPeerPairImpl(t, false, false, 90*time.Second, nil)

	names := []string{"MacBest.txt", "Macbest.txt", "macbest.txt"}
	local := map[string]string{}
	items := make([]common.LocalAs, 0, len(names))
	for i, n := range names {
		p := filepath.Join(tp.AliceSaveDir, "src"+string(rune('a'+i))+".txt")
		require.NoError(os.WriteFile(p, []byte("content of "+n+"\n"), 0o644))
		local[n] = p
		items = append(items, common.LocalAs{Local: p, Remote: n})
	}
	n, err := tp.Alice.AddFilesAs(items)
	require.NoError(err)
	require.Equal(3, n)
	for _, name := range names {
		WaitForRemoteFile(t, tp.Bob.SyncTracker, name, 10*time.Second)
	}

	dest := filepath.Join(t.TempDir(), "pulled")
	require.NoError(os.MkdirAll(dest, 0o755))
	landed := map[string]string{}
	for _, name := range names {
		to, err := tp.Bob.PullFileTo(name, filepath.Join(dest, name))
		require.NoError(err, name)
		landed[name] = to
	}
	entries, err := os.ReadDir(dest)
	require.NoError(err)
	files := 0
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".txt" {
			files++
		}
	}
	require.Equal(3, files, "three files, never one truncating another")
	if caseInsensitiveDisk(t, dest) {
		require.Equal(filepath.Join(dest, "MacBest.txt"), landed["MacBest.txt"])
		require.Equal(filepath.Join(dest, "Macbest (2).txt"), landed["Macbest.txt"])
		require.Equal(filepath.Join(dest, "macbest (3).txt"), landed["macbest.txt"])
	} else {
		for _, name := range names {
			require.Equal(filepath.Join(dest, name), landed[name])
		}
	}
	for _, name := range names {
		sameBytes(t, local[name], landed[name])
	}
}
