// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"os"
	"path/filepath"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/stretchr/testify/require"
)

// forceFoldsCase makes every folder count as one that ignores case, so the
// tests run the same on every disk.
func forceFoldsCase(t *testing.T) {
	t.Helper()
	testkit.Swap(t, foldsCaseDir, func(string) bool { return true })
}

// A pull to a name that differs only by case from a file already in the
// folder lands on the first free "name (n).ext", never in that file. A pull
// to the file's own name keeps it.
func TestCaseFreeTarget_NeverAnotherFile(t *testing.T) {
	forceFoldsCase(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Asd.txt"), []byte("first"), 0o644))

	got, clash := caseFreeTarget(filepath.Join(dir, "asd.txt"))
	require.True(t, clash)
	require.Equal(t, filepath.Join(dir, "asd (2).txt"), got)

	got, clash = caseFreeTarget(filepath.Join(dir, "Asd.txt"))
	require.False(t, clash, "the file's own name")
	require.Equal(t, filepath.Join(dir, "Asd.txt"), got)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "asd (2).txt"), []byte("second"), 0o644))
	got, clash = caseFreeTarget(filepath.Join(dir, "ASD.txt"))
	require.True(t, clash)
	require.Equal(t, filepath.Join(dir, "ASD (3).txt"), got)

	got, clash = caseFreeTarget(filepath.Join(dir, "new.txt"))
	require.False(t, clash)
	require.Equal(t, filepath.Join(dir, "new.txt"), got)
}

// The inbox resumes a partial pull only of a file of the same name: on a
// disk that ignores case, MacBest.txt.kdbitmap answers for Macbest.txt too.
func TestInboxTarget_NeverResumesAnotherFile(t *testing.T) {
	forceFoldsCase(t)
	inbox := t.TempDir()
	first := filepath.Join(inbox, "MacBest.txt")
	require.NoError(t, os.WriteFile(first, []byte("partial"), 0o644))
	require.NoError(t, os.WriteFile(filesystem.BitmapPath(first), []byte("x"), 0o644))
	kd := &KeibiDrop{logger: quietLogger(), Inbox: inbox}

	require.Equal(t, first, kd.inboxTarget("MacBest.txt"), "a partial pull of the same name resumes")
	got := kd.inboxTarget("Macbest.txt")
	require.NotEqual(t, filepath.Join(inbox, "Macbest.txt"), got, "never the other file's sidecar")
	if fi1, err := os.Stat(got); err == nil {
		fi2, err := os.Stat(first)
		require.NoError(t, err)
		require.False(t, os.SameFile(fi1, fi2))
	}
}
