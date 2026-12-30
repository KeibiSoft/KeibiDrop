//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package service

import (
	"context"
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/wallclock"
	"github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/zeebo/xxh3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	ErrGRPCNotMounted         = status.Error(codes.FailedPrecondition, "filesystem not mounted")
	ErrGRPCInvalidArgument    = status.Error(codes.InvalidArgument, "invalid argument")
	ErrGRPCFailedPrecondition = status.Error(codes.FailedPrecondition, "failed precondition")
	ErrGRPCAlreadyExists      = status.Error(codes.AlreadyExists, "already exists")
	ErrGRPCNotFound           = status.Error(codes.NotFound, "notFound")
	ErrGRPCReadOnlyShare      = status.Error(codes.PermissionDenied, "share is read-only")
	ErrGRPCUnsafePath         = status.Error(codes.InvalidArgument, "path escapes the save root")
)

type KeibidropServiceImpl struct {
	bindings.UnimplementedKeibiServiceServer
	Session      *session.Session
	Logger       *slog.Logger
	SyncTracker  *synctracker.SyncTracker
	OnEvent      func(string)
	OnDisconnect func() // Called (in goroutine) when peer sends DISCONNECT; cancels context to trigger cleanup.
	// OnTransferOffer receives a friend's transfer offer (0.6.0, send.go).
	OnTransferOffer func(*bindings.TransferOfferRequest)
	// OnSharedFileRead receives the LocalFiles key of a no-FUSE shared file the
	// friend opens, so the sharer checks it for edits. It must not block.
	OnSharedFileRead func(name string)
	// PeerCodec is what this side may pack for the connected peer, derived from
	// the handshake. Nil means raw frames.
	PeerCodec func() codec.Policy
	// OthersOnly reports a Teleport file of this side that only other friends
	// were offered: it does not exist for the friend who asks. Nil means none.
	OthersOnly func(path string) bool

	// ShareReadOnly rejects every inbound mutation (add/edit/remove/rename,
	// file or dir) before it touches disk or the tracker. The origin-side
	// guarantee behind the read_only share mode; DISCONNECT still passes.
	ShareReadOnly bool

	// readOnlyRefusalLogged keeps the refusal log to one line per session.
	readOnlyRefusalLogged atomic.Bool

	// readOnlyRefusals counts refused peer mutations. A test reads it to prove
	// the mutation reached this origin, not only that the disk is unchanged.
	readOnlyRefusals atomic.Uint64

	// fs is published while the server is already serving: Run() backfills it
	// after the first mount, and mount/unmount swap it mid-session. Handlers
	// load it atomically through FS() instead of reading a bare field.
	fs atomic.Pointer[filesystem.FS]

	// pendingRemoves buffers REMOVE_FILE events for 1000ms. If an ADD_FILE or
	// RENAME_FILE arrives for the same path within that window, the REMOVE is
	// cancelled (it was part of git's atomic .lock→rename dance, not a real deletion).
	pendingRemovesMu sync.Mutex
	pendingRemoves   map[string]*pendingRemove
	// pendingDirRemoves: a friend's folder removals waiting for their files'
	// buffered removes (bufferRemoveDir); under pendingRemovesMu.
	pendingDirRemoves map[string]*time.Timer
	dirRemoveMu       sync.Mutex // one folder removal at a time (removeFriendDir)
}

// FS returns the current FUSE tree, or nil before the first publish or after
// unmount. Handlers nil-check per call.
func (kd *KeibidropServiceImpl) FS() *filesystem.FS { return kd.fs.Load() }

// SetFS publishes the FUSE tree to running handlers.
func (kd *KeibidropServiceImpl) SetFS(f *filesystem.FS) { kd.fs.Store(f) }

// statFromAttr builds a fuse.Stat_t from a peer-sent Attr. Remote files are
// presented as owned by the current user; Nlink is always 1.
func statFromAttr(a *bindings.Attr) *fuse.Stat_t {
	return &fuse.Stat_t{
		Dev:      a.Dev,
		Ino:      a.Ino,
		Mode:     a.Mode,
		Nlink:    1,
		Uid:      uint32(os.Getuid()),
		Gid:      uint32(os.Getgid()),
		Size:     a.Size,
		Atim:     fuse.NewTimespec(time.Unix(0, int64(a.AccessTime))),
		Mtim:     fuse.NewTimespec(time.Unix(0, int64(a.ModificationTime))),
		Ctim:     fuse.NewTimespec(time.Unix(0, int64(a.ChangeTime))),
		Birthtim: fuse.NewTimespec(time.Unix(0, int64(a.BirthTime))),
		Flags:    a.Flags,
	}
}

func (kd *KeibidropServiceImpl) Debug(context.Context, *bindings.DebugRequest) (*bindings.DebugResponse, error) {
	kd.Logger.Info("Debug called. Success!")

	return &bindings.DebugResponse{}, nil
}

func (kd *KeibidropServiceImpl) Notify(_ context.Context, req *bindings.NotifyRequest) (*bindings.NotifyResponse, error) {
	logger := kd.Logger.With("method", "notify", "req-type", req.Type, "path", req.Path)

	// Handle DISCONNECT before FS checks — it doesn't need a mounted filesystem.
	if req.Type == bindings.NotifyType_DISCONNECT {
		logger.Info("Peer requested graceful disconnect")
		kd.cancelAllPendingRemoves()
		if kd.OnEvent != nil {
			kd.OnEvent("peer_disconnected:")
		}
		// Cancel context in a goroutine to trigger Run()'s ctx.Done() cleanup.
		// Must not call Stop() directly here — it tears down the gRPC server
		// we're currently handling a request on, which would deadlock.
		if kd.OnDisconnect != nil {
			go kd.OnDisconnect()
		}
		return &bindings.NotifyResponse{Status: "ok"}, nil
	}

	// Read-only share: refuse every peer mutation before it reaches disk or
	// the tracker. Log once per session, not once per refused notify.
	if kd.ShareReadOnly {
		kd.readOnlyRefusals.Add(1)
		if kd.readOnlyRefusalLogged.CompareAndSwap(false, true) {
			logger.Warn("Refusing peer mutation: share is read-only", "first-path", req.Path)
		}
		return nil, ErrGRPCReadOnlyShare
	}
	// Reject a peer path that could escape the save root, before it reaches the tracker.
	if isUnsafeNotify(req.Type, req.Path, req.OldPath) {
		logger.Warn("Refusing peer path outside the save root", "oldPath", req.OldPath)
		return nil, ErrGRPCUnsafePath
	}

	// Drop macOS/FUSE internal files — ephemeral, never meant to be synced.
	if IsInternalPath(req.Path) {
		// FUSE turns unlink of a still-open file into a rename to
		// .fuse_hiddenN. Drop the hidden name but keep the effect: the
		// source left the folder. Apply it as a buffered remove.
		if req.Type == bindings.NotifyType_RENAME_FILE &&
			strings.Contains(req.Path, ".fuse_hidden") &&
			req.OldPath != "" && !strings.Contains(req.OldPath, ".fuse_hidden") {
			logger.Info("Rename to FUSE hidden name, buffering remove of source", "path", req.OldPath)
			// Base 0: the rename base describes the hidden target, not
			// the source leaving the folder.
			kd.bufferRemove(req.OldPath, 0, logger)
		}
		return &bindings.NotifyResponse{}, nil
	}

	if kd.FS() == nil && kd.SyncTracker == nil {
		logger.Warn("Filesystem not mounted")
		return nil, ErrGRPCNotMounted
	}

	switch req.Type {
	case bindings.NotifyType_UNKNOWN:
		logger.Warn("Unknown notification")
		return nil, ErrGRPCInvalidArgument
	case bindings.NotifyType_ADD_DIR:
		logger.Info("Mkdir called")
		kd.cancelPendingDirRemove(req.Path) // the folder is back

		// Without a mount there is no tree to add a folder to; files under it
		// still arrive with their paths. Same rule as ADD_FILE.
		if kd.FS() == nil || kd.FS().Root() == nil {
			logger.Debug("No filesystem, directory not mirrored")
			return &bindings.NotifyResponse{}, nil
		}

		if kd.FS().Root() == nil {
			logger.Warn("Nil Root FS")
			return nil, ErrGRPCFailedPrecondition
		}

		err := kd.FS().Root().MkdirFromPeer(req.Path, 0755) // Use FromPeer to avoid notification loop.
		if err != 0 {
			return nil, ErrGRPCFailedPrecondition
		}
	case bindings.NotifyType_EDIT_DIR:
		logger.Info("Edit dir is not implemented")
		// TODO: Modify the attr time as per the client payload.
	case bindings.NotifyType_REMOVE_DIR:
		// The friend removed the folder. Its files' removes wait 1000 ms
		// (bufferRemove), so the folder's removal waits longer, then takes
		// what is left only when none of it is this side's (removeFriendDir).
		logger.Info("Buffering folder remove", "path", req.Path)
		kd.bufferRemoveDir(req.Path, logger)
	case bindings.NotifyType_ADD_FILE:
		// Cancel any pending buffered REMOVE for this path — the file wasn't
		// really deleted, git just did REMOVE→CREATE as part of atomic write.
		kd.CancelPendingRemove(req.Path)

		if req.Attr == nil {
			logger.Error("Failed to add file, invalid attr", "error", ErrGRPCInvalidArgument)
			return nil, ErrGRPCInvalidArgument
		}

		if (kd.FS() == nil || kd.FS().Root() == nil) && kd.SyncTracker != nil {
			kd.SyncTracker.RemoteFilesMu.Lock()
			defer kd.SyncTracker.RemoteFilesMu.Unlock()
			existing, ok := kd.SyncTracker.RemoteFiles[req.Path]
			if ok {
				// A smaller size is usually a stale temp-file ADD arriving after a
				// rename set the real size; those carry an older mtime, so reject
				// only when older. A real shrink (git HEAD 25->21) is newer: accept.
				// Strict <: equal-mtime shrink is accepted; reject only provably stale ADDs.
				if uint64(req.Attr.Size) < existing.Size &&
					req.Attr.ModificationTime < existing.LastEditTime {
					logger.Info("Ignoring stale ADD_FILE (smaller, older mtime)",
						"path", req.Path, "staleSize", req.Attr.Size, "currentSize", existing.Size)
					return &bindings.NotifyResponse{}, nil
				}
				// Update existing entry (peer overwrote the file).
				existing.Size = uint64(req.Attr.Size)
				existing.LastEditTime = req.Attr.ModificationTime
				existing.Atime = req.Attr.AccessTime
				existing.Mode = req.Attr.Mode
				existing.BaseMtimeNs = req.BaseMtimeNs
				logger.Info("Updated existing remote file", "path", req.Path, "newSize", req.Attr.Size)
				return &bindings.NotifyResponse{}, nil
			}

			kd.SyncTracker.RemoteFiles[req.Path] = &synctracker.File{
				Name:         req.Name,
				RelativePath: req.Path,
				Size:         uint64(req.Attr.Size),
				LastEditTime: req.Attr.ModificationTime,
				CreatedTime:  req.Attr.BirthTime,
				Atime:        req.Attr.AccessTime,
				Mode:         req.Attr.Mode,
				BaseMtimeNs:  req.BaseMtimeNs,
			}

			if kd.OnEvent != nil {
				kd.OnEvent(fmt.Sprintf("file_arrived:%s:%d", req.Name, req.Attr.Size))
			}

			return &bindings.NotifyResponse{}, nil
		}

		if kd.FS() == nil {
			logger.Warn("Nil FS")
			return nil, ErrGRPCFailedPrecondition
		}

		if kd.FS().Root() == nil {
			logger.Warn("Nil Root FS")
			return nil, ErrGRPCFailedPrecondition
		}

		if handled, err := kd.lateAnnounceOfGoneName(logger, req); handled {
			if err != nil {
				return nil, ErrGRPCInvalidArgument
			}
			return &bindings.NotifyResponse{}, nil
		}

		err := kd.FS().Root().AddRemoteFileWithBase(logger, req.Path, req.Name, statFromAttr(req.Attr), req.BaseMtimeNs)
		if err != nil {
			return nil, ErrGRPCInvalidArgument
		}

		// Mirror into SyncTracker so the desktop/mobile file list (which reads
		// SyncTracker.RemoteFiles) shows files added over the FUSE path (#164).
		kd.upsertRemoteInTracker(req)

		if kd.OnEvent != nil {
			name := req.Name
			if name == "" {
				name = filepath.Base(req.Path)
			}
			kd.OnEvent(fmt.Sprintf("file_arrived:%s:%d", name, req.Attr.Size))
		}
	case bindings.NotifyType_EDIT_FILE:
		kd.CancelPendingRemove(req.Path)

		if req.Attr == nil {
			logger.Error("Failed to add file, invalid attr", "error", ErrGRPCInvalidArgument)
			return nil, ErrGRPCFailedPrecondition
		}

		if (kd.FS() == nil || kd.FS().Root() == nil) && kd.SyncTracker != nil {
			kd.SyncTracker.RemoteFilesMu.Lock()
			defer kd.SyncTracker.RemoteFilesMu.Unlock()
			f, ok := kd.SyncTracker.RemoteFiles[req.Path]
			if !ok {
				name := req.Name
				if name == "" {
					name = filepath.Base(req.Path)
				}
				kd.SyncTracker.RemoteFiles[req.Path] = &synctracker.File{
					Name:         name,
					RelativePath: req.Path,
					Size:         uint64(req.Attr.Size),
					LastEditTime: req.Attr.ModificationTime,
					CreatedTime:  req.Attr.BirthTime,
					Atime:        req.Attr.AccessTime,
					Mode:         req.Attr.Mode,
					BaseMtimeNs:  req.BaseMtimeNs,
				}
			} else {
				f.Name = req.Name
				f.RelativePath = req.Path
				f.Size = uint64(req.Attr.Size)
				f.LastEditTime = req.Attr.ModificationTime
				f.CreatedTime = req.Attr.BirthTime
				f.Atime = req.Attr.AccessTime
				f.Mode = req.Attr.Mode
				f.BaseMtimeNs = req.BaseMtimeNs
			}

			if kd.OnEvent != nil {
				name := req.Name
				if name == "" {
					name = filepath.Base(req.Path)
				}
				kd.OnEvent(fmt.Sprintf("file_arrived:%s:%d", name, req.Attr.Size))
			}

			return &bindings.NotifyResponse{}, nil
		}

		if kd.FS() == nil {
			logger.Warn("Nil FS")
			return nil, ErrGRPCFailedPrecondition
		}

		if kd.FS().Root() == nil {
			logger.Warn("Nil Root FS")
			return nil, ErrGRPCFailedPrecondition
		}

		if handled, err := kd.lateAnnounceOfGoneName(logger, req); handled {
			if err != nil {
				return nil, ErrGRPCFailedPrecondition
			}
			return &bindings.NotifyResponse{}, nil
		}

		err := kd.FS().Root().EditRemoteFileWithBase(logger, req.Path, req.Name, statFromAttr(req.Attr), req.BaseMtimeNs)

		if err != nil {
			return nil, ErrGRPCFailedPrecondition
		}

		// Keep SyncTracker in sync on the FUSE path too (#164).
		kd.upsertRemoteInTracker(req)
	case bindings.NotifyType_REMOVE_FILE:
		// Buffer REMOVE for 1000ms. Git's atomic write pattern is:
		//   REMOVE HEAD → CREATE HEAD → RENAME HEAD.lock (all within <1ms)
		// If an ADD_FILE or RENAME_FILE arrives for the same path within the
		// window, the REMOVE is cancelled — it was part of an atomic write,
		// not a real user deletion.
		logger.Info("Buffering remove (1000ms)", "path", req.Path)
		kd.bufferRemove(req.Path, req.BaseMtimeNs, logger)
	case bindings.NotifyType_RENAME_FILE:
		// Cancel pending removes for both old and new path.
		// Git renames .lock→final: the final path may have a pending REMOVE.
		kd.CancelPendingRemove(req.Path)
		kd.CancelPendingRemove(req.OldPath)

		// Peer renamed/moved a file. OldPath -> Path.
		logger.Info("Rename file", "oldPath", req.OldPath, "newPath", req.Path)

		isDirRename := false
		ownSource := false // the friend moved a file of ours, not one it sent
		if kd.FS() != nil && kd.FS().Root() != nil {
			// On a disk that ignores case, a source that folds onto another
			// entry never entered the mount: the friend's file comes in under
			// its new name. A target that folds onto an entry stays out.
			r := kd.FS().Root()
			if r.CaseAlias(req.OldPath) {
				logger.Info("Rename of a name that is not an entry here: it folds onto another entry, whose file stays", "oldPath", req.OldPath)
				if req.Attr != nil {
					_ = r.AddRemoteFileWithBase(logger, req.Path, filepath.Base(req.Path), statFromAttr(req.Attr), req.BaseMtimeNs)
				}
				return &bindings.NotifyResponse{}, nil
			}
			if r.CaseClash(req.Path, req.OldPath) != "" {
				return &bindings.NotifyResponse{}, nil
			}
			// The same for a source that another friend's copy holds here, and
			// such a copy leaves the target's name first.
			if r.OthersCopy(req.OldPath) {
				if req.Attr != nil {
					_ = r.AddRemoteFileWithBase(logger, req.Path, filepath.Base(req.Path), statFromAttr(req.Attr), req.BaseMtimeNs)
				}
				return &bindings.NotifyResponse{}, nil
			}
			if err := r.MakeRoom(req.Path); err != nil {
				logger.Error("Another friend's copy could not be moved aside, so the rename stays out", "path", req.Path, "error", err)
				return &bindings.NotifyResponse{}, nil
			}
			defer r.CaseUnclaim(req.Path)
			defer r.CaseRenamed(req.Path)
			oldDiskPath := filepath.Clean(filepath.Join(kd.FS().Root().RealPathOfFile, req.OldPath))
			newDiskPath := filepath.Clean(filepath.Join(kd.FS().Root().RealPathOfFile, req.Path))

			// Crossing directory moves: applying the peer's move over ours
			// nests the trees. The rank keeps ONE move; the loser undoes.
			if crossed, ourNew, ourOld := kd.FS().Root().CrossingDirMove(req.OldPath, req.Path); crossed {
				if kd.FS().Root().TieBreakPeerWins.Load() {
					if undoErr := kd.FS().Root().UndoLocalDirMove(ourNew, ourOld); undoErr != nil {
						logger.Error("Crossing-move undo failed, applying the peer move on top",
							"ourMove", ourOld+" -> "+ourNew, "error", undoErr)
					} else {
						logger.Info("Crossing directory moves: peer outranks, local move undone",
							"ourMove", ourOld+" -> "+ourNew)
					}
				} else {
					logger.Info("Crossing directory moves: local move outranks, peer move skipped",
						"peerMove", req.OldPath+" -> "+req.Path)
					return &bindings.NotifyResponse{}, nil
				}
			}

			// A swap whose declared base is older than LOCAL authority must not
			// clobber the disk before the acceptance verdict (which preserves
			// the local bytes as a conflict copy). Git-style flows never trip
			// this: their targets hold no local authority.
			conflictSkip := kd.FS().Root().SwapWouldConflict(req.Path, req.BaseMtimeNs)

			if conflictSkip {
				// The temp's prefetched bytes (if any) refetch under the
				// canonical name after the verdict; drop the litter.
				if rmErr := os.Remove(oldDiskPath); rmErr != nil && !os.IsNotExist(rmErr) {
					logger.Warn("Failed to drop swap temp", "path", oldDiskPath, "error", rmErr)
				}
			} else {
				// Rename the file on disk FIRST, before updating maps.
				// The prefetch deferred cleanup also tries to rename, but it races with
				// this handler — if prefetch finishes before RENAME arrives, the deferred
				// cleanup sees no path change and skips the disk rename.
				if err := os.MkdirAll(filepath.Dir(newDiskPath), 0o755); err != nil {
					logger.Warn("Failed to create dirs for rename", "error", err)
				}
				if err := filesystem.RenameShared(oldDiskPath, newDiskPath); err != nil {
					// Not fatal — file may not exist yet (prefetch still in progress),
					// or prefetch deferred cleanup already moved it.
					if !os.IsNotExist(err) {
						logger.Warn("Disk rename failed", "from", oldDiskPath, "to", newDiskPath, "error", err)
					}
				} else {
					filesystem.MoveSidecar(oldDiskPath, newDiskPath)
					logger.Info("Renamed file on disk", "from", oldDiskPath, "to", newDiskPath)
				}
			}

			// Peek for a local object at the target BEFORE the map re-key:
			// map locks stay sequential, never nested.
			kd.FS().Root().AfmLock.Lock()
			localTarget, hasLocalTarget := kd.FS().Root().AllFileMap[req.Path]
			kd.FS().Root().AfmLock.Unlock()

			// Cancel any in-flight prefetch for the old path before
			// updating maps — prevents it from racing with disk rename
			// or subsequent Open on the new path.
			kd.FS().Root().RemoteFilesLock.Lock()
			file, exists := kd.FS().Root().RemoteFiles[req.OldPath]
			target, targetTracked := kd.FS().Root().RemoteFiles[req.Path]
			// A DISTINCT object already at the target (tracked OR local-only):
			// never blind-replace it — retire the temp's entry and let the
			// acceptance path update the canonical object (split-brain guard,
			// same disease ADD_FILE had).
			collision := exists && ((targetTracked && target != file) ||
				(hasLocalTarget && localTarget != file))
			if exists {
				file.StopFill()
				delete(kd.FS().Root().RemoteFiles, req.OldPath)
				if !collision {
					file.RelativePath = req.Path
					file.Name = filepath.Base(req.Path)
					file.RealPathOfFile = newDiskPath
					kd.FS().Root().RemoteFiles[req.Path] = file
					logger.Info("Renamed remote file reference", "oldPath", req.OldPath, "newPath", req.Path)
				}
			}
			kd.FS().Root().RemoteFilesLock.Unlock()

			// Also update AllFileMap. If the target keeps a distinct object
			// (collision), only retire the old-path entry.
			kd.FS().Root().AfmLock.Lock()
			if f, ok := kd.FS().Root().AllFileMap[req.OldPath]; ok {
				ownSource = !exists
				delete(kd.FS().Root().AllFileMap, req.OldPath)
				tgtLocal, hasTgtLocal := kd.FS().Root().AllFileMap[req.Path]
				if !collision && (!hasTgtLocal || tgtLocal == f) {
					f.RelativePath = req.Path
					f.Name = filepath.Base(req.Path)
					f.RealPathOfFile = newDiskPath
					kd.FS().Root().AllFileMap[req.Path] = f
				}
			}
			kd.FS().Root().AfmLock.Unlock()

			// A directory travels as RENAME_FILE: re-key its entry and
			// children, and skip the file-shaped branches below.
			if st, statErr := os.Stat(newDiskPath); statErr == nil && st.IsDir() {
				isDirRename = true
				root := kd.FS().Root()
				root.Adm.Lock()
				if sub, dok := root.AllDirMap[req.OldPath]; dok {
					delete(root.AllDirMap, req.OldPath)
					sub.RelativePath = req.Path
					sub.LocalDownloadFolder = newDiskPath
					root.AllDirMap[req.Path] = sub
				}
				root.Adm.Unlock()
				root.RekeyChildren(req.OldPath, req.Path)
			}

			// Collision or conflict: the target object is canonical; run the
			// announced state through the acceptance path (watermark, conflict
			// preserve, bitmap reset/reconcile, prefetch).
			if !isDirRename && (collision || conflictSkip) && req.Attr != nil {
				if err := kd.FS().Root().AddRemoteFileWithBase(logger, req.Path, filepath.Base(req.Path), statFromAttr(req.Attr), req.BaseMtimeNs); err != nil {
					logger.Error("Rename acceptance failed; the peer must retry",
						"path", req.Path, "error", err)
					return nil, ErrGRPCFailedPrecondition
				}
			}

			// Check if the renamed file needs re-downloading.
			// Cases: (a) file doesn't exist locally (prefetch was still
			// in progress on the old path and got cancelled above),
			// (b) file exists but has wrong size (git index-pack appends
			// 20-byte SHA-1 checksum between the initial write and rename).
			if exists && !isDirRename && !collision && !conflictSkip && req.Attr != nil && req.Attr.Size > 0 {
				needsRedownload := false
				localInfo, statErr := os.Stat(newDiskPath)
				if statErr != nil {
					needsRedownload = true
					logger.Info("File missing after rename, scheduling re-download",
						"remoteSize", req.Attr.Size, "path", req.Path)
				} else if localInfo.Size() != req.Attr.Size {
					needsRedownload = true
					logger.Info("Size mismatch after rename, scheduling re-download",
						"localSize", localInfo.Size(), "remoteSize", req.Attr.Size, "path", req.Path)
				}

				if needsRedownload {
					if err := kd.FS().Root().AddRemoteFileWithBase(logger, req.Path, filepath.Base(req.Path), statFromAttr(req.Attr), req.BaseMtimeNs); err != nil {
						logger.Error("Re-download after rename failed; the peer must retry",
							"path", req.Path, "error", err)
						return nil, ErrGRPCFailedPrecondition
					}
				}
			}

			// Handle lock-file → final-file renames (git's .lock pattern).
			// The ADD_FILE for .lock was debounced and arrives later, but the
			// RENAME arrives immediately. If the target already exists in
			// RemoteFiles (e.g., .git/HEAD), trigger re-download now so the
			// peer doesn't read stale content during the debounce window.
			if !exists && !ownSource && !isDirRename && !collision && !conflictSkip && req.Attr != nil && req.Attr.Size > 0 {
				// The rename's SOURCE was a transient temp the peer never received
				// (git writes tmp_pack_XXX / *.lock then renames to the FINAL name),
				// so neither map had it and the disk rename above failed with
				// ENOENT — nothing materialized the destination. The RENAME event
				// carries the destination's Attr, so create/refresh it as a remote
				// on-demand file here. Previously this fired ONLY when the target was
				// ALREADY tracked (true for git's HEAD, but NOT for a brand-new pack/
				// idx/index), so those final clone artifacts intermittently never
				// propagated → peer ".git/objects" empty → "bad object HEAD".
				logger.Info("Rename of untracked source: materializing destination",
					"path", req.Path, "size", req.Attr.Size)
				if err := kd.FS().Root().AddRemoteFileWithBase(logger, req.Path, filepath.Base(req.Path), statFromAttr(req.Attr), req.BaseMtimeNs); err != nil {
					// Swallowing this is what left ".git/objects" empty and produced
					// "bad object HEAD" on the peer.
					logger.Error("Materializing the rename destination failed; the peer must retry",
						"path", req.Path, "error", err)
					return nil, ErrGRPCFailedPrecondition
				}
			}

			// The friend moved a file of ours, and the bytes stay ours: when
			// ours is newer than the version moved, it goes out under the new
			// name.
			if ownSource && !isDirRename && req.Attr != nil {
				kd.FS().Root().AnnounceIfNewer(req.Path, int64(req.Attr.ModificationTime))
			}
		}

		// Handle non-FUSE mode.
		if kd.SyncTracker != nil {
			kd.SyncTracker.RemoteFilesMu.Lock()
			f, exactHit := kd.SyncTracker.RemoteFiles[req.OldPath]
			if exactHit {
				delete(kd.SyncTracker.RemoteFiles, req.OldPath)
				f.RelativePath = req.Path
				f.Name = filepath.Base(req.Path)
				if req.Attr != nil && req.Attr.Size > 0 {
					f.Size = uint64(req.Attr.Size)
				}
				kd.SyncTracker.RemoteFiles[req.Path] = f
				logger.Info("Renamed file in sync tracker", "oldPath", req.OldPath, "newPath", req.Path, "size", f.Size)
			} else if !isDirRename && !ownSource && req.Attr != nil && req.Attr.Size > 0 {
				// Old path wasn't tracked (temp file notification was debounced away).
				// Create entry with the correct size from the RENAME attr.
				kd.SyncTracker.RemoteFiles[req.Path] = &synctracker.File{
					Name:         filepath.Base(req.Path),
					RelativePath: req.Path,
					Size:         uint64(req.Attr.Size),
					LastEditTime: req.Attr.ModificationTime,
				}
				logger.Info("Created file from RENAME (old path not tracked)", "path", req.Path, "size", req.Attr.Size)
			}
			// Children of a renamed directory, both key shapes. File
			// renames take the exact hit above and never pay the walk.
			if isDirRename || !exactHit {
				rekeyPrefix := func(oldP, newP string) {
					oldPre := oldP + "/"
					var stale []string
					for k := range kd.SyncTracker.RemoteFiles {
						if strings.HasPrefix(k, oldPre) {
							stale = append(stale, k)
						}
					}
					for _, k := range stale {
						cf := kd.SyncTracker.RemoteFiles[k]
						delete(kd.SyncTracker.RemoteFiles, k)
						nk := newP + k[len(oldP):]
						cf.RelativePath = nk
						cf.Name = filepath.Base(nk)
						kd.SyncTracker.RemoteFiles[nk] = cf
					}
				}
				rekeyPrefix(req.OldPath, req.Path)
				if strings.HasPrefix(req.OldPath, "/") {
					rekeyPrefix(strings.TrimPrefix(req.OldPath, "/"), strings.TrimPrefix(req.Path, "/"))
				} else {
					rekeyPrefix("/"+req.OldPath, "/"+req.Path)
				}
			}
			kd.SyncTracker.RemoteFilesMu.Unlock()
		}
	case bindings.NotifyType_RENAME_DIR:
		// Peer renamed/moved a directory. OldPath -> Path.
		logger.Info("Rename directory", "oldPath", req.OldPath, "newPath", req.Path)
		kd.cancelPendingDirRemove(req.OldPath)
		kd.cancelPendingDirRemove(req.Path)

		if kd.FS() != nil && kd.FS().Root() != nil {
			r := kd.FS().Root()
			if r.CaseAlias(req.OldPath) || r.CaseClash(req.Path, req.OldPath) != "" {
				return &bindings.NotifyResponse{}, nil
			}
			defer r.CaseUnclaim(req.Path)
			defer r.CaseRenamed(req.Path)
			kd.FS().Root().Adm.Lock()
			if dir, ok := kd.FS().Root().AllDirMap[req.OldPath]; ok {
				delete(kd.FS().Root().AllDirMap, req.OldPath)
				dir.RelativePath = req.Path
				dir.Name = filepath.Base(req.Path)
				kd.FS().Root().AllDirMap[req.Path] = dir
				logger.Info("Renamed directory reference", "oldPath", req.OldPath, "newPath", req.Path)
			}
			kd.FS().Root().Adm.Unlock()
		}
	}

	kd.reportPeerChange(req)
	logger.Info("Success")

	return &bindings.NotifyResponse{}, nil
}

// reportPeerChange queues a handled peer change for the file manager refresh,
// so an open Explorer or Nautilus window shows it. A buffered REMOVE
// reports itself when it runs (executeRemove). No mount: no-op.
func (kd *KeibidropServiceImpl) reportPeerChange(req *bindings.NotifyRequest) {
	fs := kd.FS()
	if fs == nil {
		return
	}
	for _, c := range peerChanges(req) {
		fs.PeerChanged(c.path, c.kind)
	}
}

// peerChange is one path a friend's notification touches, and what happened
// to it.
type peerChange struct {
	path string
	kind filesystem.PeerChange
}

// peerChanges lists what a notification did to each path, for the file manager
// refresh and the kernel push. A rename removes the old path and adds the new.
// Removes report after their buffers.
func peerChanges(req *bindings.NotifyRequest) []peerChange {
	switch req.Type {
	case bindings.NotifyType_ADD_FILE:
		return []peerChange{{req.Path, filesystem.PeerAdded}}
	case bindings.NotifyType_EDIT_FILE:
		return []peerChange{{req.Path, filesystem.PeerEdited}}
	case bindings.NotifyType_ADD_DIR:
		return []peerChange{{req.Path, filesystem.PeerDirAdded}}
	case bindings.NotifyType_RENAME_FILE:
		return []peerChange{{req.OldPath, filesystem.PeerRemoved}, {req.Path, filesystem.PeerAdded}}
	case bindings.NotifyType_RENAME_DIR:
		return []peerChange{{req.OldPath, filesystem.PeerDirRemoved}, {req.Path, filesystem.PeerDirAdded}}
	}
	return nil
}

// BatchNotify processes multiple notifications in a single RPC call.
// This eliminates per-notification round-trip overhead during large clones.
func (kd *KeibidropServiceImpl) BatchNotify(ctx context.Context, req *bindings.BatchNotifyRequest) (*bindings.BatchNotifyResponse, error) {
	logger := kd.Logger.With("method", "batch-notify", "count", len(req.Notifications), "seq", req.Seq)
	logger.Info("Processing batch")

	if kd.ShareReadOnly {
		kd.readOnlyRefusals.Add(uint64(len(req.Notifications)))
		if kd.readOnlyRefusalLogged.CompareAndSwap(false, true) {
			logger.Warn("Refusing peer mutation batch: share is read-only")
		}
		return nil, ErrGRPCReadOnlyShare
	}

	var processed uint32
	for _, n := range req.Notifications {
		_, err := kd.Notify(ctx, n)
		if err != nil {
			logger.Error("Failed to process notification in batch", "path", n.Path, "type", n.Type, "error", err)
			continue
		}
		processed++
	}

	logger.Info("Batch complete", "processed", processed)
	return &bindings.BatchNotifyResponse{Status: "ok", Processed: processed}, nil
}

// ReadOnlyRefusals returns how many peer mutations this origin refused
// because the share is read-only.
func (kd *KeibidropServiceImpl) ReadOnlyRefusals() uint64 { return kd.readOnlyRefusals.Load() }

// pendingRemove is one buffered REMOVE_FILE: its timer plus when it was
// armed, so executeRemove can skip the delete if a local write is newer.
type pendingRemove struct {
	timer   *time.Timer
	armedAt time.Time
}

// removeBufferDelay is how long a friend's REMOVE_FILE waits for an ADD or a
// RENAME that cancels it. A variable so a test can shrink it.
var removeBufferDelay = seam.New(1000 * time.Millisecond)

// bufferRemove delays a REMOVE_FILE by 1000ms; CancelPendingRemove discards
// it. The declared base rides along for the edit-race check.
func (kd *KeibidropServiceImpl) bufferRemove(path string, baseMtimeNs int64, logger *slog.Logger) {
	kd.pendingRemovesMu.Lock()
	defer kd.pendingRemovesMu.Unlock()

	if kd.pendingRemoves == nil {
		kd.pendingRemoves = make(map[string]*pendingRemove)
	}

	// Cancel any existing pending remove for this path.
	if pr, ok := kd.pendingRemoves[path]; ok {
		pr.timer.Stop()
	}

	armedAt := time.Now()
	pr := &pendingRemove{armedAt: armedAt}
	pr.timer = time.AfterFunc(removeBufferDelay.Load(), func() {
		kd.pendingRemovesMu.Lock()
		delete(kd.pendingRemoves, path)
		kd.pendingRemovesMu.Unlock()

		logger.Info("Executing buffered remove (no ADD/RENAME arrived)", "path", path)
		kd.executeRemove(path, baseMtimeNs, logger, armedAt)
	})
	kd.pendingRemoves[path] = pr
}

// CancelPendingRemove cancels a buffered REMOVE_FILE if one exists. Called
// when a peer ADD_FILE/EDIT_FILE/RENAME_FILE arrives for the same path (git's
// atomic .lock→rename dance) and when a LOCAL event lands new content at the
// path: the buffered remove would otherwise delete the fresh local bytes.
func (kd *KeibidropServiceImpl) CancelPendingRemove(path string) {
	kd.pendingRemovesMu.Lock()
	defer kd.pendingRemovesMu.Unlock()

	if kd.pendingRemoves == nil {
		return
	}
	if pr, ok := kd.pendingRemoves[path]; ok {
		pr.timer.Stop()
		delete(kd.pendingRemoves, path)
		kd.Logger.Info("Cancelled buffered remove", "path", path)
	}
}

// cancelAllPendingRemoves stops every buffered remove (on disconnect). The
// SyncTracker and FS outlive the session; a timer surviving into the next
// session would remove a freshly re-synced file.
func (kd *KeibidropServiceImpl) cancelAllPendingRemoves() {
	kd.pendingRemovesMu.Lock()
	defer kd.pendingRemovesMu.Unlock()
	for _, pr := range kd.pendingRemoves {
		pr.timer.Stop()
	}
	kd.pendingRemoves = nil
	for _, t := range kd.pendingDirRemoves {
		t.Stop()
	}
	kd.pendingDirRemoves = nil
}

// dirRemoveDelay is how long a friend's folder removal waits: past the 1000
// ms buffer of the file removes before it (rm -r sends a folder's files
// first). A variable so a test can shrink it.
var dirRemoveDelay = seam.New(1200 * time.Millisecond)

// bufferRemoveDir delays a friend's REMOVE_DIR by dirRemoveDelay. An ADD_DIR
// or a rename of the folder cancels it (cancelPendingDirRemove).
func (kd *KeibidropServiceImpl) bufferRemoveDir(path string, logger *slog.Logger) {
	kd.pendingRemovesMu.Lock()
	defer kd.pendingRemovesMu.Unlock()
	if kd.pendingDirRemoves == nil {
		kd.pendingDirRemoves = make(map[string]*time.Timer)
	}
	if t, ok := kd.pendingDirRemoves[path]; ok {
		t.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(dirRemoveDelay.Load(), func() {
		kd.pendingRemovesMu.Lock()
		current := kd.pendingDirRemoves[path] == t // not cancelled or replaced meanwhile
		if current {
			delete(kd.pendingDirRemoves, path)
		}
		kd.pendingRemovesMu.Unlock()
		if current {
			kd.removeFriendDir(path, logger)
		}
	})
	kd.pendingDirRemoves[path] = t
}

// cancelPendingDirRemove drops a buffered folder removal: the friend made the
// folder again, or moved it.
func (kd *KeibidropServiceImpl) cancelPendingDirRemove(path string) {
	kd.pendingRemovesMu.Lock()
	defer kd.pendingRemovesMu.Unlock()
	if t, ok := kd.pendingDirRemoves[path]; ok {
		t.Stop()
		delete(kd.pendingDirRemoves, path)
		kd.Logger.Info("Cancelled buffered folder remove", "path", path)
	}
}

// removeFriendDir runs a friend's buffered folder removal, bottom-up, when only
// empty folders and files that never sync remain. A folder that holds a file of
// this side's stays, with the folders above it.
func (kd *KeibidropServiceImpl) removeFriendDir(path string, logger *slog.Logger) {
	fs := kd.FS()
	if fs == nil {
		return
	}
	root := fs.Root()
	if root == nil {
		return
	}
	saveRoot := filepath.Clean(root.LocalDownloadFolder)
	disk := filepath.Clean(filepath.Join(saveRoot, path))
	rel, err := filepath.Rel(saveRoot, disk)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		logger.Warn("Refusing a folder removal outside the save folder", "path", path)
		return
	}
	// One removal at a time: rm -r's folders arrive together, their timers
	// fire together, and their trees overlap.
	kd.dirRemoveMu.Lock()
	kept := !pruneFriendDir(disk)
	kd.dirRemoveMu.Unlock()
	if kept {
		logger.Info("Folder kept: it holds this side's files", "path", path)
		return
	}
	fusePath := path
	if !strings.HasPrefix(fusePath, "/") {
		fusePath = "/" + fusePath
	}
	root.Adm.Lock()
	for k := range root.AllDirMap {
		if k == fusePath || strings.HasPrefix(k, fusePath+"/") {
			delete(root.AllDirMap, k)
		}
	}
	root.Adm.Unlock()
	logger.Info("Executed buffered folder remove", "path", path)
	fs.PeerChanged(path, filesystem.PeerDirRemoved)
}

// pruneFriendDir removes dir bottom-up when all that is left in it can go. It
// never follows a symlink and reports whether dir is gone.
func pruneFriendDir(dir string) bool {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || !info.IsDir() {
		return false // a symlink or a file under the folder's name
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	keep := false
	var leftovers []string
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		switch {
		case e.IsDir():
			if !pruneFriendDir(p) {
				keep = true
			}
		case e.Type().IsRegular() && leftoverOnly(e.Name()):
			leftovers = append(leftovers, p)
		default:
			keep = true // this side's file, or a symlink
		}
	}
	if keep {
		return false
	}
	for _, p := range leftovers {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return false
		}
	}
	err = os.Remove(dir)
	return err == nil || os.IsNotExist(err)
}

// leftoverOnly reports whether a file never syncs and means nothing once the
// friend's folder is gone: a sidecar, a SQLite -shm, OS metadata.
func leftoverOnly(name string) bool {
	return IsInternalPath("/"+name) || strings.HasPrefix(name, "._")
}

// executeRemove runs the buffered REMOVE_FILE. armedAt: a cache file written
// after it survives. baseMtimeNs: a dirty file above it is preserved first.
func (kd *KeibidropServiceImpl) executeRemove(path string, baseMtimeNs int64, logger *slog.Logger, armedAt time.Time) {
	// Snapshot FS/root once: teardown may SetFS(nil) while this timer
	// goroutine runs, and repeated loads would race it (nil-receiver panic).
	fs := kd.FS()
	var root *filesystem.Dir
	if fs != nil {
		root = fs.Root()
	}
	if root != nil {
		cachePath := filepath.Clean(filepath.Join(root.LocalDownloadFolder, path))
		// Maps key by "/".
		fusePath := path
		if !strings.HasPrefix(fusePath, "/") {
			fusePath = "/" + fusePath
		}
		// On a disk that ignores case, a friend's name that folds onto another
		// entry here never entered the mount, and its disk path is that
		// entry's file: nothing of the friend's to delete on the disk.
		alias := root.CaseAlias(fusePath)
		if alias {
			logger.Info("Remove of a name that is not an entry here: it folds onto another entry, whose file stays", "path", path)
		}
		if root.OthersCopy(fusePath) {
			logger.Info("Remove of a name that another friend's copy holds here: the copy stays", "path", path)
			return
		}
		if st, err := os.Stat(cachePath); err == nil && !armedAt.IsZero() && st.ModTime().After(armedAt) {
			// A read also makes and fills the cache file. Only a write of
			// this peer outranks the delete: a newer mtime alone kept a
			// peer's deleted vim swap file on the reader (4 Oct).
			if known, local := root.LocalAuthority(fusePath); !known || local {
				logger.Info("Skipping buffered remove, local write is newer", "path", path)
				return
			}
		}
		// held: this side had the file (an item, a friend entry, a copy on
		// disk). Without one, the friend deleted a file before this side heard
		// of it: nothing is stale, so nothing refreshes.
		held := false
		// A delete by a friend that never saw the version here: preserve it as
		// a sibling first.
		if !alias && root.SwapWouldConflict(fusePath, baseMtimeNs) {
			if _, pErr := root.PreserveConflictSiblingForDelete(logger, fusePath); pErr != nil {
				logger.Error("Delete raced a local edit and preservation failed, refusing the delete",
					"path", path, "error", pErr)
				return
			}
			held = true
		}
		// Mark the friend's object before the maps change: Getattr and OpenEx
		// refuse to adopt a marked object, so none comes back between the two
		// deletes.
		root.RemoteFilesLock.RLock()
		if rf := root.RemoteFiles[fusePath]; rf != nil {
			rf.PeerStoppedSharing.Store(true)
		}
		root.RemoteFilesLock.RUnlock()

		// Web and no-FUSE peers send bare names; the FUSE maps key by "/".
		hasOpenHandles := false
		root.AfmLock.Lock()
		file, exists := root.AllFileMap[fusePath]
		if exists && file != nil {
			held = true
			file.PeerStoppedSharing.Store(true)
			openCount := file.CountOpenDescriptors()
			if openCount > 0 {
				hasOpenHandles = true
				logger.Info("File has open handles, marking for removal after download", "path", path, "openHandles", openCount)
			} else {
				delete(root.AllFileMap, fusePath)
			}
		}
		root.AfmLock.Unlock()

		root.RemoteFilesLock.Lock()
		if rf, rfOk := root.RemoteFiles[fusePath]; rfOk {
			held = true
			rf.StopFill()
			delete(root.RemoteFiles, fusePath)
		}
		root.RemoteFilesLock.Unlock()

		if !hasOpenHandles && !alias {
			rmErr := os.Remove(cachePath)
			if rmErr != nil && !os.IsNotExist(rmErr) {
				logger.Warn("Failed to remove cache file", "path", cachePath, "error", rmErr)
			}
			held = held || !os.IsNotExist(rmErr)
			// Its sidecar too, as the local unlink drops it: an orphan
			// outlives the file and reads as a later same-name file's state.
			_ = os.Remove(filesystem.BitmapPath(cachePath))
		}
		if held {
			fs.PeerChanged(path, filesystem.PeerRemoved)
		}
	}

	if kd.SyncTracker != nil {
		kd.SyncTracker.RemoteFilesMu.Lock()
		delete(kd.SyncTracker.RemoteFiles, path)
		kd.SyncTracker.RemoteFilesMu.Unlock()
	}
}

// upsertRemoteInTracker mirrors a peer ADD_FILE/EDIT_FILE into
// SyncTracker.RemoteFiles. The desktop/mobile file lists read SyncTracker, so
// the FUSE path must update it too — otherwise files added over FUSE never
// appear in the list even though FUSE serves them (#164). Keyed by req.Path to
// match the RENAME_FILE and REMOVE_FILE handlers.
func (kd *KeibidropServiceImpl) upsertRemoteInTracker(req *bindings.NotifyRequest) {
	if kd.SyncTracker == nil || req.Attr == nil {
		return
	}
	name := req.Name
	if name == "" {
		name = filepath.Base(req.Path)
	}
	kd.SyncTracker.RemoteFilesMu.Lock()
	defer kd.SyncTracker.RemoteFilesMu.Unlock()
	if f, ok := kd.SyncTracker.RemoteFiles[req.Path]; ok {
		f.Name = name
		f.RelativePath = req.Path
		f.Size = uint64(req.Attr.Size)
		f.LastEditTime = req.Attr.ModificationTime
		f.CreatedTime = req.Attr.BirthTime
		f.Atime = req.Attr.AccessTime
		f.Mode = req.Attr.Mode
		f.BaseMtimeNs = req.BaseMtimeNs
		return
	}
	kd.SyncTracker.RemoteFiles[req.Path] = &synctracker.File{
		Name:         name,
		RelativePath: req.Path,
		Size:         uint64(req.Attr.Size),
		LastEditTime: req.Attr.ModificationTime,
		CreatedTime:  req.Attr.BirthTime,
		Atime:        req.Attr.AccessTime,
		Mode:         req.Attr.Mode,
		BaseMtimeNs:  req.BaseMtimeNs,
	}
}

// resolveFUSEPath returns the on-disk path for a peer-requested path in FUSE
// mode: AllFileMap first (keys carry a leading "/"), then SyncTracker.LocalFiles
// (drag-and-drop AddFile entries), except that a file this side shared wins
// over the peer's own copy. Returns "" if not found. Each map lock is held
// briefly; the caller has checked that kd.FS() and its Root are non-nil.
func (kd *KeibidropServiceImpl) resolveFUSEPath(path string) string {
	fuseKey := path
	if !strings.HasPrefix(fuseKey, "/") {
		fuseKey = "/" + fuseKey
	}
	root := kd.FS().Root()
	root.AfmLock.RLock()
	f, ok := root.AllFileMap[fuseKey]
	root.AfmLock.RUnlock()
	if ok && (root.OthersCopy(fuseKey) || kd.OthersOnly != nil && kd.OthersOnly(fuseKey)) {
		ok = false
	}
	if ok && !root.HoldsPeersCopy(fuseKey) {
		return f.RealPathOfFile
	}
	if shared := kd.sharedFilePath(path); shared != "" {
		return shared
	}
	if ok {
		return f.RealPathOfFile
	}
	return ""
}

// sharedFilePath is the on-disk path of a file this side shared with AddFile
// under path, with or without its leading "/"; "" when there is none.
func (kd *KeibidropServiceImpl) sharedFilePath(path string) string {
	if kd.SyncTracker == nil {
		return ""
	}
	kd.SyncTracker.LocalFilesMu.RLock()
	defer kd.SyncTracker.LocalFilesMu.RUnlock()
	if lf, ok := kd.SyncTracker.LocalFiles[strings.TrimPrefix(path, "/")]; ok {
		return lf.RealPathOfFile
	}
	if lf, ok := kd.SyncTracker.LocalFiles[path]; ok {
		return lf.RealPathOfFile
	}
	return ""
}

func (kd *KeibidropServiceImpl) Read(stream bindings.KeibiService_ReadServer) error {
	logger := kd.Logger.With("method", "server-read")

	if (kd.FS() == nil || kd.FS().Root() == nil) && kd.SyncTracker != nil {
		isOpen := false

		var fh *os.File
		var openedPath string
		// Allocated on the first request. A stream that never reads costs no buffer.
		var buf []byte
		var packer *codec.Packer

		for {
			rec, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					if fh != nil {
						fh.Close()
					}
					logger.Info("Read stream finished")
					return nil
				}
				if fh != nil {
					fh.Close()
				}
				if peerCancelled(err) {
					logger.Debug("Stream cancelled by peer", "error", err)
					return nil
				}
				logger.Error("Failed to receive from stream", "error", err)
				return status.Error(codes.Internal, "failed to receive read request")
			}

			if !isOpen {
				isOpen = true
				// Normalize: FUSE peers send "/filename", no-FUSE uses bare "filename".
				// LocalFiles keys use bare names (from AddFile's finfo.Name()).
				lookupPath := strings.TrimPrefix(rec.Path, "/")
				// Lock only the lookup; copy the path and stream lock-free.
				kd.SyncTracker.LocalFilesMu.RLock()
				key := lookupPath
				f, ok := kd.SyncTracker.LocalFiles[key]
				if !ok {
					// Fallback: try original path (e.g. full path stored by PullFile).
					key = rec.Path
					f, ok = kd.SyncTracker.LocalFiles[key]
				}
				var realPath string
				if ok {
					realPath = f.RealPathOfFile
				}
				kd.SyncTracker.LocalFilesMu.RUnlock()
				if !ok {
					logger.Warn("File not found", "rec", rec)
					return status.Error(codes.NotFound, "file not found")
				}
				if kd.OnSharedFileRead != nil {
					kd.OnSharedFileRead(key)
				}

				fh, err = kd.openServeRead(realPath)
				if err != nil {
					logger.Error("Failed to open real file", "error", err)
					return status.Error(codes.Internal, "error accessing file")
				}
				openedPath = rec.Path
				packer = kd.packerFor(fh, rec.Path)
			} else if openedPath != rec.Path {
				fh.Close()
				logger.Error("Multiple paths in same stream not supported", "requested", rec.Path)
				return status.Error(codes.InvalidArgument, "stream can only read a single file")
			}

			if buf == nil {
				buf = make([]byte, config.GRPCStreamBuffer)
			}
			requested := int(rec.Size)
			size := clampReadSize(requested, len(buf))
			offset, offsetOK := safeReadOffset(rec.Offset)
			if !offsetOK {
				fh.Close()
				logger.Warn("Peer requested an out-of-range read offset", "offset", rec.Offset)
				return status.Error(codes.InvalidArgument, "read offset out of range")
			}
			if size != requested {
				logger.Warn("Requested size out of range, clamped to buffer", "requested", requested, "buffer", len(buf))
			}

			n, err := fh.ReadAt(buf[:size], offset)
			if err != nil && !errors.Is(err, io.EOF) {
				fh.Close()
				logger.Error("Failed to read file", "error", err)
				return status.Error(codes.Internal, "error reading file")
			}

			data, frames := packer.Pack(buf[:n], readKind(size))
			err = stream.Send(&bindings.ReadResponse{
				Data:   data,
				Frames: frames,
			})
			if err != nil {
				if errors.Is(err, io.EOF) {
					if fh != nil {
						fh.Close()
					}
					logger.Info("Read stream finished")
					return nil
				}
				if fh != nil {
					fh.Close()
				}
				logger.Error("Failed to send read data", "error", err)
				return status.Error(codes.Internal, "failed to send data")
			}
		}
	}

	if kd.FS() == nil || kd.FS().Root() == nil {
		logger.Error("FS or Root is nil")
		return ErrGRPCFailedPrecondition
	}

	isOpen := false
	// NOTE: We do NOT hold AfmLock for the entire stream anymore.
	// This was causing deadlocks with FUSE Open() which needs AfmLock.Lock().
	// Instead, we only lock briefly to look up the file path.

	var fh *os.File
	var openedPath string
	// Allocated on the first request. A stream that never reads costs no buffer.
	var buf []byte
	var packer *codec.Packer

	for {
		rec, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if fh != nil {
					fh.Close()
				}
				logger.Info("Read stream finished")
				return nil
			}
			if fh != nil {
				fh.Close()
			}
			if peerCancelled(err) {
				logger.Debug("Stream cancelled by peer", "error", err)
				return nil
			}
			logger.Error("Failed to receive from stream", "error", err)
			return status.Error(codes.Internal, "failed to receive read request")
		}

		if !isOpen {
			isOpen = true

			realPath := kd.resolveFUSEPath(rec.Path)
			if realPath == "" {
				logger.Warn("File not found", "rec", rec)
				return status.Error(codes.NotFound, "file not found")
			}

			fh, err = kd.openServeRead(realPath)
			if err != nil {
				logger.Error("Failed to open real file", "error", err)
				return status.Error(codes.Internal, "error accessing file")
			}
			openedPath = rec.Path
			packer = kd.packerFor(fh, rec.Path)
		} else if openedPath != rec.Path {
			fh.Close()
			logger.Error("Multiple paths in same stream not supported", "requested", rec.Path)
			return status.Error(codes.InvalidArgument, "stream can only read a single file")
		}

		if buf == nil {
			buf = make([]byte, config.GRPCStreamBuffer)
		}
		requested := int(rec.Size)
		size := clampReadSize(requested, len(buf))
		offset, offsetOK := safeReadOffset(rec.Offset)
		if !offsetOK {
			fh.Close()
			logger.Warn("Peer requested an out-of-range read offset", "offset", rec.Offset)
			return status.Error(codes.InvalidArgument, "read offset out of range")
		}
		if size != requested {
			logger.Warn("Requested size out of range, clamped to buffer", "requested", requested, "buffer", len(buf))
		}

		n, err := fh.ReadAt(buf[:size], offset)
		if err != nil && !errors.Is(err, io.EOF) {
			fh.Close()
			logger.Error("Failed to read file", "error", err)
			return status.Error(codes.Internal, "error reading file")
		}

		data, frames := packer.Pack(buf[:n], readKind(size))
		err = stream.Send(&bindings.ReadResponse{
			Data:   data,
			Frames: frames,
		})
		if err != nil {
			if errors.Is(err, io.EOF) {
				if fh != nil {
					fh.Close()
				}
				logger.Info("Read stream finished")
				return nil
			}
			if fh != nil {
				fh.Close()
			}
			logger.Error("Failed to send read data", "error", err)
			return status.Error(codes.Internal, "failed to send data")
		}
	}
}

// StreamFile pushes an entire file's contents to the client in sequential
// chunks. The client sends one request; the server streams all data from
// start_offset to EOF with no per-chunk round-trip overhead.
func (kd *KeibidropServiceImpl) StreamFile(req *bindings.StreamFileRequest, stream bindings.KeibiService_StreamFileServer) error {
	logger := kd.Logger.With("method", "stream-file", "path", req.Path)

	// Look up the file — same logic as the Read handler for both modes.
	var realPath string

	if (kd.FS() == nil || kd.FS().Root() == nil) && kd.SyncTracker != nil {
		lookupPath := strings.TrimPrefix(req.Path, "/")
		kd.SyncTracker.LocalFilesMu.RLock()
		key := lookupPath
		f, ok := kd.SyncTracker.LocalFiles[key]
		if !ok {
			key = req.Path
			f, ok = kd.SyncTracker.LocalFiles[key]
		}
		kd.SyncTracker.LocalFilesMu.RUnlock()
		if ok {
			realPath = f.RealPathOfFile
			if kd.OnSharedFileRead != nil {
				kd.OnSharedFileRead(key)
			}
		}
	} else if kd.FS() != nil && kd.FS().Root() != nil {
		realPath = kd.resolveFUSEPath(req.Path)
	}

	if realPath == "" {
		logger.Warn("File not found", "path", req.Path)
		return status.Error(codes.NotFound, "file not found")
	}

	fh, err := kd.openServeRead(realPath)
	if err != nil {
		logger.Error("Failed to open file", "error", err)
		return status.Error(codes.Internal, "error accessing file")
	}
	defer fh.Close()

	finfo, err := fh.Stat()
	if err != nil {
		logger.Error("Failed to stat file", "error", err)
		return status.Error(codes.Internal, "error stat file")
	}
	fileSize := uint64(finfo.Size())
	packer := kd.packerFor(fh, req.Path)

	// A start offset PAST EOF is an invalid request (for example a stale resume): reject it
	// rather than return an empty stream a client could mistake for a successful zero-byte
	// pull. An offset exactly AT EOF is the legitimate "already complete" case (streams nothing).
	if req.StartOffset > fileSize {
		logger.Warn("StreamFile start offset past EOF", "startOffset", req.StartOffset, "fileSize", fileSize)
		return status.Errorf(codes.OutOfRange, "start_offset %d exceeds file size %d", req.StartOffset, fileSize)
	}

	// StreamFile sends at most BlockSize per frame, and never more than the file holds.
	buf := make([]byte, streamBufSize(fileSize, req.StartOffset))
	chunkSize := uint64(config.BlockSize)
	offset := req.StartOffset

	logger.Info("StreamFile starting", "fileSize", fileSize, "startOffset", offset)

	for offset < fileSize {
		size := chunkSize
		if offset+size > fileSize {
			size = fileSize - offset
		}

		n, readErr := fh.ReadAt(buf[:size], int64(offset))
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			logger.Error("Failed to read file", "offset", offset, "error", readErr)
			return status.Error(codes.Internal, "error reading file")
		}
		// A short read inside the stream's starting size means the file shrank:
		// abort, as a short frame and a clean end read as a complete file. The
		// text reaches 0.5.x receivers as it is.
		if uint64(n) < size {
			logger.Warn("File shrank while it was being sent", "offset", offset, "read", n, "want", size)
			return status.Error(codes.Aborted, "file changed while it was being sent")
		}

		data, frames := packer.Pack(buf[:n], codec.KindStream)
		if sendErr := stream.Send(&bindings.StreamFileResponse{
			Data:      data,
			Frames:    frames,
			Offset:    offset,
			TotalSize: fileSize,
		}); sendErr != nil {
			// Client cancelled or disconnected — normal during file close.
			logger.Info("StreamFile send ended", "offset", offset, "error", sendErr)
			return sendErr
		}

		offset += uint64(n)
	}

	logger.Info("StreamFile complete", "bytesSent", offset-req.StartOffset)
	return nil
}

// readBatchMaxPaths bounds one ReadBatch request.
const readBatchMaxPaths = 512

// readBatchFrameSize is the payload cap per ReadBatch frame.
const readBatchFrameSize = 512 * 1024

// resolveBatchPath resolves one announced path to its real path, in FUSE or
// no-FUSE mode. Empty means not found.
func (kd *KeibidropServiceImpl) resolveBatchPath(path string) string {
	if (kd.FS() == nil || kd.FS().Root() == nil) && kd.SyncTracker != nil {
		lookupPath := strings.TrimPrefix(path, "/")
		kd.SyncTracker.LocalFilesMu.RLock()
		defer kd.SyncTracker.LocalFilesMu.RUnlock()
		if f, ok := kd.SyncTracker.LocalFiles[lookupPath]; ok {
			return f.RealPathOfFile
		}
		if f, ok := kd.SyncTracker.LocalFiles[path]; ok {
			return f.RealPathOfFile
		}
		return ""
	}
	if kd.FS() != nil && kd.FS().Root() != nil {
		return kd.resolveFUSEPath(path)
	}
	return ""
}

// ReadBatch streams a set of files in requested order. One request replaces a
// per-file round trip for each small file. The budget is soft: the current
// file finishes, no new file starts past it. A per-file failure sends an
// err_code frame and the batch continues.
func (kd *KeibidropServiceImpl) ReadBatch(req *bindings.ReadBatchRequest, stream bindings.KeibiService_ReadBatchServer) error {
	logger := kd.Logger.With("method", "read-batch", "files", len(req.Paths))
	if len(req.Paths) == 0 {
		return nil
	}
	if len(req.Paths) > readBatchMaxPaths {
		return status.Error(codes.InvalidArgument, "too many paths in one batch")
	}
	budget := req.MaxBytes
	if budget == 0 || budget > config.GRPCStreamBuffer {
		budget = config.GRPCStreamBuffer
	}
	buf := make([]byte, readBatchFrameSize)
	var sent uint64
	served := 0
	for _, p := range req.Paths {
		if sent >= budget {
			break
		}
		realPath := kd.resolveBatchPath(p)
		if realPath == "" {
			if err := stream.Send(&bindings.ReadBatchResponse{Path: p, ErrCode: 1, FileDone: true}); err != nil {
				return err
			}
			continue
		}
		if err := kd.streamBatchFile(stream, p, realPath, buf, req.MaxFileBytes, &sent); err != nil {
			return err
		}
		served++
	}
	logger.Info("Batch served", "served", served, "bytes", sent)
	return nil
}

// streamBatchFile sends one file as frames. A read failure sends an err_code
// frame and returns nil so the batch continues; a Send failure returns the
// error and kills the batch.
func (kd *KeibidropServiceImpl) streamBatchFile(stream bindings.KeibiService_ReadBatchServer, path, realPath string, buf []byte, head uint64, sent *uint64) error {
	fh, err := kd.openServeRead(realPath)
	if err != nil {
		return stream.Send(&bindings.ReadBatchResponse{Path: path, ErrCode: 2, FileDone: true})
	}
	defer fh.Close()
	finfo, err := fh.Stat()
	if err != nil {
		return stream.Send(&bindings.ReadBatchResponse{Path: path, ErrCode: 2, FileDone: true})
	}
	total := uint64(finfo.Size())
	if total == 0 {
		return stream.Send(&bindings.ReadBatchResponse{Path: path, FileDone: true})
	}
	// A head (max_file_bytes) is the first head bytes, file_done on the last.
	limit := total
	if head > 0 && head < total {
		limit = head
	}
	packer := kd.packerFor(fh, path)
	var offset uint64
	for offset < limit {
		want := min(limit-offset, uint64(len(buf)))
		n, rerr := fh.ReadAt(buf[:want], int64(offset))
		if n > 0 {
			end := offset + uint64(n)
			data, frames := packer.Pack(buf[:n], codec.KindBatch)
			if serr := stream.Send(&bindings.ReadBatchResponse{
				Path:      path,
				Offset:    offset,
				Data:      data,
				Frames:    frames,
				TotalSize: total,
				FileDone:  end >= limit,
			}); serr != nil {
				return serr
			}
			offset = end
			*sent += uint64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && offset >= limit {
				return nil
			}
			return stream.Send(&bindings.ReadBatchResponse{Path: path, ErrCode: 2, FileDone: true})
		}
	}
	return nil
}

// GetChunkHashes streams per-chunk xxh3-64 fingerprints for a file. Path
// resolution and authorization mirror StreamFile exactly.
func (kd *KeibidropServiceImpl) GetChunkHashes(req *bindings.GetChunkHashesRequest, stream bindings.KeibiService_GetChunkHashesServer) error {
	logger := kd.Logger.With("method", "get-chunk-hashes", "path", req.Path)

	if req.ChunkSize == 0 {
		return status.Error(codes.InvalidArgument, "chunk_size must be non-zero")
	}
	// Reject an out-of-range chunk_size before allocating: a peer-supplied value
	// near MaxUint64 (or several GiB) would otherwise make([]byte, cs) OOM/panic
	// the whole process. The legitimate caller passes 512 KiB, far under the cap.
	if req.ChunkSize > config.GRPCStreamBuffer {
		return status.Error(codes.InvalidArgument, "chunk_size too large")
	}

	// Resolve path using the same logic as StreamFile.
	var realPath string

	if (kd.FS() == nil || kd.FS().Root() == nil) && kd.SyncTracker != nil {
		lookupPath := strings.TrimPrefix(req.Path, "/")
		kd.SyncTracker.LocalFilesMu.RLock()
		f, ok := kd.SyncTracker.LocalFiles[lookupPath]
		if !ok {
			f, ok = kd.SyncTracker.LocalFiles[req.Path]
		}
		kd.SyncTracker.LocalFilesMu.RUnlock()
		if ok {
			realPath = f.RealPathOfFile
		}
	} else if kd.FS() != nil && kd.FS().Root() != nil {
		realPath = kd.resolveFUSEPath(req.Path)
	}

	if realPath == "" {
		logger.Warn("File not found", "path", req.Path)
		return status.Error(codes.NotFound, "file not found")
	}

	fh, err := kd.openServeRead(realPath)
	if err != nil {
		logger.Error("Failed to open file", "error", err)
		return status.Error(codes.Internal, "error accessing file")
	}
	defer fh.Close()

	finfo, err := fh.Stat()
	if err != nil {
		logger.Error("Failed to stat file", "error", err)
		return status.Error(codes.Internal, "error stat file")
	}
	fileSize := uint64(finfo.Size())

	cs := req.ChunkSize
	from := req.FromChunk
	count := req.Count
	buf := make([]byte, cs)

	logger.Info("GetChunkHashes starting", "fileSize", fileSize, "fromChunk", from, "count", count, "chunkSize", cs)

	for c := from; ; c++ {
		if count != 0 && c >= from+count {
			break
		}
		offset := c * cs
		if offset >= fileSize {
			break
		}
		size := cs
		if offset+size > fileSize {
			size = fileSize - offset
		}
		n, readErr := fh.ReadAt(buf[:size], int64(offset))
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			logger.Error("Failed to read chunk", "chunk", c, "error", readErr)
			return status.Error(codes.Internal, "error reading file")
		}
		if n == 0 {
			break
		}
		h := xxh3.Hash(buf[:n])
		if sendErr := stream.Send(&bindings.GetChunkHashesResponse{
			ChunkIndex: c,
			Hash:       h,
		}); sendErr != nil {
			logger.Info("GetChunkHashes send ended", "chunk", c, "error", sendErr)
			return sendErr
		}
	}

	logger.Info("GetChunkHashes complete")
	return nil
}

// Rekey drives the responder side of the entropy fold: an ephemeral hybrid-KEM whose shared
// secret mixes into the session ratchet for post-quantum forward secrecy. Self-synchronizing
// on the wire (no mid-stream key swap), so a stray or forged Rekey can't brick the connection.
func (kd *KeibidropServiceImpl) Rekey(_ context.Context, req *bindings.RekeyRequest) (*bindings.RekeyResponse, error) {
	if kd.Session == nil {
		return nil, status.Error(codes.FailedPrecondition, "no active session for rekey")
	}
	return kd.Session.RespondToFold(req)
}

// Heartbeat responds to connection health checks.
// Used by HealthMonitor to detect connection loss.
func (kd *KeibidropServiceImpl) Heartbeat(_ context.Context, req *bindings.HeartbeatRequest) (*bindings.HeartbeatResponse, error) {
	return &bindings.HeartbeatResponse{
		Timestamp:    uint64(wallclock.Now().UnixNano()), //nolint:gosec // G115: UnixNano is positive after 1970
		ReqTimestamp: req.Timestamp,
		Seq:          req.Seq,
	}, nil
}
