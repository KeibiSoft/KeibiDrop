// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: SaveFile skips a local file only when it is complete: the right size, no
// ABOUTME: sidecar and no registry entry. A killed pull's file of zeros is not saved.

package mobile

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// newSaveFileAPI builds an API over an engine with no session: a pull it
// starts fails at once with ErrInvalidSession, which tells a skip from a pull.
func newSaveFileAPI(t *testing.T, name string, size int) (*API, string) {
	t.Helper()
	u, err := url.Parse("https://relay.invalid")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	save := t.TempDir()
	kd, err := common.NewKeibiDropWithIP(ctx, testkit.DiscardLogger(), false, u, 0, 0, "", save, false, false, "::1")
	require.NoError(t, err)
	t.Cleanup(kd.Shutdown)
	kd.SyncTracker.RemoteFiles[name] = &synctracker.File{Name: name, RelativePath: name, Size: uint64(size)}
	return &API{kd: kd, savePath: save}, filepath.Join(save, name)
}

// A file of the right name and size that no pull of this install finished is
// pulled again. With no session the pull fails at once and the file stays as it
// was.
func TestSaveFile_FileNoPullFinishedIsPulledAgain(t *testing.T) {
	content := []byte("a file of the same name and size from somewhere else")
	api, local := newSaveFileAPI(t, "notes.txt", len(content))
	require.NoError(t, os.WriteFile(local, content, 0o644))

	_, err := api.SaveFile("notes.txt")
	require.Error(t, err, "a file no pull finished was reported saved")
	back, err := os.ReadFile(local)
	require.NoError(t, err)
	require.Equal(t, content, back, "untouched")
}

// A file at the announced size with a sidecar beside it is a cut pull, not a
// saved file: SaveFile pulls (and here fails, with no session) instead of
// answering with the path.
func TestSaveFile_FullSizeFileWithASidecarIsNotReportedSaved(t *testing.T) {
	size := 8 << 20
	api, local := newSaveFileAPI(t, "big.bin", size)
	require.NoError(t, os.WriteFile(local, make([]byte, size), 0o644))
	bm := filesystem.NewChunkBitmapWithSize(int64(size), 4<<20)
	bm.Set(0)
	require.NoError(t, bm.Save(filesystem.BitmapPath(local)))

	_, err := api.SaveFile("big.bin")
	require.ErrorIs(t, err, common.ErrInvalidSession, "a pull was attempted")
	require.FileExists(t, filesystem.BitmapPath(local), "the sidecar stays for the resume")
	require.True(t, api.HasResumableDownload("big.bin"))
}

// A file of another size is pulled, never answered with its path.
func TestSaveFile_SizeMismatchIsNotReportedSaved(t *testing.T) {
	size := 8 << 20
	api, local := newSaveFileAPI(t, "big.bin", size)
	require.NoError(t, os.WriteFile(local, []byte("an older, shorter version"), 0o644))

	_, err := api.SaveFile("big.bin")
	require.ErrorIs(t, err, common.ErrInvalidSession, "a pull was attempted")
}
