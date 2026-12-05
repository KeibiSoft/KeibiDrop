// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: StreamFile aborts when the file shrinks under it, instead of sending a short
// ABOUTME: frame and a clean end that a receiver reads as a complete file.

//go:build !android

package service

import (
	"os"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// truncatingStream records frames like testkit.Stream and truncates the file
// to `to` bytes right after the first frame went out.
type truncatingStream struct {
	testkit.Stream[struct{}, *bindings.StreamFileResponse]
	path string
	to   int64
}

func (s *truncatingStream) Send(resp *bindings.StreamFileResponse) error {
	if err := s.Stream.Send(resp); err != nil {
		return err
	}
	if len(s.Sent) == 1 {
		return os.Truncate(s.path, s.to)
	}
	return nil
}

// nineMiBSvc serves a 9 MiB file: two full chunks and a 1 MiB tail.
func nineMiBSvc(t *testing.T) (*KeibidropServiceImpl, string) {
	t.Helper()
	path := t.TempDir() + "/nine.bin"
	require.NoError(t, os.WriteFile(path, make([]byte, 9<<20), 0o644))
	return newTestSvc(t, path, "nine.bin"), path
}

func requireAborted(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.Aborted, st.Code())
	assert.Equal(t, "file changed while it was being sent", st.Message())
}

func TestStreamFile_ShrinkMidStreamIsAborted(t *testing.T) {
	svc, path := nineMiBSvc(t)
	stream := &truncatingStream{path: path, to: 5 << 20}
	err := svc.StreamFile(&bindings.StreamFileRequest{Path: "nine.bin"}, stream)
	requireAborted(t, err)
	assert.Len(t, stream.Sent, 1, "the short frame is not sent")
}

func TestStreamFile_ShrinkToChunkBoundaryIsAborted(t *testing.T) {
	svc, path := nineMiBSvc(t)
	stream := &truncatingStream{path: path, to: int64(config.BlockSize)}
	err := svc.StreamFile(&bindings.StreamFileRequest{Path: "nine.bin"}, stream)
	requireAborted(t, err)
	assert.Len(t, stream.Sent, 1, "a read of zero bytes inside the size is a shrink, not an end")
}

func TestStreamFile_UnchangedFileStreamsAllFrames(t *testing.T) {
	svc, _ := nineMiBSvc(t)
	stream := &testkit.Stream[struct{}, *bindings.StreamFileResponse]{}
	err := svc.StreamFile(&bindings.StreamFileRequest{Path: "nine.bin"}, stream)
	require.NoError(t, err)
	require.Len(t, stream.Sent, 3)
	assert.EqualValues(t, 0, stream.Sent[0].Offset)
	assert.EqualValues(t, config.BlockSize, stream.Sent[1].Offset)
	assert.EqualValues(t, 2*config.BlockSize, stream.Sent[2].Offset)
}
