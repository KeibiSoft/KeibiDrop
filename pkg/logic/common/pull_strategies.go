// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
package common

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pullStreamFile downloads via the server-streaming StreamFile RPC. The server pushes
// all chunks after one request, with no per-chunk round trip. Resume starts at the
// first incomplete chunk because no-FUSE downloads are contiguous.
func (kd *KeibiDrop) pullStreamFile(
	ctx context.Context,
	bitmap *filesystem.ChunkBitmap,
	f *os.File,
	relPath string,
	fileSize uint64,
	blockSize int,
	bitmapPath string,
	logger *slog.Logger,
) error {
	// Snapshot the client under kd.mu. Teardown can nil kd.session concurrently.
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil || s.GRPCClient == nil {
		return ErrInvalidSession
	}
	client := s.GRPCClient

	first := bitmap.NextMissing(0)
	if first < 0 {
		return nil
	}
	startOffset := uint64(first) * uint64(blockSize)
	if startOffset >= fileSize {
		return nil
	}

	stream, err := client.StreamFile(ctx, &bindings.StreamFileRequest{
		Path:        relPath,
		StartOffset: startOffset,
	})
	if err != nil {
		return fmt.Errorf("open stream: %w", err)
	}

	var chunksWritten atomic.Int32
	for {
		resp, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				break
			}
			if ctx.Err() == context.Canceled {
				_ = bitmap.Save(bitmapPath)
				logger.Info("Download paused", "progress", bitmap.Progress())
				return ErrDownloadPaused
			}
			_ = bitmap.Save(bitmapPath)
			// The sender aborts a stream when the file shrinks under it and
			// refuses a resume offset past a shrunk file. Both mean the
			// announced bytes are gone, not a link fault.
			if c := status.Code(err); c == codes.Aborted || c == codes.OutOfRange {
				logger.Warn("Download incomplete, the source changed (partial state preserved)", "rpc", err, "progress", bitmap.Progress())
				return ErrIncompleteTransfer
			}
			logger.Error("Download failed (partial state preserved)", "error", err, "progress", bitmap.Progress())
			return err
		}

		// Packed frames become the bytes the checks below read.
		data, err := codec.Unpack(resp.Data, resp.Frames)
		if err != nil {
			_ = bitmap.Save(bitmapPath)
			logger.Error("Download failed, a frame did not unpack (partial state preserved)", "offset", resp.Offset, "error", err, "progress", bitmap.Progress())
			return err
		}

		// A frame inside the announced size must fill its chunk or the file's
		// tail: a short frame comes from a file that shrank under the sender.
		// Frames at or past the announced size come from a source that grew.
		if resp.Offset < fileSize {
			want := uint64(blockSize)
			if resp.Offset+want > fileSize {
				want = fileSize - resp.Offset
			}
			if resp.Offset%uint64(blockSize) != 0 || uint64(len(data)) < want {
				_ = bitmap.Save(bitmapPath)
				logger.Warn("Download incomplete, a frame did not fill its chunk (partial state preserved)",
					"offset", resp.Offset, "bytes", len(data), "want", want, "progress", bitmap.Progress())
				return ErrIncompleteTransfer
			}
		}

		if _, err := f.WriteAt(data, int64(resp.Offset)); err != nil {
			return fmt.Errorf("write at %d: %w", resp.Offset, err)
		}

		chunkIdx := int(resp.Offset / uint64(blockSize))
		bitmap.Set(chunkIdx)

		if chunksWritten.Add(1)%25 == 0 {
			_ = bitmap.Save(bitmapPath)
		}
	}
	return nil
}

// pullParallelRead downloads via N parallel bidirectional Read streams. Each worker
// owns an interleaved shard of chunk indices. Interleaved shards saturate the link
// and keep per-stream ordering, which gRPC requires.
//
//nolint:unused // kept as alternative strategy for high-latency links
func (kd *KeibiDrop) pullParallelRead(
	ctx context.Context,
	cancel context.CancelFunc,
	bitmap *filesystem.ChunkBitmap,
	f *os.File,
	relPath string,
	fileSize uint64,
	blockSize int,
	bitmapPath string,
	logger *slog.Logger,
) error {
	totalChunks := bitmap.Total()
	nWorkers := filesystem.StreamPoolSize
	if totalChunks < nWorkers {
		nWorkers = totalChunks
	}

	// Snapshot the client under kd.mu before the workers start. Teardown can nil
	// kd.session mid-transfer, and the workers must not read it again.
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil || s.GRPCClient == nil {
		return ErrInvalidSession
	}
	client := s.GRPCClient

	var wg sync.WaitGroup
	errCh := make(chan error, nWorkers)
	var chunksWritten atomic.Int32

	for w := 0; w < nWorkers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()

			stream, err := client.Read(ctx)
			if err != nil {
				errCh <- fmt.Errorf("worker %d: open stream: %w", workerID, err)
				cancel()
				return
			}
			defer stream.CloseSend()

			for i := workerID; i < totalChunks; i += nWorkers {
				if bitmap.Has(i) {
					continue
				}

				offset := uint64(i) * uint64(blockSize)
				size := uint64(blockSize)
				if offset+size > fileSize {
					size = fileSize - offset
				}

				if err := stream.Send(&bindings.ReadRequest{
					Handle: 0,
					Path:   relPath,
					Offset: offset,
					Size:   uint32(size), // #nosec G115 -- size is bounded by blockSize
				}); err != nil {
					errCh <- fmt.Errorf("worker %d: send chunk %d: %w", workerID, i, err)
					cancel()
					return
				}

				resp, err := stream.Recv()
				if err != nil {
					errCh <- fmt.Errorf("worker %d: recv chunk %d: %w", workerID, i, err)
					cancel()
					return
				}
				data, err := codec.Unpack(resp.Data, resp.Frames)
				if err != nil {
					errCh <- fmt.Errorf("worker %d: unpack chunk %d: %w", workerID, i, err)
					cancel()
					return
				}

				if uint64(len(data)) != size {
					errCh <- fmt.Errorf("worker %d: chunk %d: got %d bytes, expected %d", workerID, i, len(data), size)
					cancel()
					return
				}

				if _, err := f.WriteAt(data, int64(offset)); err != nil {
					errCh <- fmt.Errorf("worker %d: write chunk %d: %w", workerID, i, err)
					cancel()
					return
				}

				bitmap.Set(i)

				if chunksWritten.Add(1)%25 == 0 {
					_ = bitmap.Save(bitmapPath)
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	if err := <-errCh; err != nil {
		_ = bitmap.Save(bitmapPath)
		if ctx.Err() == context.Canceled {
			logger.Info("Download paused", "progress", bitmap.Progress())
			return ErrDownloadPaused
		}
		logger.Error("Download failed (partial state preserved)", "error", err, "progress", bitmap.Progress())
		return err
	}
	return nil
}
