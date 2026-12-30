// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"context"
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// Timeout is the peer-join wait budget in seconds: 10 minutes minus a 5s
// margin, matching the relay registration TTL.
const Timeout = 10*60 - 5

// bridgeRoundWait bounds one round's wait for a joiner on the bridge. It matches the
// direct accept window, so a round is the same length whichever path it takes.
var bridgeRoundWait = seam.New(15 * time.Second) // The round tests shrink it.

// joinBridgeWait bounds the joiner's wait for the creator's hello on its bridge
// leg. A creator with an open inbound accepts our direct dial, then dials our
// listener for the full DirectDialTimeout before it takes the bridge, because a
// direct handshake carries no reachability verdict. It can also still be inside
// one direct accept window when we arrive. The window covers both, with margin.
var joinBridgeWait = 2 * (session.DirectDialTimeout + bridgeRoundWait.Load())

// dropOutboundConn closes a completed outbound conn and forgets it. Every LAN bail-out
// needs this: the outbound handshake has already succeeded by then, and ResetOutboundCrypto
// only wipes the keys, so without it the conn is stranded when we fall through to
// direct or bridge.
func (kd *KeibiDrop) dropOutboundConn() {
	if c := kd.session.OutboundConn(); c != nil {
		c.Close()
		kd.session.SetOutboundConn(nil)
	}
}

// rpcSession returns the session a file operation may use, or nil. It reads
// kd.session under kd.mu, which the run loop holds when it nils the session.
func (kd *KeibiDrop) rpcSession() *session.Session {
	kd.mu.Lock()
	s := kd.session
	ready := s != nil && s.GRPCClient != nil // set under kd.mu by connectGRPCClientWithRetry
	kd.mu.Unlock()
	if !ready {
		return nil
	}
	return s
}

// Add a file to be tracked.
func (kd *KeibiDrop) AddFile(path string) error {
	logger := kd.logger.With("method", "add-file")
	sess := kd.rpcSession()
	if sess == nil {
		logger.Error("Invalid session", "error", ErrInvalidSession)
		return ErrInvalidSession
	}

	cleanPath := filepath.Clean(path)

	finfo, err := os.Stat(cleanPath)
	if err != nil {
		logger.Error("Failed to add file", "error", err)
		return err
	}

	name := finfo.Name()

	if finfo.IsDir() {
		logger.Warn("File is a directory", "error", syscall.EISDIR)
		return syscall.EISDIR
	}

	atime, btime := statTimes(finfo)
	file := &synctracker.File{
		Name:           name,
		RelativePath:   name,
		RealPathOfFile: cleanPath,
		Size:           uint64(finfo.Size()),
		LastEditTime:   uint64(finfo.ModTime().UnixNano()),
		CreatedTime:    btime,
		Atime:          atime,
	}

	kd.SyncTracker.LocalFilesMu.Lock()
	defer kd.SyncTracker.LocalFilesMu.Unlock()
	req := addFileNotify(name, finfo, file.LastEditTime)
	kd.trackAddLocked(file, req) // upsert: allows retry after failed notification

	_, err = kd.sendNotify(context.Background(), req)
	if err != nil {
		logger.Error("Failed to notify peer", "error", err)
		return err
	}

	// Seed the shared-file watcher with what the friend has now.
	kd.seedShareWatch(file)

	if kd.sharedStore != nil && kd.dlRegistry != nil {
		tag := kd.dlRegistry.peerTag(sess.PeerFingerprint(), kd.registryKey)
		kd.persistSharedFile(tag, file)
	}

	logger.Info("Success")

	return nil
}

// trackAddLocked tracks file as shared and gives its announce the base it
// started from: the version offered or pulled before under the name, so a
// friend's newer edit stays as a conflict copy, or -1 for a first add. This side
// never looked at a file the friend may have there, and the friend's own
// IMG_0001.JPG was overwritten by a newer one (2026-12-29). The same version
// again declares nothing. LocalFilesMu is held.
func (kd *KeibiDrop) trackAddLocked(file *synctracker.File, req *bindings.NotifyRequest) {
	switch prev := kd.SyncTracker.LocalFiles[file.RelativePath]; {
	case prev == nil:
		req.BaseMtimeNs = -1
	case prev.LastEditTime != file.LastEditTime:
		req.BaseMtimeNs = int64(prev.LastEditTime) // #nosec G115 -- Unix nanoseconds fit int64
	}
	kd.SyncTracker.LocalFiles[file.RelativePath] = file
}

func (kd *KeibiDrop) persistSharedFile(tag [16]byte, file *synctracker.File) {
	if kd.sharedStore == nil {
		return
	}
	entries := kd.sharedStore.Load()
	entries = append(entries, sharedEntry{
		PeerTag: tag,
		Path:    file.RealPathOfFile,
		Size:    file.Size,
		ModTime: file.LastEditTime,
		Rel:     file.RelativePath,
	})
	kd.sharedStore.Save(entries)
}

// UnshareFile removes a file from the shared list and notifies the peer.
// Does NOT delete the file from disk.
func (kd *KeibiDrop) UnshareFile(name string) error {
	kd.SyncTracker.LocalFilesMu.Lock()
	_, exists := kd.SyncTracker.LocalFiles[name]
	delete(kd.SyncTracker.LocalFiles, name)
	kd.SyncTracker.LocalFilesMu.Unlock()

	if !exists {
		return fmt.Errorf("file %q not shared", name)
	}

	kd.mu.Lock()
	sess := kd.session
	client := kd.KDClient
	kd.mu.Unlock()
	if sess != nil && client != nil {
		_, _ = client.Notify(context.Background(), &bindings.NotifyRequest{
			Type: bindings.NotifyType(types.RemoveFile),
			Path: name,
		})
	}
	return nil
}

// AddFileAs adds a file with a custom remote name (preserving folder structure).
// The peer creates any parent folders itself.
func (kd *KeibiDrop) AddFileAs(localPath string, remoteName string) error {
	logger := kd.logger.With("method", "add-file-as")
	if kd.rpcSession() == nil {
		return ErrInvalidSession
	}
	file, req, err := addFileRecord(localPath, remoteName)
	if err != nil {
		return err
	}

	kd.SyncTracker.LocalFilesMu.Lock()
	kd.trackAddLocked(file, req)
	kd.SyncTracker.LocalFilesMu.Unlock()

	// The announce runs outside the lock: readers of the list must not wait
	// on a round trip to the peer.
	if _, err = kd.sendNotify(context.Background(), req); err != nil {
		logger.Error("Failed to notify peer", "error", err)
		return err
	}

	logger.Info("Success", "remoteName", remoteName)
	return nil
}

// LocalAs is one file to share: where it is here, and the name the peer sees.
type LocalAs struct {
	Local  string
	Remote string
}

// AddFilesAs shares many files at once, as AddFileAs shares one: all are
// tracked under one short lock, then announced in BatchNotify batches of
// announceBatchSize, outside the lock. AddFileAs per file sent one RPC each
// and held the list for each round trip: a 12,789-file folder took 33 s and
// froze the app's file list. Files it cannot read are skipped. Returns how
// many were announced; a batch that still fails after its retries is untracked
// again, with the rest, and ends the call.
func (kd *KeibiDrop) AddFilesAs(items []LocalAs) (int, error) {
	logger := kd.logger.With("method", "add-files-as")
	// The share belongs to this session's friend: it stops if the session
	// changes, and it is kept under their name only.
	sess := kd.rpcSession()
	if sess == nil {
		return 0, ErrInvalidSession
	}
	files := make([]*synctracker.File, 0, len(items))
	reqs := make([]*bindings.NotifyRequest, 0, len(items))
	skipped := 0
	for _, it := range items {
		file, req, err := addFileRecord(it.Local, it.Remote)
		if err != nil {
			skipped++
			continue
		}
		files = append(files, file)
		reqs = append(reqs, req)
	}

	kd.SyncTracker.LocalFilesMu.Lock()
	for i, f := range files {
		kd.trackAddLocked(f, reqs[i])
	}
	kd.SyncTracker.LocalFilesMu.Unlock()

	ctx := context.Background()
	announced := 0
	for start, seq := 0, uint64(1); start < len(reqs); start, seq = start+announceBatchSize, seq+1 {
		end := min(start+announceBatchSize, len(reqs))
		err := error(ErrInvalidSession)
		if kd.rpcSession() == sess {
			_, err = kd.sendAnnounceBatch(ctx, logger, &bindings.BatchNotifyRequest{
				Notifications: reqs[start:end],
				Seq:           seq,
				Timestamp:     uint64(time.Now().UnixNano()),
			})
		}
		if err != nil {
			kd.SyncTracker.LocalFilesMu.Lock()
			for _, f := range files[start:] {
				if kd.SyncTracker.LocalFiles[f.RelativePath] == f {
					delete(kd.SyncTracker.LocalFiles, f.RelativePath)
				}
			}
			kd.SyncTracker.LocalFilesMu.Unlock()
			kd.persistSharedFilesFor(sess, files[:start])
			logger.Error("Failed to share files", "announced", announced, "of", len(reqs), "error", err)
			return announced, err
		}
		announced = end
	}
	// Kept for this friend as AddFileAs keeps each file, in one write: a new
	// session with them restores the shares from it (resilience.go).
	kd.persistSharedFilesFor(sess, files)
	logger.Info("Shared files", "count", announced, "skipped", skipped)
	return announced, nil
}

// addFileRecord stats localPath and builds what AddFileAs and AddFilesAs
// track and announce for it.
func addFileRecord(localPath, remoteName string) (*synctracker.File, *bindings.NotifyRequest, error) {
	cleanPath := filepath.Clean(localPath)
	finfo, err := os.Stat(cleanPath)
	if err != nil {
		return nil, nil, err
	}
	if finfo.IsDir() {
		return nil, nil, syscall.EISDIR
	}

	atime, btime := statTimes(finfo)
	file := &synctracker.File{
		Name:           filepath.Base(remoteName),
		RelativePath:   remoteName,
		RealPathOfFile: cleanPath,
		Size:           uint64(finfo.Size()),
		LastEditTime:   uint64(finfo.ModTime().UnixNano()),
		CreatedTime:    btime,
		Atime:          atime,
	}
	req := &bindings.NotifyRequest{
		Type: bindings.NotifyType(types.AddFile),
		Path: remoteName,
		Attr: &bindings.Attr{
			Mode:             uint32(finfo.Mode().Perm()) | syscall.S_IFREG,
			Size:             finfo.Size(),
			AccessTime:       atime,
			ModificationTime: file.LastEditTime,
			ChangeTime:       file.LastEditTime,
			BirthTime:        btime,
			Flags:            0o444,
		},
	}
	return file, req, nil
}

func (kd *KeibiDrop) ListFiles() (remote []string, local []string) {
	remote = []string{}
	local = []string{}

	kd.SyncTracker.LocalFilesMu.RLock()
	defer kd.SyncTracker.LocalFilesMu.RUnlock()

	kd.SyncTracker.RemoteFilesMu.RLock()
	defer kd.SyncTracker.RemoteFilesMu.RUnlock()

	for k, v := range kd.SyncTracker.LocalFiles {
		local = append(local, fmt.Sprintf("[Local] Path: %v Size: %v RealPath: %v\n", k, v.Size, v.RealPathOfFile))
	}

	for k, v := range kd.SyncTracker.RemoteFiles {
		remote = append(remote, fmt.Sprintf("[Remote] Path: %v Size: %v RealPath: %v\n", k, v.Size, v.RealPathOfFile))
	}

	return remote, local
}

// PullFile downloads remoteName to localPath. Only one pull of a local file runs
// at a time. A second pull of a file that is still downloading returns
// ErrDownloadInProgress and does not touch the file.
func (kd *KeibiDrop) PullFile(remoteName, localPath string) error {
	_, err := kd.PullFileTo(remoteName, localPath)
	return err
}

// PullFileTo is PullFile that returns where the file landed. On a folder that
// ignores case, a name that matches another file lands on the first free "name
// (n).ext", and the event "case_clash:<remote>:<local name>" says so.
func (kd *KeibiDrop) PullFileTo(remoteName, localPath string) (string, error) {
	localPath = filepath.Clean(localPath)
	if alt, clash := caseFreeTarget(localPath); clash {
		kd.logger.Warn("A file in this folder differs from the name only by case, and the disk ignores case: pulling to a new name",
			"method", "pull-file", "remoteName", remoteName, "localPath", localPath, "savedAs", alt)
		kd.emitEvent("case_clash:" + remoteName + ":" + filepath.Base(alt))
		localPath = alt
	}
	if !kd.claimPull(localPath) {
		kd.logger.Warn("This file is already downloading", "method", "pull-file", "remoteName", remoteName, "localPath", localPath)
		return localPath, ErrDownloadInProgress
	}
	defer kd.releasePull(localPath)
	return localPath, kd.pullFile(remoteName, localPath)
}

// pullFile does the pull. The caller holds the claim on localPath.
func (kd *KeibiDrop) pullFile(remoteName, localPath string) error {
	logger := kd.logger.With("method", "pull-file")
	sess := kd.rpcSession()
	if sess == nil {
		logger.Error("Invalid session", "error", ErrInvalidSession)
		return ErrInvalidSession
	}

	localPath = filepath.Clean(localPath)

	// Snapshot remote file metadata under a short read lock.
	kd.SyncTracker.RemoteFilesMu.RLock()
	listed, remFilePtr, ok := kd.remoteFileLocked(remoteName)
	var fileCopy synctracker.File
	if ok {
		fileCopy = *remFilePtr
	}
	kd.SyncTracker.RemoteFilesMu.RUnlock()
	if !ok {
		logger.Error("Not found", "remoteName", remoteName)
		return fmt.Errorf("%w: the friend does not share %q (%w)", ErrNotFound, remoteName, syscall.ENOENT)
	}

	fileSize := fileCopy.Size
	relPath := fileCopy.RelativePath
	logger.Info("PullFile starting", "remoteName", remoteName, "localPath", localPath, "fileSize", fileSize, "relPath", relPath)

	// Ensure parent directories exist.
	if dir := filepath.Dir(localPath); dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			logger.Error("Failed to create parent directories", "error", err)
			return err
		}
	}
	// This pull is about to write the file: it is no longer a finished
	// download.
	kd.forgetCompleted(localPath)

	// Check for resumable partial download.
	bitmapPath := filesystem.BitmapPath(localPath)
	var bitmap *filesystem.ChunkBitmap
	var f *os.File
	var err error

	if info, statErr := os.Stat(localPath); statErr == nil && info.Size() == int64(fileSize) {
		// Partial file exists at expected size. Try loading bitmap.
		// A sidecar with another chunk size (the Teleport path writes 512 KiB
		// chunks) would send this stream to the wrong offsets: start fresh.
		if bm, loadErr := filesystem.LoadChunkBitmap(bitmapPath, int64(fileSize)); loadErr == nil && bm.ChunkSizeBytes() != config.BlockSize {
			logger.Info("Sidecar has another chunk size, starting fresh", "chunkSize", bm.ChunkSizeBytes(), "want", config.BlockSize)
		} else if loadErr == nil {
			bitmap = bm
			f, err = filesystem.OpenShared(localPath, os.O_WRONLY, 0644)
			if err != nil {
				logger.Error("Failed to open partial file for resume", "error", err)
				return err
			}
			logger.Info("Resuming download", "progress", bitmap.Progress(), "have", bitmap.Have(), "total", bitmap.Total())
		}
	}

	if bitmap == nil {
		// Fresh download. OpenShared: this handle lives for the whole
		// transfer, and without delete sharing it blocks rename/unlink of
		// the file on Windows.
		f, err = filesystem.OpenShared(localPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			logger.Error("Failed to create local file", "error", err)
			return err
		}
		bitmap = filesystem.NewChunkBitmapWithSize(int64(fileSize), config.BlockSize)
		if fileSize > 0 {
			// The sidecar goes down before the pre-allocation, so a crash at
			// any point leaves a file that reads as partial.
			if err := bitmap.Save(bitmapPath); err != nil {
				logger.Error("Failed to write the sidecar", "error", err)
				f.Close()
				return err
			}
			if err := f.Truncate(int64(fileSize)); err != nil {
				logger.Error("Failed to pre-allocate file", "error", err)
				f.Close()
				return err
			}
		}
	}
	defer f.Close()

	if bitmap != nil && bitmap.IsComplete() {
		os.Remove(bitmapPath)
		// A complete file must leave the registry, or the next auto-resume
		// takes it for a fresh download and truncates it.
		if kd.dlRegistry != nil {
			kd.dlRegistry.Unregister(bitmapPath)
		}
		logger.Info("File already fully downloaded")
		goto updateTracker
	}

	if bitmap != nil && bitmap.Total() > 0 {
		// Snapshot kd.ctx under kd.mu: Run's reconnect branch swaps it under the same lock.
		kd.mu.Lock()
		ctx := kd.ctx
		kd.mu.Unlock()
		dlCtx, dlCancel := context.WithCancel(ctx)
		defer dlCancel()
		kd.registerDownload(remoteName, bitmapPath, dlCancel)
		kd.activeDownloadsMu.Lock()
		kd.activeBitmaps[remoteName] = bitmap
		kd.activeDownloadsMu.Unlock()
		if kd.dlRegistry != nil {
			tag := kd.dlRegistry.peerTag(sess.PeerFingerprint(), kd.registryKey)
			kd.dlRegistry.Register(bitmapPath, tag)
		}
		if kd.HealthMonitor != nil {
			kd.HealthMonitor.TransferStarted()
			defer kd.HealthMonitor.TransferEnded()
		}
		defer kd.unregisterDownload(remoteName)

		if err := kd.pullStreamFile(dlCtx, bitmap, f, relPath, fileSize, config.BlockSize, bitmapPath, logger); err != nil {
			return err
		}
		_ = bitmap.Save(bitmapPath)
		// A clean end of stream is not a complete file: a sender whose file
		// shrank ends early. The sidecar and the registry entry stay.
		if !bitmap.IsComplete() {
			logger.Warn("Download incomplete, the stream ended early (partial state preserved)", "have", bitmap.Have(), "total", bitmap.Total())
			return ErrIncompleteTransfer
		}
	}

	// Download complete. Clean up bitmap and registry entry.
	os.Remove(bitmapPath)
	if kd.dlRegistry != nil {
		kd.dlRegistry.Unregister(bitmapPath)
	}

updateTracker:
	// Close the write handle before finalizeDownload's metadata apply: Windows
	// stamps its cached LastWriteTime at handle close, which would overwrite
	// Chtimes. The deferred Close then returns ErrClosed, ignored.
	_ = f.Close()
	kd.finalizeDownload(listed, localPath, fileCopy)
	kd.markCompleted(localPath)

	if fi, statErr := os.Stat(localPath); statErr == nil {
		logger.Info("PullFile complete", "expectedSize", fileSize, "actualSize", fi.Size(), "match", uint64(fi.Size()) == fileSize)
	}
	logger.Info("Success")
	return nil
}

// PullFileWithParams downloads remoteName to localPath using the specified
// blockSize (bytes per gRPC chunk) and nWorkers (parallel streams).
// Intended for benchmarking; production code uses PullFile with defaults.
func (kd *KeibiDrop) PullFileWithParams(remoteName, localPath string, blockSize, nWorkers int) error {
	logger := kd.logger.With("method", "pull-file-with-params")
	// Snapshot the session/client under kd.mu once; the worker goroutines below must
	// not re-read kd.session, which teardown can nil mid-transfer.
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if s == nil || s.GRPCClient == nil {
		return ErrInvalidSession
	}
	client := s.GRPCClient
	if kd.HealthMonitor != nil {
		kd.HealthMonitor.TransferStarted()
		defer kd.HealthMonitor.TransferEnded()
	}

	localPath = filepath.Clean(localPath)

	kd.SyncTracker.RemoteFilesMu.RLock()
	listed, remFilePtr, ok := kd.remoteFileLocked(remoteName)
	var fileCopy synctracker.File
	if ok {
		fileCopy = *remFilePtr
	}
	kd.SyncTracker.RemoteFilesMu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: the friend does not share %q (%w)", ErrNotFound, remoteName, syscall.ENOENT)
	}

	fileSize := fileCopy.Size
	relPath := fileCopy.RelativePath

	if dir := filepath.Dir(localPath); dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}

	bitmapPath := filesystem.BitmapPath(localPath)
	// OpenShared: the transfer-long handle must not block rename/unlink on
	// Windows (no delete sharing in plain os.Create).
	f, err := filesystem.OpenShared(localPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer f.Close()

	if fileSize > 0 {
		if err := f.Truncate(int64(fileSize)); err != nil {
			return err
		}
	}

	bitmap := filesystem.NewChunkBitmapWithSize(int64(fileSize), blockSize)
	if bitmap == nil || bitmap.Total() == 0 {
		goto updateTracker
	}

	{
		totalChunks := bitmap.Total()
		if nWorkers > totalChunks {
			nWorkers = totalChunks
		}

		// Snapshot kd.ctx under kd.mu: Run's reconnect branch swaps it under the same lock.
		kd.mu.Lock()
		ctx := kd.ctx
		kd.mu.Unlock()
		dlCtx, dlCancel := context.WithCancel(ctx)
		defer dlCancel()
		kd.registerDownload(remoteName, bitmapPath, dlCancel)
		defer kd.unregisterDownload(remoteName)

		var wg sync.WaitGroup
		errCh := make(chan error, nWorkers)
		var chunksWritten atomic.Int32

		for w := 0; w < nWorkers; w++ {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()
				stream, err := client.Read(dlCtx)
				if err != nil {
					errCh <- fmt.Errorf("worker %d: open stream: %w", workerID, err)
					dlCancel()
					return
				}
				defer stream.CloseSend()

				for i := workerID; i < totalChunks; i += nWorkers {
					offset := uint64(i) * uint64(blockSize)
					size := uint64(blockSize)
					if offset+size > fileSize {
						size = fileSize - offset
					}

					if err := stream.Send(&bindings.ReadRequest{
						Path:   relPath,
						Offset: offset,
						Size:   uint32(size), // #nosec G115 -- size is bounded by blockSize (4 MiB)
					}); err != nil {
						errCh <- fmt.Errorf("worker %d: send chunk %d: %w", workerID, i, err)
						dlCancel()
						return
					}

					resp, err := stream.Recv()
					if err != nil {
						errCh <- fmt.Errorf("worker %d: recv chunk %d: %w", workerID, i, err)
						dlCancel()
						return
					}
					data, err := codec.Unpack(resp.Data, resp.Frames)
					if err != nil {
						errCh <- fmt.Errorf("worker %d: unpack chunk %d: %w", workerID, i, err)
						dlCancel()
						return
					}

					if _, err := f.WriteAt(data, int64(offset)); err != nil {
						errCh <- fmt.Errorf("worker %d: write chunk %d: %w", workerID, i, err)
						dlCancel()
						return
					}

					bitmap.Set(i)
					if chunksWritten.Add(1)%100 == 0 {
						_ = bitmap.Save(bitmapPath)
					}
				}
			}(w)
		}

		wg.Wait()
		close(errCh)
		if err := <-errCh; err != nil {
			logger.Error("Download failed", "error", err)
			_ = bitmap.Save(bitmapPath)
			return err
		}
	}

	os.Remove(bitmapPath)

updateTracker:
	kd.finalizeDownload(listed, localPath, fileCopy)
	kd.markCompleted(localPath)
	return nil
}

// finalizeDownload records a completed download in the sync tracker: it points
// the remote entry at the local path and registers the file as locally held.
func (kd *KeibiDrop) finalizeDownload(remoteName, localPath string, fileCopy synctracker.File) {
	fileCopy.RealPathOfFile = localPath
	kd.SyncTracker.RemoteFilesMu.Lock()
	if rf, ok := kd.SyncTracker.RemoteFiles[remoteName]; ok {
		rf.RealPathOfFile = localPath
	}
	kd.SyncTracker.RemoteFilesMu.Unlock()
	kd.SyncTracker.LocalFilesMu.Lock()
	// A file this side shares under the same name stays in the share: the pull
	// landed beside it, and replacing the entry would serve the friend its own
	// bytes back. A re-pull to the same path updates it.
	if own, ok := kd.SyncTracker.LocalFiles[remoteName]; !ok || own == nil || own.RealPathOfFile == localPath {
		kd.SyncTracker.LocalFiles[remoteName] = &fileCopy
	} else {
		kd.logger.Info("Pull kept beside this side's own shared file of the same name", "name", remoteName, "pulled", localPath)
	}
	kd.SyncTracker.LocalFilesMu.Unlock()
	if kd.PreserveMetadata {
		// #nosec G115 -- unix nanos fit in int64
		if err := filesystem.ApplyOriginMetadata(localPath, fileCopy.Mode, int64(fileCopy.Atime), int64(fileCopy.LastEditTime)); err != nil {
			kd.logger.Warn("preserve_metadata apply failed", "path", localPath, "error", err)
		}
	}
}

func (kd *KeibiDrop) registerDownload(name, bitmapPath string, cancel context.CancelFunc) {
	kd.activeDownloadsMu.Lock()
	kd.activeDownloads[name] = cancel
	if kd.activeSidecars == nil {
		kd.activeSidecars = make(map[string]string)
	}
	kd.activeSidecars[name] = bitmapPath
	kd.activeDownloadsMu.Unlock()
}

func (kd *KeibiDrop) unregisterDownload(name string) {
	kd.activeDownloadsMu.Lock()
	delete(kd.activeDownloads, name)
	delete(kd.activeBitmaps, name)
	delete(kd.activeSidecars, name)
	kd.activeDownloadsMu.Unlock()
}

// remoteFileLocked finds name in the friend's list, with or without the leading
// slash of a Teleport share, and returns the spelling the list holds. The
// caller holds RemoteFilesMu.
func (kd *KeibiDrop) remoteFileLocked(name string) (string, *synctracker.File, bool) {
	other := "/" + name
	if strings.HasPrefix(name, "/") {
		other = strings.TrimPrefix(name, "/")
	}
	for _, n := range []string{name, other} {
		if f, ok := kd.SyncTracker.RemoteFiles[n]; ok {
			return n, f, true
		}
	}
	return name, nil, false
}

// markCompleted records localPath as a finished download, as it is on disk
// after finalizeDownload applied the friend's times.
func (kd *KeibiDrop) markCompleted(localPath string) {
	if kd.completed == nil {
		return
	}
	if info, err := os.Stat(localPath); err == nil {
		kd.completed.Mark(localPath, info)
	}
}

func (kd *KeibiDrop) forgetCompleted(localPath string) {
	if kd.completed != nil {
		kd.completed.Forget(localPath)
	}
}

// CompletedDownload reports whether localPath is a download this install
// finished and nothing changed since. The size alone does not tell: a pull
// killed before its first sidecar leaves a full-size file too.
func (kd *KeibiDrop) CompletedDownload(localPath string) bool {
	if kd.completed == nil || kd.PartialDownload(localPath) {
		return false
	}
	info, err := os.Stat(localPath)
	return err == nil && kd.completed.Matches(localPath, info)
}

// PartialDownload reports whether localPath is a download that did not
// finish: its sidecar is beside it, or the download registry still holds it.
// The registry entry outlives a sidecar that was removed by hand.
func (kd *KeibiDrop) PartialDownload(localPath string) bool {
	bitmapPath := filesystem.BitmapPath(filepath.Clean(localPath))
	if _, err := os.Stat(bitmapPath); err == nil {
		return true
	}
	return kd.dlRegistry != nil && kd.dlRegistry.Has(bitmapPath)
}

// claimPull marks localPath as being pulled. It returns false if a pull of that
// file is already running. A second pull finds no .kdbitmap until the first one
// saves it, takes the file for a fresh download and truncates the written bytes.
func (kd *KeibiDrop) claimPull(localPath string) bool {
	kd.activeDownloadsMu.Lock()
	defer kd.activeDownloadsMu.Unlock()
	if _, busy := kd.pulling[localPath]; busy {
		return false
	}
	if kd.pulling == nil {
		kd.pulling = make(map[string]struct{})
	}
	kd.pulling[localPath] = struct{}{}
	return true
}

func (kd *KeibiDrop) releasePull(localPath string) {
	kd.activeDownloadsMu.Lock()
	delete(kd.pulling, localPath)
	kd.activeDownloadsMu.Unlock()
}

// CancelDownload cancels an active download. The partial file and bitmap
// are preserved on disk so the next PullFile call resumes automatically.
func (kd *KeibiDrop) CancelDownload(remoteName string) error {
	kd.activeDownloadsMu.Lock()
	cancel, ok := kd.activeDownloads[remoteName]
	sidecar := kd.activeSidecars[remoteName]
	kd.activeDownloadsMu.Unlock()
	if !ok {
		return fmt.Errorf("no active download for %q", remoteName)
	}
	// The person paused it: the reconnect auto-resume must leave it alone.
	// A teardown cancels the same context, so the mark is made here,
	// before the cancel, and not where the pull sees the cancellation.
	if kd.dlRegistry != nil && sidecar != "" {
		kd.dlRegistry.SetPaused(sidecar, true)
	}
	cancel()
	return nil
}

// GetDownloadProgress returns the download progress for a file as a fraction
// [0.0, 1.0]. Returns -1 if the file has no active or resumable download.
func (kd *KeibiDrop) GetDownloadProgress(remoteName string) float64 {
	kd.activeDownloadsMu.Lock()
	resolvedBitmapKey, ok := resolveKeyWithFallback(remoteName, func(k string) bool {
		return kd.activeBitmaps[k] != nil
	})
	var bm *filesystem.ChunkBitmap
	if ok {
		bm = kd.activeBitmaps[resolvedBitmapKey]
	}
	kd.activeDownloadsMu.Unlock()
	if ok && bm != nil {
		return bm.Progress()
	}

	kd.SyncTracker.RemoteFilesMu.RLock()
	resolvedRFKey, ok := resolveKeyWithFallback(remoteName, func(k string) bool {
		_, exists := kd.SyncTracker.RemoteFiles[k]
		return exists
	})
	if !ok {
		kd.SyncTracker.RemoteFilesMu.RUnlock()
		return -1
	}
	rf := kd.SyncTracker.RemoteFiles[resolvedRFKey]
	kd.SyncTracker.RemoteFilesMu.RUnlock()
	localPath := filepath.Join(kd.ToSave, rf.RelativePath)
	bitmapPath := filesystem.BitmapPath(localPath)
	diskBm, err := filesystem.LoadChunkBitmap(bitmapPath, int64(rf.Size))
	if err != nil {
		return -1
	}
	return diskBm.Progress()
}

func (kd *KeibiDrop) ExportFingerprint() (string, error) {
	logger := kd.logger.With("method", "export-fingerprint")
	if kd.session == nil {
		logger.Warn("Nil pointer deference")
		return "", ErrNilPointer
	}

	fp := kd.session.OwnFingerprint

	logger.Info("Success", "fingerprint", fp)

	return fp, nil
}

func (kd *KeibiDrop) AddPeerFingerprint(fp string) error {
	return kd.setPeerFingerprint(fp, originUser)
}

// setPeerFingerprint records the peer to connect to. While a connect to
// another peer is in flight, a person's or an agent's new peer displaces it:
// left alone, the later rounds of that connect hash the new peer into their
// bridge token and the old peer never pairs. The watchdog's peer never
// displaces anyone and is refused instead. The check and the write share
// kd.mu with beginConnect, which snapshots the peer under the same lock.
func (kd *KeibiDrop) setPeerFingerprint(fp string, o connectOrigin) error {
	logger := kd.logger.With("method", "add-peer-fingerprint")
	if kd.session == nil {
		logger.Warn("Nil pointer deference")
		return ErrNilPointer
	}

	fp = NormalizePeerCode(fp)

	err := ValidateFingerprint(fp)
	if err != nil {
		logger.Error("Failed to validate fingerprint", "error", err)
		return err
	}

	kd.mu.Lock()
	// A session whose link is up keeps its peer: its reconnect, bridge token,
	// resume tags and trust decisions all read it. Disconnect first.
	if kd.linkUpWithOtherLocked(fp) {
		kd.mu.Unlock()
		logger.Info("Refused: a session with another peer is up")
		return ErrConnectedElsewhere
	}
	cur := kd.inflight
	displace := cur != nil && cur.peerFP != fp && !kd.connectAbortRequested()
	// The watchdog never displaces a person's connect, but it ends the
	// passive LAN listen, as beginConnect does.
	if displace && o == originWatchdog && cur.origin != originListen {
		kd.mu.Unlock()
		return ErrConnectInProgress
	}
	if displace {
		logger.Info("New peer displaces the connect in flight")
		if cur.origin == originListen {
			kd.lanListenDisplaced.Store(true)
		}
		kd.connectCancelled.Store(true)
		cur.abortCancel()
	}
	kd.session.SetExpectedPeerFingerprint(fp)
	kd.mu.Unlock()

	return nil
}

// linkUpWithOtherLocked reports whether a session with a peer other than fp
// runs with its link up. A session whose reconnect retries is not up: a new
// peer supersedes it (supersedeLinklessSession). Under kd.mu.
func (kd *KeibiDrop) linkUpWithOtherLocked(fp string) bool {
	if !kd.running.Load() || kd.session == nil {
		return false
	}
	if cur := kd.session.PeerFingerprint(); cur == "" || cur == fp {
		return false
	}
	rm := kd.ReconnectManager
	return rm == nil || rm.State() == session.ReconnectStateConnected
}

// linkUpWithOther is linkUpWithOtherLocked for a caller without kd.mu.
func (kd *KeibiDrop) linkUpWithOther(fp string) bool {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	return kd.linkUpWithOtherLocked(fp)
}

// busyWithOther reports whether a session with a peer other than fp runs, its
// link up or not. Nothing connects by itself then: a card asks the person.
func (kd *KeibiDrop) busyWithOther(fp string) bool {
	return kd.IsRunning() && kd.connectedPeer() != fp
}

func (kd *KeibiDrop) GetPeerFingerprint() (string, error) {
	logger := kd.logger.With("method", "get-peer-fingerprint")
	if kd.session == nil {
		logger.Warn("Nil pointer deference")
		return "", ErrNilPointer
	}

	return kd.session.PeerFingerprint(), nil
}

// SetPeerDirectAddress parses a direct LAN peer address (e.g. "fe80::1%eth0:26431"),
// stores the peer IP and port, and sets TOFU mode for the handshake.
func (kd *KeibiDrop) SetPeerDirectAddress(addr string) error {
	if kd.session == nil {
		return ErrNilPointer
	}
	ip, zone, port, err := ParsePeerDirectAddress(addr)
	if err != nil {
		return err
	}
	// Dialing needs a port; port-less forms are only valid for role decisions.
	if port == 0 {
		return fmt.Errorf("missing port in address %q", addr)
	}
	// A LAN listen in flight reads the peer's address, port and code while it
	// waits for a tap. End it before the new peer is written, as a connect to
	// a contact does, so it never reads half of one or dials it as its own.
	kd.stopListenLAN()
	if zone != "" {
		kd.PeerIPv6IP = ip + "%" + zone
	} else {
		kd.PeerIPv6IP = ip
	}
	kd.session.PeerPort = port
	kd.session.SetExpectedPeerFingerprint("TOFU")
	if kd.IsLocalMode {
		kd.PeerLocalAddrs = []string{kd.PeerIPv6IP}
	}
	return nil
}

// waitForPeerFingerprint blocks until the expected peer fingerprint is set
// (via AddPeerFingerprint or a relay lookup), polling once a second up to the
// connection Timeout. Returns ErrTimeoutReached if it never arrives.
// CancelPendingConnect makes a CreateRoom or JoinRoom still waiting for the
// peer return ErrConnectCancelled. Disconnect calls it, so the daemon does
// not stay busy for Timeout after the operator gave up.
func (kd *KeibiDrop) CancelPendingConnect() {
	kd.connectCancelled.Store(true)
	kd.abortConnect()
}

// waitingForPeerCode is the connect status while no friend's code is known:
// nothing can start without it, and a person who added the friend on one side
// only must hear why the other side waits.
const waitingForPeerCode = "Waiting for your friend's code: add it here or open their invite"

func (kd *KeibiDrop) waitForPeerFingerprint() error {
	if kd.session.PeerFingerprint() == "" {
		// Tell the person why the connect waits: the friend's code is missing.
		kd.emitConnectStatus(waitingForPeerCode)
		kd.logger.Info("Waiting for the friend's code: add it on this side, open their invite, or pick them from LAN discovery")
	}
	for elapsed := 0; elapsed < Timeout; elapsed++ {
		if kd.session.PeerFingerprint() != "" {
			return nil
		}
		if kd.connectAbortRequested() {
			return ErrConnectCancelled
		}
		time.Sleep(time.Second)
	}
	kd.logger.Error("Timeout reached", "error", ErrTimeoutReached)
	return ErrTimeoutReached
}

// finishConnect runs the shared post-connection setup for JoinRoom and
// CreateRoom: start the gRPC server, dial the client with retry, init
// connection resilience, then either signal ready (no-FUSE) or mount FUSE.
func (kd *KeibiDrop) finishConnect(logger *slog.Logger) error {
	// Clear the teardown latch: a prior Stop() set tearingDown to make an in-flight reconnect
	// bail, but this is a fresh CreateRoom/JoinRoom (the previous teardown already completed),
	// so the gRPC-stack publishes below must not be gated off.
	kd.tearingDown.Store(false)

	kd.filesystemReady = make(chan struct{})
	kd.filesystemReadyOnce = sync.Once{}

	// Arm the in-band ratchet on both fresh conns before the gRPC readers start. Both
	// handshakes are done, so the negotiated capability is known.
	kd.session.ApplyKeyUpdateNegotiation()

	// Every peer that completes a handshake here is 0.5.0 or newer (an older
	// build is refused with session.ErrPeerTooOld), and those builds keep
	// posting presence after a disconnect. See presenceReliable.
	kd.presenceReliable.Store(kd.session.PeerFingerprint(), true)

	// What the handlers may pack for this peer, from the caps the handshake
	// learned. It runs before Start builds the handlers that read it.
	kd.setCodecPolicy()

	// The saved contact takes the name and kind of this handshake, before the
	// session reads as running.
	kd.refreshContactName(logger)
	kd.dropConnectRequest(kd.session.PeerFingerprint())

	// Before the friend's first message: its files must not meet another
	// friend's view.
	kd.mu.Lock()
	fs := kd.FS
	kd.mu.Unlock()
	kd.scopeTeleportToFriend(fs)

	kd.Start()

	// Retry dialing until the gRPC server is ready.
	if err := kd.connectGRPCClientWithRetry(15 * time.Second); err != nil {
		logger.Error("Failed to connect to grpc server after retries", "error", err)
		return err
	}

	// Bring up the QUIC control channel alongside TCP (fail-soft, non-blocking).
	kd.StartQUICControlChannel()

	// Start health monitoring, reconnection, and relay keepalive.
	if err := kd.InitConnectionResilience(); err != nil {
		logger.Warn("Failed to init connection resilience", "error", err)
	}

	// A new session: record the friend's per-start id, so a later reconnect can
	// tell a restart from a blip, and start a new record of what it heard.
	kd.checkFriendRestart(logger, true)

	// Eager fold: make the session forward-secret against later identity-key theft in about one
	// round trip. Best-effort and initiator-only; a no-op on the responder or with the ratchet off.
	kd.maybeStartEagerFold()

	if !kd.IsFUSE {
		// Commit the running flag before Run() does. Run() stores it only after
		// it receives the Start signal; a Stop() in that gap is a no-op, and the
		// queued Start then revives the session after the caller stopped it.
		kd.running.Store(true)
		// Unblock Run()'s <-filesystemReady so it can process signals.
		kd.filesystemReadyOnce.Do(func() { close(kd.filesystemReady) })
		kd.saveFirstContact(logger)
		logger.Info("Success, starting without FUSE")
		return nil
	}

	if err := kd.setupFilesystem(logger, kd.filesystemReady); err != nil {
		return err
	}

	// Same running-flag commit as the no-FUSE branch.
	kd.running.Store(true)
	kd.saveFirstContact(logger)
	logger.Info("Success")
	return nil
}

// The pauses between a joiner's looks for the friend's room.
var (
	relayFastRetryDelay = seam.New(200 * time.Millisecond)
	relayRetryDelay     = seam.New(1 * time.Second)
	relaySlowRetryDelay = seam.New(3 * time.Second)
)

func (kd *KeibiDrop) JoinRoom() error {
	kd.supersedeLinklessSession()
	return kd.runConnect(originUser, kd.joinRoom)
}

func (kd *KeibiDrop) joinRoom() error {
	defer kd.clearConnectStatus()
	logger := kd.logger.With("method", "join-room")
	if kd.session == nil {
		logger.Warn("Nil pointer deference")
		return ErrNilPointer
	}
	if kd.running.Load() {
		logger.Warn("Already running, aborting...")
		return ErrAlreadyRunning
	}

	kd.prepareBridgePolicy(logger)

	// Wait for the expected peer fingerprint to be set.
	if err := kd.waitForPeerFingerprint(); err != nil {
		return err
	}

	// Get peer info from relay (needed for both direct and bridge paths).
	if kd.IsLocalMode {
		// Local mode: exchange public keys before the PQC handshake. A creator
		// our dial cannot reach may dial us instead; then we create and it
		// joins (lan_role_swap.go).
		peerAddr := net.JoinHostPort(kd.PeerIPv6IP, strconv.Itoa(kd.session.PeerPort))
		swapped, err := kd.joinLocalKeyExchange(logger, peerAddr)
		if err != nil {
			logger.Error("Failed local key exchange", "error", err)
			return err
		}
		if swapped {
			logger.Info("Local key exchange complete on the creator's dial; going on as the creator")
			return kd.createAfterKeyExchange(kd.logger.With("method", "create-room", "role-swap", true))
		}
		logger.Info("Local key exchange complete (join side)")
	} else {
		kd.emitConnectStatus("Waiting for peer...")
		// Quick polls for the first second: when both sides connect at once the
		// first fetch lands before the creator has registered, and a one-second
		// sleep was the whole connect time of a bridge pair (about 1 s against
		// 70 ms once the registration is seen, measured 2026-09-30). Then once a
		// second while the peer is likely mid-click, then every three seconds. A
		// joiner waiting for an absent peer cost the relay one request per second
		// for the whole minute, once per redial (BUGS 16). Sixty seconds in
		// total, as before, and four more requests.
		const relayPhase0 = 5  // attempts at relayFastRetryDelay
		const relayPhase1 = 14 // attempts at relayRetryDelay
		const relayPhase2 = 15 // attempts at relaySlowRetryDelay
		relayMaxRetries := relayPhase0 + relayPhase1 + relayPhase2
		// Snapshot kd.ctx under kd.mu: Run's reconnect branch swaps it under the same lock.
		kd.mu.Lock()
		ctx := kd.ctx
		kd.mu.Unlock()
		var relayErr error
		for attempt := 0; attempt <= relayMaxRetries; attempt++ {
			relayErr = kd.getRoomFromRelay(kd.session.PeerFingerprint())
			if relayErr == nil {
				break
			}
			if !errors.Is(relayErr, ErrNotFound) {
				return relayErr
			}
			if kd.unanswered() {
				return fmt.Errorf("join-room: %w", ErrNoAnswer)
			}
			if attempt == 0 {
				logger.Info("Peer not on the relay yet, waiting for it")
			}
			if attempt == relayPhase0+relayPhase1 {
				kd.emitConnectStatus("peer_not_ready")
				logger.Info("Peer still not on the relay, polling every three seconds")
			}
			if attempt < relayMaxRetries {
				delay := relayFastRetryDelay
				if attempt >= relayPhase0 {
					delay = relayRetryDelay
				}
				if attempt >= relayPhase0+relayPhase1 {
					delay = relaySlowRetryDelay
				}
				select {
				case <-time.After(delay.Load()):
				case <-ctx.Done():
					return ctx.Err()
				case <-kd.connectAbortDone():
					return ErrConnectCancelled
				}
			}
		}
		if relayErr != nil {
			return fmt.Errorf("%w after %d attempts: %w", ErrPeerNotOnRelay, relayMaxRetries, relayErr)
		}
	}
	return kd.joinAfterKeyExchange(logger)
}

// joinAfterKeyExchange is the joiner's connect once it holds the creator's
// keys: a local-mode creator whose key exchange ran on its own dial goes on
// here too.
func (kd *KeibiDrop) joinAfterKeyExchange(logger *slog.Logger) error {
	// Connection priority: LAN (2s per addr) → direct IPv6 (15s) → bridge relay.
	{
		// 1. Try LAN addresses first (only in local mode; internet mode skips this).
		lanConnected := false
		if kd.IsLocalMode && len(kd.PeerLocalAddrs) > 0 {
			logger.Info("Trying LAN addresses first", "addrs", kd.PeerLocalAddrs)
			// Offer the creator a second dial for its outbound leg in case its
			// dial back cannot reach our listener (lan_reverse_leg.go).
			kd.session.OwnReverseLeg = true
			for _, localAddr := range kd.PeerLocalAddrs {
				addr := net.JoinHostPort(localAddr, strconv.Itoa(kd.session.PeerPort))
				logger.Info("Trying LAN address", "addr", addr)
				conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					logger.Info("LAN address failed", "addr", addr, "error", err)
					continue
				}
				// LAN connection succeeded, do handshake on this connection.
				if err := session.PerformOutboundHandshakeOnConn(kd.session, conn); err != nil {
					conn.Close()
					logger.Warn("LAN handshake failed", "addr", addr, "error", err)
					continue
				}
				logger.Info("LAN connection succeeded!", "addr", addr)
				kd.PeerIPv6IP = localAddr
				lanConnected = true

				// Snapshot under kd.mu: a prior bridge-fallback timeout or a concurrent
				// Shutdown can leave the listener nil here. Accept on a nil interface panics.
				kd.mu.Lock()
				ln := kd.listener
				kd.mu.Unlock()
				if ln == nil {
					logger.Warn("Listener not open for LAN inbound accept")
					// Outbound handshake already succeeded; close it so we don't
					// strand the conn and stale crypto state on this bail-out.
					kd.dropOutboundConn()
					kd.session.ResetOutboundCrypto()
					return ErrListenerNotOpen
				}

				// Our inbound leg: the creator's dial back, or, when a firewall
				// drops it, a second dial of ours that carries the creator's
				// outbound leg (lan_reverse_leg.go).
				if err := kd.lanInboundLeg(logger, ln.(deadlineListener), addr); err != nil {
					logger.Warn("LAN inbound leg failed", "error", err)
					// The outbound leg already handshaked, so drop it too rather than
					// strand it when we fall through to direct or bridge.
					kd.dropOutboundConn()
					lanConnected = false
					// A build too old to read stays too old on every other
					// path.
					if errors.Is(err, session.ErrPeerTooOld) {
						kd.session.ResetOutboundCrypto()
						return err
					}
				}
				break
			}
			if lanConnected {
				kd.ConnectionMode = ModeLAN
				if kd.OnEvent != nil {
					kd.OnEvent(modeEvent(ModeLAN))
				}
				goto connected
			}
			// Reset crypto state after failed LAN attempts.
			kd.session.ResetOutboundCrypto()
			// A cancel or a teardown ended the LAN attempt: stop here rather than
			// go on to the relay or the bridge.
			if kd.connectAbortRequested() {
				return ErrConnectCancelled
			}
		}

		// A creator that is a browser with the WebRTC lane: offer first
		// (rtc_leg.go). The bound is short, and the bridge below is what it was
		// in 0.5.1.
		if viaRTC, err := kd.tryRTCJoin(logger); err != nil {
			return err
		} else if viaRTC {
			goto connected
		}

		// Learn our own reachability before the dial when no fresh verdict is cached:
		// a blocked joiner that knows it skips the 15 s accept wait and tells the
		// creator to skip its 15 s dial, so the mixed shape is up in about a second
		// instead of sixteen (measured 2026-09-09: 16 to 26 s on a fresh daemon,
		// 1 s once the verdict was cached). The relay answers a reachable listener
		// within a round trip and a blocked one within its own dial timeout, and
		// the verdict lives probeCacheTTL, so this costs a later join nothing.
		if !kd.IsLocalMode && kd.BridgeAddr != "" {
			kd.mu.Lock()
			probeCtx := kd.ctx
			kd.mu.Unlock()
			kd.ProbeInboundReachability(probeCtx)
		}

		// Leg shape hints for the creator (advisory, see session.PeerHandshakeMessage).
		// Keeping the direct leg needs a creator that knows the shape; its
		// registration says whether it does.
		kd.session.OwnInboundBlocked = kd.InboundBlocked()
		kd.session.OwnMixedLegs = kd.BridgeAddr != "" && kd.PeerMixedLegs()

		// 2. Try direct P2P: IPv6 first, then the public IPv4 from the peer's
		// registration (a NAS with a forwarded port has no IPv6 route to
		// offer). A family the relay could not reach is skipped; dialing it
		// would only burn the timeout.
		directErr := kd.dialPeerDirect(logger, kd.peerDialAddrs(kd.session.PeerPort))

		needBridge := false
		// keepDirectOut: the direct outbound stays (it carries our reads) and only
		// the inbound leg comes from the bridge. Needs a creator that keeps its
		// side of it, which OwnMixedLegs already checked.
		keepDirectOut := false

		switch {
		case directErr == nil:
			// Direct outbound succeeded. Accept inbound with 15s timeout.
			// If the peer can't reach us (firewall blocks inbound IPv6),
			// fall back to bridge for both directions, or keep the direct
			// outbound and bridge only the inbound when the creator can.
			// Nothing reaches our listener, so the peer's dial cannot arrive.
			switch {
			case kd.InboundBlocked() && kd.BridgeAddr != "" && kd.session.OwnMixedLegs:
				logger.Info("Inbound is blocked on this network, keeping the direct outbound and taking the inbound from the bridge")
				keepDirectOut = true
			case kd.InboundBlocked() && kd.BridgeAddr != "":
				logger.Info("Inbound is blocked on this network, taking the bridge without waiting on accept")
				needBridge = true
			default:
				logger.Info("Direct P2P outbound connected, waiting for inbound (15s timeout)")

				// Snapshot under kd.mu: a prior bridge-fallback timeout or a concurrent
				// Shutdown can leave the listener nil here. Accept on a nil interface panics.
				kd.mu.Lock()
				ln := kd.listener
				kd.mu.Unlock()
				if ln == nil {
					logger.Warn("Listener not open for direct P2P inbound accept")
					// Outbound handshake already succeeded; close it so we don't
					// strand the conn and stale crypto state on this bail-out.
					kd.dropOutboundConn()
					kd.session.ResetOutboundCrypto()
					return ErrListenerNotOpen
				}

				release := kd.boundAccept(ln.(deadlineListener), 15*time.Second)
				// Same junk-connection tolerance as the create side: a relay
				// probe or a scanner must not kill the return leg.
				var inConn net.Conn
				var acceptErr error
				for {
					inConn, acceptErr = ln.Accept()
					if acceptErr != nil {
						break
					}
					if hsErr := handshakeOrClose(kd.session, inConn); hsErr != nil {
						if errors.Is(hsErr, session.ErrPeerTooOld) {
							// The creator's flight named no cipher: a verified
							// peer we cannot read, so no bridge round would
							// help.
							release()
							kd.dropOutboundConn()
							kd.session.ResetOutboundCrypto()
							return hsErr
						}
						logger.Warn("Inbound handshake failed, accepting again", "error", hsErr)
						continue
					}
					break
				}
				release()

				if acceptErr != nil && kd.connectAbortRequested() {
					kd.dropOutboundConn()
					kd.session.ResetOutboundCrypto()
					return ErrConnectCancelled
				}
				if acceptErr != nil {
					logger.Warn("Inbound accept failed", "error", acceptErr)
					kd.noteEmptyAcceptWindow() // nothing reached us here; skip the wait next time
					needBridge = kd.BridgeAddr != ""
					if !needBridge {
						if kd.StrictMode {
							return fmt.Errorf("inbound accept timed out; strict mode keeps the relay fallback off")
						}
						return fmt.Errorf("inbound accept timed out and no bridge configured")
					}
					if kd.session.OwnMixedLegs {
						// The creator's own dial to us is timing out right now; it
						// then keeps our leg and dials pair2, as we do here.
						logger.Info("Keeping the direct outbound, taking the inbound from the bridge")
						keepDirectOut = true
						needBridge = false
					}
				} else {
					kd.markInboundReachable()
					kd.ConnectionMode = ModeDirect
					if kd.OnEvent != nil {
						kd.OnEvent(modeEvent(ModeDirect))
					}
				}
			}

			if needBridge {
				logger.Info("Falling back to bridge for both directions")
				// Close the direct outbound; we'll redo both via bridge.
				if c := kd.session.OutboundConn(); c != nil {
					c.Close()
					kd.session.SetOutboundConn(nil)
				}
				kd.session.ResetOutboundCrypto()
			}
			if keepDirectOut {
				inConn, err := kd.dialBridgeDir("pair2", logger)
				if err != nil {
					kd.dropOutboundConn()
					kd.session.ResetOutboundCrypto()
					return fmt.Errorf("bridge dial (inbound): %w", err)
				}
				if err := kd.joinBridgeInbound(inConn); err != nil {
					kd.dropOutboundConn()
					kd.session.ResetOutboundCrypto()
					return fmt.Errorf("bridge inbound handshake: %w", err)
				}
				kd.ConnectionMode = ModeDirectOut
				if kd.OnEvent != nil {
					kd.OnEvent(modeEvent(ModeDirectOut))
				}
			}
		case kd.BridgeAddr != "":
			logger.Warn("Direct P2P failed, falling back to bridge", "error", directErr, "bridge", kd.BridgeAddr)
			needBridge = true
			kd.session.ResetOutboundCrypto()
		default:
			logger.Error("Direct P2P failed and no bridge configured", "error", directErr)
			if kd.StrictMode {
				return fmt.Errorf("direct P2P failed; strict mode keeps the relay fallback off: %w", directErr)
			}
			return directErr
		}

		if needBridge {
			if err := kd.joinOverBridge(logger); err != nil {
				return err
			}
			kd.ConnectionMode = ModeBridge
			if kd.OnEvent != nil {
				kd.OnEvent(modeEvent(ModeBridge))
			}
		}
	}

connected:
	return kd.finishConnect(logger)
}

// joinOverBridge takes both legs over the bridge. After a failure neither stays
// open: the bridge pairs by room, so the next try met this side's own first leg
// there, and the friend who came found nobody.
func (kd *KeibiDrop) joinOverBridge(logger *slog.Logger) (err error) {
	outConn, err := kd.dialBridgeDir("pair1", logger)
	if err != nil {
		return fmt.Errorf("bridge dial (outbound): %w", err)
	}
	if err := session.PerformOutboundHandshakeOnConn(kd.session, outConn); err != nil {
		outConn.Close()
		return fmt.Errorf("bridge outbound handshake: %w", err)
	}
	defer func() {
		if err != nil {
			kd.dropOutboundConn()
			kd.session.ResetOutboundCrypto()
		}
	}()
	inConn, err := kd.dialBridgeDir("pair2", logger)
	if err != nil {
		return fmt.Errorf("bridge dial (inbound): %w", err)
	}
	if err := kd.joinBridgeInbound(inConn); err != nil {
		return fmt.Errorf("bridge inbound handshake: %w", err)
	}
	return nil
}

// Connect determines the creator/joiner role automatically using
// deterministic fingerprint comparison and calls CreateRoom or JoinRoom.
// Lower fingerprint = creator (registers to relay, accepts inbound).
// Higher fingerprint = joiner (fetches from relay, dials out).
func (kd *KeibiDrop) Connect() error {
	kd.supersedeLinklessSession()
	return kd.connect(originUser)
}

func (kd *KeibiDrop) connect(o connectOrigin) error {
	logger := kd.logger.With("method", "connect")
	if kd.session == nil {
		return ErrNilPointer
	}
	ownFP := kd.session.OwnFingerprint
	peerFP := kd.session.PeerFingerprint()
	if peerFP == "" {
		return ErrEmptyFingerprint
	}
	if peerFP == "TOFU" {
		return ErrNoLocalTiebreak
	}
	if ownFP == peerFP {
		return ErrIdenticalFingerprints
	}
	if ownFP < peerFP {
		logger.Info("Fingerprint tiebreak: I am creator", "own", ownFP[:8], "peer", peerFP[:8])
		return kd.runConnect(o, func() error {
			// Said once the connect has the slot, so createRoom takes it back.
			// The words of a refused connect stayed, and the window waited on.
			kd.emitConnectStatus("Waiting for peer to connect...")
			return kd.createRoom()
		})
	}
	logger.Info("Fingerprint tiebreak: I am joiner", "own", ownFP[:8], "peer", peerFP[:8])
	return kd.runConnect(o, kd.joinRoom)
}

// LocalConnectRole picks who creates (listens) vs joins (dials) in local mode.
// Smaller name creates; if names collide (random), smaller address breaks it.
func LocalConnectRole(myName, peerName, myAddr, peerAddr string) (create bool) {
	if myName != peerName {
		return myName < peerName
	}
	return myAddr < peerAddr
}

// DecideLocalRole reports whether this peer should create (listen) rather than join (dial) for
// a local-mode connection to peerName at peerAddr. It feeds LocalConnectRole this peer's LAN
// IPv4 and the peer's bare IP (port/zone stripped), so colliding names compare like-for-like.
func DecideLocalRole(myName, peerName, peerAddr string) bool {
	logger := slog.Default().With("fn", "DecideLocalRole")
	peerIP := peerAddr
	if ip, _, _, err := ParsePeerDirectAddress(peerAddr); err == nil {
		peerIP = ip
	}
	myAddr := GetDiscoveryLANAddress()
	if myName == peerName && myAddr == peerIP {
		logger.Warn("Local role tie unresolved, both peers may pick the same role", "peer-name", peerName, "peer-addr", peerIP)
	}
	return LocalConnectRole(myName, peerName, myAddr, peerIP)
}

// connectRetryWait bounds how long a caller waits for a connect that a cancel
// is unwinding before it is refused outright.
const connectRetryWait = 60 * time.Second

// inflightConnect is the one CreateRoom or JoinRoom while it runs: the peer it
// dials, the abort context a cancel ends its long waits through, and its
// result for the callers that joined it.
type inflightConnect struct {
	peerFP      string
	origin      connectOrigin
	abortCtx    context.Context
	abortCancel context.CancelFunc
	done        chan struct{} // closed when the connect returns; err is set first
	err         error
}

// connectOrigin says who asked for a connect: a person or an agent, the
// auto-connect watchdog, or the LAN listen. A person may displace the watchdog,
// never the reverse, and both end the listen.
type connectOrigin int

const (
	originUser connectOrigin = iota
	originWatchdog
	// originListen is ListenLAN's create: it waits for whoever taps. It
	// never joins or ends another connect.
	originListen
)

// runConnect runs body as the one connect in flight, from any frontend. Each
// frontend guards its own button (room_action, OpInProgress, the mobile op
// state), and none of them sees the engine's auto-connect dial. A click during
// one reached CreateRoom again (2026-09-16, 0.4.8) and opened a second bridge
// leg with the same pair1 token: the bridge paired the creator with itself and
// the real joiner read EOF.
//
// A second caller for the same peer joins the connect in flight and gets its
// result. A person or an agent asking for another peer displaces it: their
// choice wins over the watchdog. A caller that lands while a cancel unwinds
// the connect waits for the slot instead of failing.
func (kd *KeibiDrop) runConnect(o connectOrigin, body func() error) error {
	p, joined, err := kd.beginConnect(o)
	if err != nil {
		return err
	}
	if joined {
		<-p.done
		return p.err
	}
	err = body()
	kd.endConnect(p, err)
	return err
}

// beginConnect takes the connect slot, or returns the connect to join.
func (kd *KeibiDrop) beginConnect(o connectOrigin) (p *inflightConnect, joined bool, err error) {
	deadline := time.Now().Add(connectRetryWait)
	for {
		kd.mu.Lock()
		cur := kd.inflight
		want := ""
		if kd.session != nil {
			want = kd.session.PeerFingerprint()
		}
		if cur == nil {
			// Under kd.mu with onBusyWord: a busy word lands before this
			// connect starts or ends it once started.
			busy := kd.callBusyLocked(want)
			if busy == nil {
				ctx, cancel := context.WithCancel(context.Background())
				p = &inflightConnect{peerFP: want, origin: o, abortCtx: ctx, abortCancel: cancel, done: make(chan struct{})}
				kd.inflight = p
			}
			kd.mu.Unlock()
			if busy != nil {
				return nil, false, busy
			}
			kd.connectInFlight.Store(true)
			kd.connectAborted.Store(false)
			kd.connectCancelled.Store(false)
			return p, false, nil
		}
		kd.mu.Unlock()
		switch {
		case o == originListen:
			// The passive listen waits only on a free slot; the surface
			// starts it again once it is idle.
			return nil, false, ErrConnectInProgress
		case kd.connectAbortRequested():
			// A cancel is unwinding it; the slot frees shortly.
		case cur.origin == originListen:
			// The connect in flight is the LAN listen. A person's connect and
			// the watchdog's dial both end it, a typed address too: a join that
			// folded into the listen never dialed.
			kd.logger.Info("Connect ends the LAN listen in flight", "watchdog", o == originWatchdog)
			kd.lanListenDisplaced.Store(true)
			kd.connectCancelled.Store(true)
			kd.abortConnect()
		case want != "" && cur.peerFP == want:
			kd.logger.Info("Connect joins the one already in flight to the same peer")
			return cur, true, nil
		case o == originUser && want != "":
			kd.logger.Info("Connect displaces the one in flight: another peer was asked for")
			kd.connectCancelled.Store(true)
			kd.abortConnect()
		default:
			kd.logger.Info("Connect refused: one is already in flight")
			return nil, false, ErrConnectInProgress
		}
		if !time.Now().Before(deadline) {
			kd.logger.Info("Connect refused: the one in flight did not unwind in time")
			return nil, false, ErrConnectInProgress
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// supersedeLinklessSession ends a session that is still marked running but
// has no link: its reconnect is retrying, waiting for the peer, or gave up. One
// whose friend said goodbye ends by itself in a moment, and it waits for that.
// Before, a person's connect in that window answered "already running" until
// the retry budget ran out, and a browser tab reloaded mid-reconnect could not
// pair again without a disconnect first (KeibiDropWeb issue 67). It runs
// before the role is picked, because Stop's teardown makes a new session and
// an incognito identity changes its fingerprint. The peer the caller
// registered carries over. A session with a live link is left alone, and the
// watchdog never calls this: it defers to the reconnect instead.
func (kd *KeibiDrop) supersedeLinklessSession() {
	if !kd.running.Load() {
		return
	}
	kd.mu.Lock()
	rm := kd.ReconnectManager
	hasFS := kd.FS != nil
	want := ""
	if kd.session != nil {
		want = kd.session.PeerFingerprint()
	}
	kd.mu.Unlock()
	switch {
	case kd.peerLeaving.Load():
		for end := time.Now().Add(connectTeardownWait); kd.running.Load() && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
	case rm == nil || rm.State() == session.ReconnectStateConnected:
		return
	default:
		kd.logger.With("method", "connect").Info("Connect supersedes a session with no link",
			"reconnect_state", rm.State().String())
		if hasFS {
			_ = kd.UnmountFilesystem()
		}
		kd.Stop()
	}
	kd.mu.Lock()
	if kd.session != nil && want != "" && kd.session.PeerFingerprint() == "" {
		kd.session.SetExpectedPeerFingerprint(want)
	}
	kd.mu.Unlock()
}

// endConnect frees the slot and hands the result to the callers that joined.
func (kd *KeibiDrop) endConnect(p *inflightConnect, err error) {
	kd.mu.Lock()
	if kd.inflight == p {
		kd.inflight = nil
	}
	kd.mu.Unlock()
	p.err = err
	close(p.done)
	p.abortCancel()
	kd.connectInFlight.Store(false)
}

// connectAbortRequested reports that a cancel reached the connect in flight.
func (kd *KeibiDrop) connectAbortRequested() bool {
	return kd.connectAborted.Load() || kd.connectCancelled.Load()
}

// abortConnect ends the blocking waits of the connect in flight. The flags
// serve the polling waits; this serves the ones parked on a socket or a timer.
func (kd *KeibiDrop) abortConnect() {
	kd.mu.Lock()
	p := kd.inflight
	kd.mu.Unlock()
	if p != nil {
		p.abortCancel()
	}
}

// connectTeardownWait bounds how long a teardown waits for the connect in
// flight to return. A variable so the test can shrink it.
var connectTeardownWait = 5 * time.Second

// endConnectInFlight cancels the connect in flight and waits for it to return,
// up to connectTeardownWait. A wait parked in Accept ends through the
// listener's deadline, cleared again once the connect returned. The teardown
// calls it before it nils the session: a join woken by the closing listener
// went on to use the nil session and crashed the app on quit (2026-10-08, a
// stuck local-mode join).
func (kd *KeibiDrop) endConnectInFlight() {
	kd.mu.Lock()
	p := kd.inflight
	ln := kd.listener
	kd.mu.Unlock()
	if p == nil {
		return
	}
	kd.CancelPendingConnect()
	dl, _ := ln.(deadlineListener)
	if dl != nil {
		_ = dl.SetDeadline(time.Now())
	}
	select {
	case <-p.done:
	case <-time.After(connectTeardownWait):
		kd.logger.Warn("The connect in flight did not return before the teardown")
	}
	if dl != nil {
		_ = dl.SetDeadline(time.Time{})
	}
}

// boundAccept gives the Accept that follows its time, and ends it when the
// connect in flight is cancelled, also when that happened just before: this
// deadline took the place of the one a busy word had set, and the join waited for
// good (CI, 2026-12-30). release ends the watch and clears the deadline.
func (kd *KeibiDrop) boundAccept(ln deadlineListener, limit time.Duration) (release func()) {
	_ = ln.SetDeadline(time.Now().Add(limit))
	abort := context.Background()
	kd.mu.Lock()
	if kd.inflight != nil {
		abort = kd.inflight.abortCtx
	}
	kd.mu.Unlock()
	ended := make(chan struct{})
	stop := context.AfterFunc(abort, func() {
		_ = ln.SetDeadline(time.Now())
		close(ended)
	})
	return func() {
		if !stop() {
			<-ended
		}
		_ = ln.SetDeadline(time.Time{})
	}
}

// connectAbortDone is what a blocking wait selects on. Nil outside a connect,
// and a nil channel never fires.
func (kd *KeibiDrop) connectAbortDone() <-chan struct{} {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.inflight == nil {
		return nil
	}
	return kd.inflight.abortCtx.Done()
}

// closeOnAbort closes c when a cancel arrives while a handshake waits on it, so
// the wait returns at once instead of at its deadline. stop ends the watch.
func (kd *KeibiDrop) closeOnAbort(c net.Conn) (stop func()) {
	done := make(chan struct{})
	abort := kd.connectAbortDone()
	go func() {
		select {
		case <-abort:
			_ = c.Close()
		case <-done:
		}
	}()
	return func() { close(done) }
}

func (kd *KeibiDrop) CreateRoom() error {
	return kd.createRoomAs(originUser)
}

// createRoomAs is CreateRoom for the given origin: ListenLAN creates as
// originListen, so a person's connect or the watchdog's dial ends it.
func (kd *KeibiDrop) createRoomAs(o connectOrigin) error {
	kd.supersedeLinklessSession()
	return kd.runConnect(o, kd.createRoom)
}

func (kd *KeibiDrop) createRoom() error {
	defer kd.clearConnectStatus()
	logger := kd.logger.With("method", "create-room")
	if kd.session == nil {
		logger.Warn("Nil pointer deference")
		return ErrNilPointer
	}
	if kd.running.Load() {
		logger.Warn("Already running, aborting...")
		return ErrAlreadyRunning
	}

	kd.prepareBridgePolicy(logger)

	if !kd.IsLocalMode {
		if err := kd.registerRoomToRelay(); err != nil {
			return err
		}
	}

	logger.Info("Waiting for peer to join...")

	// Wait for the expected peer fingerprint (skip if already set, e.g. local mode TOFU).
	if err := kd.waitForPeerFingerprint(); err != nil {
		return err
	}

	// In local mode, exchange public keys before the PQC handshake. When the
	// exchange ran on our own dial to the joiner, our listener cannot be
	// reached and we join instead (lan_role_swap.go).
	if kd.IsLocalMode {
		if err := kd.acceptLocalKeyExchange(logger); err != nil {
			if errors.Is(err, errRolesSwapped) {
				return kd.joinAfterKeyExchange(kd.logger.With("method", "join-room", "role-swap", true))
			}
			return err
		}
	}
	return kd.createAfterKeyExchange(logger)
}

// createAfterKeyExchange is the creator's connect once it holds the joiner's
// keys: a local-mode joiner whose key exchange ran on the creator's dial goes
// on here too.
func (kd *KeibiDrop) createAfterKeyExchange(logger *slog.Logger) error {
	// A leg parked between rounds belongs to this create only.
	defer kd.closeParkedBridgeIn()

	// Rendezvous loop. One round is [direct accept window] then [one bridge attempt].
	// The LOOP supplies the window a human needs, not the per-round timeouts: one person
	// creates, sends the code by chat, the other pastes it. Measured on the WAN pair, the
	// old single round gave up 38s after create and the joiner arrived at 51s. The budget
	// is Timeout, the same 595s the relay registration already lives for, so one number
	// governs the whole connect flow.
	{
		budget := time.Now().Add(Timeout * time.Second)
		for round := 0; ; round++ {
			if kd.connectAbortRequested() {
				return fmt.Errorf("create-room: %w", ErrConnectCancelled)
			}
			done, err := kd.createRendezvousRound(logger, round)
			if err != nil {
				return err
			}
			if done {
				break
			}
			if kd.unanswered() {
				return fmt.Errorf("create-room: %w", ErrNoAnswer)
			}
			if !time.Now().Before(budget) {
				return fmt.Errorf("create-room: no peer arrived within %ds", Timeout)
			}
			// The relay keepalive only starts after a peer connects, and a registration
			// lives relayEntryTTL. Without this refresh the room stops being findable
			// halfway through its own budget and the joiner gets "peer not found".
			// Register once per round, about every 15 s. The relay picks the
			// pair's bridge at the joiner's first fetch and hands it to the
			// creator on its next registration.
			if !kd.IsLocalMode {
				if rErr := kd.registerRoomToRelay(); rErr != nil {
					logger.Warn("Could not refresh the relay registration while waiting", "error", rErr)
				}
			}
			logger.Info("No peer yet; reopening the room for another round",
				"round", round, "remaining", time.Until(budget).Round(time.Second))
		}
	}

	// Reopen listener if it was closed during bridge fallback.
	if kd.listener == nil {
		addr := net.JoinHostPort("", strconv.Itoa(kd.inboundPort))
		newLn, lnErr := listenInbound("tcp", addr)
		if lnErr != nil {
			return fmt.Errorf("reopen listener: %w", lnErr)
		}
		kd.listener = newLn
	}

	return kd.finishConnect(logger)
}

// createRendezvousRound runs one round of the creator's rendezvous: the direct listener
// and one bridge leg are open at the same time for bridgeRoundWait, and the first joiner
// that speaks wins. It reports whether the session is connected. A false with no error
// means nobody arrived, and the caller re-arms for another round while its budget lasts.
func (kd *KeibiDrop) createRendezvousRound(logger *slog.Logger, round int) (bool, error) {
	// On the internet the relay's probe of the public address says whether the
	// joiner's dial can arrive. In local mode the joiner dials the LAN address it
	// discovered, which the probe never tested: a home router with no port forward
	// is blocked to the relay and open to the peer on the same subnet (2026-09-15:
	// the creator went bridge-only on that verdict while the joiner's LAN dial sat
	// in its backlog, and neither side connected).
	inboundBlocked := !kd.IsLocalMode && kd.InboundBlocked()
	roundWait := bridgeRoundWait.Load()
	noPublicAddr := !kd.IsLocalMode && kd.LocalIPv6IP == "" && kd.PublicIPv4() == ""

	// A previous round closed the listener on its way out. Re-arm it, so this round
	// can take a direct joiner.
	if kd.listener == nil && kd.BridgeAddr != "" && round > 0 && !inboundBlocked {
		addr := net.JoinHostPort("", strconv.Itoa(kd.inboundPort))
		if newLn, lnErr := listenInbound("tcp", addr); lnErr == nil {
			kd.listener = newLn
		} else {
			logger.Warn("Could not re-arm the inbound listener for this round", "error", lnErr)
		}
	}

	direct := kd.listener != nil
	switch {
	case kd.listener == nil && kd.BridgeAddr == "":
		return false, fmt.Errorf("create-room: inbound listener not open and no bridge configured")
	case kd.listener == nil:
		logger.Warn("Inbound listener not open (prior bridge fallback), using bridge")
	case noPublicAddr && kd.BridgeAddr != "":
		logger.Info("No public address known, skipping direct P2P, using bridge")
		direct = false
	case inboundBlocked && kd.BridgeAddr != "":
		// Nothing reaches our listener, so the joiner's dial cannot arrive.
		logger.Info("Inbound is blocked on this network, skipping direct P2P, using bridge")
		direct = false
	}

	// Both legs open at once; the first joiner that speaks wins the round. Before
	// 2026-09-09 the round was a direct window THEN a bridge window with the
	// listener closed, so a joiner that arrived during the bridge half landed on
	// the bridge for both legs although its direct dial would have worked
	// (measured on the NAS rig: about every other fresh join).
	arrivals := make(chan roundArrival, 8)
	legs := 0
	var acceptor *directAcceptor
	if direct {
		acceptor = startDirectAcceptor(kd.listener.(deadlineListener), arrivals, roundWait)
		legs++
	}
	bridgeLeg := &bridgeLegHolder{}
	if kd.BridgeAddr != "" {
		if park, skipReason := kd.shouldParkBridgeLeg(kd.session.PeerFingerprint()); park {
			go kd.watchBridgeLeg(logger, bridgeLeg, kd.takeParkedBridgeIn(), roundWait, arrivals)
			legs++
		} else {
			kd.closeParkedBridgeIn()
			skipped := kd.bridgeSkippedRounds.Add(1)
			// Once every four rounds, so a minute of absence is one line.
			if round%4 == 0 {
				logger.Info(skipReason, "round", round, "legs_skipped", skipped)
			}
			if legs == 0 {
				// The bridge was the only leg this round. Wait the round out
				// rather than spinning the create loop, and ask the relay
				// again next time round.
				select {
				case <-time.After(roundWait):
					return false, nil
				case <-kd.connectAbortDone():
					return false, fmt.Errorf("create-room: %w", ErrConnectCancelled)
				}
			}
		}
	}

	// The WebRTC leg, for a browser friend (rtc_leg.go): it answers an offer
	// from the relay's rtc queue and counts as direct. Off for a saved contact
	// of another kind, in local mode, and on a relay without the route.
	rtcLeg := kd.rtcHolder()
	if rtcLeg != nil && !rtcLeg.off() {
		legCtx, legCancel := context.WithCancel(context.Background())
		rtcLeg.arm(legCancel)
		go kd.watchRTCLeg(legCtx, logger, rtcLeg, roundWait, arrivals)
		legs++
	}

	// stopLegs ends whatever leg did not win. The winner's conn is already in the
	// session, and is named so the bridge holder spares it when it is the bridge
	// leg; the other leg is closed, not parked: this round is over for good.
	stopLegs := func(winner net.Conn) {
		if acceptor != nil {
			acceptor.stop()
		}
		bridgeLeg.closeForWinner(winner)
		if rtcLeg != nil {
			rtcLeg.closeForWinner(winner)
		}
	}

	for pending := legs; pending > 0; {
		var a roundArrival
		select {
		case a = <-arrivals:
		case <-kd.connectAbortDone():
			// A cancel arrived mid-round. The legs are closed rather than parked:
			// this create is over and nobody reads them again.
			stopLegs(nil)
			return false, fmt.Errorf("create-room: %w", ErrConnectCancelled)
		}
		switch {
		case a.err != nil && a.via == viaDirect:
			pending--
			if !isTimeout(a.err) {
				logger.Warn("Inbound accept failed this round", "error", a.err)
			}
		case a.err != nil && a.via == viaRTC:
			pending--
			rtcLeg.noteError(logger, a.err)
		case a.err != nil:
			pending--
			switch {
			case a.conn != nil && isTimeout(a.err):
				// Nobody spoke; the bridge may still pair the room next round.
				kd.parkBridgeIn(a.conn)
				logger.Info("No joiner on the bridge this round")
			case a.conn != nil:
				_ = a.conn.Close()
			default:
				logger.Warn("Bridge leg unavailable this round", "error", a.err)
			}
		case a.via == viaDirect:
			// The public internet delivers junk connections: the relay's
			// reachability probe and port scanners connect and close. A failed
			// handshake must not kill the room; the acceptor keeps accepting.
			// This is safe: the handshake writes to the session only after the
			// fingerprint check passes.
			if hsErr := handshakeOrClose(kd.session, a.conn); hsErr != nil {
				if errors.Is(hsErr, session.ErrPeerTooOld) {
					// A verified joiner whose flight named no cipher. Its
					// fingerprint passed, so this is the friend, on a build
					// this one cannot read; no later round changes that.
					stopLegs(nil)
					return false, hsErr
				}
				logger.Warn("Inbound handshake failed, accepting again", "error", hsErr)
				continue
			}
			stopLegs(nil)
			return kd.finishDirectInbound(logger, a.conn)
		case a.via == viaRTC: // a browser's channels opened; its flight follows
			if err := session.PerformInboundHandshakeWait(kd.session, a.conn, roundWait); err != nil {
				kd.session.ResetInboundCrypto()
				rtcLeg.closeLegs()
				if errors.Is(err, session.ErrPeerTooOld) {
					stopLegs(nil)
					return false, err
				}
				logger.Info("WebRTC leg handshake failed", "error", err)
				pending--
				continue
			}
			stopLegs(a.conn)
			return kd.finishRTCInbound(logger, rtcLeg.take())
		default: // a joiner spoke on the bridge leg
			if err := session.PerformInboundHandshakeWait(kd.session, a.conn, roundWait); err != nil {
				kd.session.ResetInboundCrypto()
				_ = a.conn.Close()
				if errors.Is(err, session.ErrPeerTooOld) {
					stopLegs(nil)
					return false, err
				}
				logger.Info("Bridge leg handshake failed", "error", err)
				pending--
				continue
			}
			stopLegs(a.conn)
			return kd.finishBridgeInbound(logger)
		}
	}

	// Nobody arrived. The listener stays open for the next round: closing it
	// here reset a dial that had just landed in its backlog (seen 2026-09-09
	// 20:49: the joiner read "connection reset" 33 ms after connecting and fell
	// to all-bridge), and a dial in the gap got "connection refused" with the
	// same outcome. A dial nobody reads is no longer a hazard: the joiner waits
	// for the leg acknowledgement, and the next round's acceptor answers it.
	// An empty window says nothing about reachability (the joiner had not
	// arrived yet), so it marks nothing: the first round used to mark the
	// inbound blocked when no probe verdict existed, which turned every later
	// round bridge-only and advertised "blocked" to the joiner (BUGS 33). The
	// relay probe is the reachability oracle; the joiner's accept window, where
	// a dial was due, is the other evidence (JoinRoom).
	return false, nil
}

// finishDirectInbound completes a round whose joiner arrived on the listener: the
// return leg is dialed directly, or taken from the bridge (for our outbound only
// when the joiner keeps its direct leg, for both legs otherwise).
func (kd *KeibiDrop) finishDirectInbound(logger *slog.Logger, conn net.Conn) (bool, error) {
	// Direct inbound succeeded; the accept loop verified the handshake.
	kd.markInboundReachable()

	addr, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return false, fmt.Errorf("failed to cast TCP address")
	}
	peerIP := addr.IP.String()
	if addr.Zone != "" {
		peerIP = peerIP + "%" + addr.Zone
	}
	kd.PeerIPv6IP = peerIP

	// Try direct outbound to peer. If it fails (peer behind firewall), fall
	// back to the bridge: for both legs with an old joiner, for our outbound
	// only with a joiner that keeps its direct leg (it says so in its
	// handshake). One that also says its inbound is blocked spares us the
	// dial that would only time out.
	outboundAddr := net.JoinHostPort(peerIP, strconv.Itoa(kd.session.PeerPort))
	mixed := kd.session.PeerMixedLegs && kd.BridgeAddr != ""
	var dialErr error
	if mixed && kd.session.PeerInboundBlocked {
		dialErr = errPeerInboundBlocked
		logger.Info("Joiner advertises a blocked inbound; skipping the direct dial")
	} else {
		// The address it dialed us from first, then the other family it
		// advertised: a joiner that reached us over IPv4 may take its own
		// inbound over IPv6, or the other way round.
		addrs := []string{outboundAddr}
		for _, a := range kd.peerDialAddrs(kd.session.PeerPort) {
			if a != outboundAddr {
				addrs = append(addrs, a)
			}
		}
		if kd.IsLocalMode {
			// A listener on the LAN answers within milliseconds; a firewall
			// that drops the dial must not hold the joiner's reverse leg.
			if kd.session.PeerReverseLeg && reverseLegAccept.Load() {
				// The joiner may dial its reverse leg while this dial is in
				// flight: the listener keeps it until we return.
				defer kd.openToReverseLegs()()
			}
			dialErr = lanDialBack.Load()(kd, logger, addrs)
		} else {
			dialErr = kd.dialPeerDirect(logger, addrs)
		}
	}
	switch {
	case dialErr == nil:
		if kd.IsLocalMode {
			kd.ConnectionMode = ModeLAN
		} else {
			kd.ConnectionMode = ModeDirect
		}
	case kd.IsLocalMode && kd.session.PeerReverseLeg && reverseLegAccept.Load():
		// The joiner's listener cannot be reached and local mode has no bridge:
		// the joiner dials once more, and that connection is our outbound leg.
		// No crypto reset: the outbound handshake derives its own key.
		logger.Info("Dial back to the joiner failed; taking its reverse leg", "error", dialErr)
		if err := kd.acceptReverseLeg(logger); err != nil {
			return false, fmt.Errorf("lan reverse leg: %w (dial back: %v)", err, dialErr)
		}
		kd.ConnectionMode = ModeLAN
	case mixed:
		// Keep the accepted leg (it carries the joiner's reads) and take only
		// our outbound from the bridge. No crypto reset: the outbound
		// handshake derives its own key, and the suite the inbound negotiated
		// is the one the joiner's session already holds.
		logger.Info("Joiner keeps its direct leg; taking our outbound from the bridge", "error", dialErr)
		outConn, err := kd.dialBridgeDir("pair2", logger)
		if err != nil {
			return false, fmt.Errorf("bridge dial (outbound): %w", err)
		}
		if err := session.PerformOutboundHandshakeOnConn(kd.session, outConn); err != nil {
			outConn.Close()
			return false, fmt.Errorf("bridge outbound handshake: %w", err)
		}
		kd.ConnectionMode = ModeDirectIn
	case kd.BridgeAddr != "":
		logger.Warn("Direct outbound to peer failed, falling back to bridge for outbound", "error", dialErr)
		// Reset outbound crypto state for bridge handshake.
		kd.session.ResetOutboundCrypto()
		// Close direct inbound too; we need both via bridge.
		if c := kd.session.InboundConn(); c != nil {
			c.Close()
			kd.session.SetInboundConn(nil)
		}
		kd.session.ResetInboundCrypto()
		// The joiner takes the bridge for both legs as well and waits on pair2
		// for our outbound while dialing pair1 for its own; this round's bridge
		// leg is gone, so open a fresh one for it.
		logger.Info("Bridge mode: connecting to relay", "addr", kd.BridgeAddr)
		if !kd.bridgeInbound(logger) {
			return false, nil
		}
		return kd.finishBridgeInbound(logger)
	default:
		return false, dialErr
	}
	if kd.OnEvent != nil {
		kd.OnEvent(modeEvent(kd.ConnectionMode))
	}
	return true, nil
}

// finishBridgeInbound completes a round whose inbound leg is on the bridge: the
// outbound leg is dialed on pair2.
func (kd *KeibiDrop) finishBridgeInbound(logger *slog.Logger) (bool, error) {
	kd.ConnectionMode = ModeBridge
	if kd.OnEvent != nil {
		kd.OnEvent(modeEvent(ModeBridge))
	}
	outConn, err := kd.dialBridgeDir("pair2", logger)
	if err != nil {
		return false, fmt.Errorf("bridge dial (outbound): %w", err)
	}
	if err := session.PerformOutboundHandshakeOnConn(kd.session, outConn); err != nil {
		outConn.Close()
		return false, fmt.Errorf("bridge outbound handshake: %w", err)
	}
	return true, nil
}

// ConnectToContact looks up a contact by fingerprint, registers it, and connects.
// It knocks first, so the contact's device connects or shows "wants to
// connect". Without the relay route, the connect runs as in 0.5.1.
func (kd *KeibiDrop) ConnectToContact(fingerprint string) error {
	if kd.AddressBook == nil {
		return fmt.Errorf("no address book loaded")
	}
	c := kd.AddressBook.Lookup(fingerprint)
	if c == nil {
		return fmt.Errorf("contact not found in address book")
	}
	// No knock while a session with someone else is up: a device of mine
	// would connect at once to a device that cannot take it.
	if kd.linkUpWithOther(c.Fingerprint) {
		return ErrConnectedElsewhere
	}
	defer kd.beginCall(c.Fingerprint)()
	if err := kd.Knock(c.Fingerprint, IntentConnect, nil); err != nil && !errors.Is(err, ErrNotFound) {
		kd.logger.Info("Knock before the connect failed; connecting anyway", "method", "connect-to-contact", "error", err)
	}
	return waitForFriend(func() error { return kd.connectToContactNoKnock(c.Fingerprint) })
}

// ConnectAndWait is Connect for a window with a Cancel button. It counts as a call,
// so that a cancel between two looks ends it too.
func (kd *KeibiDrop) ConnectAndWait() error {
	fp, _ := kd.GetPeerFingerprint()
	defer kd.beginCall(fp)()
	return waitForFriend(kd.Connect)
}

// waitForFriend runs connect again while nobody is there, for as long as the side
// that creates waits. Only the two codes decide which side a device is: one person
// waited ten minutes for the friend's Accept, and the other one was told after a
// minute to check the code. A cancel ends the call (beginCall), and with it the
// next try.
func waitForFriend(connect func() error) error {
	until := time.Now().Add(Timeout * time.Second)
	for {
		err := connect()
		if !FriendNotThere(err) || !time.Now().Before(until) {
			return err
		}
	}
}

// FriendNotThere reports whether a connect found nobody: the friend is not on the
// relay yet, or the room they left there by an earlier session led to no one.
func FriendNotThere(err error) bool {
	var wait net.Error
	return errors.Is(err, ErrPeerNotOnRelay) || (errors.As(err, &wait) && wait.Timeout())
}

// SaveCurrentPeerAsContact saves the currently connected peer as a named contact.
func (kd *KeibiDrop) SaveCurrentPeerAsContact(name string) error {
	if kd.AddressBook == nil {
		return fmt.Errorf("no address book loaded")
	}
	if kd.session == nil {
		return ErrNilPointer
	}
	if !kd.session.PeerIsPersistent {
		return fmt.Errorf("peer is in incognito mode and cannot be saved")
	}
	fp := kd.session.PeerFingerprint()
	if fp == "" || fp == "TOFU" {
		return fmt.Errorf("no verified peer fingerprint")
	}
	// The contact keeps the name and kind the peer declared in its handshake,
	// and gets the trust level the usage answer sets.
	_, _, theirName, theirKind := kd.session.PeerInfo()
	return kd.saveContact(fp, name, theirName, theirKind, kd.DefaultTrust())
}

// IsPeerPersistent returns whether the currently connected peer has a stable identity.
func (kd *KeibiDrop) IsPeerPersistent() bool {
	if kd.session == nil {
		return false
	}
	return kd.session.PeerIsPersistent
}

// NotifyDisconnect sends a best-effort DISCONNECT notification to the peer
// so they can clean up immediately instead of waiting for health monitor timeout.
func (kd *KeibiDrop) NotifyDisconnect() {
	logger := kd.logger.With("method", "notify-disconnect")
	// A create or join that is still waiting for its peer has no session yet, so
	// kd.Stop returns early and cannot reach it. The polling waits watch this
	// flag; abortConnect ends the ones parked on a socket or a timer, and
	// cancelCalls the ones whose answer or knock is still on its way.
	kd.cancelCalls()
	kd.connectAborted.Store(true)
	kd.abortConnect()
	if kd.session == nil || kd.session.GRPCClient == nil {
		logger.Warn("Skipping disconnect notification: no session or gRPC client")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := kd.sendNotify(ctx, &bindings.NotifyRequest{
		Type: bindings.NotifyType_DISCONNECT,
	})
	if err != nil {
		logger.Warn("Failed to send disconnect notification", "error", err)
	} else {
		logger.Info("Disconnect notification sent successfully")
	}
}

// This is blocking.
func (kd *KeibiDrop) MountFilesystem(toMount string, toSave string, isSecond bool) error {
	logger := kd.logger.With("method", "mount-filesystem")
	logger.Info("Mounting virtual filesystem", "virtual-folder", toMount, "passhtrough-folder", toSave, "isSecond", isSecond)
	if kd.session == nil || kd.KDSvc == nil {
		logger.Warn("Session not established", "error", ErrSessionNotEstablished)
		return ErrSessionNotEstablished
	}

	if kd.FS != nil {
		logger.Warn("Filesystem already mounted", "error", ErrFilesystemAlreadyMounted)
		return ErrFilesystemAlreadyMounted
	}

	fs := filesystem.NewFS(logger)
	kd.wireFS(fs)
	kd.KDSvc.SetFS(fs)

	if err := fs.Mount(filepath.Clean(toMount), isSecond, filepath.Clean(toSave)); err != nil {
		logger.Error("Filesystem mount failed", "error", err)
		return err
	}
	return nil
}

// UnmountFilesystem ends the session's use of the Teleport folder. Every front
// end calls it on a disconnect, whoever ended the session, and on the way out.
// The folder stays mounted and keeps the friend's files and the files programs
// have open, as it does when only the friend leaves (handleNotifyDisconnect):
// the same friend goes on where it was, and a session with another friend clears
// them first (scopeTeleportToFriend). Run unmounts when the app exits. The
// desktop app used to clear them on each disconnect: a program that kept a file
// open read zeros, and what it wrote reached nobody (2026-12-28).
func (kd *KeibiDrop) UnmountFilesystem() error {
	logger := kd.logger.With("method", "unmonut-filesystem")
	logger.Info("Ending the session's use of the virtual filesystem")

	kd.StopConnectionResilience()

	kd.mu.Lock()
	fs := kd.FS
	kd.mu.Unlock()
	if fs == nil {
		logger.Warn("Nil filesystem", "error", ErrNilFilesystem)
		return ErrNilFilesystem
	}

	if kd.KDSvc != nil {
		kd.KDSvc.SetFS(nil)
	}

	fs.CancelInFlight()

	logger.Info("Success")
	return nil
}

// scopeTeleportToFriend makes the Teleport folder the friend's of this session:
// the same friend's files stay, another friend's go, on this side the creator or
// the joiner. A friend with a fixed identity marks its copies on disk, so another
// friend's session leaves them alone after a restart as well. Nil fs is a device
// without the folder.
func (kd *KeibiDrop) scopeTeleportToFriend(fs *filesystem.FS) {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	if fs == nil || s == nil {
		return
	}
	fp := s.PeerFingerprint()
	var tag filesystem.FriendTag
	if s.PeerIsPersistent {
		tag, _ = kd.teleportOfferTag(fp)
	}
	kd.teleportSent.forgetNames()
	left := fs.EnsurePeerScope(fp, tag)
	kd.restoreAwayEdits(fp)
	now := folderFriend{name: kd.peerDisplayName(fp), comesBack: s.PeerIsPersistent}
	kd.mu.Lock()
	before := kd.teleportFriend
	kd.teleportFriend = now
	kd.mu.Unlock()
	if left == "" {
		return
	}
	kd.logger.Info("Teleport shows another friend's files from now on", "friend", identity.ShortCode(fp), "before", identity.ShortCode(left))
	kd.emitEvent("teleport_switched:" + teleportSwitchedText(now, before))
}

// folderFriend is a friend whose files Teleport shows. One without a fixed
// identity, such as a browser, comes as somebody new every time.
type folderFriend struct {
	name      string
	comesBack bool
}

// TeleportFriend names the friend whose files Teleport shows, connected or not;
// "" before the first session.
func (kd *KeibiDrop) TeleportFriend() string {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	return kd.teleportFriend.name
}

// teleportSwitchedText tells the person why files went from the folder, and when
// they come back. Every front end shows it as it is.
func teleportSwitchedText(now, before folderFriend) string {
	text := "Teleport now shows " + now.name + "'s files."
	if before.comesBack {
		text += " " + before.name + "'s come back when you connect with " + before.name + "."
	}
	return text
}
