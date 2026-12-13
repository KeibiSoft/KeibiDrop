// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/stretchr/testify/require"
)

// A friend's REMOVE of a partly fetched file takes its sidecar along, as the
// local unlink does.
func TestRemoveFile_FuseMode_DropsSidecar(t *testing.T) {
	svc, _, tmpDir := newFuseServiceForRemoveTests(t)
	shortRemoveBuffers(t)
	cachePath := filepath.Join(tmpDir, "part.bin")
	sidecar := filesystem.BitmapPath(cachePath)
	require.NoError(t, os.WriteFile(cachePath, make([]byte, 64<<10), 0o644)) // a partial fetch
	require.NoError(t, os.WriteFile(sidecar, []byte("chunk state"), 0o600))

	_, err := svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_ADD_FILE, Path: "/part.bin", Name: "part.bin",
		Attr: &bindings.Attr{Size: 4 << 20, ModificationTime: 1000000, Mode: 0o644},
	})
	require.NoError(t, err)
	past := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(cachePath, past, past)) // the copy predates the REMOVE arming
	_, err = svc.Notify(context.Background(), &bindings.NotifyRequest{
		Type: bindings.NotifyType_REMOVE_FILE, Path: "/part.bin",
	})
	require.NoError(t, err)

	testkit.Eventually(t, 5*time.Second, 2*time.Millisecond, func() bool {
		_, cacheErr := os.Stat(cachePath)
		_, sidecarErr := os.Stat(sidecar)
		return os.IsNotExist(cacheErr) && os.IsNotExist(sidecarErr)
	}, "a friend's REMOVE must remove the cache file and its sidecar")
}
