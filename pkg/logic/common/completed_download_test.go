// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: Only a download this install finished counts as saved: the record
// ABOUTME: survives a restart and a changed file, or one never pulled, does not match.

package common

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCompletedDownload_OnlyAFinishedPullCounts(t *testing.T) {
	data := bytes.Repeat([]byte("c16-"), 300000)
	kd, dst, _ := newPullTestKD(t, &servingCli{data: data}, "f.bin", len(data))

	// The same size on disk, not written by a pull: never trusted.
	require.NoError(t, os.WriteFile(dst, make([]byte, len(data)), 0o644))
	require.False(t, kd.CompletedDownload(dst), "a full-size file no pull finished counts as saved")

	require.NoError(t, kd.PullFile("f.bin", dst))
	requireFileEquals(t, dst, data)
	require.True(t, kd.CompletedDownload(dst), "a finished pull does not count as saved")

	// Changed after the pull: the record no longer matches.
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(dst, later, later))
	require.False(t, kd.CompletedDownload(dst), "a file changed after the pull counts as saved")
}

func TestCompletedStore_SurvivesARestartAndForgets(t *testing.T) {
	dir, key := t.TempDir(), []byte("0123456789abcdef0123456789abcdef")
	file := filepath.Join(dir, "x.bin")
	require.NoError(t, os.WriteFile(file, []byte("finished"), 0o644))
	info, err := os.Stat(file)
	require.NoError(t, err)

	newCompletedStore(dir, key).Mark(file, info)
	again := newCompletedStore(dir, key)
	require.True(t, again.Matches(file, info), "the record is lost on restart")

	again.Forget(file)
	require.False(t, newCompletedStore(dir, key).Matches(file, info), "Forget did not persist")
}
