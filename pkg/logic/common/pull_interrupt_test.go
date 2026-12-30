// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
// ABOUTME: Guards two download behaviours after an interruption: a killed pull must not leave a
// ABOUTME: full-size file without a chunk map, and a download the user paused must stay paused on reconnect.

package common

import (
	"context"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// servingCli serves every requested StreamFile to the end and counts the
// streams opened.
type servingCli struct {
	bindings.KeibiServiceClient
	data    []byte
	streams atomic.Int32
}

func (c *servingCli) StreamFile(ctx context.Context, req *bindings.StreamFileRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[bindings.StreamFileResponse], error) {
	c.streams.Add(1)
	return &servingStream{data: c.data, offset: req.StartOffset}, nil
}

type servingStream struct {
	grpc.ClientStream
	data   []byte
	offset uint64
}

func (s *servingStream) Recv() (*bindings.StreamFileResponse, error) {
	if s.offset >= uint64(len(s.data)) {
		return nil, io.EOF
	}
	end := min(s.offset+uint64(config.BlockSize), uint64(len(s.data)))
	resp := &bindings.StreamFileResponse{Data: s.data[s.offset:end], Offset: s.offset}
	s.offset = end
	return resp, nil
}

// TestPull_WindowBeforeFirstSidecarLeavesNoFullSizeFileWithoutChunkMap: a kill
// between the full-size pre-allocation and the first .kdbitmap must not leave a
// file that SaveFile reads as saved.
func TestPull_WindowBeforeFirstSidecarLeavesNoFullSizeFileWithoutChunkMap(t *testing.T) {
	data := twoChunks()
	cli := &fakeStreamCli{data: data, release: make(chan struct{})}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	join := startHeldPull(t, kd, "f.bin", dst) // the pull is held after its first chunk: the kill window

	info, err := os.Stat(dst)
	require.NoError(t, err)
	_, sidecarErr := os.Stat(filesystem.BitmapPath(dst))
	fullSizeNoMap := info.Size() == int64(len(data)) && os.IsNotExist(sidecarErr)

	close(cli.release)
	require.NoError(t, join())
	require.False(t, fullSizeNoMap, "mid-pull the destination is full size (%d bytes) with no .kdbitmap: a kill here is read as a finished file", info.Size())
}

// TestPull_UserPausedDownloadIsNotResumedOnReconnect: CancelDownload is the
// user's pause. The reconnect path (resumePartialDownloads) must not pull that
// file again until the user asks.
func TestPull_UserPausedDownloadIsNotResumedOnReconnect(t *testing.T) {
	data := twoChunks()
	cli := &fakeStreamCli{data: data, release: make(chan struct{})}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	join := startHeldPull(t, kd, "f.bin", dst)

	require.NoError(t, kd.CancelDownload("f.bin"))
	require.ErrorIs(t, join(), ErrDownloadPaused)
	before, err := os.ReadFile(dst)
	require.NoError(t, err)

	// The link comes back: the peer now serves the whole file.
	serve := &servingCli{data: data}
	kd.mu.Lock()
	kd.session = &session.Session{GRPCClient: serve, ExpectedPeerFingerprint: "test-peer"}
	kd.mu.Unlock()
	testkit.Within(5*time.Second, "the reconnect auto-resume", func() error {
		kd.resumePartialDownloads(kd.logger)
		return nil
	})

	after, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.EqualValues(t, 0, serve.streams.Load(), "the reconnect re-opened a stream for a download the user paused")
	require.Equal(t, before, after, "bytes of a paused download changed after the reconnect")
}

// TestPull_KilledPullIsRecoveredByAutoResumeWithCorrectBytes: a killed pull
// stays in the registry, and the reconnect path pulls the whole file again,
// ending with the source bytes.
func TestPull_KilledPullIsRecoveredByAutoResumeWithCorrectBytes(t *testing.T) {
	data := twoChunks()
	cli := &fakeStreamCli{data: data, release: make(chan struct{})}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	join := startHeldPull(t, kd, "f.bin", dst)

	snap, err := os.ReadFile(dst) // disk state at the kill instant
	require.NoError(t, err)
	require.NoError(t, kd.CancelDownload("f.bin"))
	require.ErrorIs(t, join(), ErrDownloadPaused)
	// A kill writes nothing on the way out: restore the snapshot and drop the
	// sidecar the pause saved.
	require.NoError(t, os.WriteFile(dst, snap, 0o644))
	require.NoError(t, os.Remove(filesystem.BitmapPath(dst)))
	// The registry entry was written when the pull started and survives a kill.
	kd.dlRegistry.Register(filesystem.BitmapPath(dst), kd.dlRegistry.peerTag("test-peer", kd.registryKey))

	serve := &servingCli{data: data}
	kd.mu.Lock()
	kd.session = &session.Session{GRPCClient: serve, ExpectedPeerFingerprint: "test-peer"}
	kd.mu.Unlock()
	kd.resumePartialDownloads(kd.logger)

	requireFileEquals(t, dst, data)
	require.EqualValues(t, 1, serve.streams.Load())
}
