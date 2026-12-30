// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The download registry keeps the paused mark across a restart, reads a
// ABOUTME: 0.5.x registry file, and clears the mark when the person starts the pull again.

package common

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDownloadRegistry_PausedMarkSurvivesARestart(t *testing.T) {
	dir, key := t.TempDir(), []byte("0123456789abcdef0123456789abcdef")
	tag := [16]byte{1, 2, 3}
	a, b := filepath.Join(dir, "a.bin.kdbitmap"), filepath.Join(dir, "b.bin.kdbitmap")

	r := newDownloadRegistry(dir, key)
	r.Register(a, tag)
	r.Register(b, tag)
	r.SetPaused(a, true)
	r.SetPaused(filepath.Join(dir, "unregistered.kdbitmap"), true) // ignored

	again := newDownloadRegistry(dir, key)
	require.True(t, again.Paused(a), "the paused mark is lost on restart")
	require.False(t, again.Paused(b))
	require.ElementsMatch(t, []string{a, b}, again.ForPeer(tag))
	require.False(t, again.Paused(filepath.Join(dir, "unregistered.kdbitmap")))

	again.Register(a, tag) // the person resumes it
	require.False(t, newDownloadRegistry(dir, key).Paused(a), "a resumed pull is still marked paused")
}

// A registry written by 0.5.x maps each path to a bare tag. 0.6.0 reads it, and
// keeps writing unpaused entries in that form.
func TestDownloadRegistry_ReadsTheOldFormat(t *testing.T) {
	dir, key := t.TempDir(), []byte("0123456789abcdef0123456789abcdef")
	r := newDownloadRegistry(dir, key) // derives the file key and path
	old := map[string][16]byte{filepath.Join(dir, "x.kdbitmap"): {9}}
	plaintext, err := json.Marshal(old)
	require.NoError(t, err)
	ct, err := encryptAESGCM(r.key, plaintext)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(r.path, ct, 0o600))

	loaded := newDownloadRegistry(dir, key)
	require.Equal(t, []string{filepath.Join(dir, "x.kdbitmap")}, loaded.ForPeer([16]byte{9}))
	require.False(t, loaded.Paused(filepath.Join(dir, "x.kdbitmap")))

	loaded.Register(filepath.Join(dir, "y.kdbitmap"), [16]byte{9})
	data, err := os.ReadFile(loaded.path)
	require.NoError(t, err)
	pt, err := decryptAESGCM(loaded.key, data)
	require.NoError(t, err)
	var asOld map[string][16]byte
	require.NoError(t, json.Unmarshal(pt, &asOld), "unpaused entries must stay readable by 0.5.x")
	require.Len(t, asOld, 2)
}
