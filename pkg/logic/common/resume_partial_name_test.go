// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The reconnect auto-resume names a partial download the way the peer shares it,
// ABOUTME: on Windows too, and never deletes a partial file or its sidecar.

package common

import (
	"os"
	"path/filepath"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The Windows case runs on every platform: the separator is an argument. A name
// that keeps its backslash (`\big.bin`) is one the peer does not find.
func TestPartialRemoteName(t *testing.T) {
	type partialCase struct {
		save, local, sep string
		want             string
		under            bool
	}
	cases := []partialCase{
		{`C:\Users\bob\save`, `C:\Users\bob\save\big.bin`, `\`, "big.bin", true},
		{`C:\Users\bob\save`, `C:\Users\bob\save\trip\day1.jpg`, `\`, "trip/day1.jpg", true},
		{`C:\Users\bob\save\`, `C:\Users\bob\save\big.bin`, `\`, "big.bin", true},
		{`C:\`, `C:\big.bin`, `\`, "big.bin", true},
		{`C:\Users\bob\save`, `C:\Users\bob\Downloads\KeibiDrop\big.bin`, `\`, "", false},
		{`C:\Users\bob\save`, `C:\Users\bob\save-old\big.bin`, `\`, "", false},
		{`C:\Users\bob\save`, `C:\Users\bob\save`, `\`, "", false},
		{"/home/bob/save", "/home/bob/save/big.bin", "/", "big.bin", true},
		{"/home/bob/save", "/home/bob/save/trip/day1.jpg", "/", "trip/day1.jpg", true},
		{"/home/bob/save", "/home/bob/Downloads/KeibiDrop/big.bin", "/", "", false},
		{"/home/bob/save", "/home/bob/save-old/big.bin", "/", "", false},
		{"/home/bob/save", "/home/bob/save", "/", "", false},
		{"", "/home/bob/save/big.bin", "/", "", false},
	}
	testkit.RunTable(t, cases, func(c partialCase) string { return c.local + " under " + c.save },
		func(t *testing.T, c partialCase) error {
			got, under := partialRemoteName(c.save, c.local, c.sep)
			require.Equal(t, c.under, under, "%q under %q", c.local, c.save)
			require.Equal(t, c.want, got, "%q under %q", c.local, c.save)
			return nil
		})
}

// registerPartial writes a partial of data with its first chunk present
// at dst and registers it for the test peer, as a cut pull leaves it.
func registerPartial(t *testing.T, kd *KeibiDrop, dst string, data []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
	writePartial(t, dst, data, 1)
	tag := kd.dlRegistry.peerTag("test-peer", kd.registryKey)
	kd.dlRegistry.Register(filesystem.BitmapPath(dst), tag)
}

func requireKept(t *testing.T, kd *KeibiDrop, dst string, size int) {
	t.Helper()
	info, err := os.Stat(dst)
	require.NoError(t, err, "the partial file is kept")
	require.EqualValues(t, size, info.Size())
	bm := loadSidecar(t, dst, size)
	require.Equal(t, 1, bm.Have(), "the sidecar is kept as it was")
	require.True(t, kd.dlRegistry.Has(filesystem.BitmapPath(dst)), "the registry entry is kept")
}

// The peer answers "not found" (its announce has not arrived, or it no longer
// shares the file): the partial, its sidecar and the registry entry stay.
func TestResumePartialDownloads_NotFoundKeepsThePartialAndItsSidecar(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(_ int, _ uint64) ([]*bindings.StreamFileResponse, error) {
		return nil, status.Error(codes.NotFound, "file not found")
	}}
	kd, dst, _ := newPullTestKD(t, cli, "big.bin", len(data))
	delete(kd.SyncTracker.RemoteFiles, "big.bin") // the announce has not arrived
	registerPartial(t, kd, dst, data)

	kd.resumePartialDownloads(kd.logger)

	requireKept(t, kd, dst, len(data))
	require.Equal(t, []uint64{uint64(config.BlockSize)}, cli.startOffsets(), "it asked the peer for the file by its name")
}

// The same auto-resume with a peer that has the file resumes from the sidecar
// and completes, with the platform's separator.
func TestResumePartialDownloads_ResumesFromTheSidecar(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: serveAll(data)}
	kd, dst, _ := newPullTestKD(t, cli, "big.bin", len(data))
	delete(kd.SyncTracker.RemoteFiles, "big.bin")
	registerPartial(t, kd, dst, data)

	kd.resumePartialDownloads(kd.logger)

	requireComplete(t, kd, "big.bin", dst, data)
	require.Equal(t, []uint64{uint64(config.BlockSize)}, cli.startOffsets())
}

// A partial joined with a separator the platform does not use (a Windows
// path read on this Mac) is not under the save folder: it is left alone,
// never deleted, and the peer is not asked for a name with a backslash.
func TestResumePartialDownloads_BackslashPathIsLeftAlone(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(_ int, _ uint64) ([]*bindings.StreamFileResponse, error) {
		return nil, status.Error(codes.NotFound, "file not found")
	}}
	kd, _, _ := newPullTestKD(t, cli, "big.bin", len(data))
	if filepath.Separator == '\\' {
		t.Skip("on Windows the backslash is the separator; TestResumePartialDownloads_ResumesFromTheSidecar covers it")
	}
	delete(kd.SyncTracker.RemoteFiles, "big.bin")
	dst := kd.ToSave + `\big.bin`
	registerPartial(t, kd, dst, data)

	kd.resumePartialDownloads(kd.logger)

	requireKept(t, kd, dst, len(data))
	require.Empty(t, cli.startOffsets(), "the peer was not asked")
	_, listed := kd.SyncTracker.RemoteFiles[`\big.bin`]
	require.False(t, listed, "no entry under a name the peer never shared")
}

// An inbox entry (a pull outside the save folder) has no name this side can
// derive: the offer that pulled it resumes it. The auto-resume leaves it, its
// sidecar and its registry entry alone and lists nothing for it.
func TestResumePartialDownloads_LeavesAPullOutsideTheSaveFolderToItsOffer(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: serveAll(data)}
	kd, _, _ := newPullTestKD(t, cli, "big.bin", len(data))
	delete(kd.SyncTracker.RemoteFiles, "big.bin")
	inbox := filepath.Join(t.TempDir(), "Downloads", "KeibiDrop")
	dst := filepath.Join(inbox, "big.bin")
	registerPartial(t, kd, dst, data)

	kd.resumePartialDownloads(kd.logger)

	requireKept(t, kd, dst, len(data))
	require.Empty(t, cli.startOffsets(), "the peer was not asked")
	require.Empty(t, kd.SyncTracker.RemoteFiles, "no entry for a path")
}
