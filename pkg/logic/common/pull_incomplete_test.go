// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: A pull reports success only when every announced chunk arrived whole: a stream
// ABOUTME: that ends early keeps its sidecar, and the sidecar is on disk from
// ABOUTME: the first frame, so a kill never leaves a full-size file that reads as saved.

package common

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// scriptedStreamCli answers StreamFile from a script per call: the frames for
// the requested offset, then the error the stream ends with (nil is a clean
// end). It records every start offset; other RPCs panic.
type scriptedStreamCli struct {
	bindings.KeibiServiceClient
	script func(call int, start uint64) ([]*bindings.StreamFileResponse, error)
	hold   chan struct{} // when set, every Recv waits for it, or for the stream's context
	opened chan struct{} // when set, closed as the first stream opens
	once   sync.Once
	mu     sync.Mutex
	starts []uint64
}

func (c *scriptedStreamCli) StreamFile(ctx context.Context, req *bindings.StreamFileRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[bindings.StreamFileResponse], error) {
	c.mu.Lock()
	call := len(c.starts)
	c.starts = append(c.starts, req.StartOffset)
	c.mu.Unlock()
	frames, end := c.script(call, req.StartOffset)
	if c.opened != nil {
		c.once.Do(func() { close(c.opened) })
	}
	return &scriptedStream{ctx: ctx, frames: frames, end: end, hold: c.hold}, nil
}

func (c *scriptedStreamCli) startOffsets() []uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uint64(nil), c.starts...)
}

type scriptedStream struct {
	grpc.ClientStream
	ctx    context.Context
	frames []*bindings.StreamFileResponse
	end    error
	hold   chan struct{}
	i      int
}

func (s *scriptedStream) Recv() (*bindings.StreamFileResponse, error) {
	if s.hold != nil {
		select {
		case <-s.hold:
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	}
	if s.i < len(s.frames) {
		f := s.frames[s.i]
		s.i++
		return f, nil
	}
	if s.end != nil {
		return nil, s.end
	}
	return nil, io.EOF
}

// tenMiB returns 10 MiB with no zero byte: two full 4 MiB chunks and a half
// one.
func tenMiB() []byte {
	n := 10 << 20
	return bytes.Repeat([]byte("alice to bob, payload 123 "), n/26+1)[:n]
}

// framesOf cuts [from, to) of data into frames of BlockSize, the last one
// shorter when to is not on a chunk boundary, as a sender streams them.
func framesOf(data []byte, from, to uint64) []*bindings.StreamFileResponse {
	var out []*bindings.StreamFileResponse
	for off := from; off < to; off += uint64(config.BlockSize) {
		end := min(off+uint64(config.BlockSize), to)
		out = append(out, &bindings.StreamFileResponse{Data: data[off:end], Offset: off, TotalSize: uint64(len(data))})
	}
	return out
}

// serveAll is the script of a sender whose file did not change.
func serveAll(data []byte) func(int, uint64) ([]*bindings.StreamFileResponse, error) {
	return func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		return framesOf(data, start, uint64(len(data))), nil
	}
}

func loadSidecar(t *testing.T, dst string, size int) *filesystem.ChunkBitmap {
	t.Helper()
	bm, err := filesystem.LoadChunkBitmap(filesystem.BitmapPath(dst), int64(size))
	require.NoError(t, err, "the sidecar loads")
	return bm
}

// requireIncomplete pins what every incomplete pull leaves behind: the error,
// the partial file at the announced size, its sidecar with `have` chunks, the
// registry entry, and no local file recorded as saved.
func requireIncomplete(t *testing.T, kd *KeibiDrop, name, dst string, size, have int, err error) {
	t.Helper()
	require.ErrorIs(t, err, ErrIncompleteTransfer)
	info, statErr := os.Stat(dst)
	require.NoError(t, statErr, "the partial file stays")
	require.EqualValues(t, size, info.Size(), "the partial file keeps the announced size")
	bm := loadSidecar(t, dst, size)
	require.Equal(t, have, bm.Have(), "chunks marked present")
	require.False(t, bm.IsComplete())
	require.True(t, kd.dlRegistry.Has(filesystem.BitmapPath(dst)), "the registry keeps the pull for the auto-resume")
	kd.SyncTracker.LocalFilesMu.RLock()
	_, saved := kd.SyncTracker.LocalFiles[name]
	kd.SyncTracker.LocalFilesMu.RUnlock()
	require.False(t, saved, "an incomplete pull is not recorded as a local file")
	require.True(t, kd.PartialDownload(dst))
}

// requireComplete pins what a complete pull leaves: the bytes, no sidecar, no
// registry entry, and the local file recorded.
func requireComplete(t *testing.T, kd *KeibiDrop, name, dst string, want []byte) {
	t.Helper()
	requireFileEquals(t, dst, want)
	require.NoFileExists(t, filesystem.BitmapPath(dst), "the sidecar is gone")
	require.False(t, kd.dlRegistry.Has(filesystem.BitmapPath(dst)), "the registry entry is gone")
	kd.SyncTracker.LocalFilesMu.RLock()
	_, saved := kd.SyncTracker.LocalFiles[name]
	kd.SyncTracker.LocalFilesMu.RUnlock()
	require.True(t, saved, "the complete pull is recorded as a local file")
	require.False(t, kd.PartialDownload(dst))
}

func TestPullFile_FullStreamSucceedsAndRemovesSidecar(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: serveAll(data)}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	require.NoError(t, kd.PullFile("f.bin", dst))
	requireComplete(t, kd, "f.bin", dst, data)
	require.Equal(t, []uint64{0}, cli.startOffsets())
}

// A sender whose file shrank to one chunk ends the stream cleanly after that
// chunk. The receiver must keep the sidecar and report the pull incomplete.
func TestPullFile_CleanEOFMissingChunksIsIncomplete(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		return framesOf(data, start, uint64(config.BlockSize)), nil
	}}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	err := kd.PullFile("f.bin", dst)
	requireIncomplete(t, kd, "f.bin", dst, len(data), 1, err)
}

// 10 MiB announced, 9 MiB sent: the last frame carries 1 MiB where the chunk
// wants 2 MiB. Only the two full chunks count.
func TestPullFile_ShortLastChunkFrameIsIncomplete(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		return framesOf(data, start, 9<<20), nil
	}}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	err := kd.PullFile("f.bin", dst)
	requireIncomplete(t, kd, "f.bin", dst, len(data), 2, err)
}

// A short frame in the middle of the file: the chunk before it counts, the
// short one and everything after it do not.
func TestPullFile_ShortMiddleFrameIsIncomplete(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		frames := framesOf(data, start, uint64(len(data)))
		frames[1].Data = frames[1].Data[:1<<20]
		return frames, nil
	}}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	err := kd.PullFile("f.bin", dst)
	requireIncomplete(t, kd, "f.bin", dst, len(data), 1, err)
}

// A frame that does not start on a chunk boundary marks nothing.
func TestPullFile_UnalignedOffsetIsIncomplete(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(_ int, _ uint64) ([]*bindings.StreamFileResponse, error) {
		return []*bindings.StreamFileResponse{{Data: data[100 : 100+config.BlockSize], Offset: 100, TotalSize: uint64(len(data))}}, nil
	}}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	err := kd.PullFile("f.bin", dst)
	requireIncomplete(t, kd, "f.bin", dst, len(data), 0, err)
}

// The sender aborts the stream when its file shrinks under it. The sidecar is
// on disk although fewer than 25 frames were written.
func TestPullFile_AbortedMidStreamIsIncomplete(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		return framesOf(data, start, uint64(config.BlockSize)), status.Error(codes.Aborted, "file changed while it was being sent")
	}}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	err := kd.PullFile("f.bin", dst)
	requireIncomplete(t, kd, "f.bin", dst, len(data), 1, err)
}

// A resume whose start offset is past a file that shrank before: the sender
// answers OutOfRange; the partial and its sidecar stay as they were.
func TestPullFile_OutOfRangeOnResumeIsIncomplete(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		return nil, status.Errorf(codes.OutOfRange, "start_offset %d exceeds file size %d", start, 3<<20)
	}}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	writePartial(t, dst, data, 1)
	err := kd.PullFile("f.bin", dst)
	requireIncomplete(t, kd, "f.bin", dst, len(data), 1, err)
	require.Equal(t, []uint64{uint64(config.BlockSize)}, cli.startOffsets(), "the resume asked from the first missing chunk")
}

// writePartial writes data's first `have` chunks into dst at the full size
// (zeros after them) and a sidecar that marks those chunks present.
func writePartial(t *testing.T, dst string, data []byte, have int) {
	t.Helper()
	partial := make([]byte, len(data))
	copy(partial, data[:have*config.BlockSize])
	require.NoError(t, os.WriteFile(dst, partial, 0o644))
	bm := filesystem.NewChunkBitmapWithSize(int64(len(data)), config.BlockSize)
	for i := 0; i < have; i++ {
		bm.Set(i)
	}
	require.NoError(t, bm.Save(filesystem.BitmapPath(dst)))
}

// A sidecar the Teleport path wrote (512 KiB chunks) beside a file at the
// announced size: the pull starts fresh instead of streaming to offsets of
// the wrong unit.
func TestPullFile_SidecarWithOtherChunkSizeStartsFresh(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: serveAll(data)}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	require.NoError(t, os.WriteFile(dst, make([]byte, len(data)), 0o644))
	bm := filesystem.NewChunkBitmapWithSize(int64(len(data)), 512<<10)
	bm.Set(0)
	bm.Set(1)
	require.NoError(t, bm.Save(filesystem.BitmapPath(dst)))
	require.NoError(t, kd.PullFile("f.bin", dst))
	requireComplete(t, kd, "f.bin", dst, data)
	require.Equal(t, []uint64{0}, cli.startOffsets(), "the pull started from zero")
}

// An incomplete pull, then the sender has the whole file again: the second
// pull resumes at the first missing chunk and completes.
func TestPullFile_IncompleteThenRetryResumesAndCompletes(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: func(call int, start uint64) ([]*bindings.StreamFileResponse, error) {
		if call == 0 {
			return framesOf(data, start, uint64(config.BlockSize)), nil
		}
		return framesOf(data, start, uint64(len(data))), nil
	}}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	err := kd.PullFile("f.bin", dst)
	requireIncomplete(t, kd, "f.bin", dst, len(data), 1, err)
	require.NoError(t, kd.PullFile("f.bin", dst))
	requireComplete(t, kd, "f.bin", dst, data)
	require.Equal(t, []uint64{0, uint64(config.BlockSize)}, cli.startOffsets())
}

// A source that grew sends frames past the announced size; they keep their
// old handling and the pull of the announced bytes succeeds.
func TestPullFile_GrownSourceFramesPastAnnouncedSizeStillSucceed(t *testing.T) {
	data := tenMiB()
	extra := bytes.Repeat([]byte("grew"), 1<<18)
	cli := &scriptedStreamCli{script: func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		frames := framesOf(data, start, uint64(len(data)))
		frames = append(frames, &bindings.StreamFileResponse{Data: extra, Offset: uint64(len(data)), TotalSize: uint64(len(data) + len(extra))})
		return frames, nil
	}}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	require.NoError(t, kd.PullFile("f.bin", dst))
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.True(t, bytes.Equal(got[:len(data)], data), "the announced bytes are there")
	require.NoFileExists(t, filesystem.BitmapPath(dst))
}

func TestPullFile_ZeroByteFileStillSucceeds(t *testing.T) {
	cli := &scriptedStreamCli{script: serveAll(nil)}
	kd, dst, _ := newPullTestKD(t, cli, "empty.bin", 0)
	require.NoError(t, kd.PullFile("empty.bin", dst))
	requireComplete(t, kd, "empty.bin", dst, nil)
	require.Empty(t, cli.startOffsets(), "nothing to stream")
}

// A cancel mid-stream is a pause, not an incomplete transfer: the sidecar
// stays and the error says paused.
func TestPullFile_CancelMidStreamStaysPaused(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: serveAll(data), hold: make(chan struct{}), opened: make(chan struct{})}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	join := testkit.Go(func() error { return kd.PullFile("f.bin", dst) })
	<-cli.opened
	testkit.Eventually(t, 5*time.Second, time.Millisecond, func() bool { return kd.CancelDownload("f.bin") == nil }, "the download is registered")
	err := join()
	require.ErrorIs(t, err, ErrDownloadPaused)
	bm := loadSidecar(t, dst, len(data))
	require.Equal(t, 0, bm.Have())
	require.True(t, kd.dlRegistry.Has(filesystem.BitmapPath(dst)))
}

// The sidecar is on disk before the first frame arrives, so a kill at any point
// leaves a file that every Save path reads as partial.
func TestPullFile_SidecarExistsBeforeTheFirstFrame(t *testing.T) {
	data := tenMiB()
	cli := &scriptedStreamCli{script: serveAll(data), hold: make(chan struct{}), opened: make(chan struct{})}
	kd, dst, _ := newPullTestKD(t, cli, "f.bin", len(data))
	join := testkit.Go(func() error { return kd.PullFile("f.bin", dst) })
	<-cli.opened

	bm := loadSidecar(t, dst, len(data))
	require.Equal(t, 0, bm.Have(), "no frame yet")
	require.Equal(t, 3, bm.Total())
	require.Equal(t, config.BlockSize, bm.ChunkSizeBytes())
	info, err := os.Stat(dst)
	require.NoError(t, err)
	require.EqualValues(t, len(data), info.Size(), "pre-allocated to the announced size")
	require.True(t, kd.PartialDownload(dst))

	close(cli.hold)
	require.NoError(t, join())
	requireComplete(t, kd, "f.bin", dst, data)
}

// A sidecar removed by hand or by an app's cleanup leaves the registry entry,
// and the file still reads as partial.
func TestPartialDownload_RegistryEntryWithoutSidecar(t *testing.T) {
	kd := newBareKD()
	kd.dlRegistry = newDownloadRegistry("", nil)
	dst := filepath.Join(t.TempDir(), "f.bin")
	require.NoError(t, os.WriteFile(dst, []byte("full size, no sidecar"), 0o644))
	require.False(t, kd.PartialDownload(dst), "nothing says this file is partial")
	kd.dlRegistry.Register(filesystem.BitmapPath(dst), [16]byte{1})
	require.True(t, kd.PartialDownload(dst), "the registry says the pull did not finish")
	kd.dlRegistry.Unregister(filesystem.BitmapPath(dst))
	require.False(t, kd.PartialDownload(dst))
	kd.dlRegistry = nil
	require.NoError(t, os.WriteFile(filesystem.BitmapPath(dst), []byte("x"), 0o644))
	require.True(t, kd.PartialDownload(dst), "a sidecar alone says it too, with no registry")
}

// The error's text reaches people as it is. It must read as a sentence and
// carry none of the substrings the kd and kdmcp classifiers map to another
// code; "not found" would also have made the auto-resume delete the file.
func TestErrIncompleteTransfer_TextIsFriendly(t *testing.T) {
	msg := ErrIncompleteTransfer.Error()
	require.Equal(t, strings.ToLower(msg), msg, "lower case")
	require.False(t, strings.HasSuffix(msg, ".") || strings.HasSuffix(msg, "!"), "no trailing punctuation")
	for _, s := range []string{
		"no such file", "not found", "not shared", "no active download", "enoent",
		"already in progress", "already running", "timeout", "deadline exceeded",
		"invalid", "not connected", "session not established", "nil pointer",
		"daemon not running", "unknown command", "unknown show target", "usage:",
		"mismatch", "refused", "notfound",
	} {
		require.NotContains(t, msg, s)
	}
}
