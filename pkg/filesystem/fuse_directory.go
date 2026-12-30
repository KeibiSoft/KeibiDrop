//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// Portions of this file are derived from the cgofuse project,
// which is licensed under the MIT License.
// Copyright (c) 2018–2023, Bill Zissimopoulos and cgofuse contributors.
// See https://github.com/billziss-gh/cgofuse for details.
//

package filesystem

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	keibidrop "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"github.com/KeibiSoft/KeibiDrop/internal/wallclock"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/pkg/xattr"
	"github.com/zeebo/xxh3"
)

// recoverPanic recovers from panics in FUSE handlers and logs the error.
// Pass a pointer to the error return value to set it to EIO on panic.
func (d *Dir) recoverPanic(funcName string, errCode *int) {
	if r := recover(); r != nil {
		d.logger.Error("PANIC in FUSE handler", "function", funcName, "error", r)
		if errCode != nil {
			*errCode = -winfuse.EIO
		}
	}
}

const maxPathLen = 1023
const maxNameLen = 255

func checkPath(path string) int {
	if len(path) > maxPathLen {
		return -int(syscall.ENAMETOOLONG)
	}
	for _, component := range strings.Split(path, "/") {
		if len(component) > maxNameLen {
			return -int(syscall.ENAMETOOLONG)
		}
	}
	return 0
}

func (d *Dir) refreshDirStat(dirPath string) {
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, dirPath))
	if st, err := platLstat(cleanPath); err == nil {
		d.Adm.Lock()
		if dir, ok := d.AllDirMap[dirPath]; ok && dir.stat != nil {
			dir.stat.Ctim = st.Ctim
			dir.stat.Mtim = st.Mtim
		}
		d.Adm.Unlock()
	}
}

func (d *Dir) refreshFileStat(filePath string) {
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, filePath))
	if st, err := platLstat(cleanPath); err == nil {
		d.AfmLock.Lock()
		if f, ok := d.AllFileMap[filePath]; ok {
			f.metaMu.Lock()
			if f.stat != nil {
				f.stat.Ctim = st.Ctim
				f.stat.Mtim = st.Mtim
			}
			f.metaMu.Unlock()
		}
		d.AfmLock.Unlock()
	}
}

func (d *Dir) Access(path string, _mask uint32) (errCode int) {
	defer d.recoverPanic("Access", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	// logger := d.logger.With("method", "access", "path", path, "mask", _mask)
	// logger.Debug("Access called")

	d.RemoteFilesLock.RLock()
	_, ok := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	if ok {
		// logger.Debug("Access OK (remote file)")
		return 0
	}

	realPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	_, err := platStat(realPath)
	if err != nil {
		// logger.Warn("Access FAILED", "error", err, "realPath", realPath)
		return int(convertOsErrToSyscallErrno("stat", err))
	}

	// logger.Debug("Access OK (local file)")
	return 0
}

func (d *Dir) Chmod(path string, mode uint32) (errCode int) {
	defer d.recoverPanic("Chmod", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}

	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	if err := platChmod(cleanPath, mode); err != nil {
		if !os.IsNotExist(err) {
			return int(convertOsErrToSyscallErrno("chmod", err))
		}
	}

	now := winfuse.NewTimespec(time.Now())
	applyMode := func(st *winfuse.Stat_t) {
		st.Mode = (st.Mode & winfuse.S_IFMT) | (mode & ^uint32(winfuse.S_IFMT))
		st.Ctim = now
	}

	d.AfmLock.Lock()
	if f, ok := d.AllFileMap[path]; ok && f.stat != nil {
		// Guard the stat write under metaMu. OpenEx/prefetch read f.stat.Mode on
		// the same *File via metaMu, a different lock than AfmLock, so a bare
		// write here races their reads. metaMu is innermost; AfmLock stays held.
		// Take a value snapshot under metaMu so the notify below builds its Attr
		// from a stable copy, with no lock held across StatToAttr's allocation.
		f.metaMu.Lock()
		applyMode(f.stat)
		statSnap := *f.stat
		fresh := f.unsentToFriendLocked()
		f.metaMu.Unlock()
		d.AfmLock.Unlock()
		if d.hasOnLocalChange() {
			d.OnLocalChange(types.FileEvent{
				Path:   path,
				Action: types.EditFile,
				Attr:   types.StatToAttr(&statSnap),
				Fresh:  fresh,
			})
		}
		return 0
	}
	d.AfmLock.Unlock()

	d.Adm.Lock()
	if dir, ok := d.AllDirMap[path]; ok && dir.stat != nil {
		applyMode(dir.stat)
		stat := dir.stat
		d.Adm.Unlock()
		if d.hasOnLocalChange() {
			d.OnLocalChange(types.FileEvent{
				Path:   path,
				Action: types.EditDir,
				Attr:   types.StatToAttr(stat),
			})
		}
		return 0
	}
	d.Adm.Unlock()

	d.RemoteFilesLock.Lock()
	if rf, ok := d.RemoteFiles[path]; ok && rf.stat != nil {
		rf.metaMu.Lock()
		applyMode(rf.stat)
		rf.metaMu.Unlock()
	}
	d.RemoteFilesLock.Unlock()

	return 0
}

func (d *Dir) Chown(path string, uid uint32, gid uint32) (errCode int) {
	defer d.recoverPanic("Chown", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}

	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	chownUid, chownGid := int(uid), int(gid)
	if uid == ^uint32(0) {
		chownUid = -1
	}
	if gid == ^uint32(0) {
		chownGid = -1
	}
	if err := platChown(cleanPath, chownUid, chownGid); err != nil {
		// EPERM: caller is not root and lacks CAP_CHOWN. Expected for non-privileged flows.
		// ENOENT: file vanished between lookup and chown. A benign race.
		// ENOSYS: platform has no chown (Windows). The in-memory update below still applies.
		if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ENOSYS) {
			d.logger.Warn("Chown: disk chown failed, in-memory stat will diverge",
				"path", cleanPath, "uid", chownUid, "gid", chownGid, "error", err)
		}
	}

	now := winfuse.NewTimespec(time.Now())
	applyOwner := func(st *winfuse.Stat_t) {
		if uid != ^uint32(0) {
			st.Uid = uid
			st.Mode &^= winfuse.S_ISUID | winfuse.S_ISGID
		}
		if gid != ^uint32(0) {
			st.Gid = gid
		}
		st.Ctim = now
	}

	d.AfmLock.Lock()
	if f, ok := d.AllFileMap[path]; ok && f.stat != nil {
		// metaMu guards f.stat against the OpenEx/prefetch metaMu readers (see Chmod).
		f.metaMu.Lock()
		applyOwner(f.stat)
		f.metaMu.Unlock()
	}
	d.AfmLock.Unlock()

	d.Adm.Lock()
	if dir, ok := d.AllDirMap[path]; ok && dir.stat != nil {
		applyOwner(dir.stat)
	}
	d.Adm.Unlock()

	d.RemoteFilesLock.Lock()
	if rf, ok := d.RemoteFiles[path]; ok && rf.stat != nil {
		rf.metaMu.Lock()
		applyOwner(rf.stat)
		rf.metaMu.Unlock()
	}
	d.RemoteFilesLock.Unlock()

	return 0
}

// Create creates a new file.
//
// oflag includes exactly one access mode: O_RDONLY, O_WRONLY, or O_RDWR.
// O_APPEND, O_CREAT, O_TRUNC, and O_EXCL can be OR'd in. Use winfuse.O_ACCMODE
// to extract the access mode (portable across macOS/Linux/Windows).
//
// Create is dead on all platforms: cgofuse routes creates through CreateEx
// (see host.go create dispatch). It exists only to satisfy
// fuse.FileSystemInterface. It delegates to CreateEx so one implementation
// exists: no duplicated logic to drift, and it stays correct if ever called.
func (d *Dir) Create(path string, flags int, mode uint32) (errCode int, retFh uint64) {
	fi := winfuse.FileInfo_t{Flags: flags}
	errc := d.CreateEx(path, mode, &fi)
	return errc, fi.Fh
}

// shouldPrefetchOnOpen decides whether Open starts a background prefetch for a
// file of the given size. prefetchOnOpen forces it; otherwise files >= autoMB
// megabytes auto-prefetch (autoMB <= 0 disables auto). Smaller files stay pure
// on-demand: instant open, fetch only what is read. Prefetch cooperates with
// on-demand jumps, so a seek into a not-yet-filled region never lags.
func shouldPrefetchOnOpen(prefetchOnOpen bool, autoMB int, size uint64) bool {
	if prefetchOnOpen {
		return true
	}
	if autoMB <= 0 {
		return false
	}
	return size >= uint64(autoMB)*1024*1024
}

// vcsMetaDirs are the repository metadata directories whose stores are mmap'd, so they must
// keep the page cache. Match by directory, not extension: the store has no telling suffix
// (git's "index", pijul's "pristine/db").
var vcsMetaDirs = []string{".git/", ".pijul/"}

// fuseOpLog enables per-op experiment logging (KD_FUSE_OPLOG=1). High volume,
// off by default.
var fuseOpLog = os.Getenv("KD_FUSE_OPLOG") == "1"

// shouldUseDirectIo reports whether a file must bypass the kernel page cache.
// True for files that need real-time sync (write access, not VCS metadata).
// False for VCS metadata (mmap must work) and for mmap-dependent files
// (PDF, images) that apps like Preview need.
func shouldUseDirectIo(path string, flags int) bool {
	// VCS metadata: keep the page cache so the store can be mmap'd. A direct_io file cannot
	// be mapped, so the first page touch raises SIGBUS and kills the client. git mmaps its
	// pack files and index. pijul's pristine is one mmap'd Sanakirja B-tree.
	for _, dir := range vcsMetaDirs {
		if strings.Contains(path, "/"+dir) || strings.HasPrefix(path, dir) {
			return false
		}
	}

	// SQLite's WAL index ("<db>-shm") is shared memory that every SQLite
	// process maps MAP_SHARED. A direct_io map of it raises SIGBUS on macOS and
	// "disk I/O error" on Linux.
	if strings.HasSuffix(path, "-shm") {
		return false
	}

	// PDF, images, and videos need mmap for Preview.app/QuickTime.
	// These apps open files with O_RDWR but read content via mmap.
	lowerPath := strings.ToLower(path)
	mmapExtensions := []string{".pdf", ".jpg", ".jpeg", ".png", ".gif", ".tiff", ".heic", ".webp", ".mov", ".mp4"}
	for _, ext := range mmapExtensions {
		if strings.HasSuffix(lowerPath, ext) {
			return false
		}
	}

	// Write access: use direct_io for real-time sync.
	accessMode := flags & winfuse.O_ACCMODE
	if accessMode == winfuse.O_WRONLY || accessMode == winfuse.O_RDWR {
		return true
	}

	// Windows: WinFsp's cache manager otherwise serves stale bytes after an
	// accepted remote update, because reads never reach this layer again.
	// Remote visibility beats read caching. The mmap carve-outs above apply.
	if runtime.GOOS == "windows" {
		return true
	}

	// Read-only: allow the page cache.
	return false
}

// CreateEx implements FileSystemOpenEx interface for per-file direct_io control.
func (d *Dir) CreateEx(path string, mode uint32, fi *winfuse.FileInfo_t) (errCode int) {
	defer d.recoverPanic("CreateEx", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	// A name that folds onto another entry would share its disk copy.
	if other, atLeaf := d.caseClash(path, ""); other != "" {
		d.noteCaseClash(path, other)
		return caseClashErr(atLeaf)
	}
	defer d.caseUnclaim(path)
	// d.logger.Info("FUSE create", "path", path, "mode", mode)
	logger := d.logger.With("method", "create-ex", "path", path)

	flags := fi.Flags
	// On Windows, WinFSP does not include O_CREAT in fi.Flags for CreateEx
	// because the "create" semantics are implicit in the call itself.
	// Ensure O_CREAT is set so platOpen actually creates the file.
	flags |= syscall.O_CREAT
	// The fd is the backing cache handle, not the client's handle: open it
	// RDWR regardless of client access mode (the OpenEx localize path does
	// the same). A read-only fd fails Write on Windows with EACCES, which
	// the EBADF fallback does not catch; on unix it costs a reopen per write.
	flags = (flags &^ winfuse.O_ACCMODE) | syscall.O_RDWR
	// accessMode := flags & winfuse.O_ACCMODE
	// logger.Info("CreateEx called", "flags", flags, "accessMode", accessMode, "mode", mode)

	relativePath := path
	localPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	// Made from nothing: no file under the name on disk, and not a friend's.
	_, lstatErr := platLstat(localPath)
	d.RemoteFilesLock.RLock()
	_, friends := d.RemoteFiles[relativePath]
	d.RemoteFilesLock.RUnlock()
	createdHere := os.IsNotExist(lstatErr) && !friends

	// A name this side removed a file from: the create replaces that file
	// (git checkout, a save by replace). It starts from the removed file's
	// stamps, as a swap-save does: the friend that holds the version this
	// side held takes the new bytes as the next turn, not as a concurrent
	// create, and the new stamp goes above the friend's version. A brand-new
	// name keeps -1: no earlier version.
	editBase, friendNs := int64(-1), int64(0)
	if b, fv, replaced := d.replacedStamps(relativePath); replaced {
		if b > 0 {
			editBase = b
		}
		friendNs = fv
	}

	d.AfmLock.Lock()
	defer d.AfmLock.Unlock()
	if err := d.makeRoomLocked(relativePath); err != nil {
		logger.Error("Another friend's copy could not be moved aside", "error", err)
		return -winfuse.EIO
	}
	d.OpenMapLock.Lock()
	defer d.OpenMapLock.Unlock()

	// Extract permission bits only (mode may include S_IFREG file type bits).
	// Ensure owner has write permission so file can be reopened after close.
	// Without this, files created with mode 0444 (read-only) cannot be reopened for write.
	createMode := mode & 0o777
	if createMode&0o200 == 0 {
		createMode |= 0o200 // Add owner write permission.
	}
	if createMode == 0 {
		createMode = 0o644 // Default when mode is 0.
	}

	fd, err := platOpen(localPath, flags, createMode)
	if err != nil {
		logger.Error("Failed to create file", "error", err)
		return int(convertOsErrToSyscallErrno("open", err))
	}

	name := strings.Split(localPath, "/")

	f := &File{
		logger:          logger,
		openFileCounter: OpenFileCounter{counter: 1},
		Inode:           uint64(fd),
		Name:            name[len(name)-1],
		RelativePath:    relativePath,
		RealPathOfFile:  localPath,
		StreamProvider:  d.OpenStreamProvider(),
		NotRemoteSynced: true,
		IsLocalPresent:  true,
		LocalNewer:      true,
		// A fresh create has no prior peer version. -1 is a REAL base (unlike
		// 0 = unknown): a concurrent same-name create on the peer is provable.
		// A create that replaces a file removed here starts from it (above).
		EditBaseMtimeNs: editBase,
		RemoteMtimeNs:   friendNs,
		CreatedHere:     createdHere,
	}

	if stgo, statErr := platLstat(localPath); statErr == nil {
		st := new(winfuse.Stat_t)
		*st = stgo
		uid, gid, _ := winfuse.Getcontext()
		st.Uid = uid
		st.Gid = gid
		f.stat = st
	}

	handleID := allocHandleID()
	f.CurrentHandleID = handleID
	d.AllFileMap[relativePath] = f
	d.OpenFileHandlers[handleID] = &HandleEntry{FD: fd, File: f}

	fi.Fh = handleID
	fi.DirectIo = shouldUseDirectIo(path, flags)
	// logger.Info("Created file", "fd", fd, "directIo", fi.DirectIo)
	return 0
}

// OpenEx implements FileSystemOpenEx interface for per-file direct_io control.
func (d *Dir) OpenEx(path string, fi *winfuse.FileInfo_t) (errCode int) {
	if fuseOpLog {
		d.logger.Debug("oplog OpenEx", "path", path, "flags", fi.Flags)
		// The handle the open got and what it told the kernel about its page cache.
		defer func() {
			d.logger.Debug("oplog OpenEx done", "path", path, "errc", errCode, "fh", fi.Fh,
				"directIo", fi.DirectIo, "keepCache", fi.KeepCache)
		}()
	}
	defer d.recoverPanic("OpenEx", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	// A name that folds onto another entry would open that entry's disk copy.
	if d.caseAlias(path) {
		return -winfuse.ENOENT
	}
	if d.ReadOnlyMount() &&
		fi.Flags&(winfuse.O_WRONLY|winfuse.O_RDWR|winfuse.O_APPEND|winfuse.O_CREAT|winfuse.O_TRUNC) != 0 {
		return -winfuse.EROFS
	}
	flags := fi.Flags
	// d.logger.Info("FUSE open", "path", path, "flags", flags)
	logger := d.logger.With("method", "open-ex", "path", path, "flags", flags)

	localPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	hasCreate := flags&syscall.O_CREAT != 0
	hasExcl := flags&syscall.O_EXCL != 0

	// Snapshot whether this path is a known remote file before AfmLock is taken.
	// A RemoteFilesLock read under AfmLock inverts the codebase lock order
	// (RemoteFilesLock -> Adm -> AfmLock, used by Getattr and AddRemoteFile) and
	// deadlocks under Go's RWMutex writer-preference when an AddRemoteFile
	// writer is pending. The value only seeds a new File's LocalNewer below; a
	// microsecond-stale read self-corrects on the next announce.
	d.RemoteFilesLock.RLock()
	remEntry, isRemoteFile := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()

	d.AfmLock.Lock()
	fh, ok := d.AllFileMap[path]
	if ok && !isRemoteFile && d.othersCopy(fh) {
		if !hasCreate {
			d.AfmLock.Unlock()
			return -winfuse.ENOENT
		}
		if err := d.makeRoomLocked(path); err != nil {
			d.AfmLock.Unlock()
			logger.Error("Another friend's copy could not be moved aside", "error", err)
			return -winfuse.EIO
		}
		fh, ok = nil, false
	}

	if hasCreate && hasExcl && ok {
		d.AfmLock.Unlock()
		return -winfuse.EEXIST
	}

	if !ok {
		fileExists := false
		if _, statErr := os.Stat(localPath); statErr == nil {
			fileExists = true
		}

		if hasCreate && hasExcl && fileExists {
			d.AfmLock.Unlock()
			return -winfuse.EEXIST
		}

		if fileExists || hasCreate {
			if remEntry != nil && !hasCreate && remEntry.PeerStoppedSharing.Load() {
				// The friend removed it while this open ran (as in Getattr).
				d.AfmLock.Unlock()
				return -winfuse.ENOENT
			}
			if remEntry != nil && !hasCreate {
				// The peer announced this path and a cache copy from an earlier
				// session is on disk. Adopt the announced entry: it carries the
				// chunk bitmap. A second, bitmap-less object for the same path
				// made every read fetch its block again (7 GB for 557 MB of
				// clips, 2026-09-06).
				fh = remEntry
				fh.metaMu.Lock()
				fh.IsLocalPresent = true
				fh.metaMu.Unlock()
			} else {
				fh = &File{
					logger:         d.logger,
					Name:           getNameFromPath(path),
					RelativePath:   path,
					RealPathOfFile: localPath,
					IsLocalPresent: fileExists,
					LocalNewer:     !isRemoteFile, // A remote file must not be marked local newer.
					StreamProvider: d.OpenStreamProvider(),
					stat:           &winfuse.Stat_t{},
				}
				switch {
				case fileExists && flags&syscall.O_TRUNC != 0:
					// The file is being rewritten: whatever cache copy it was, it
					// is a local edit from here on.
					dropSidecar(localPath)
				case fileExists && !isRemoteFile:
					// Before the peer's announce a cache copy from an earlier
					// session must not pass for a local file (sidecar.go).
					d.adoptCacheCopy(fh, localPath)
				}
			}
			d.AllFileMap[path] = fh
			if !isRemoteFile && !hasCreate && d.othersCopy(fh) {
				d.AfmLock.Unlock()
				return -winfuse.ENOENT
			}
		} else {
			d.AfmLock.Unlock()
			// logger.Debug("File not found", "localPath", localPath)
			return -winfuse.ENOENT
		}
	}

	// The file is already open: reuse the shared handle, but only while it is
	// still active. OpenIfActive increments the open count only if it is >0.
	// The kernel calls Release once per open(), so each open must add a count.
	// Otherwise a racing async Release of an earlier handle drops the count to
	// 0 and tears down the shared fd/pool; this open's Read then sees ok=false,
	// blind-preads the sparse cache file, and returns zeros. If the count just
	// hit 0 (last handle in teardown), fall through to a fresh open.
	if fh.openFileCounter.OpenIfActive() {
		handleID := fh.CurrentHandleID
		d.OpenMapLock.RLock()
		entry, live := d.OpenFileHandlers[handleID]
		if live {
			entry.more.Add(1)
		}
		d.OpenMapLock.RUnlock()
		if live {
			d.AfmLock.Unlock()
			fi.Fh = handleID
			fi.DirectIo = shouldUseDirectIo(path, flags)
			return 0
		}
		// Counted, but the handle is gone: a Windows rename closes the
		// handles of both paths under their count. Reusing it would send
		// every later op to the miss path, and a write would never announce.
		fh.openFileCounter.Reset()
	}

	fh.metaMu.RLock()
	isLocalPresent := fh.IsLocalPresent
	localNewer := fh.LocalNewer
	fh.metaMu.RUnlock()
	d.AfmLock.Unlock()

	// Check whether the remote has a newer version.
	remoteHasUpdate := false
	var remoteTotalSize uint64
	var remoteBitmap *ChunkBitmap
	needsRemark := false
	d.RemoteFilesLock.RLock()
	remoteFile, hasRemote := d.RemoteFiles[path]
	if hasRemote {
		// Read this File's metadata (stat/NotLocalSynced) under metaMu. Release
		// and the notify handlers write them under metaMu, reached via a
		// different map lock. This only makes the reads race-free.
		remoteFile.metaMu.RLock()
		// logger.Info("=== REMOTE CHECK ===", "path", path, "hasRemote", hasRemote, "NotLocalSynced", remoteFile.NotLocalSynced)
		if remoteFile.stat != nil {
			remoteTotalSize = uint64(remoteFile.stat.Size)
		}
		remoteBitmap = remoteFile.Bitmap
		// Stream from the peer only when the local copy is not authoritative.
		// A local write or rename sets LocalNewer=true (e.g. git's atomic
		// index.lock->index on commit); the local content then wins. Without
		// this guard, the incomplete-download check below fires whenever
		// Download.BytesDownloaded (it counts only remote fetches) lags the
		// stat.Size that refreshFileStat updated from the local write. The
		// peer's stale bytes then re-stream over the just-written file: the
		// "git index file corrupt" failure on Linux (macOS usually wins the
		// race). Peer edits set LocalNewer=false, so live-collab still streams.
		if !localNewer {
			if remoteFile.NotLocalSynced {
				// logger.Info("Remote has newer version, streaming from remote", "path", path)
				remoteHasUpdate = true
			} else if remoteTotalSize > 0 {
				// Even when NotLocalSynced=false, verify the download is complete.
				// File size is unusable: pre-allocation makes the file look complete.
				// Download.BytesDownloaded tracks the bytes actually received.
				bytesDownloaded := remoteFile.Download.BytesDownloaded.Load()
				if bytesDownloaded < remoteTotalSize {
					// logger.Info("Download incomplete, re-streaming from remote", "bytesDownloaded", bytesDownloaded, "remoteSize", remoteTotalSize)
					remoteHasUpdate = true
					needsRemark = true
				}
			}
		}
		remoteFile.metaMu.RUnlock()
	}
	d.RemoteFilesLock.RUnlock()

	// Re-mark for streaming outside the read lock.
	if needsRemark && hasRemote {
		d.RemoteFilesLock.Lock()
		if rf, ok := d.RemoteFiles[path]; ok {
			rf.metaMu.Lock()
			rf.NotLocalSynced = true
			rf.metaMu.Unlock()
		}
		d.RemoteFilesLock.Unlock()
	}

	// Open locally when the local version is newer.
	if isLocalPresent && localNewer {
		accessMode := flags & winfuse.O_ACCMODE
		// logger.Info("Opening local file", "flags", flags, "accessMode", accessMode, "localPath", localPath)

		// Verify file actually exists before trying to open
		if _, statErr := os.Stat(localPath); statErr != nil {
			// logger.Warn("File marked as local but doesn't exist on disk", "error", statErr, "localPath", localPath)
			// File doesn't exist - might need to create it
			// Fall through to remote/creation path by setting isLocalPresent=false
			isLocalPresent = false
		} else {
			// Convert FUSE flags to syscall-compatible flags for opening existing file
			var sysFlags int
			switch accessMode {
			case winfuse.O_RDONLY:
				sysFlags = syscall.O_RDONLY
			case winfuse.O_WRONLY:
				sysFlags = syscall.O_WRONLY
			case winfuse.O_RDWR:
				sysFlags = syscall.O_RDWR
			}
			if flags&syscall.O_APPEND != 0 {
				sysFlags |= syscall.O_APPEND
			}

			fd, err := platOpen(localPath, sysFlags, 0)
			if err != nil {
				logger.Error("Failed to open local file", "error", err, "sysFlags", sysFlags)
				return int(convertOsErrToSyscallErrno("open", err))
			}

			d.AfmLock.Lock()
			d.OpenMapLock.Lock()
			if handleID, joined := d.joinHandleLocked(fh); joined {
				d.OpenMapLock.Unlock()
				d.AfmLock.Unlock()
				_ = platClose(fd)
				fi.Fh = handleID
				fi.DirectIo = shouldUseDirectIo(path, flags)
				return 0
			}
			fh.Inode = uint64(fd)
			fh.openFileCounter.Open()
			handleID := allocHandleID()
			fh.CurrentHandleID = handleID
			d.OpenFileHandlers[handleID] = &HandleEntry{FD: fd, File: fh}
			d.OpenMapLock.Unlock()
			d.AfmLock.Unlock()

			fi.Fh = handleID
			fi.DirectIo = shouldUseDirectIo(path, flags)
			// logger.Info("Opened local file", "fh", fd, "directIo", fi.DirectIo)
			return 0
		}
	}

	// Create the file when O_CREAT is set and no local copy exists.
	if hasCreate && !isLocalPresent {
		parentDir := filepath.Dir(localPath)
		if err := os.MkdirAll(parentDir, 0750); err != nil {
			logger.Error("Failed to create parent directories", "error", err)
			return -winfuse.EIO
		}

		accessMode := flags & winfuse.O_ACCMODE
		var sysFlags int
		switch accessMode {
		case winfuse.O_RDONLY:
			sysFlags = syscall.O_RDONLY | syscall.O_CREAT
		case winfuse.O_WRONLY:
			sysFlags = syscall.O_WRONLY | syscall.O_CREAT
		case winfuse.O_RDWR:
			sysFlags = syscall.O_RDWR | syscall.O_CREAT
		default:
			sysFlags = syscall.O_RDWR | syscall.O_CREAT
		}
		if flags&syscall.O_TRUNC != 0 {
			sysFlags |= syscall.O_TRUNC
		}

		fd, err := platOpen(localPath, sysFlags, 0644)
		if err != nil {
			logger.Error("Failed to create file via OpenEx", "error", err)
			return int(convertOsErrToSyscallErrno("open", err))
		}

		d.AfmLock.Lock()
		d.OpenMapLock.Lock()
		if handleID, joined := d.joinHandleLocked(fh); joined {
			d.OpenMapLock.Unlock()
			d.AfmLock.Unlock()
			_ = platClose(fd)
			fi.Fh = handleID
			fi.DirectIo = shouldUseDirectIo(path, flags)
			return 0
		}
		fh.Inode = uint64(fd)
		fh.openFileCounter.Open()
		fh.metaMu.Lock()
		fh.IsLocalPresent = true
		if !fh.NotRemoteSynced {
			// The base declares the newest version whose bytes this session
			// could have seen. HeldMtimeNs, not the metadata watermark: an
			// accepted announce with no fetch must not raise the base
			// (model v3, blind-overwrite preservation).
			fh.EditBaseMtimeNs = max(fh.HeldMtimeNs, fh.LastAnnouncedMtimeNs)
			if fh.EditBaseMtimeNs == 0 && fh.RemoteMtimeNs > 0 {
				// A peer version exists and this peer never held any bytes:
				// the session starts from no prior content, the same class
				// as a fresh create. Base 0 would read as unknown and skip
				// preservation.
				fh.EditBaseMtimeNs = -1
			}
		}
		fh.NotRemoteSynced = true
		fh.metaMu.Unlock()
		handleID := allocHandleID()
		fh.CurrentHandleID = handleID
		d.OpenFileHandlers[handleID] = &HandleEntry{FD: fd, File: fh}
		d.OpenMapLock.Unlock()
		d.AfmLock.Unlock()

		fi.Fh = handleID
		fi.DirectIo = shouldUseDirectIo(path, flags)
		if flags&syscall.O_TRUNC != 0 {
			d.refreshFileStat(path)
		}
		return 0
	}

	// isLocalPresent=false without hasCreate means a remote file.
	if !isLocalPresent && !hasCreate {
		// Continue to remote-file handling below.
	} else if isLocalPresent && localNewer {
		// The branch above handles this case. Guard against logic errors.
		logger.Error("Logic error: isLocalPresent && localNewer should have been handled")
		return -winfuse.EIO
	}

	// No session (a disconnect keeps the mount and the peer's files): no
	// stream can bring the peer's bytes. A nil provider in NewStreamPool was a
	// nil-pointer panic, EIO for each such open, and every Windows stat opens
	// the file (4 Oct). A copy with all its chunks serves as it is.
	var fsp types.FileStreamProvider
	gen := d.lanes() // before the provider: a change after it moves the pool on its next read
	if remoteHasUpdate {
		if fsp = d.OpenStreamProvider(); fsp == nil {
			if remoteTotalSize > 0 && (remoteBitmap == nil || !remoteBitmap.IsComplete()) {
				logger.Debug("No session to fetch the peer's bytes")
				return -winfuse.EIO
			}
			remoteHasUpdate = false
		}
	}

	// Remote file: check for a partial download or create the cache file.
	var existingLocalSize int64
	localStat, err := os.Stat(localPath)
	if err == nil {
		existingLocalSize = localStat.Size()
		// logger.Info("Found existing partial download", "existingSize", existingLocalSize)
	}

	parentDir := filepath.Dir(localPath)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		logger.Error("Failed to create parent directories", "error", err)
		return -winfuse.EIO
	}

	cacheMode := uint32(0644)
	if fh != nil {
		fh.metaMu.RLock()
		if fh.stat != nil {
			cacheMode = fh.stat.Mode & 0o777
		}
		fh.metaMu.RUnlock()
		if cacheMode == 0 {
			cacheMode = 0644
		}
	}
	fd, err := openCacheFile(localPath, cacheMode)
	if err != nil {
		logger.Error("Failed to create cache file", "error", err)
		return int(convertOsErrToSyscallErrno("open", err))
	}

	// Open the stream pool + cache FD (network call, no locks held).
	var pool *StreamPool
	var streamCancel context.CancelFunc
	var cacheFD *os.File
	if remoteHasUpdate {
		streamCtx, cancel := context.WithCancel(d.Ctx())
		streamCancel = cancel
		pool, err = NewStreamPool(fsp, streamCtx, uint64(fd), path, poolSizeForFile(int64(remoteTotalSize))) // On-demand jumps. Prefetch uses StreamFile separately.
		if err != nil {
			cancel()
			streamCancel = nil
			// The connection is being replaced. A reader still gets the parts
			// on this disk: Read opens a pool when it needs one, and fails for
			// a missing part while there is none.
			if flags&(winfuse.O_ACCMODE|syscall.O_TRUNC) != winfuse.O_RDONLY || !fh.holdsChunks() {
				_ = platClose(fd)
				logger.Error("Failed to open stream pool", "error", err)
				return -winfuse.EIO
			}
			logger.Debug("No stream to the friend, opening with the parts on this disk", "error", err)
		} else {
			pool.gen.Store(gen)
		}
		// Open persistent cache FD for on-demand writes (avoids open/close per
		// chunk). Via platOpen for FILE_SHARE_DELETE: this handle lives for
		// the whole download, and a rename-over-target on Windows is denied
		// while any handle without delete sharing is open.
		cfd, cfdErr := openCacheFD(localPath, syscall.O_CREAT|syscall.O_WRONLY, 0600)
		if cfdErr != nil {
			cancel()
			if pool != nil {
				pool.Close()
			}
			_ = platClose(fd)
			logger.Error("Failed to open cache FD", "error", cfdErr)
			return -winfuse.EIO
		}
		cacheFD = os.NewFile(uintptr(cfd), localPath)
	}

	undo := func() {
		if cacheFD != nil {
			_ = cacheFD.Close()
		}
		_ = platClose(fd)
		if pool != nil {
			pool.Close()
		}
		if streamCancel != nil {
			streamCancel()
		}
	}

	d.AfmLock.Lock()
	cur, ok := d.AllFileMap[path]
	if !ok {
		// The friend's remove ran while this open held no lock, and the O_CREAT
		// above made the cache file again: an orphan nobody announced. Undo the
		// open.
		if cacheFD != nil {
			_ = cacheFD.Close()
		}
		_ = platClose(fd)
		_ = os.Remove(localPath)
		dropSidecar(localPath)
		d.AfmLock.Unlock()
		if pool != nil {
			pool.Close()
		}
		if streamCancel != nil {
			streamCancel()
		}
		return -winfuse.ENOENT
	}
	if cur != fh {
		// A program renamed a new file over this one meanwhile.
		d.AfmLock.Unlock()
		undo()
		return d.OpenEx(path, fi)
	}
	d.OpenMapLock.Lock()
	if handleID, joined := d.joinHandleLocked(fh); joined {
		d.OpenMapLock.Unlock()
		d.AfmLock.Unlock()
		undo()
		fi.Fh = handleID
		fi.DirectIo = shouldUseDirectIo(path, flags)
		fi.KeepCache = false
		return 0
	}
	fh.metaMu.Lock()
	if fh.LocalNewer && !localNewer {
		// A program saved the file while this open prepared the friend's
		// version of it. Finished as prepared, the open gave the saved file
		// the friend's length and sent its readers to the friend.
		fh.metaMu.Unlock()
		d.OpenMapLock.Unlock()
		d.AfmLock.Unlock()
		undo()
		return d.OpenEx(path, fi)
	}
	fh.IsLocalPresent = true
	if remoteHasUpdate {
		fh.NotLocalSynced = true
		// Pre-allocate the local file to the expected size for out-of-order writes.
		// Without this, non-sequential reads (e.g. a video moov atom at the end)
		// can corrupt the file. macOS reads video non-sequentially (header,
		// trailer, then content).
		if existingLocalSize == 0 && remoteTotalSize > 0 {
			_ = os.Truncate(localPath, int64(remoteTotalSize))
		}
	}
	fh.metaMu.Unlock()
	fh.Inode = uint64(fd)
	fh.openFileCounter.Open()
	handleID := allocHandleID()
	fh.CurrentHandleID = handleID
	d.OpenFileHandlers[handleID] = &HandleEntry{FD: fd, File: fh}

	if remoteHasUpdate {
		fh.StreamPool = pool
		fh.StreamCancel = streamCancel
		if cacheFD != nil && fh.CacheFD == nil {
			fh.beginDiskWriter()
		}
		fh.CacheFD = cacheFD
		fh.Download.Reset(remoteTotalSize)

		// Local file size is not used for resume tracking on purpose.
		// Pre-allocation creates a full-size file of zeros, which falsely marks
		// the download complete. Trust only Download.BytesDownloaded, which
		// Read() operations track explicitly.
	}
	d.OpenMapLock.Unlock()
	d.AfmLock.Unlock()

	// Prefetch-on-open: fill the rest of the file in the background while
	// on-demand reads serve immediate seeks. The two cooperate via the chunk
	// bitmap: prefetch skips chunks reads already got. Force when PrefetchOnOpen;
	// otherwise auto for files >= PrefetchAutoMB. Large files get wire-speed
	// sequential fill plus lag-free jumps; small files stay pure on-demand
	// (instant open, fetch only what is read). The guard stops a second handle
	// on the same file from starting a duplicate.
	if remoteHasUpdate {
		fill := shouldPrefetchOnOpen(d.PrefetchOnOpen, d.PrefetchAutoMB, remoteTotalSize) && !fh.fillActive.Load()
		fh.fillDue.Store(fill && pool == nil)
		if fill && pool != nil {
			d.startPrefetch(logger, fh, path)
		}
	}

	d.paceKernel(fh, path)
	fi.Fh = handleID
	fi.DirectIo = shouldUseDirectIo(path, flags)
	// Remote file: do not let the kernel keep the page cache across opens. A
	// peer can edit the file underneath (live collab). macFUSE drops its data
	// cache only on a size change, so a same-size in-place edit would keep
	// serving stale pages. KeepCache=false makes each open re-read through the
	// Read handler, which the reset bitmap then re-fetches. This is per-file:
	// local mmap writes (git's index) keep their cache and stay consistent,
	// unlike with the global auto_cache mount option, which corrupts them.
	fi.KeepCache = false
	// logger.Info("Opened for remote streaming", "fh", fd, "directIo", fi.DirectIo, "remoteHasUpdate", remoteHasUpdate, "fhNotLocalSynced", fh.NotLocalSynced, "poolNil", fh.StreamPool == nil)
	return 0
}

// joinHandleLocked gives an open of f the handle that another open of it made
// meanwhile. Two opens of a file nobody had open both find it closed and both
// prepare a handle; one that stayed beside the other was never closed, with its
// descriptor and streams. AfmLock and OpenMapLock are held.
func (d *Dir) joinHandleLocked(f *File) (handleID uint64, joined bool) {
	entry, live := d.OpenFileHandlers[f.CurrentHandleID]
	if !live || entry.File != f || !f.openFileCounter.OpenIfActive() {
		return 0, false
	}
	entry.more.Add(1)
	return f.CurrentHandleID, true
}

// holdsChunks reports whether some of the friend's bytes are on this disk.
func (f *File) holdsChunks() bool {
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	return f.Bitmap != nil && f.Bitmap.Have() > 0
}

// Destroy runs on unmount.
func (d *Dir) Destroy() {
	d.releaseKernelCache()
	if p := d.onDestroy.Load(); p != nil {
		(*p)()
	}
}

func (d *Dir) Flush(path string, fh uint64) (errCode int) {
	defer d.recoverPanic("Flush", &errCode)
	if fuseOpLog {
		d.logger.Debug("oplog Flush", "path", path, "fh", fh)
	}
	return 0 // Success. The real sync happens in Fsync/Release.
}

func (d *Dir) Fsync(path string, datasync bool, fh uint64) (errCode int) {
	defer d.recoverPanic("Fsync", &errCode)
	if fuseOpLog {
		d.logger.Debug("oplog Fsync", "path", path, "fh", fh, "datasync", datasync)
	}
	// d.logger.Info("FUSE fsync", "path", path, "fh", fh)
	localPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	logger := d.logger.With("method", "fsync", "path", localPath)

	d.OpenMapLock.RLock()
	entry, ok := d.OpenFileHandlers[fh]
	d.OpenMapLock.RUnlock()

	if ok {
		err := platFsync(entry.FD)
		if err == nil {
			return 0
		}
		// On Windows, "bad file descriptor" is ERROR_INVALID_HANDLE (6), not POSIX EBADF.
		// Fall through to the fallback for any handle-related error.
		if !errors.Is(err, syscall.EBADF) && !errors.Is(err, os.ErrClosed) {
			logger.Error("Fsync failed", "error", err)
			return int(convertOsErrToSyscallErrno("fsync", err))
		}
	}

	// Handle not found or EBADF: fd was already closed (Release called before Fsync).
	// This is a FUSE race condition. Workaround: open, fsync, close.
	{
		// Open with write access. FlushFileBuffers on Windows requires it.
		fd, openErr := platOpen(localPath, syscall.O_RDWR, 0)
		if openErr != nil {
			// The file may be renamed or deleted. The data is already written.
			return 0
		}

		fsyncErr := platFsync(fd)
		_ = platClose(fd)

		if fsyncErr != nil {
			return int(convertOsErrToSyscallErrno("fsync", fsyncErr))
		}

		return 0
	}
}

func (d *Dir) Fsyncdir(path string, datasync bool, fh uint64) (errCode int) {
	defer d.recoverPanic("Fsyncdir", &errCode)
	// d.logger.Debug("FUSE Fsyncdir (stub)", "path", path, "datasync", datasync, "fh", fh)
	return 0 // Success. Directory syncs are no-ops here.
}

func (d *Dir) Getattr(path string, stat *winfuse.Stat_t, fh uint64) (errCode int) {
	if fuseOpLog {
		// The size and mtime the kernel gets for the path.
		defer func() {
			d.logger.Debug("oplog Getattr", "path", path, "fh", fh, "errc", errCode,
				"size", stat.Size, "mtimeNs", stat.Mtim.Sec*1e9+stat.Mtim.Nsec)
		}()
	}
	defer d.recoverPanic("Getattr", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	// The kernel and WinFsp look a name up before an open, an unlink or a
	// rename: a name that folds onto another entry is not found.
	if d.caseAlias(path) {
		return -winfuse.ENOENT
	}
	if runtime.GOOS == "windows" && d.ReadOnlyMount() {
		// A Windows delete reaches the file system only at cleanup, where an
		// EROFS cannot fail the call. The read-only attribute makes Windows
		// refuse it first.
		defer func() {
			if errCode == 0 && stat.Mode&winfuse.S_IFMT != winfuse.S_IFDIR {
				stat.Flags |= winfuse.UF_READONLY
			}
		}()
	}
	// Do not log getattr: large clones call it 200,000+ times.
	// Synchronous logging on this hot path causes 30-second hangs.
	logger := d.logger.With("method", "get-attr", "path", path, "fh", fh)

	// Hide .kdbitmap sidecar files from FUSE: they are internal download state.
	if strings.HasSuffix(path, ".kdbitmap") {
		return -winfuse.ENOENT
	}

	// CRITICAL: lock order is RemoteFilesLock -> Adm -> AfmLock.
	// This order prevents deadlock with AddRemoteFile.
	d.RemoteFilesLock.RLock()
	isRemote := len(d.RemoteFiles) != 0
	d.RemoteFilesLock.RUnlock()

	if isRemote {
		d.RemoteFilesLock.RLock()
		defer d.RemoteFilesLock.RUnlock()
	}

	d.Adm.Lock()
	defer d.Adm.Unlock()
	d.AfmLock.Lock()
	defer d.AfmLock.Unlock()

	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	// Check whether the file is remote, and add it to the local tree.
	if isRemote {
		remFile, okRemote := d.RemoteFiles[path]
		if okRemote && remFile.PeerStoppedSharing.Load() {
			// The friend removed it, and the remove is deleting the maps and
			// the cache file now. An adoption here put it back.
			okRemote = false
			if _, has := d.AllFileMap[path]; !has {
				return -winfuse.ENOENT
			}
		}
		if okRemote {
			// Check whether the file is also present locally. Do the lstat before
			// metaMu is taken: the syscall needs nothing from remFile (cleanPath
			// derives from path only), and metaMu held across it would stall every
			// other op on this File (Read/OpenEx/Write/Release) behind a slow lstat.
			stgo, lstatErr := platLstat(cleanPath)
			// Guard remFile.stat under its metaMu for the rest of the branch: the
			// code below mutates it in place while Read/OpenEx read it via a
			// different lock (OpenMapLock). Every path here returns, so the defer
			// releases metaMu (innermost) before the map locks; no deadlock.
			remFile.metaMu.Lock()
			defer remFile.metaMu.Unlock()
			if lstatErr != nil {
				// The file is not local. Add it; Open downloads it.
				copyFusestatFromFusestat(stat, remFile.stat)
				d.AllFileMap[path] = remFile
				return 0
			}

			// The file is also present locally. Compare the stats.
			// One object per path: the open must find the announced entry, with
			// its bitmap, and not build a bitmap-less twin from the cache copy.
			if _, has := d.AllFileMap[path]; !has {
				d.AllFileMap[path] = remFile
			}

			auxStat := &stgo

			if isModificationTimeNewer(auxStat, remFile.stat) {
				// A remote file with no genuine local edit keeps the announced
				// origin view. The local cache file is a download target: its
				// fresh mtime is a write artifact, not content truth. Adopting
				// it here poisoned the served times and copy tools stamped
				// extracted files with the cache time instead of the origin's.
				if !remFile.LocalNewer && !remFile.HadEdits {
					copyFusestatFromFusestat(stat, remFile.stat)
					return 0
				}
				if auxStat.Size > 0 {
					savedUid := remFile.stat.Uid
					savedGid := remFile.stat.Gid
					savedMode := remFile.stat.Mode
					copyFusestatFromFusestat(remFile.stat, auxStat)
					remFile.stat.Uid = savedUid
					remFile.stat.Gid = savedGid
					if !platDiskModeIsAuthoritative {
						remFile.stat.Mode = savedMode
					}
				}
				copyFusestatFromFusestat(stat, remFile.stat)
				return 0
			}

			copyFusestatFromFusestat(stat, remFile.stat)
			return 0
		}
	}

	stgo, lstatErr := platLstat(cleanPath)
	if lstatErr != nil {
		// ENOENT is normal: macOS probes hundreds of paths (Spotlight, fsevents,
		// .DS_Store). Log only unexpected errors.
		if !os.IsNotExist(lstatErr) {
			logger.Error("Failed to lstat path", "clean-path", cleanPath, "error", lstatErr)
		}
		cerr := convertOsErrToSyscallErrno("lstat", lstatErr)
		return int(cerr)
	}

	// No Lamport timestamps: the last edit wins.

	*stat = stgo
	gtAtim := func(fst, snd winfuse.Timespec) bool {
		return fst.Time().After(snd.Time())
	}

	found := false

	dir, ok := d.AllDirMap[path]
	if ok && dir.stat != nil && gtAtim(dir.stat.Mtim, stat.Mtim) {
		copyFusestatFromFusestat(stat, dir.stat)
	}
	if ok && dir.stat != nil && !gtAtim(dir.stat.Mtim, stat.Mtim) {
		copyFusestatFromFusestat(stat, dir.stat)
	}
	if ok {
		found = ok
	}

	f, ok := d.AllFileMap[path]
	if ok && d.othersCopy(f) {
		return -winfuse.ENOENT
	}
	// Guard the shared *stat under the File's metaMu: Getattr mutates f.stat in
	// place here while Read/OpenEx read it through OpenMapLock, a different
	// lock, hence the data race. metaMu is innermost (no map lock under it).
	if ok && f != nil {
		f.metaMu.Lock()
		if f.stat != nil && gtAtim(f.stat.Mtim, stat.Mtim) {
			copyFusestatFromFusestat(stat, f.stat)
		}
		if f.stat != nil && !gtAtim(f.stat.Mtim, stat.Mtim) {
			savedUid := f.stat.Uid
			savedGid := f.stat.Gid
			savedMode := f.stat.Mode
			copyFusestatFromFusestat(f.stat, stat)
			f.stat.Uid = savedUid
			f.stat.Gid = savedGid
			if !platDiskModeIsAuthoritative {
				f.stat.Mode = savedMode
			}
			copyFusestatFromFusestat(stat, f.stat)
		}
		f.metaMu.Unlock()
	}
	if ok {
		found = ok
	}

	// TODO: Refactor this function.

	// File not found in tree.

	// The second stat is avoidable.
	finfo, err := os.Stat(cleanPath)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Error("Failed to determine if dir or file", "error", err)
		}
		return int(convertOsErrToSyscallErrno("stat", err))
	}

	if !found {
		if finfo.IsDir() {
			dir := &Dir{
				logger:              logger,
				Adm:                 sync.RWMutex{},
				AfmLock:             sync.RWMutex{},
				Inode:               stat.Ino,
				RelativePath:        path,
				LocalDownloadFolder: cleanPath, // TODO: Verify whether to drop the last path segment.
				IsLocalPresent:      true,
				Root:                d,
				OpenFileHandlers:    make(map[uint64]*HandleEntry),
				OpenMapLock:         sync.RWMutex{},
				PeerLastEdit:        0,
				AllDirMap:           make(map[string]*Dir),
				AllFileMap:          make(map[string]*File),
				stat:                &winfuse.Stat_t{},

				RemoteFilesLock: sync.RWMutex{},
				RemoteFiles:     make(map[string]*File),
			}
			copyFusestatFromFusestat(dir.stat, stat)
			d.AllDirMap[path] = dir
			// d.OnLocalChange(types.FileEvent{
			// 	Action: types.AddDir,
			// 	Path:   path,
			// 	Attr:   types.StatToAttr(dir.stat),
			// })
		} else {
			f := &File{
				logger:         logger,
				Inode:          stat.Ino,
				RelativePath:   path,
				RealPathOfFile: cleanPath,
				IsLocalPresent: true,
				Root:           d,
				PeerLastEdit:   0,
				Name:           getNameFromPath(path),
				stat:           &winfuse.Stat_t{},
				StreamProvider: d.OpenStreamProvider(),
			}
			copyFusestatFromFusestat(f.stat, stat)
			// A file whose sidecar marks a cache copy of a friend's file is
			// bitmap-gated, as on an open. The kernel looks a name up before it
			// opens it, so the lookup adopts the copy.
			if !d.adoptSidecarInto(f, cleanPath) {
				f.HeldMtimeNs = stat.Mtim.Sec*1e9 + stat.Mtim.Nsec
			}

			d.AllFileMap[path] = f
			if d.othersCopy(f) {
				return -winfuse.ENOENT
			}
			// d.OnLocalChange(types.FileEvent{
			// 	Action: types.AddFile,
			// 	Path:   path,
			// 	Attr:   types.StatToAttr(f.stat),
			// })
		}

	}

	return 0
}

func (d *Dir) Init() {
	// d.logger.Info("Init", "inode", d.Inode)
	// syscall.Chdir(d.LocalDownloadFolder)
	d.captureKernelCache()
}

func (d *Dir) Link(oldpath string, newpath string) (errCode int) {
	defer d.recoverPanic("Link", &errCode)
	if e := checkPath(oldpath); e != 0 {
		return e
	}
	if e := checkPath(newpath); e != 0 {
		return e
	}
	// d.logger.Debug("FUSE Link (stub - not supported)", "oldPath", oldpath, "newPath", newpath, "inode", d.Inode)
	// Hard links are not supported. EPERM is more accurate than ENOSYS.
	return -winfuse.EPERM
}

func (d *Dir) Mkdir(path string, mode uint32) (errCode int) {
	defer d.recoverPanic("Mkdir", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	// A file manager's trash folder: refused, so the delete happens in place.
	if types.IsOSTrashPath(path) {
		return -winfuse.EPERM
	}
	if other, atLeaf := d.caseClash(path, ""); other != "" {
		d.noteCaseClash(path, other)
		return caseClashErr(atLeaf)
	}
	defer d.caseUnclaim(path)
	return d.mkdirInternal(path, mode, true)
}

// MkdirFromPeer creates a directory without notifying the peer (to avoid loops).
func (d *Dir) MkdirFromPeer(path string, mode uint32) (errCode int) {
	if other, atLeaf := d.caseClash(path, ""); other != "" {
		d.noteCaseClash(path, other)
		return caseClashErr(atLeaf)
	}
	defer d.caseUnclaim(path)
	return d.mkdirInternal(path, mode, false)
}

func (d *Dir) mkdirInternal(path string, mode uint32, notifyPeer bool) (errCode int) {
	// d.logger.Info("FUSE mkdir", "path", path, "mode", mode, "notifyPeer", notifyPeer)

	// The root directory always exists. WinFSP calls Mkdir("\") on mount and
	// on every file notification. Return success at once.
	cp := filepath.Clean(path)
	if cp == "." || cp == string(filepath.Separator) || cp == "/" || cp == "\\" {
		return 0
	}

	logger := d.logger.With("method", "mkdir", "path", path, "mode", mode)
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	err := platMkdir(cleanPath, mode)
	if err != nil && errors.Is(err, os.ErrNotExist) && isInsideRoot(d.LocalDownloadFolder, cleanPath) {
		// An announce for a deep file can arrive before the announce that makes
		// its parent. Make the chain, then do the mkdir again.
		if os.MkdirAll(filepath.Dir(cleanPath), 0o755) == nil {
			err = platMkdir(cleanPath, mode)
		}
	}
	if err != nil {
		// On Windows, FUSE can call Mkdir for directories that already exist
		// (e.g. during git clone when peer notifications race with local ops).
		// Treat EEXIST as success: the directory exists, which is the goal.
		if errors.Is(err, os.ErrExist) {
			// Not an error. Update internal state below.
		} else {
			logger.Error("Failed to mkdir", "path", cleanPath, "error", err)
			return int(convertOsErrToSyscallErrno("mkdir", err))
		}
	}

	// Made here from nothing: the friend cannot know it before its ADD_DIR.
	fresh := notifyPeer && err == nil
	if stgo, statErr := platLstat(cleanPath); statErr == nil {
		st := new(winfuse.Stat_t)
		*st = stgo
		if notifyPeer {
			uid, gid, _ := winfuse.Getcontext()
			st.Uid = uid
			st.Gid = gid
		}

		d.Adm.Lock()
		dir := &Dir{
			CreatedHere:         fresh,
			logger:              logger,
			Adm:                 sync.RWMutex{},
			AfmLock:             sync.RWMutex{},
			Inode:               st.Ino,
			RelativePath:        path,
			LocalDownloadFolder: cleanPath,
			IsLocalPresent:      true,
			Root:                d,
			OpenFileHandlers:    make(map[uint64]*HandleEntry),
			OpenMapLock:         sync.RWMutex{},
			AllDirMap:           make(map[string]*Dir),
			AllFileMap:          make(map[string]*File),
			stat:                st,
			RemoteFilesLock:     sync.RWMutex{},
			RemoteFiles:         make(map[string]*File),
		}
		d.AllDirMap[path] = dir
		d.Adm.Unlock()

		if notifyPeer && d.hasOnLocalChange() {
			d.OnLocalChange(types.FileEvent{
				Path:   path,
				Action: types.AddDir,
				Attr:   types.StatToAttr(st),
				Fresh:  fresh,
			})
		}
	}

	d.refreshDirStat(filepath.Dir(path))
	return 0
}

func (d *Dir) Mknod(path string, mode uint32, dev uint64) (errCode int) {
	defer d.recoverPanic("Mknod", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	// d.logger.Info("Mknod", "path", path, "inode", d.Inode)

	path = filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	logger := d.logger.With("method", "mknod", "path", path, "mode", mode, "dev", dev)
	err := platMknod(path, mode, int(dev)) // #nosec G115
	if err != nil {
		logger.Error("Failed to mknor", "errro", err)
		return int(convertOsErrToSyscallErrno("mknod", err))
	}
	return 0
}

// Open is dead on all platforms: cgofuse routes opens through OpenEx (see
// host.go's open dispatch). The suite passes with this returning ENOSYS on
// Linux+macOS. It exists only to satisfy the base fuse.FileSystemInterface;
// OpenEx is the real open path. It delegates to OpenEx so no duplicated open
// logic can drift. That duplication hid the handle-counter bug, now fixed
// once in OpenEx.
func (d *Dir) Open(path string, flags int) (errCode int, retFh uint64) {
	fi := winfuse.FileInfo_t{Flags: flags}
	errc := d.OpenEx(path, &fi)
	return errc, fi.Fh
}

func (d *Dir) Opendir(path string) (errCode int, retFh uint64) {
	defer d.recoverPanic("Opendir", &errCode)
	if e := checkPath(path); e != 0 {
		return e, 0
	}
	// d.logger.Info("FUSE opendir", "path", path)
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	// Ensure the directory exists (it may not yet on a fresh mount).
	_ = os.MkdirAll(cleanPath, 0755)

	f, err := platOpendir(cleanPath)
	if err != nil {
		logger := d.logger.With("method", "opendir", "path", cleanPath)
		logger.Error("Failed to open dir", "error", err)
		return int(convertOsErrToSyscallErrno("opendir", err)), 0
	}

	return 0, uint64(f)
}

func (d *Dir) Readdir(path string, fill func(name string, stat *winfuse.Stat_t, offset int64) bool, offset int64, fh uint64) (errCode int) {
	defer d.recoverPanic("Readdir", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	logger := d.logger.With("method", "readdir", "path", cleanPath)

	dirEn, err := os.ReadDir(cleanPath)
	if err != nil {
		logger.Error("Failed to read dir", "error", err)
		return int(convertOsErrToSyscallErrno("readdir", err))
	}

	// The names with a sidecar are copies of a friend's files, and only those
	// can be another friend's.
	copies := make(map[string]struct{})
	for _, dir := range dirEn {
		if name, isSidecar := strings.CutSuffix(dir.Name(), ".kdbitmap"); isSidecar {
			copies[name] = struct{}{}
		}
	}

	localFiles := make(map[string]struct{})
	fill(".", nil, 0)
	fill("..", nil, 0)
	for _, dir := range dirEn {
		name := dir.Name()
		if strings.HasSuffix(name, ".kdbitmap") {
			continue // Hide download progress sidecar files from FUSE readdir.
		}
		if _, isCopy := copies[name]; isCopy && d.OthersCopy(strings.TrimSuffix(path, "/")+"/"+name) {
			continue
		}
		localFiles[name] = struct{}{}
		if !fill(name, nil, 0) {
			break
		}
	}

	// Add remote files/dirs absent locally, filtered to direct children of this path.
	d.RemoteFilesLock.RLock()
	defer d.RemoteFilesLock.RUnlock()
	remoteFiles, remoteDirs := remoteChildrenForDir(d.RemoteFiles, path)
	for name := range remoteFiles {
		if _, exists := localFiles[name]; !exists {
			fill(name, nil, 0)
		}
	}
	for name := range remoteDirs {
		if _, exists := localFiles[name]; !exists {
			fill(name, nil, 0)
		}
	}

	// d.logger.Info("FUSE readdir", "path", path, "local", len(localFiles), "remoteFiles", len(remoteFiles), "remoteDirs", len(remoteDirs))
	return 0
}

func (d *Dir) Readlink(path string) (errCode int, target string) {
	defer d.recoverPanic("Readlink", &errCode)
	if e := checkPath(path); e != 0 {
		return e, ""
	}
	// d.logger.Debug("FUSE Readlink (stub)", "path", path, "inode", d.Inode)
	// The filesystem has no symlinks. Return EINVAL (not a symlink).
	return -winfuse.EINVAL, ""
}

// resolveHandleByPath returns an open handle entry for path. WinFsp
// multiplexes user opens onto a cached file context, so the per-open fh does
// not round-trip reliably: ops arrive with a stale fh while a live entry for
// the path exists (each user open still runs OpenEx). Caller holds
// OpenMapLock.
func (d *Dir) resolveHandleByPath(path string) (uint64, *HandleEntry, bool) {
	for id, e := range d.OpenFileHandlers {
		if e.File != nil && e.File.RelativePath == path {
			return id, e, true
		}
	}
	return 0, nil, false
}

// copySettleDelay comes before the first size check of a file closed with no
// Write (fcopyfile); copySettleStep paces the checks after it. Variables so a
// test can shrink them. Release reads them before the checks start.
var (
	copySettleDelay = 500 * time.Millisecond
	copySettleStep  = 100 * time.Millisecond
)

func (d *Dir) Release(path string, fh uint64) (errCode int) {
	defer d.recoverPanic("Release", &errCode)
	// d.logger.Info("FUSE release", "path", path, "fh", fh)
	logger := d.logger.With("method", "release", "path", path, "fh", fh)

	d.OpenMapLock.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			d.OpenMapLock.Unlock()
		}
	}()

	entry, ok := d.OpenFileHandlers[fh]
	if !ok && runtime.GOOS == "windows" {
		// A missed release must still run the close bookkeeping and the
		// close-announce, or the peer never announces and handles leak.
		fh, entry, ok = d.resolveHandleByPath(path)
	}
	if !ok {
		fh, entry, ok = d.releaseHeldLocked(fh)
	}
	if !ok {
		// The handle is not in the map: already released, or a late fcopyfile handle.
		// Do not close. Return success.
		// logger.Warn("Release called for unknown fh (already released or fcopyfile race)")
		return 0
	}
	f := entry.File

	v := f.openFileCounter.Release()
	entry.more.Add(-1)

	if fuseOpLog {
		f.metaMu.RLock()
		d.logger.Debug("oplog Release", "path", path, "fh", fh, "openCount", v,
			"hadEdits", f.HadEdits, "notRemoteSynced", f.NotRemoteSynced)
		f.metaMu.RUnlock()
	}

	// Debug: log all relevant state at Release entry.
	// logger.Info("=== RELEASE ===",
	// 	"path", path,
	// 	"openCount", v,
	// 	"NotRemoteSynced", f.NotRemoteSynced,
	// 	"HadEdits", f.HadEdits,
	// 	"IsLocalPresent", f.IsLocalPresent,
	// 	"LocalNewer", f.LocalNewer)

	if v == 0 {
		f.forgetKernelAhead()
		err := platClose(entry.FD)
		if err != nil {
			logger.Error("Failed to close fd", "error", err)
			return int(convertOsErrToSyscallErrno("release", err))
		}

		delete(d.OpenFileHandlers, fh)

		// Single notification path: notify the peer when the file was created or edited locally.
		f.metaMu.RLock()
		notRemoteSynced := f.NotRemoteSynced
		hadEdits := f.HadEdits
		localNewer := f.LocalNewer
		f.metaMu.RUnlock()
		// Do not announce an open that wrote nothing (pijul locks source repos
		// RDWR). Such an announce makes the owner drop its authority.
		needsNotify := (hadEdits || (notRemoteSynced && localNewer)) && d.hasOnLocalChange()

		// Chunks never fetched: the announce would present them as content.
		// Start the fill and announce when it completes (prefetchFile).
		f.metaMu.Lock()
		if !hadEdits && !localNewer {
			f.NotRemoteSynced = false // nothing of this side's: the next session has its own base
		}
		deferToFill := (needsNotify || f.AnnounceAfterFill) && writeNeedsFillLocked(f)
		if deferToFill {
			f.AnnounceAfterFill = true
			if f.Ledger != nil && f.stat != nil {
				// The dirty records take the identity the announce will
				// carry and reach the sidecar, durable, before the fill:
				// a restart during the fill then restores the edit.
				f.Ledger.SettleDirty(f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec)
			}
		}
		f.metaMu.Unlock()
		if deferToFill {
			needsNotify = false
			// Synchronous: the records are on disk when close returns, so a
			// stop right after it loses nothing. One fsync of the written
			// bytes, only for a partial edit of a copy with chunks missing.
			f.flushSidecarSynced()
			if !f.fillActive.Load() {
				d.startPrefetch(logger, f, path)
			}
		}

		if needsNotify {
			cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
			stgo, lstatErr := platLstat(cleanPath)
			if lstatErr != nil {
				// The file was deleted between close and notification. Skip the notification.
				return 0
			}

			// logger.Info("Release lstat result", "path", path, "size", stgo.Size)

			if !hadEdits {
				// No FUSE Write calls seen. The data arrived via fcopyfile (Finder
				// drag-and-drop), which bypasses FUSE Write entirely. The lstat
				// size can be partial because fcopyfile still flushes. Defer the
				// notification with back-off until the file size stabilizes
				// (consecutive lstats return the same size).
				// A later announce covers these bytes: FSKit's create closes
				// the new file at once, and its writes come through a later
				// open whose close announces them.
				f.metaMu.RLock()
				announcedBefore := f.LastAnnouncedMtimeNs
				f.metaMu.RUnlock()
				settle, step := copySettleDelay, copySettleStep
				go func() {
					// Wait for fcopyfile to finish. Require 3 consecutive lstats
					// with the same size, after a 500ms initial delay. fcopyfile
					// on large files can pause between writes, so 2 matches are
					// not enough (469 MB -> 469 MB -> then 611 MB).
					time.Sleep(settle)
					prevSize := int64(-1)
					stableCount := 0
					for attempt := 0; attempt < 15; attempt++ {
						delay := time.Duration(3+attempt) * step
						time.Sleep(delay)
						if f.openFileCounter.CountOpenDescriptors() > 0 {
							return
						}
						recheckStat, recheckErr := platLstat(cleanPath)
						if recheckErr != nil {
							return
						}
						if recheckStat.Size == prevSize {
							stableCount++
							if stableCount >= 2 {
								f.metaMu.Lock()
								if f.LastAnnouncedMtimeNs != announcedBefore {
									f.metaMu.Unlock()
									return
								}
								base := f.EditBaseMtimeNs
								fresh := f.unsentToFriendLocked()
								f.NotRemoteSynced = false
								f.HadEdits = false
								diskNs := recheckStat.Mtim.Sec*1e9 + recheckStat.Mtim.Nsec
								stampCopyIn(f, &recheckStat)
								f.LastAnnouncedMtimeNs = recheckStat.Mtim.Sec*1e9 + recheckStat.Mtim.Nsec
								if f.LastAnnouncedMtimeNs > f.HeldMtimeNs {
									f.HeldMtimeNs = f.LastAnnouncedMtimeNs
								}
								f.metaMu.Unlock()
								d.settleLocalStamp(path, diskNs, recheckStat.Mtim.Sec*1e9+recheckStat.Mtim.Nsec)
								d.OnLocalChange(types.FileEvent{
									Path:        path,
									Action:      types.AddFile,
									Attr:        types.StatToAttr(&recheckStat),
									BaseMtimeNs: base,
									Fresh:       fresh,
								})
								return
							}
						} else {
							stableCount = 0
						}
						prevSize = recheckStat.Size
					}
					// Timeout on stable size. Send the current stat.
					finalStat, finalErr := platLstat(cleanPath)
					if finalErr != nil {
						return
					}
					f.metaMu.Lock()
					if f.LastAnnouncedMtimeNs != announcedBefore {
						f.metaMu.Unlock()
						return
					}
					base := f.EditBaseMtimeNs
					fresh := f.unsentToFriendLocked()
					f.NotRemoteSynced = false
					f.HadEdits = false
					diskNs := finalStat.Mtim.Sec*1e9 + finalStat.Mtim.Nsec
					stampCopyIn(f, &finalStat)
					f.LastAnnouncedMtimeNs = finalStat.Mtim.Sec*1e9 + finalStat.Mtim.Nsec
					if f.LastAnnouncedMtimeNs > f.HeldMtimeNs {
						f.HeldMtimeNs = f.LastAnnouncedMtimeNs
					}
					f.metaMu.Unlock()
					d.settleLocalStamp(path, diskNs, finalStat.Mtim.Sec*1e9+finalStat.Mtim.Nsec)
					d.OnLocalChange(types.FileEvent{
						Path:        path,
						Action:      types.AddFile,
						Attr:        types.StatToAttr(&finalStat),
						BaseMtimeNs: base,
						Fresh:       fresh,
					})
				}()
			} else {
				d.announceLocalEdit(f, path, stgo)
			}
		}

		// Reset sync state for future opens. Guard under metaMu (OpenEx reads
		// IsLocalPresent/NotLocalSynced via AfmLock, a different lock). Release
		// metaMu before the AfmLock acquisition below to avoid a metaMu->AfmLock cycle.
		f.metaMu.Lock()
		f.IsLocalPresent = true
		// Mark as synced only when the download is complete.
		// Use ChunkBitmap (preferred) or BytesDownloaded as fallback.
		if f.Bitmap != nil {
			if f.Bitmap.IsComplete() {
				f.NotLocalSynced = false
				// logger.Info("Download complete (all chunks verified)", "progress", f.Bitmap.Progress())
			}
		} else {
			// Fallback for files without bitmap (local-origin or legacy).
			expectedSize := f.Download.TotalSize.Load()
			bytesDownloaded := f.Download.BytesDownloaded.Load()
			switch {
			case expectedSize > 0 && bytesDownloaded >= expectedSize:
				f.NotLocalSynced = false
			case expectedSize > 0:
				// Download incomplete: keep NotLocalSynced=true.
			default:
				cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
				if localInfo, statErr := os.Stat(cleanPath); statErr == nil && localInfo.Size() > 0 {
					f.NotLocalSynced = false
				}
			}
		}
		f.metaMu.Unlock()

		// The peer stopped sharing and the download completed: remove from AllFileMap.
		if f.PeerStoppedSharing.Load() {
			d.AfmLock.Lock()
			delete(d.AllFileMap, path)
			d.AfmLock.Unlock()
			// The friend removed the file while it was open here; the last
			// handle is now closed, so finish the remove. A file this side
			// wrote to stays: the edit announce makes it this side's file.
			if !hadEdits && !needsNotify {
				cachePath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
				if err := os.Remove(cachePath); err != nil && !os.IsNotExist(err) {
					logger.Warn("Failed to remove the cache file of a file the friend removed", "error", err)
				}
				_ = os.Remove(BitmapPath(cachePath))
				pushKernelChange(path, winfuse.NOTIFY_UNLINK)
			}
		}

		// Take pool/cacheFD/cancel references, clear them under the lock, then
		// close outside the lock. OpenMapLock must not be held during network I/O.
		pool := f.StreamPool
		streamCancel := f.StreamCancel
		cacheFD := f.CacheFD
		f.StreamPool = nil
		f.StreamCancel = nil
		f.CacheFD = nil
		if pool != nil || cacheFD != nil {
			d.OpenMapLock.Unlock()
			unlocked = true
			// Abort in-flight network reads first so CacheWg.Wait() below cannot
			// block on a read-ahead goroutine stuck in a 16 MiB fetch. The stream
			// context cancel plus the pool close make any in-flight pool.ReadAt
			// return promptly (mirrors drainInFlightOperations); the read-ahead
			// goroutine then exits and calls CacheWg.Done(). The async cache
			// writer touches only cacheFD, not the pool, so the pool close before
			// the wait is safe for it.
			if streamCancel != nil {
				streamCancel()
			}
			if pool != nil {
				if closeErr := pool.Close(); closeErr != nil {
					logger.Error("Failed to close stream pool", "error", closeErr)
				}
			}
			if cacheFD != nil {
				f.CacheWg.Wait() // Wait for in-flight async cache writes to finish.
				f.flushSidecar()
				if closeErr := f.closeCache(cacheFD); closeErr != nil {
					logger.Error("Failed to close cache FD", "error", closeErr)
				}
				// This handle's writer is done. The last writer standing
				// applies the origin metadata (see endDiskWriter): prefetch
				// can still be landing bytes, and an apply before its final
				// write would get restamped.
				f.endDiskWriter(d, filepath.Clean(filepath.Join(d.LocalDownloadFolder, path)))
			}
			return 0 // Already unlocked. Return.
		}
	}

	return 0
}

func (d *Dir) Releasedir(path string, fh uint64) (errCode int) {
	defer d.recoverPanic("Releasedir", &errCode)
	// d.logger.Info("Releasedir", "path", path, "inode", d.Inode, "fh", fh)
	logger := d.logger.With("method", "release-dir", "path", path, "fh", fh)
	err := platClose(int(fh)) // #nosec G115
	if err != nil {
		logger.Error("Failed to release", "error", err)
		return int(convertOsErrToSyscallErrno("release", err))
	}

	return 0
}

// Rename renames a file or directory. macOS apps use atomic rename-swap
// (renamex_np with RENAME_SWAP), which cgofuse does not expose. Such
// requests fall back to a basic rename.
func (d *Dir) Rename(oldpath string, newpath string) (errCode int) {
	defer d.recoverPanic("Rename", &errCode)
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	if e := checkPath(oldpath); e != 0 {
		return e
	}
	if e := checkPath(newpath); e != 0 {
		return e
	}
	// Into a trash folder that already exists on disk: same refusal as Mkdir.
	if types.IsOSTrashPath(newpath) {
		return -winfuse.EPERM
	}
	// On a disk that ignores case, the source must be an entry and the target
	// must not fold onto another entry. A case-only rename of one entry is
	// fine.
	if d.caseAlias(oldpath) {
		return -winfuse.ENOENT
	}
	if other, atLeaf := d.caseClash(newpath, oldpath); other != "" {
		d.noteCaseClash(newpath, other)
		return caseClashErr(atLeaf)
	}
	defer d.caseUnclaim(newpath)
	defer func() {
		if errCode == 0 {
			d.caseRenamed(newpath)
		}
	}()
	// d.logger.Info("FUSE rename", "old", oldpath, "new", newpath)
	// d.logger.Warn("FUSE Rename called",
	// 	"oldpath", oldpath,
	// 	"newpath", newpath,
	// 	"note", "macOS apps may use RENAME_SWAP - not supported by cgofuse")

	oldBase := filepath.Base(oldpath)
	newBase := filepath.Base(newpath)
	if oldBase == "." || oldBase == ".." || newBase == "." || newBase == ".." {
		return -winfuse.EINVAL
	}

	cleanOldPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, oldpath))
	cleanNewPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, newpath))
	logger := d.logger.With("method", "rename", "old-path", cleanOldPath, "new-path", cleanNewPath)

	if err := d.MakeRoom(newpath); err != nil {
		logger.Error("Another friend's copy could not be moved aside", "error", err)
		return -winfuse.EIO
	}

	// A rename onto a tracked file is an app swap-save. Declare the newest
	// version of the target whose bytes this peer held, as an in-place edit
	// does: the receiver then preserves its bytes when they are newer than
	// anything the saving app could have read. swapSeen is the newest stamp
	// this peer has seen for the target: the announce below must sit above it.
	swapBase, swapSeen := d.swapStamps(newpath)

	// On Windows, rename fails when source or target has an open handle.
	// Close all held handles on either path before the rename.
	if runtime.GOOS == "windows" {
		d.OpenMapLock.Lock()
		for fh, entry := range d.OpenFileHandlers {
			entryPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, entry.File.RelativePath))
			if entryPath == cleanOldPath || entryPath == cleanNewPath {
				_ = platClose(entry.FD)
				delete(d.OpenFileHandlers, fh)
			}
		}
		d.OpenMapLock.Unlock()
	}

	// The ousted target's long-lived handles point at the inode this rename
	// displaces: later writes through them would land in the wrong file, and
	// Windows refuses to replace a file they hold open.
	d.markLocalGone(newpath, true) // before the rename: no late landing writes into its result
	d.AfmLock.RLock()
	tgt := d.AllFileMap[newpath]
	d.AfmLock.RUnlock()
	if tgt == nil {
		d.RemoteFilesLock.RLock()
		tgt = d.RemoteFiles[newpath]
		d.RemoteFilesLock.RUnlock()
	}
	if tgt != nil {
		d.OpenMapLock.Lock()
		if tgt.StreamCancel != nil {
			tgt.StreamCancel()
			tgt.StreamCancel = nil
		}
		if tgt.StreamPool != nil {
			tgt.StreamPool.Close()
			tgt.StreamPool = nil
		}
		if tgt.CacheFD != nil {
			_ = tgt.closeCache(tgt.CacheFD)
			tgt.CacheFD = nil
			// Counter only: no disk apply under OpenMapLock, and the
			// rename replaces these bytes anyway.
			tgt.dropDiskWriter()
		}
		d.OpenMapLock.Unlock()
	}

	d.AfmLock.RLock()
	src := d.AllFileMap[oldpath]
	d.AfmLock.RUnlock()
	if src != nil {
		src.sidecarSave.Lock()
	}
	err := platRename(cleanOldPath, cleanNewPath)
	if err == nil && (src.hasBitmap() || tgt.hasBitmap()) {
		MoveSidecar(cleanOldPath, cleanNewPath)
	}
	if src != nil {
		src.sidecarSave.Unlock()
	}
	if err != nil {
		d.markLocalGone(newpath, false)
		logger.Error("Failed to rename", "error", err)
		return int(convertOsErrToSyscallErrno("rename", err))
	}

	// One stat serves the dir check and the announce attr: no extra
	// syscall on the file-rename hot path.
	var renStat winfuse.Stat_t
	renStatOK := false
	if stgo, statErr := platLstat(cleanNewPath); statErr == nil {
		renStat = stgo
		renStatOK = true
	}
	isDirRename := renStatOK && renStat.Mode&winfuse.S_IFMT == winfuse.S_IFDIR

	// Remove the destination entry from AllFileMap (rename-over-existing).
	// Do not remove it from RemoteFiles: the peer still tracks this file.
	d.AfmLock.Lock()
	delete(d.AllFileMap, newpath)
	d.AfmLock.Unlock()

	// Update internal maps to reflect the rename.
	var movedLocal *File
	var movedMemNs int64      // the identity Write stamped, before refreshFileStat reads the disk
	var leftVersions [2]int64 // the version the file carries as it leaves oldpath
	d.AfmLock.Lock()
	if f, ok := d.AllFileMap[oldpath]; ok {
		delete(d.AllFileMap, oldpath)
		f.RelativePath = newpath
		f.Name = getNameFromPath(newpath)
		f.RealPathOfFile = cleanNewPath
		d.AllFileMap[newpath] = f
		movedLocal = f
		f.metaMu.Lock()
		f.CreatedHere = false // the new name can be one the friend knows
		if f.LocalNewer && f.stat != nil {
			movedMemNs = f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec
		}
		leftVersions[0] = f.RemoteMtimeNs
		if f.stat != nil {
			leftVersions[1] = f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec
		}
		f.metaMu.Unlock()
	}
	d.AfmLock.Unlock()

	// Update AllDirMap when a directory was renamed.
	d.Adm.Lock()
	if dir, ok := d.AllDirMap[oldpath]; ok {
		delete(d.AllDirMap, oldpath)
		dir.RelativePath = newpath
		dir.LocalDownloadFolder = cleanNewPath
		d.AllDirMap[newpath] = dir
	}
	d.Adm.Unlock()

	// A directory move carries its subtree: re-key the children and
	// record the move for the crossing check.
	if isDirRename {
		d.RekeyChildren(oldpath, newpath)
		d.RecordLocalDirMove(oldpath, newpath)
	}

	// Refresh stats after the map update.
	oldParent := filepath.Dir(oldpath)
	newParent := filepath.Dir(newpath)
	d.refreshDirStat(oldParent)
	if oldParent != newParent {
		d.refreshDirStat(newParent)
	}
	d.refreshFileStat(newpath)
	d.refreshDirStat(newpath)

	// Also update RemoteFiles when the file was remote.
	d.RemoteFilesLock.Lock()
	if f, ok := d.RemoteFiles[oldpath]; ok {
		delete(d.RemoteFiles, oldpath)
		f.RelativePath = newpath
		f.Name = getNameFromPath(newpath)
		f.RealPathOfFile = cleanNewPath
		d.RemoteFiles[newpath] = f
	} else if movedLocal != nil {
		// A LOCAL file swapped over a tracked target: the moved object is the
		// content now, so it must also be the tracked object. Leaving the old
		// target entry made later acceptances run on a stale parallel object
		// (split-brain) while this object silently lost the swap.
		if old, ok := d.RemoteFiles[newpath]; ok && old != movedLocal {
			old.metaMu.Lock()
			watermark := old.RemoteMtimeNs
			old.metaMu.Unlock()
			movedLocal.metaMu.Lock()
			if watermark > movedLocal.RemoteMtimeNs {
				movedLocal.RemoteMtimeNs = watermark
			}
			movedLocal.metaMu.Unlock()
			d.RemoteFiles[newpath] = movedLocal
		}
	}
	d.RemoteFilesLock.Unlock()

	// Announce every kernel-originated rename: it is always a local user action,
	// also when the source is a peer file (reader moves the owner's file) or an
	// adopted own file. Peer-driven renames do not pass through this op, so
	// there is no echo.
	if d.hasOnLocalChange() {
		// Stat of the renamed file, taken once right after the disk rename.
		var attr *keibidrop.Attr
		if renStatOK {
			if !isDirRename {
				diskNs := renStat.Mtim.Sec*1e9 + renStat.Mtim.Nsec
				stampRenamedFile(movedLocal, &renStat, movedMemNs, swapSeen)
				if ahead, isAhead := keepAheadStamp(renStat.Mtim.Sec*1e9 + renStat.Mtim.Nsec); isAhead {
					renStat.Mtim = winfuse.NewTimespec(time.Unix(0, ahead))
					if movedLocal != nil {
						movedLocal.metaMu.Lock()
						if movedLocal.stat != nil {
							movedLocal.stat.Mtim = renStat.Mtim
						}
						movedLocal.LastAnnouncedMtimeNs = ahead
						movedLocal.metaMu.Unlock()
					}
				}
				d.settleLocalStamp(newpath, diskNs, renStat.Mtim.Sec*1e9+renStat.Mtim.Nsec)
			}
			attr = types.StatToAttr(&renStat)
		}

		d.OnLocalChange(types.FileEvent{
			Path:        newpath,
			OldPath:     oldpath,
			Action:      types.RenameFile,
			Attr:        attr,
			BaseMtimeNs: swapBase,
		})
	}
	// A friend may announce the old name before our rename reaches it.
	if !isDirRename && movedLocal != nil {
		d.noteRenamedAway(oldpath, newpath, leftVersions)
	}

	// d.logger.Warn("FUSE Rename SUCCESS", "oldpath", oldpath, "newpath", newpath)
	return 0
}

func (d *Dir) Rmdir(path string) (errCode int) {
	defer d.recoverPanic("Rmdir", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	if d.caseAlias(path) {
		return -winfuse.ENOENT
	}
	return d.rmdirInternal(path, true)
}

// RmdirFromPeer removes a directory without notifying the peer (to avoid loops).
func (d *Dir) RmdirFromPeer(path string) (errCode int) {
	if d.caseAlias(path) {
		return -winfuse.ENOENT
	}
	return d.rmdirInternal(path, false)
}

func (d *Dir) rmdirInternal(path string, notifyPeer bool) (errCode int) {
	// d.logger.Info("FUSE rmdir", "path", path, "notifyPeer", notifyPeer)
	logger := d.logger.With("method", "rmdir", "path", path)

	d.Adm.RLock()
	goneDir, isRemoteDir := d.AllDirMap[path]
	d.Adm.RUnlock()

	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	err := syscall.Rmdir(cleanPath)
	if err != nil && !os.IsNotExist(err) && dropSidecarsOnly(cleanPath) {
		// Only sidecars kept it, which the mount hides: the folder looked
		// empty, so rm -r saw nothing to remove.
		err = syscall.Rmdir(cleanPath)
	}
	if err != nil {
		if os.IsNotExist(err) {
			if isRemoteDir {
				d.Adm.Lock()
				delete(d.AllDirMap, path)
				d.Adm.Unlock()
			} else {
				logger.Error("Failed to remove dir - not found", "error", err)
				return int(convertOsErrToSyscallErrno("rmdir", err))
			}
		} else {
			// Real error (not empty, permission denied): fail.
			logger.Error("Failed to remove dir", "error", err)
			return int(convertOsErrToSyscallErrno("rmdir", err))
		}
	}

	// Rmdir succeeded on disk. Remove the map entry.
	d.Adm.Lock()
	delete(d.AllDirMap, path)
	d.Adm.Unlock()

	// Every folder removed through the mount goes to the friend. AllDirMap
	// holds every folder, so it cannot gate the announce; notifyPeer false
	// stops echoes.
	if notifyPeer && d.hasOnLocalChange() {
		d.OnLocalChange(types.FileEvent{
			Path:   path,
			Action: types.RemoveDir,
			Attr:   nil, // No attributes are needed for removal.
			Fresh:  goneDir != nil && goneDir.CreatedHere,
		})
	}

	d.refreshDirStat(filepath.Dir(path))
	return 0
}

func (d *Dir) Statfs(path string, stat *winfuse.Statfs_t) (errCode int) {
	defer d.recoverPanic("Statfs", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	/*
		var freeBytesAvailable uint64
		var totalNumberOfBytes uint64
		var totalNumberOfFreeBytes uint64

		freeBytesAvailable, totalNumberOfBytes, totalNumberOfFreeBytes, err := GetFreeDiskSpace(d.LocalDownloadFolder)
		if err != nil {
			logger.Error("Failed to get disk free space", "error", err)
			return winfuse.EIO
		}
	*/
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	logger := d.logger.With("method", "statfs", "path", path, "rea-path", cleanPath)

	stfs, sfsErr := platStatfs(cleanPath)
	if sfsErr != nil {
		logger.Error("Failed to stat underlying folder", "error", sfsErr)
		return int(convertOsErrToSyscallErrno("statfs", sfsErr))
	}
	*stat = stfs

	// logger.Info("Statfs", "stat", stat, "inode", d.Inode)

	return 0
}

func (d *Dir) Symlink(target string, newpath string) (errCode int) {
	defer d.recoverPanic("Symlink", &errCode)
	if e := checkPath(newpath); e != 0 {
		return e
	}
	// d.logger.Debug("FUSE Symlink (stub - not supported)", "target", target, "newpath", newpath, "inode", d.Inode)
	// Symlinks are not supported. Return EPERM.
	return -winfuse.EPERM
}

// Truncate sets the file size. On Windows, open has no truncate flag, so
// Open is followed at once by Truncate.
// announceLocalEdit announces the edited file at path with the disk stat
// stgo, clamped to the in-memory identity, and records the announce as this
// peer's newest. Release calls it when the file is complete; the fill calls
// it when the last missing chunk lands (AnnounceAfterFill).
func (d *Dir) announceLocalEdit(f *File, path string, stgo winfuse.Stat_t) {
	diskNs := stgo.Mtim.Sec*1e9 + stgo.Mtim.Nsec
	f.metaMu.Lock()
	base := f.EditBaseMtimeNs
	fresh := f.unsentToFriendLocked()
	f.NotRemoteSynced = false
	f.HadEdits = false
	f.AnnounceAfterFill = false
	if f.Ledger != nil {
		f.Ledger.Clean() // announced: the peer judges these records from here
	}
	// Do not announce a time below the in-memory identity. Write
	// sets f.stat.Mtim from the Go clock. The disk mtime comes
	// from the coarse kernel tick and can be some ms older. The
	// peer's acceptance compares against f.stat.Mtim. An announce
	// below it makes two concurrent writers reject each other and
	// never converge.
	if f.stat != nil {
		if memNs := f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec; memNs > stgo.Mtim.Sec*1e9+stgo.Mtim.Nsec {
			stgo.Mtim = f.stat.Mtim
		}
	}
	if ns := stgo.Mtim.Sec*1e9 + stgo.Mtim.Nsec; ns <= versionFloorLocked(f) {
		stgo.Mtim = winfuse.NewTimespec(time.Unix(0, stampAbove(ns, versionFloorLocked(f))))
		if f.stat != nil {
			f.stat.Mtim = stgo.Mtim
		}
	}
	ahead, isAhead := keepAheadStamp(stgo.Mtim.Sec*1e9 + stgo.Mtim.Nsec)
	if isAhead {
		stgo.Mtim = winfuse.NewTimespec(time.Unix(0, ahead))
		if f.stat != nil {
			f.stat.Mtim = stgo.Mtim
		}
	}
	f.LastAnnouncedMtimeNs = stgo.Mtim.Sec*1e9 + stgo.Mtim.Nsec
	if f.LastAnnouncedMtimeNs > f.HeldMtimeNs {
		f.HeldMtimeNs = f.LastAnnouncedMtimeNs
	}
	stamp := f.LastAnnouncedMtimeNs
	f.metaMu.Unlock()
	d.settleLocalStamp(path, diskNs, stamp)
	d.OnLocalChange(types.FileEvent{
		Path:        path,
		Action:      types.AddFile,
		Attr:        types.StatToAttr(&stgo),
		BaseMtimeNs: base,
		Fresh:       fresh,
	})
}

// unsentToFriendLocked reports, under f.metaMu, that the friend cannot have
// heard of the file: this side created it from nothing, it holds no friend
// version, and no announce of it has been queued.
func (f *File) unsentToFriendLocked() bool {
	return f.CreatedHere && f.RemoteMtimeNs == 0 && f.LastAnnouncedMtimeNs == 0
}

// writeNeedsFill reports whether f is a cache copy with chunks still missing
// that a write must not leave behind: a remote file not fully fetched. One that
// was truncated to zero has no bitmap: every byte on disk is the app's.
func writeNeedsFill(f *File) bool {
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	return writeNeedsFillLocked(f)
}

func writeNeedsFillLocked(f *File) bool {
	return f.NotLocalSynced && f.Bitmap != nil && !f.Bitmap.IsComplete()
}

// claimEditLocked makes this side the author of f, metaMu held, in the edit
// session that the next Release announces. A copy with chunks still missing stays
// a cache copy (partial): reads keep fetching the rest on demand and Release
// starts the fill. A complete copy is local from here on.
func (f *File) claimEditLocked() (partial bool) {
	f.HadEdits = true
	if !f.NotRemoteSynced {
		// First dirtying op of this edit session: record which version the
		// edit starts from, the newest whose bytes this peer held. The
		// announce carries it (conflict proof). A metadata-only accept must
		// not raise it (model v3, blind-overwrite preservation).
		f.EditBaseMtimeNs = max(f.HeldMtimeNs, f.LastAnnouncedMtimeNs)
		if f.EditBaseMtimeNs == 0 && f.RemoteMtimeNs > 0 {
			// Never held any bytes of an existing peer version: no prior
			// content, the fresh-create class.
			f.EditBaseMtimeNs = -1
		}
	}
	partial = writeNeedsFillLocked(f)
	if !partial {
		f.NotLocalSynced = false // Local write makes us authoritative - don't read from remote
	}
	f.NotRemoteSynced = true // File content changed - notify peer on Release with new size
	f.LocalNewer = true
	return partial
}

// endEditLocked makes the friend the author of f, metaMu held: a newer version of
// theirs took the name, and an edit here that they never saw is a conflict copy by
// now. Nothing of the edit is left to announce: the next close told the friend of
// their own version as if it were an edit of this side. A program that still has the
// file open does not know the new version: what it writes next is of the same
// session, with the old base, so the friend keeps both. The last close ends that.
func (f *File) endEditLocked() {
	f.LocalNewer = false
	f.HadEdits = false
	f.AnnounceAfterFill = false
	if f.openFileCounter.CountOpenDescriptors() == 0 {
		f.NotRemoteSynced = false
	}
}

// fillForWrite lands the peer's bytes for every chunk of [offset, offset+n)
// still missing, through the path a read miss uses, then waits for the cache
// writes so the pwrite that follows is not overwritten by one of them. Bytes
// past the remote size are new and need nothing. Cost: one unit fetch per
// missing unit, the same stall a read of those bytes would take.
func (d *Dir) fillForWrite(logger *slog.Logger, f *File, path string, fh uint64, offset int64, n int) int {
	f.metaMu.RLock()
	bm := f.Bitmap
	f.metaMu.RUnlock()
	if bm == nil {
		return 0
	}
	size := bm.FileSize()
	cs := int64(bm.ChunkSizeBytes())
	end := min(offset+int64(n), size)
	for pos := (offset / cs) * cs; pos < end; pos += cs {
		c := int(pos / cs)
		if bm.Has(c) {
			continue
		}
		buf := make([]byte, min(cs, size-pos))
		if rc := d.Read(path, buf, pos, fh); rc < 0 {
			return rc
		}
		// The read lands its range through an async cache writer: wait for
		// it before trusting the bitmap, and before the pwrite that follows.
		f.CacheWg.Wait()
		if !bm.Has(c) {
			f.metaMu.RLock()
			changed := f.Bitmap != bm
			f.metaMu.RUnlock()
			if changed { // cut, emptied or a newer version: other chunks count now
				return d.fillForWrite(logger, f, path, fh, offset, n)
			}
			logger.Warn("Write into an unfetched chunk: the fill did not land it", "chunk", c)
			return -winfuse.EIO
		}
	}
	return 0
}

// rehashWritten refreshes the stored fingerprints of the chunks a local write
// covered, from the bytes on disk. A chunk that cannot be read back keeps its
// bit with a zero fingerprint: it is never cleared, or the fill would land
// the peer's bytes over the app's.
func rehashWritten(fd int, bm *ChunkBitmap, offset int64, n int) {
	cs := int64(bm.ChunkSizeBytes())
	size := bm.FileSize()
	buf := make([]byte, cs)
	for pos := (offset / cs) * cs; pos < offset+int64(n) && pos < size; pos += cs {
		c := int(pos / cs)
		if !bm.Has(c) {
			continue
		}
		l := min(cs, size-pos)
		got, err := platPread(fd, buf[:l], pos)
		if err != nil || int64(got) != l {
			bm.SetHash(c, 0)
			continue
		}
		bm.SetHash(c, xxh3.Hash(buf[:l]))
	}
}

// truncateChangesNothing reports that a truncate to size leaves every byte as
// it is: the size this file system records and the copy on disk both have that
// size already. Some programs truncate a file to its own size at every open,
// even to read it (pijul's store does). Both sizes count: a write that reached
// the disk without a handle leaves the recorded size behind.
func truncateChangesNothing(recorded, onDisk, size int64) bool {
	return recorded == size && onDisk == size
}

// truncateIsNoop reads under the file's lock whether a truncate to size
// changes nothing (truncateChangesNothing). Doing nothing needs no lock after
// the check: a write that changes the size next comes after the truncate.
func truncateIsNoop(f *File, cleanPath string, size int64) bool {
	f.metaMu.Lock()
	defer f.metaMu.Unlock()
	if f.stat == nil {
		return false
	}
	disk, err := platLstat(cleanPath)
	return err == nil && truncateChangesNothing(f.stat.Size, disk.Size, size)
}

// lastKept is the offset of the last byte that is in f before and after a
// truncate to size.
func (f *File) lastKept(size int64) int64 {
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	return f.lastKeptLocked(size)
}

func (f *File) lastKeptLocked(size int64) int64 {
	if f.Bitmap == nil {
		return max(size-1, 0)
	}
	return max(min(size, f.Bitmap.FileSize())-1, 0)
}

// resizeLocked gives a copy with chunks never fetched its new length, metaMu
// held: the bitmap and the ledger with it, and the changed end as a write of this
// side. Its last chunk that stays is there (Truncate).
func (f *File) resizeLocked(size int64) {
	from := f.lastKeptLocked(size)
	if f.Ledger == nil {
		f.Ledger = NewChunkLedger(f.Bitmap.FileSize())
	}
	bases := f.Ledger.basesFor(f.Bitmap, from, 1)
	f.Ledger = f.Ledger.resized(size)
	f.Ledger.markRange(from, int(size-from), bases, f.HeldMtimeNs)
	f.Bitmap = f.Bitmap.resized(size)
	f.claimEditLocked()
}

// handleIsOpen reports that fh is a handle a program has on f.
func (d *Dir) handleIsOpen(fh uint64, f *File) bool {
	d.OpenMapLock.RLock()
	defer d.OpenMapLock.RUnlock()
	entry, ok := d.OpenFileHandlers[fh]
	return ok && entry.File == f
}

// truncateByName opens the file for a truncate that comes without a handle, as
// truncate(1) does: the open makes the copy and its streams, the close announces.
func (d *Dir) truncateByName(path string, size int64) int {
	fi := &winfuse.FileInfo_t{Flags: winfuse.O_RDWR}
	if rc := d.OpenEx(path, fi); rc != 0 {
		return rc
	}
	defer d.Release(path, fi.Fh)
	return d.Truncate(path, size, fi.Fh)
}

func (d *Dir) Truncate(path string, size int64, fh uint64) (errCode int) {
	if fuseOpLog {
		d.logger.Debug("oplog Truncate", "path", path, "size", size, "fh", fh)
	}
	defer d.recoverPanic("Truncate", &errCode)
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	if e := checkPath(path); e != 0 {
		return e
	}
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	logger := d.logger.With("method", "truncate", "path", path, "size", size, "fh", fh)

	if info, statErr := os.Stat(cleanPath); statErr == nil && info.IsDir() {
		return -winfuse.EISDIR
	}

	// The disk cut and the flags that claim it share one metaMu hold: a warm
	// landing checks those flags and writes under the same lock, so it never
	// lands the peer's old bytes between the two (landWarmFile).
	d.AfmLock.RLock()
	f := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	if f == nil {
		// Unknown to the mount: no flags to claim and nothing to announce.
		if err := platTruncate(cleanPath, size); err != nil {
			logger.Error("Failed to truncate", "error", err)
			return int(convertOsErrToSyscallErrno("truncate", err))
		}
		return 0
	}
	// No byte changes: the copy, its stamps and its flags stay as they are.
	// Before, the call below moved the identity to the present, so a reader
	// that polled made its copy newer than every edit the friend sent, and
	// those edits never arrived.
	if truncateIsNoop(f, cleanPath, size) {
		return 0
	}
	// A new length for a copy with chunks never fetched is an edit of the last
	// chunk that was there before and still is, and goes the way of a write there
	// (A6): that chunk is fetched first, and the close announces when no chunk is
	// missing. Announced at once, the holes were content: the friend got zeros in
	// its own file. A cut under a fill came back at the old length.
	resize := size > 0 && writeNeedsFill(f)
	if resize {
		if !d.handleIsOpen(fh, f) {
			return d.truncateByName(path, size)
		}
		if rc := d.fillForWrite(logger, f, path, fh, f.lastKept(size), 1); rc != 0 {
			return rc
		}
	}
	f.metaMu.Lock()
	if size > 0 && writeNeedsFillLocked(f) && (!resize || !f.Bitmap.HasRange(f.lastKeptLocked(size), 1)) {
		f.metaMu.Unlock() // a newer version of the friend's came in between
		return d.Truncate(path, size, fh)
	}
	err := platTruncate(cleanPath, size)

	// Re-stat and propagate the new SIZE to the peer. A truncate has no Write/Release to ride,
	// so without this a shrink never reaches the peer: it keeps the old (larger) size and serves
	// stale bytes past the new EOF (integrity violation). refreshFileStat only refreshes
	// timestamps, so update Size here too, snapshot under metaMu, then notify EDIT_FILE outside
	// the locks (same discipline as Chmod).
	var st winfuse.Stat_t
	statErr := err
	if err == nil {
		st, statErr = platLstat(cleanPath)
	}
	var statSnap winfuse.Stat_t
	var baseSnap int64
	haveSnap, sizeChanged, freshSnap, resized, emptied := false, false, false, false, false
	if f.stat != nil && statErr == nil {
		sizeChanged = st.Size != f.stat.Size
		mtime := st.Mtim
		identity := f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec
		if sizeChanged {
			// A size change is a new version: stamp it above every version
			// known here, as Write does.
			floor := max(versionFloorLocked(f), identity)
			// The stamp goes to the disk copy: a stamp ahead of the clock is
			// rounded up to the disk grain, as a save does.
			ns, _ := keepAheadStamp(stampAbove(st.Mtim.Sec*1e9+st.Mtim.Nsec, floor))
			mtime = winfuse.NewTimespec(time.Unix(0, ns))
		} else if st.Mtim.Sec*1e9+st.Mtim.Nsec < identity {
			// The same size changes no bytes. Keep the identity that a write
			// gave the file: the disk time can be below it.
			mtime = f.stat.Mtim
		}
		f.stat.Size = st.Size
		f.stat.Ctim = st.Ctim
		f.stat.Mtim = mtime
		statSnap = *f.stat
		haveSnap = true
		freshSnap = f.unsentToFriendLocked()
		if sizeChanged {
			// A bare truncate is a content edit: claim authority so a
			// crossing peer edit is judged against it and can be preserved.
			f.LocalNewer = true
		}
		if size == 0 {
			// Nothing unfetched survives a truncate to zero: later writes
			// need no fill and the file is local from here on. Without the
			// bitmap no late byte of the friend's lands (landChunk).
			emptied = f.Bitmap != nil
			f.Bitmap = nil
			f.NotLocalSynced = false
			f.Ledger = nil
		} else if sizeChanged && f.Bitmap != nil {
			if resized = resize; resized {
				f.resizeLocked(size)
			} else {
				// A complete copy is local from here on, as after a write. From
				// the last chunk that stays on, its fingerprints tell of bytes
				// that are gone.
				f.NotLocalSynced = false
				from := f.lastKeptLocked(size)
				f.Bitmap.MarkStale(from, int(f.Bitmap.FileSize()-from))
			}
		}
		// HeldMtimeNs is NOT stamped here: it carries announce-clock values
		// only (fetch watermark, own announces). The disk mtime after a
		// truncate is local wall time and would overstate the next
		// session's base.
		if f.NotRemoteSynced {
			baseSnap = f.EditBaseMtimeNs
		} else {
			baseSnap = max(f.HeldMtimeNs, f.LastAnnouncedMtimeNs)
			if baseSnap == 0 && f.RemoteMtimeNs > 0 {
				// Never held any bytes of an existing peer version: the
				// fresh-create class.
				baseSnap = -1
			}
		}
		// Do NOT stamp LastAnnouncedMtimeNs here: a truncate is usually the
		// first act of an O_TRUNC save whose open skipped the session flip
		// (remote-open path). Stamping made the follow-up Write adopt the
		// truncate's own time as its base, hiding real conflicts.
	}
	f.metaMu.Unlock()
	if err != nil {
		logger.Error("Failed to truncate", "error", err)
		return int(convertOsErrToSyscallErrno("truncate", err))
	}
	if emptied {
		f.sidecarSave.Lock()
		dropSidecar(cleanPath)
		f.sidecarSave.Unlock()
	}
	if resized {
		f.flushSidecar() // the one on the disk is for the old length
		return 0         // the close announces it
	}
	// Only emit on an actual size change. Windows re-opens an O_TRUNC file by calling Truncate
	// even when the size is unchanged; a no-op truncate must not churn the peer with a redundant
	// EDIT_FILE. A genuine grow/shrink/overwrite always changes the size.
	if haveSnap && sizeChanged && d.hasOnLocalChange() {
		d.settleLocalStamp(path, st.Mtim.Sec*1e9+st.Mtim.Nsec, statSnap.Mtim.Sec*1e9+statSnap.Mtim.Nsec)
		d.OnLocalChange(types.FileEvent{Path: path, Action: types.EditFile, Attr: types.StatToAttr(&statSnap), BaseMtimeNs: baseSnap, Fresh: freshSnap})
	}
	return 0
}

// Unlink removes a file.
func (d *Dir) Unlink(path string) (errCode int) {
	defer d.recoverPanic("Unlink", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	// A name that folds onto another entry: deleting its disk copy would
	// delete that entry's file.
	if d.caseAlias(path) {
		return -winfuse.ENOENT
	}
	return d.unlinkInternal(path, true)
}

// UnlinkFromPeer removes a file without notifying the peer (to avoid loops).
func (d *Dir) UnlinkFromPeer(path string) (errCode int) {
	if d.caseAlias(path) {
		return -winfuse.ENOENT
	}
	return d.unlinkInternal(path, false)
}

func (d *Dir) unlinkInternal(path string, notifyPeer bool) (errCode int) {
	// d.logger.Info("FUSE unlink", "path", path, "notifyPeer", notifyPeer)
	logger := d.logger.With("method", "unlink", "path", path)

	// Capture the delete's base before the maps are cleaned: a dirty
	// receiver above it proves the delete raced an edit and preserves.
	var removeBase int64
	if notifyPeer {
		removeBase = d.targetIdentity(path)
		// Before the entry leaves the maps: a friend's announce of this
		// version that is on its way must find the record, not an empty name.
		versions, size := d.versionsOf(path)
		base, _ := d.swapStamps(path)
		d.noteRemovedHere(path, versions, size, base)
	}

	// Before the maps and the disk: a warm landing or a fill in flight must not
	// write the deleted file back (landWarmFile, openCopy).
	d.markLocalGone(path, true)

	// Check if this is a remote-only file (not downloaded locally).
	d.RemoteFilesLock.Lock()
	_, isRemote := d.RemoteFiles[path]
	if isRemote {
		delete(d.RemoteFiles, path)
		// logger.Info("Removed remote file from map", "path", path)
	}
	d.RemoteFilesLock.Unlock()

	// Also clean up AllFileMap.
	d.AfmLock.Lock()
	goneFile := d.AllFileMap[path]
	delete(d.AllFileMap, path)
	d.AfmLock.Unlock()

	// The friend knows a file created here from nothing that is not a
	// friend's file only from our announces (fresh), and not at all when none
	// was queued (unannounced): the notify worker then sends no delete.
	var fresh, unannounced bool
	if notifyPeer && goneFile != nil && !isRemote {
		goneFile.metaMu.Lock()
		fresh = goneFile.CreatedHere && goneFile.RemoteMtimeNs == 0
		unannounced = fresh && goneFile.LastAnnouncedMtimeNs == 0
		goneFile.metaMu.Unlock()
	}

	// On Windows, close any open handle we hold on this file before removing.
	// Windows does not allow deleting files with open handles.
	if runtime.GOOS == "windows" {
		cleanTarget := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
		d.OpenMapLock.Lock()
		for fh, entry := range d.OpenFileHandlers {
			entryPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, entry.File.RelativePath))
			if entryPath == cleanTarget {
				_ = platClose(entry.FD)
				delete(d.OpenFileHandlers, fh)
				break
			}
		}
		d.OpenMapLock.Unlock()
	}

	// Try to unlink local file (may not exist if remote-only).
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	err := platUnlink(cleanPath)
	// After the file: a sidecar write racing the unlink finds no copy.
	dropSidecar(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			// File doesn't exist locally.
			if isRemote {
				// Remote-only file - we already cleaned up the maps, success.
				// logger.Info("Remote-only file removed (no local copy)", "path", path)
			} else {
				// No remote entry and no local file - file doesn't exist.
				logger.Error("Failed to unlink - file not found", "error", err)
				d.forgetRemovedHere(path)
				return int(convertOsErrToSyscallErrno("unlink", err))
			}
		} else {
			// Real error (permission denied, etc.) - fail regardless.
			logger.Error("Failed to unlink", "error", err)
			d.forgetRemovedHere(path)
			return int(convertOsErrToSyscallErrno("unlink", err))
		}
	}

	// Refresh parent directory stat (ctime/mtime change on unlink)
	d.refreshDirStat(filepath.Dir(path))

	// Notify peer about the removed file.
	if notifyPeer && d.hasOnLocalChange() && (!isRemote || err == nil) {
		d.OnLocalChange(types.FileEvent{
			Path:        path,
			Action:      types.RemoveFile,
			Attr:        nil,
			BaseMtimeNs: removeBase,
			Fresh:       fresh,
			Unannounced: unannounced,
		})
	}

	return 0
}

// Utimens sets file access and modification times.
// We return success but don't persist the changes (timestamps come from underlying storage).
func (d *Dir) Utimens(path string, tmsp []winfuse.Timespec) (errCode int) {
	if fuseOpLog {
		d.logger.Debug("oplog Utimens", "path", path)
	}
	defer d.recoverPanic("Utimens", &errCode)
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	if e := checkPath(path); e != 0 {
		return e
	}
	// d.logger.Debug("FUSE Utimens (stub)", "path", path, "inode", d.Inode)
	return 0 // Return success - git and other tools call this frequently.
}

// WriteStats tracks timing for Write operations (for profiling)
type WriteStats struct {
	mu              sync.Mutex
	totalCalls      int64
	totalBytes      int64
	totalLockTime   time.Duration
	totalPwriteTime time.Duration
	totalRemoteTime time.Duration
	lastReport      time.Time
}

var writeStats = &WriteStats{lastReport: time.Now()}

func (ws *WriteStats) record(lockTime, pwriteTime, remoteTime time.Duration, bytes int) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.totalCalls++
	ws.totalBytes += int64(bytes)
	ws.totalLockTime += lockTime
	ws.totalPwriteTime += pwriteTime
	ws.totalRemoteTime += remoteTime

	// Report every 100 calls or every 5 seconds
	if ws.totalCalls%100 == 0 || time.Since(ws.lastReport) > 5*time.Second {
		ws.lastReport = time.Now()
		// totalTime := ws.totalLockTime + ws.totalPwriteTime + ws.totalRemoteTime
		// mbWritten := float64(ws.totalBytes) / 1024 / 1024
		// slog.Warn("WRITE STATS",
		// 	"calls", ws.totalCalls,
		// 	"MB", fmt.Sprintf("%.2f", mbWritten),
		// 	"lock_ms", ws.totalLockTime.Milliseconds(),
		// 	"pwrite_ms", ws.totalPwriteTime.Milliseconds(),
		// 	"remote_ms", ws.totalRemoteTime.Milliseconds(),
		// 	"total_ms", totalTime.Milliseconds(),
		// 	"MB/s", fmt.Sprintf("%.2f", mbWritten/(totalTime.Seconds()+0.001)),
		// )
	}
}

// The method returns the number of bytes written.
func (d *Dir) Write(path string, buff []byte, offset int64, fh uint64) (errCode int) {
	defer d.recoverPanic("Write", &errCode)
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	// d.logger.Info("FUSE write", "path", path, "offset", offset, "len", len(buff))
	logger := d.logger.With("method", "write", "path", path, "fh", fh, "offset", offset)

	// startTotal := time.Now()

	// Hold lock during write to prevent Release from closing fd mid-write
	startLock := time.Now()
	d.OpenMapLock.RLock()
	lockTime := time.Since(startLock)

	entry, ok := d.OpenFileHandlers[fh]
	if !ok && runtime.GOOS == "windows" {
		// A missed write must still set the dirty flags and raise stat, or
		// the edit session never opens and the save never announces.
		_, entry, ok = d.resolveHandleByPath(path)
	}
	if !ok {
		d.OpenMapLock.RUnlock()
		if fuseOpLog {
			d.logger.Debug("oplog Write MISS", "path", path, "fh", fh, "offset", offset, "len", len(buff))
		}
		// macOS fcopyfile() can call Write after Release - try to reopen and write
		// slog.Warn("FCOPYFILE WORKAROUND", "path", path, "fh", fh, "offset", offset, "len", len(buff))
		cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
		startOpen := time.Now()
		fd, err := platOpen(cleanPath, syscall.O_RDWR, 0)
		openTime := time.Since(startOpen)
		if err != nil {
			logger.Warn("fcopyfile fallback open failed", "error", err)
			return int(convertOsErrToSyscallErrno("open", err))
		}
		defer func() { _ = platClose(fd) }()
		startPw := time.Now()
		n, err := platPwrite(fd, buff, offset)
		pwTime := time.Since(startPw)
		if err != nil {
			logger.Warn("fcopyfile fallback pwrite failed", "error", err)
			return int(convertOsErrToSyscallErrno("pwrite", err))
		}
		writeStats.record(openTime, pwTime, 0, n)
		// slog.Info("FCOPYFILE OK", "bytes", n, "open_ms", openTime.Milliseconds(), "pwrite_ms", pwTime.Milliseconds())
		return n
	}
	f := entry.File
	if fuseOpLog {
		d.logger.Debug("oplog Write hit", "path", path, "fh", fh, "offset", offset, "len", len(buff))
	}
	// A write into a cache copy with chunks never fetched: the chunks it
	// touches take the peer's bytes first, through the path a read miss uses
	// (A6, swap-save-stamps 2026-10-01). Without that the write landed beside
	// holes, the file became local as a whole, and the announce presented the
	// holes as content: the owner adopted zeros for 8 MiB a reader never
	// read. Read takes OpenMapLock, so the fill runs outside it and the
	// handle is looked up again.
	if writeNeedsFill(f) {
		d.OpenMapLock.RUnlock()
		if rc := d.fillForWrite(logger, f, path, fh, offset, len(buff)); rc != 0 {
			return rc
		}
		d.OpenMapLock.RLock()
		if cur, still := d.OpenFileHandlers[fh]; !still || cur.File != f {
			d.OpenMapLock.RUnlock()
			return -winfuse.EIO
		}
	}
	f.metaMu.Lock()
	partial := f.claimEditLocked()
	bm := f.Bitmap
	// A write into a cache copy is a chunk-level change the peer has not
	// judged: the ledger records it with the base it starts from, and the
	// sidecar carries it across a restart (chunk_ledger.go).
	var led *ChunkLedger
	var ledBase int64
	if partial && bm != nil {
		if f.Ledger == nil {
			f.Ledger = NewChunkLedger(bm.FileSize())
		}
		led = f.Ledger
		ledBase = f.HeldMtimeNs
	}
	f.metaMu.Unlock()
	var ledBases map[int]uint64
	if led != nil {
		ledBases = led.basesFor(bm, offset, len(buff))
	}

	startPwrite := time.Now()
	n, err := platPwrite(entry.FD, buff, offset)
	pwriteTime := time.Since(startPwrite)

	// The write is the newest truth for size and time. Coarse disk-mtime ticks
	// make a same-tick truncate+write look not-newer to Getattr, which then
	// serves the stale size (vim in-place save: reads see an empty file).
	if err == nil && n > 0 {
		f.metaMu.Lock()
		if f.stat != nil {
			if end := offset + int64(n); end > f.stat.Size {
				f.stat.Size = end
			}
			floor := max(versionFloorLocked(f), f.stat.Mtim.Sec*1e9+f.stat.Mtim.Nsec)
			f.stat.Mtim = winfuse.NewTimespec(time.Unix(0, stampAbove(wallclock.Now().UnixNano(), floor)))
		}
		f.metaMu.Unlock()
		if partial && bm != nil {
			// The stored fingerprints must describe the disk, or the next
			// reconcile keeps a chunk the app rewrote as the peer's bytes.
			rehashWritten(entry.FD, bm, offset, n)
			if led != nil {
				led.markRange(offset, n, ledBases, ledBase)
			}
		} else if bm != nil {
			// The same rule for a complete copy: the touched chunks lose their
			// fingerprint, and the next reconcile hashes them from disk.
			bm.MarkStale(offset, n)
		}
	}

	d.OpenMapLock.RUnlock() // Release AFTER Pwrite to prevent race with Release

	if err != nil {
		// fd reuse race: kernel reused fd number, old FUSE handle matched new map entry
		// but the actual fd was closed. Fallback to fcopyfile workaround.
		// Use errors.Is for robust comparison (handles wrapped errors)
		if errors.Is(err, syscall.EBADF) {
			// slog.Warn("EBADF on mapped fd, falling back to fcopyfile workaround", "path", path, "fh", fh)
			cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
			fd, err2 := platOpen(cleanPath, syscall.O_RDWR, 0)
			if err2 != nil {
				logger.Warn("EBADF fallback open failed", "error", err2)
				return int(convertOsErrToSyscallErrno("open", err2))
			}
			defer func() { _ = platClose(fd) }()
			n2, err2 := platPwrite(fd, buff, offset)
			if err2 != nil {
				logger.Warn("EBADF fallback pwrite failed", "error", err2)
				return int(convertOsErrToSyscallErrno("pwrite", err2))
			}
			// slog.Info("Fallback write OK", "bytes", n2)
			return n2
		}
		logger.Error("Failed to write", "error", err, "fh", fh)
		return int(convertOsErrToSyscallErrno("pwrite", err))
	}

	// Also update RemoteFiles to prevent new handles from reading stale remote data
	startRemote := time.Now()
	d.RemoteFilesLock.Lock()
	if rf, exists := d.RemoteFiles[path]; exists {
		// Guard under metaMu: Read/OpenEx read these on the same *File via a
		// different lock (metaMu). metaMu is innermost; RemoteFilesLock stays held.
		rf.metaMu.Lock()
		if !partial {
			rf.NotLocalSynced = false
		}
		rf.LocalNewer = true
		rf.metaMu.Unlock()
	}
	d.RemoteFilesLock.Unlock()
	remoteTime := time.Since(startRemote)

	// Record stats
	writeStats.record(lockTime, pwriteTime, remoteTime, n)

	// Log slow writes (>10ms)
	// totalTime := time.Since(startTotal)
	// if totalTime > 10*time.Millisecond {
	// 	logger.Warn("SLOW WRITE",
	// 		"total_ms", totalTime.Milliseconds(),
	// 		"lock_ms", lockTime.Milliseconds(),
	// 		"pwrite_ms", pwriteTime.Milliseconds(),
	// 		"remote_ms", remoteTime.Milliseconds(),
	// 		"bytes", n,
	// 	)
	// }

	return n
}

// errBlockFetchIncomplete settles a read-ahead block whose leader exited without
// caching it (panic, early return, or write failure), so waiters re-fetch.
var errBlockFetchIncomplete = errors.New("read-ahead block fetch did not complete")

// blockFetch coalesces concurrent on-demand fetches of the same read-ahead
// block. The leader fetches the block and writes it to cache, then settles;
// waiters read the cached block instead of fetching it over the network again.
type blockFetch struct {
	done chan struct{}
	err  error // Published by settle(); read only via wait(), after done.
	once sync.Once
	keys []int64 // Unit starts this fetch registered; finishFetch drops them.
}

// settle records the result and wakes waiters, exactly once. Idempotent, so the
// normal finish and a panic backstop can both call it without double-closing done.
func (bf *blockFetch) settle(err error) {
	bf.once.Do(func() {
		bf.err = err
		close(bf.done)
	})
}

// wait blocks until the block is settled or ctx is cancelled. err is read only
// after done is observed (closed by settle), so it needs no lock; settled is
// false when ctx cancelled first.
func (bf *blockFetch) wait(ctx context.Context) (settled bool, err error) {
	select {
	case <-bf.done:
		return true, bf.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// noteHeld records that bytes of the announced version are in this process:
// the session base reads HeldMtimeNs, so an announce can never claim a
// version this peer never held.
func (f *File) noteHeld() {
	f.metaMu.Lock()
	if f.RemoteMtimeNs > f.HeldMtimeNs {
		f.HeldMtimeNs = f.RemoteMtimeNs
	}
	f.metaMu.Unlock()
}

// gaveBytes reports that the friend's bytes for f arrived here before, in this
// session or, by the sidecar, in an earlier one.
func (f *File) gaveBytes(bitmap *ChunkBitmap) bool {
	if bitmap != nil && bitmap.Have() > 0 {
		return true
	}
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	return f.HeldMtimeNs > 0
}

// finishFetch settles the fetch and drops its unit registrations. The deletes
// are conditional so a late or backstop call cannot evict a newer leader's
// entry, and settle is idempotent, so calling this more than once is safe.
func (f *File) finishFetch(bf *blockFetch, err error) {
	if err == nil {
		// Landed remote bytes: this peer now holds (part of) the announced
		// version. Off the cache-hit path: this runs only after a fetch.
		f.noteHeld()
	}
	f.fetchMu.Lock()
	for _, k := range bf.keys {
		if f.inflight[k] == bf {
			delete(f.inflight, k)
		}
	}
	f.fetchMu.Unlock()
	bf.settle(err)
}

// prefetchRange fetches blocks [fromBlock, toBlock) ahead of the read head and
// caches them nearest first in one goroutine, windowDepth spans in flight. Only
// fully written chunks are marked present, or a later read serves hole zeros.
func (d *Dir) prefetchRange(f *File, pool *StreamPool, cacheFD *os.File, bitmap *ChunkBitmap, fromBlock, toBlock, remoteFileSize int64, ctx context.Context) {
	failedFrom := int64(-1) // first span that failed to land
	movedFrom := int64(-1)  // first block not issued because the lanes changed
	defer func() {
		f.raMu.Lock()
		f.raPrefetching = false
		if failedFrom < 0 && movedFrom >= 0 {
			// The next refill runs on the new lanes, at once.
			if b := movedFrom / int64(ReadAheadBlock); f.raPrefetchedTo > b {
				f.raPrefetchedTo = b
			}
			f.raPrimed = false
		}
		if failedFrom >= 0 {
			// The frontier moved past blocks that never landed. Pull it back, so
			// the next read refills from there instead of crawling on demand.
			if b := failedFrom / int64(ReadAheadBlock); f.raPrefetchedTo > b {
				f.raPrefetchedTo = b
			}
			// The refill also takes the rest of the head's block, as a first
			// window does: the reader is in it now.
			f.raPrimed = false
			f.raHoldUntil = time.Now().Add(windowRetryHold).UnixNano()
		}
		f.raMu.Unlock()
		f.CacheWg.Done() // Release waits on this before closing cacheFD/pool.
	}()
	if pool == nil || cacheFD == nil || bitmap == nil {
		return
	}
	sem := d.Root.PrefetchSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return
		}
	}
	ra := int64(ReadAheadBlock)
	f.raMu.Lock()
	head := f.raHeadOffset
	f.raMu.Unlock()
	rangeCtx, stopRange := context.WithCancel(ctx)
	defer stopRange()
	var queue []*windowFetch // issued and not landed, oldest first
	spans := 0               // spans issued: consecutive ones take alternate bulk lanes
	failed := false
	// land waits for the oldest span and lands it. After a failure it only
	// releases the span's waiters, who fetch on demand, and cancels the rest.
	land := func() {
		w := queue[0]
		queue = queue[1:]
		r := d.awaitSpan(w, pool)
		if failed || r.err != nil || len(r.data) == 0 {
			switch {
			case failed || ctx.Err() != nil: // a seek's cancel is not a failure
			case pool.gen.Load() != d.lanes():
				if movedFrom < 0 || w.from < movedFrom {
					movedFrom = w.from // left for the new lanes: no hold
				}
			default:
				failedFrom = w.from
			}
			failed = true
			stopRange()
			f.finishFetch(w.bf, errBlockFetchIncomplete)
			return
		}
		f.WireBytes.Add(uint64(len(r.data)))
		// Every window fetch, at debug, like the demand fetches in Read: a byte
		// census of a run needs the ranges of every lane.
		d.logger.Debug("read-ahead fetch", "path", f.RelativePath, "start", w.from, "len", len(r.data))
		if _, werr := f.markCached(cacheFD, bitmap, r.data, w.from, remoteFileSize); werr != nil {
			failed = true
			stopRange()
			f.finishFetch(w.bf, werr)
			return
		}
		f.noteLanded()
		f.finishFetch(w.bf, nil) // release waiters after the bytes are in cache
	}
blocks:
	for b := fromBlock; b < toBlock && !failed; b++ {
		if ctx.Err() != nil {
			break // shutdown or a seek cancelled this now-stale range
		}
		blockStart := b * ra
		if f.fillWillBring(blockStart) {
			break // a whole-file fill reaches this block first: it brings the rest
		}
		if blockStart < 0 || (remoteFileSize > 0 && blockStart >= remoteFileSize) {
			break // past EOF
		}
		end := blockStart + ra
		if remoteFileSize > 0 && end > remoteFileSize {
			end = remoteFileSize
		}
		if end-blockStart <= 0 {
			break
		}
		if bitmap.HasRange(blockStart, int(end-blockStart)) {
			continue // already cached
		}
		// The block goes out in spans the link can land in spanLandTarget: a
		// whole block on a fast link, down to one unit on a slow one, so a read
		// that meets a span in flight never waits long for it.
		span := d.windowSpan()
		for spanStart := blockStart; spanStart < end && !failed; spanStart += span {
			if ctx.Err() != nil {
				break blocks
			}
			spanEnd := min(spanStart+span, end)
			if bitmap.HasRange(spanStart, int(spanEnd-spanStart)) {
				continue // already cached
			}
			if !d.fetchAllowed() {
				break blocks // The disk is under the floor; a read that needs the block meets the guard itself.
			}
			if pool.gen.Load() != d.lanes() {
				// The lanes changed (a reconnect): the window leaves the lanes this
				// pool has, which may be the fallback, for the session's current ones.
				movedFrom = spanStart
				break blocks
			}
			// Own the units of the span nobody holds yet, past the leading ones
			// that landed or that a reader is fetching; a later unit owned or
			// landed ends the range (the rest is theirs).
			bf, leader, from, owned := f.beginWindowSpan(spanStart, spanEnd, d.fetchUnit(), bitmap)
			if !leader {
				continue // every missing unit of this span is already being fetched
			}
			d.raPrefetchCalls.Add(1) // observability: spans actually fetched by read-ahead
			queue = append(queue, startWindowFetch(rangeCtx, pool, spans, bf, from, owned, d.noteDelivery))
			spans++
			if len(queue) >= windowDepth || from < head+ra {
				land()
			}
		}
	}
	for len(queue) > 0 {
		land() // every span issued is received, so no fetch outlives the range
	}
}

// windowRetryHold spaces window refills after a failed one, so a link with
// every lane down sees one attempt per hold, not one per read.
const windowRetryHold = 500 * time.Millisecond

// laneCheckEvery is how often a wait on a window span checks the session's
// lanes (awaitSpan).
const laneCheckEvery = 200 * time.Millisecond

// awaitSpan waits for a window span. A pool whose window lanes failed opened
// its lanes since on the lane that survived, QUIC when TCP died: when the
// session's lanes change, it ends them, and the span is left for the new ones.
func (d *Dir) awaitSpan(w *windowFetch, pool *StreamPool) windowResult {
	tick := time.NewTicker(laneCheckEvery)
	defer tick.Stop()
	for {
		select {
		case r := <-w.done:
			return r
		case <-tick.C:
			if pool.bulkFailed.Load() && pool.gen.Load() != d.lanes() {
				pool.leaveBulk()
				return <-w.done // The fetch fails at once now.
			}
		}
	}
}

// windowDepth is how many read-ahead spans prefetchRange keeps in flight. Two
// hide a round trip plus the server's preparation, which is shorter than one 16
// MiB block's transfer; a third adds memory, not speed.
const windowDepth = bulkLanes

// windowFetch is one read-ahead span in flight: its singleflight owner, where
// it starts, and its result.
type windowFetch struct {
	bf   *blockFetch
	from int64
	done chan windowResult
}

type windowResult struct {
	data []byte
	err  error
}

// startWindowFetch fetches [from, owned) on bulk lane lane in the background and
// reports what landed to delivered. The result channel is buffered, so the fetch
// never blocks on its reader. No timer: the fetch ends when it lands, when ctx
// ends (a seek, the range stopping; readAtLane then ends its lane at once), or
// when the session's connection goes and takes the stream with it.
func startWindowFetch(ctx context.Context, pool *StreamPool, lane int, bf *blockFetch, from, owned int64, delivered func(int, time.Duration)) *windowFetch {
	w := &windowFetch{bf: bf, from: from, done: make(chan windowResult, 1)}
	go func() {
		start := time.Now()
		data, err := pool.readAtLane(ctx, lane, from, owned-from)
		if err == nil && delivered != nil {
			delivered(len(data), fetchTook.Load()(start))
		}
		w.done <- windowResult{data: data, err: err}
	}()
	return w
}

// reconcileMinSize is the file-size floor below which a remote edit is not worth
// reconciling: re-pulling a small file on demand is cheaper than a GetChunkHashes
// round trip. 16 MiB (one ReadAheadBlock).
const reconcileMinSize = int64(ReadAheadBlock)

// maybeReconcileEdit is the eligibility gate the edit reset sites call. The site has
// ALREADY done today's full reset (newBitmap is the fresh, valid "re-fetch everything"
// state). This only ADDS a background optimization: when the file is large enough and
// the pre-edit bytes are provable, either by the fingerprints the pre-edit bitmap
// carried or by hashing a local file that holds them (seed), spawn reconcileEditAsync
// to re-mark the unchanged chunks present so reads serve them from cache instead of
// re-fetching. On any failure or ineligibility the full reset simply stands.
//
// oldBitmap/oldSize are captured at the call site BEFORE the reset (oldBitmap before
// f.Bitmap is reassigned, oldSize before f.stat is overwritten). newBitmap is the live
// post-reset f.Bitmap; newSize is the incoming notify size. seed names the local file
// whose bytes are the version the edit replaced, used when oldBitmap carries no
// fingerprints: the file itself (an author's own copy, a copy adopted from a sidecar),
// or the conflict sibling the bytes moved to; "" means none. Takes no RemoteFilesLock.
func (d *Dir) maybeReconcileEdit(path string, f *File, oldBitmap, newBitmap *ChunkBitmap, oldSize, newSize int64, seed string) {
	if newBitmap == nil || newSize < reconcileMinSize {
		return
	}
	if (oldBitmap == nil || !oldBitmap.HasHashes()) && seed == "" {
		return
	}
	hasher, ok := d.OpenStreamProvider().(types.ChunkHasher)
	if !ok || hasher == nil {
		return // older peer / no RPC: full reset stands.
	}
	gate := f.beginReconcile()
	go func() {
		defer f.endReconcile(gate)
		d.reconcileEditAsync(path, f, oldBitmap, newBitmap, oldSize, newSize, seed)
	}()
}

// reconcileEditAsync runs in its own goroutine after a remote-edit full reset and marks
// the chunks proven unchanged (our hash == the peer's new hash) present again on the
// LIVE bitmap captured at spawn. With fingerprints in oldBitmap it is lock-free with
// respect to RemoteFilesLock, never waits on CacheWg, never writes the cache file, and
// never swaps f.Bitmap: the hash-matched chunks' bytes are already in cache (in-place
// edits leave the cache; the size-change site truncates, preserving the common prefix),
// so marking them present is correct. Without fingerprints it hashes seed from disk
// (seedFromLocal). On ANY error or non-match it does nothing extra and the full reset
// stands.
//
// newBitmap is a specific object: if a later edit swaps f.Bitmap again, this job's Set
// calls land on an orphaned bitmap (harmless) and the newer edit spawns its own job.
// This job never re-reads f.Bitmap.
func (d *Dir) reconcileEditAsync(path string, f *File, oldBitmap, newBitmap *ChunkBitmap, oldSize, newSize int64, seed string) {
	if newBitmap == nil {
		return
	}
	hashed := oldBitmap != nil && oldBitmap.HasHashes()
	if !hashed && seed == "" {
		return
	}
	// Bound concurrency with the same semaphore prefetch uses; abort on unmount/disconnect.
	ctx := d.Ctx()
	sem := d.Root.PrefetchSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return
		}
	}

	cs := int64(newBitmap.ChunkSizeBytes())
	if cs <= 0 {
		return
	}
	commonEnd := min(oldSize, newSize)
	count := uint64(commonEnd / cs) // only fully-covered common-prefix chunks are eligible
	if count == 0 {
		return
	}

	hasher, ok := d.OpenStreamProvider().(types.ChunkHasher)
	if !ok || hasher == nil {
		return
	}
	receiver, err := hasher.GetChunkHashes(ctx, path, uint64(cs), 0, count)
	if err != nil || receiver == nil {
		return // includes codes.Unimplemented: full reset stands.
	}

	peerHashes := make(map[int]uint64, count)
	for {
		idx, h, recvErr := receiver.Recv()
		if recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				break
			}
			return // transient failure: full reset stands.
		}
		peerHashes[int(idx)] = h
	}

	if !hashed {
		d.seedFromLocal(f, oldBitmap, newBitmap, seed, commonEnd, peerHashes, nil)
		return
	}

	decided, ok := reconcileBitmap(oldBitmap, oldSize, newSize, peerHashes)
	if !ok {
		return
	}

	for c := 0; c < int(count); c++ {
		if !decided.Has(c) {
			continue
		}
		if newBitmap.Has(c) {
			continue // a concurrent read already fetched (new content) and marked it.
		}
		h, _ := decided.Hash(c)
		newBitmap.Set(c)
		newBitmap.SetHash(c, h)
	}
	// A local write left chunks without a fingerprint, so the decision above
	// skipped them. Prove them from disk: a peer version that holds those bytes
	// fetches nothing, and one that replaced them is fetched.
	if seed != "" {
		d.seedFromLocal(f, oldBitmap, newBitmap, seed, commonEnd, peerHashes, oldBitmap.Stale)
	}
}

// seedFromLocal marks on the live bitmap every common-prefix chunk whose bytes
// in the local file seed hash to the peer's fingerprint, copying the chunk into
// the cache copy first when seed is another file: the conflict sibling the
// loser's bytes moved to, or the canonical a sibling is seeded from. A chunk is
// kept on an equal xxh3 only, so a torn read under a concurrent fetch, a short
// file or a chunk the app rewrote costs a fetch, never wrong bytes. With
// oldBitmap set only its present chunks are candidates; nil means the whole
// file at seed was the replaced version. With only set, a chunk must also
// pass it (the stale chunks of a hashed bitmap). Runs in reconcileEditAsync's
// goroutine, off the FUSE path: xxh3 at 20 GB/s, the disk read is the cost.
func (d *Dir) seedFromLocal(f *File, oldBitmap, newBitmap *ChunkBitmap, seed string, commonEnd int64, peerHashes map[int]uint64, only func(int) bool) {
	target := f.RealPathOfFile
	if target == "" {
		return
	}
	src, err := openFileShared(seed, os.O_RDONLY, 0) // cache-internal path
	if err != nil {
		return
	}
	defer src.Close()
	if st, serr := src.Stat(); serr != nil {
		return
	} else if st.Size() < commonEnd {
		commonEnd = st.Size()
	}
	var dst *os.File
	if filepath.Clean(target) != filepath.Clean(seed) {
		if dst, err = f.openCopy(target, newBitmap); err != nil {
			return
		}
		defer dst.Close()
	}
	cs := int64(newBitmap.ChunkSizeBytes())
	buf := make([]byte, cs)
	marked := 0
	for c := 0; (int64(c)+1)*cs <= commonEnd; c++ {
		if d.Ctx().Err() != nil {
			return
		}
		if oldBitmap != nil && !oldBitmap.Has(c) {
			continue
		}
		if only != nil && !only(c) {
			continue
		}
		want, known := peerHashes[c]
		if !known || newBitmap.Has(c) {
			continue
		}
		n, rerr := src.ReadAt(buf, int64(c)*cs)
		if int64(n) != cs {
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return
			}
			continue
		}
		if xxh3.Hash(buf) != want {
			continue
		}
		if dst != nil {
			n, werr := f.markCached(dst, newBitmap, buf, int64(c)*cs, newBitmap.FileSize())
			if werr != nil {
				return
			}
			if n > 0 {
				marked++
			}
			continue
		}
		if newBitmap.Has(c) {
			continue // a fetch landed the same bytes meanwhile and marked it.
		}
		newBitmap.Set(c)
		newBitmap.SetHash(c, want)
		marked++
	}
	if marked > 0 {
		f.noteLanded()
		d.logger.Debug("Reconcile seeded chunks from local bytes", "path", f.RelativePath, "seed", seed, "chunks", marked)
	}
}

// conflictCanonical returns the path a conflict sibling was preserved from, the
// inverse of conflictNames, or "" when relPath is not a sibling. Rel paths are
// slash-only on all platforms: path.*, never filepath.
func conflictCanonical(relPath string) string {
	name := getNameFromPath(relPath)
	i := strings.Index(name, ".conflict-")
	if i < 0 {
		return ""
	}
	ext := ""
	if j := strings.IndexByte(name[i+len(".conflict-"):], '.'); j >= 0 {
		ext = name[i+len(".conflict-")+j:]
	}
	return path.Join(path.Dir(relPath), name[:i]+ext)
}

// seedSiblingFromCanonical starts the reconcile that fills an announced
// conflict sibling's cache copy from the canonical this peer holds: the sibling
// is the other peer's version of the same file, so every chunk neither side
// changed is on this disk already and only the chunks that differ are fetched.
// Chunks are kept on an equal fingerprint only (seedFromLocal).
func (d *Dir) seedSiblingFromCanonical(canon string, f *File, size int64) {
	d.AfmLock.RLock()
	cf := d.AllFileMap[canon]
	d.AfmLock.RUnlock()
	if cf == nil {
		d.RemoteFilesLock.RLock()
		cf = d.RemoteFiles[canon]
		d.RemoteFilesLock.RUnlock()
	}
	if cf == nil || cf.RealPathOfFile == "" {
		return
	}
	st, err := os.Stat(cf.RealPathOfFile)
	if err != nil || st.Size() <= 0 {
		return
	}
	f.metaMu.RLock()
	bm := f.Bitmap
	f.metaMu.RUnlock()
	d.maybeReconcileEdit(f.RelativePath, f, nil, bm, st.Size(), size, cf.RealPathOfFile)
}

// fillWillBring reports whether a streaming whole-file fill lands offset within
// about one block, where a window fetch would move the same bytes twice. A fill
// farther behind does not count.
func (f *File) fillWillBring(offset int64) bool {
	return f.fillStreaming.Load() && offset-f.fillHead.Load() <= int64(ReadAheadBlock)
}

// maybeReadAhead is the predictive read-ahead detector, called on every read of a
// remote file but designed to ISSUE prefetches sparsely — at most once per
// ReadAheadBlock the read head crosses, never on every small read. It keeps a
// frontier, raPrefetchedTo (the next block index not yet prefetched), and extends
// it only when the head advances into a new block, so a stream of 512 KiB reads
// inside one 16 MiB block triggers ZERO work (the bug that defeats the purpose).
//
// The lead scales with sequential CONFIDENCE: each new block the head crosses
// sequentially doubles the window (16 -> 32 -> 64 ... blocks ahead), capped at
// ReadAheadWindowBlocks. The longer the confirmed sequential run, the further
// ahead it fetches; a slow consumer (video) and a fast bulk reader both converge
// to keeping ~window blocks resident. The design is deliberately optimistic:
//
//   - A non-sequential jump (seek) resets the window to 1 and restarts the
//     frontier at the new position; the jump read itself prefetches NOTHING, so a
//     mispredict wastes nothing. Worst case after a long run is one capped window
//     of blocks fetched that a sudden jump won't use — bounded by the cap.
//   - Read-ahead is withheld until the head is past the midpoint of its block, so
//     a header-only probe (a thumbnailer) never triggers a fetch.
func (d *Dir) maybeReadAhead(f *File, pool *StreamPool, cacheFD *os.File, bitmap *ChunkBitmap, offset int64, n int, remoteFileSize int64) {
	maxWin := d.ReadAheadWindowBlocks
	if maxWin <= 0 || pool == nil || cacheFD == nil || bitmap == nil {
		return
	}
	ra := int64(ReadAheadBlock)
	curBlock := offset / ra
	readEnd := offset + int64(n)

	f.raMu.Lock()
	headBlock := f.raHeadOffset / ra
	// FUSE delivers a sequential scan as PARALLEL, out-of-order reads (one read per
	// worker thread), so a stride test against the previous read sees constant
	// backward jumps and never fires. Classify by DISTANCE from the read head's
	// high-water mark instead: a read within +/- maxWin blocks of the head belongs to
	// this stream (parallel laggards and kernel look-ahead included); farther away is
	// a real seek. Order-independent.
	inStream := f.raStreamActive &&
		curBlock <= headBlock+int64(maxWin) &&
		curBlock >= headBlock-int64(maxWin)

	if !inStream {
		// Fresh file, or a seek: (re)start the stream here and prefetch NOTHING — a
		// mispredicted jump wastes no bandwidth, and a thumbnailer's scattered probes
		// each land here and never fetch. Cancel any now-stale in-flight prefetch.
		f.raStreamActive = true
		f.raStreamBytes = int64(n)
		f.raHeadOffset = readEnd
		f.raPrefetchedTo = curBlock + 1
		f.raWindowBlocks = 1
		f.raPrimed = false
		if f.raCancel != nil {
			f.raCancel()
			f.raCancel = nil
		}
		f.raMu.Unlock()
		return
	}
	f.raStreamBytes += int64(n)
	if readEnd > f.raHeadOffset {
		f.raHeadOffset = readEnd
	}
	headBlock = f.raHeadOffset / ra
	// Thumbnail gate: fire read-ahead only after the stream has actually CONSUMED at
	// least half a block of bytes. A scattered probe (thumbnailer) advances the head
	// but reads almost nothing, so raStreamBytes stays tiny and it never prefetches;
	// a real player streaming through the file crosses the threshold quickly.
	if !streamProvenLocked(f) {
		f.raMu.Unlock()
		return
	}
	// The frontier can never lag the read head (reset on miss).
	if f.raPrefetchedTo < headBlock+1 {
		f.raPrefetchedTo = headBlock + 1
	}
	// Refill only when the buffered lead ahead of the head has drained to half the
	// window; otherwise do nothing — reads inside the buffered region issue ZERO work.
	blocksAhead := f.raPrefetchedTo - (headBlock + 1)
	half := int64(f.raWindowBlocks) / 2
	if half < 1 {
		half = 1
	}
	if blocksAhead > half {
		f.raMu.Unlock()
		return
	}
	// One sequential prefetch in flight per file: a previous refill still running is
	// already fetching this forward region in order, so let it finish.
	if f.raPrefetching {
		f.raMu.Unlock()
		return
	}
	if f.raHoldUntil != 0 && time.Now().UnixNano() < f.raHoldUntil {
		f.raMu.Unlock()
		return // a window just failed: give the lanes a moment
	}
	// A whole-file fill at most one block behind the read head brings the
	// window's bytes first. The detector stays current, so the window starts on
	// the next read if the fill stops short.
	if f.fillWillBring(f.raHeadOffset) {
		f.raMu.Unlock()
		return
	}
	// Prime straight to the full window; prefetchRange fetches the blocks SEQUENTIALLY
	// in order at full bandwidth (nearest first), never a parallel burst that would
	// split the shared wire and delay the next-needed block.
	f.raWindowBlocks = maxWin
	from := f.raPrefetchedTo
	if !f.raPrimed && headBlock < from {
		// The stream's first window also takes the rest of the head's block,
		// which its reader would fetch one unit and one round trip at a time.
		from = headBlock
	}
	f.raPrimed = true
	target := headBlock + 1 + int64(maxWin)
	f.raPrefetchedTo = target
	f.raPrefetching = true
	if f.raCancel != nil {
		f.raCancel() // release the previous (finished) refill's context
	}
	pctx, pcancel := context.WithCancel(d.Ctx())
	f.raCancel = pcancel
	f.raMu.Unlock()

	f.CacheWg.Add(1) // paired with prefetchRange's deferred CacheWg.Done()
	go d.prefetchRange(f, pool, cacheFD, bitmap, from, target, remoteFileSize, pctx)
}

// poolRetireDelay is how long a pool replaced by a lane change stays open, so
// the reads still in it finish. It is far longer than one fetch.
var poolRetireDelay = seam.New(30 * time.Second)

// migratePool moves f to a pool on the session's current lanes and returns the
// pool the read uses. The old pool closes after poolRetireDelay. If no pool can
// open, the old one stays and counts as current, so a read tries once per change.
func (d *Dir) migratePool(f *File, old *StreamPool, fh uint64, path string, size int64, gen uint64) *StreamPool {
	prov := d.liveProvider(f)
	if prov == nil {
		old.gen.Store(gen)
		return old
	}
	streamCtx, cancel := context.WithCancel(d.Ctx())
	np, err := NewStreamPool(prov, streamCtx, fh, path, poolSizeForFile(size))
	if err != nil {
		cancel()
		old.gen.Store(gen)
		return old
	}
	np.gen.Store(gen)
	d.OpenMapLock.Lock()
	if f.StreamPool != old { // another read moved or reopened it first
		cur := f.StreamPool
		d.OpenMapLock.Unlock()
		cancel()
		_ = np.Close()
		if cur == nil {
			return old
		}
		return cur
	}
	oldCancel := f.StreamCancel
	f.StreamPool = np
	f.StreamCancel = cancel
	d.OpenMapLock.Unlock()
	time.AfterFunc(poolRetireDelay.Load(), func() {
		_ = old.Close()
		if oldCancel != nil {
			oldCancel()
		}
	})
	return np
}

// readRetrySleep is the backoff of Read's fetch retries; tests record it.
var readRetrySleep = seam.New(time.Sleep)

// relinkWait is how long a read waits for a link that a reconnect brings back.
// Through the relay to another continent that takes one to three seconds. With
// the 10 s of each try before and after it, a call ends well inside the time it
// has (macDaemonTimeoutSeconds).
var relinkWait = seam.New(10 * time.Second)

// awaitLanes waits, up to until, for the session's lanes to change from gen. It
// reports whether they did: a reconnect may have landed. The end of the session
// ends the wait.
func (d *Dir) awaitLanes(gen uint64, until time.Time) bool {
	for d.Ctx().Err() == nil && time.Now().Before(until) {
		if d.lanes() != gen {
			return true
		}
		readRetrySleep.Load()(50 * time.Millisecond)
	}
	return false
}

// readLogger is Read's logger, carrying the read's identity.
func (d *Dir) readLogger(path string, fh uint64, offset int64) *slog.Logger {
	return d.logger.With("method", "read", "path", path, "fh", fh, "offset", offset)
}

func (d *Dir) Read(path string, buff []byte, offset int64, fh uint64) (errCode int) {
	defer d.recoverPanic("Read", &errCode)
	// Built on the first line logged: a read that logs nothing allocates
	// nothing for it (a cache hit logs nothing).
	var readLog *slog.Logger
	logger := func() *slog.Logger {
		if readLog == nil {
			readLog = d.readLogger(path, fh, offset)
		}
		return readLog
	}

	// Get file info briefly, release lock before I/O (RWMutex is write-preferring)
	d.OpenMapLock.RLock()
	entry, ok := d.OpenFileHandlers[fh]
	if !ok && d.heldHandles[fh] != nil {
		// Open since before a disconnect that cleared the table.
		d.OpenMapLock.RUnlock()
		live, rc := d.reopenHeld(path, fh)
		if rc != 0 {
			return rc
		}
		fh = live
		d.OpenMapLock.RLock()
		entry, ok = d.OpenFileHandlers[fh]
	}
	if !ok && runtime.GOOS == "windows" {
		// A stale-fh read falling to the raw cache pread serves bytes an
		// accepted update already invalidated. Resolve by path so the
		// staleness/bitmap/stream logic still runs.
		_, entry, ok = d.resolveHandleByPath(path)
		if !ok && fuseOpLog {
			d.logger.Debug("oplog Read resolve-miss", "path", path, "handles", len(d.OpenFileHandlers))
		}
	}
	if fuseOpLog {
		d.logger.Debug("oplog Read", "path", path, "fh", fh, "offset", offset, "len", len(buff), "ok", ok)
	}
	var f *File
	var fd int
	var pool *StreamPool
	var cacheFD *os.File
	var notLocalSynced bool
	var bitmap *ChunkBitmap
	var remoteFileSize int64 // snapshot of f.stat.Size under lock
	if ok {
		f = entry.File
		fd = entry.FD
		pool = f.StreamPool
		cacheFD = f.CacheFD
		// Read f.NotLocalSynced and f.stat under metaMu: Getattr mutates stat in
		// place and the notify handlers write NotLocalSynced, both via a different
		// lock than this one (OpenMapLock). The bitmap too: a truncate and a newer
		// version replace it together with the size.
		f.metaMu.RLock()
		bitmap = f.Bitmap
		notLocalSynced = f.NotLocalSynced
		if f.stat != nil {
			remoteFileSize = f.stat.Size
		}
		f.metaMu.RUnlock()
	}
	d.OpenMapLock.RUnlock()

	if !ok && runtime.GOOS == "windows" {
		// WinFsp serves reads on its cached file context long after our
		// handle lifecycle drained (probe: thousands of reads with an empty
		// handle map). Resolve the OBJECT by path and run the full hybrid
		// logic with an ad hoc cache fd — the raw-cache fallback below would
		// serve bytes an accepted update already invalidated. AfmLock is
		// taken after OpenMapLock released (lock order: Afm before OpenMap).
		d.AfmLock.RLock()
		pf := d.AllFileMap[path]
		d.AfmLock.RUnlock()
		if pf != nil {
			cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
			if adhocFD, oerr := platOpen(cleanPath, syscall.O_RDONLY, 0); oerr == nil {
				defer func() { _ = platClose(adhocFD) }()
				f = pf
				fd = adhocFD
				d.OpenMapLock.RLock()
				pool = f.StreamPool
				cacheFD = f.CacheFD
				d.OpenMapLock.RUnlock()
				f.metaMu.RLock()
				notLocalSynced = f.NotLocalSynced
				bitmap = f.Bitmap
				if f.stat != nil {
					remoteFileSize = f.stat.Size
				}
				f.metaMu.RUnlock()
				ok = true
			}
		}
	}

	// If the file is remote and has no stream pool but has incomplete chunks,
	// try to create a pool on-demand so we can fetch the missing data.
	// f is nil without a handle: such a read takes the fallback below.
	// Ask for the provider only when a pool is due: the session's factory takes
	// the engine lock and allocates.
	needPool := ok && notLocalSynced && pool == nil && bitmap != nil && !bitmap.IsComplete()
	var lazyProv types.FileStreamProvider
	var lazyGen uint64
	if needPool {
		lazyGen = d.lanes()
		lazyProv = d.liveProvider(f)
	}
	if needPool && lazyProv != nil {
		// logger.Info("Creating on-demand stream pool for incomplete remote file")
		streamCtx, streamCancel := context.WithCancel(d.Ctx())
		newPool, openErr := NewStreamPool(lazyProv, streamCtx, fh, path, poolSizeForFile(remoteFileSize))
		if openErr != nil {
			streamCancel()
			if !bitmap.HasRange(offset, len(buff)) {
				logger().Warn("Failed to create on-demand stream pool", "error", openErr)
			}
		} else {
			newPool.gen.Store(lazyGen)
			d.OpenMapLock.Lock()
			if pool = f.StreamPool; pool == nil {
				f.StreamPool = newPool
				f.StreamCancel = streamCancel
				d.OpenMapLock.Unlock()
				pool = newPool
				if f.fillDue.Swap(false) && !f.fillActive.Load() {
					d.startPrefetch(logger(), f, path)
				}
			} else { // another read opened one first
				d.OpenMapLock.Unlock()
				_ = newPool.Close()
				streamCancel()
			}
		}
	}
	// The same for the cache copy: a handle opened while the file was local
	// (the author's own file, or a copy already complete) reads on after the
	// peer's version lands. Without a cache fd every miss fetched a whole
	// unit, served the slice and kept nothing: over the WAN a 1 MiB change
	// cost 176 MiB through the author's open handle (2026-10-01). Open the
	// save-folder file as OpenEx does for a remote open, so misses land once.
	if ok && notLocalSynced && pool != nil && cacheFD == nil && bitmap != nil && !bitmap.IsComplete() && f.RealPathOfFile != "" {
		if mine, cfdErr := f.openCopy(f.RealPathOfFile, bitmap); cfdErr == nil {
			d.OpenMapLock.Lock()
			if f.CacheFD == nil {
				f.beginDiskWriter()
				f.CacheFD = mine
			} else {
				_ = mine.Close() // another read attached one first
			}
			cacheFD = f.CacheFD
			d.OpenMapLock.Unlock()
		} else if !errors.Is(cfdErr, errCopyChanged) { // replaced or deleted: the name is another file's
			logger().Warn("Failed to open the cache fd for a handle that predates the peer's version", "error", cfdErr)
		}
	}

	// The part of the request inside the file decides hit or miss, so a buffer
	// past EOF is a hit when the file is all present. A read at or past the end
	// is an empty hit.
	want := len(buff)
	if remoteFileSize > 0 && offset+int64(want) > remoteFileSize {
		want = int(remoteFileSize - offset)
	}
	// A miss with no pool cannot reach the friend's bytes: fail it. The
	// fallback below would serve the holes of the cache file as zeros.
	if ok && notLocalSynced && pool == nil && bitmap != nil && remoteFileSize > offset && !bitmap.HasRange(offset, want) {
		logger().Debug("Miss with no stream to the friend, returning EIO", "offset", offset)
		return -winfuse.EIO
	}

	if ok && notLocalSynced && pool != nil {
		// The session's lanes changed since this pool opened (a reconnect, a QUIC
		// lane up or down): move to a pool on the current lanes.
		if g := d.lanes(); pool.gen.Load() != g {
			pool = d.migratePool(f, pool, fh, path, remoteFileSize, g)
		}
		// HYBRID READ: Check bitmap to decide local vs remote.
		// If all chunks for this range are already downloaded (by prefetch or prior read),
		// serve from local cache. Otherwise fetch on-demand from remote.
		hit := bitmap != nil && bitmap.HasRange(offset, want)
		if !hit && bitmap != nil && f.waitReconcile(d.Ctx(), reconcileWaitMax) {
			// A remote edit's reconcile was re-marking the unchanged chunks
			// from local bytes: look again before fetching what it kept.
			hit = bitmap.HasRange(offset, want)
		}

		// Predictive read-ahead: on sequential access, fetch upcoming blocks
		// before the read head reaches them so a high-RTT link does not stall at
		// each block boundary. Bounded, single-flighted, self-tuning, and a no-op
		// when disabled (ReadAheadWindowBlocks == 0). Runs on both hit and miss so
		// the frontier keeps advancing while reads are served from cache.
		d.maybeReadAhead(f, pool, cacheFD, bitmap, offset, len(buff), remoteFileSize)

		if hit {
			// Fast path: all chunks available locally.
			// d.logger.Info("FUSE read", "path", path, "offset", offset, "len", len(buff), "src", "bitmap")
			n, preadErr := platPread(fd, buff, offset)
			if preadErr != nil {
				logger().Error("Local pread failed after bitmap hit", "error", preadErr)
				return int(convertOsErrToSyscallErrno("pread", preadErr))
			}
			// Clamp to remote file size — pre-allocated files may contain
			// garbage bytes past the actual content boundary.
			if remoteFileSize > 0 && offset+int64(n) > remoteFileSize {
				n = int(remoteFileSize - offset)
				if n < 0 {
					n = 0
				}
			}
			return n
		}

		// d.logger.Info("FUSE read", "path", path, "offset", offset, "len", len(buff), "src", "remote")

		// On-demand fetch, in units. A miss fetches the ProbeFetch unit the read
		// starts in, or the whole span of units a request crosses (the kernel
		// reads 1 to 2 MiB at a time); the 16 MiB blocks belong to the read-ahead
		// window, which primes once a stream has proven itself. Every fetch,
		// demand or window, registers every unit it covers in the singleflight: a
		// parallel read that starts inside it joins instead of fetching again, and
		// a fetch stops before a unit another fetch owns or that already landed,
		// so no byte moves twice. Measured 2026-09-09 before this: twenty probes
		// across a cold 82 MB clip pulled all of it at block granularity, and
		// mixing unit and block fetches under one key moved 7 to 26 MB of a 32 MB
		// decode twice. Fetch bounds are multiples of
		// ChunkSize, so the cache holds, and the bitmap only ever marks, COMPLETE
		// chunks. Marking a partially-written chunk "present" was the random-seek
		// corruption bug: a later read in that chunk took the HasRange fast path
		// and served sparse-hole zeros from the pre-allocated cache file.
		cs := int64(ChunkSize)
		ra := int64(ReadAheadBlock)
		reqEnd := offset + int64(want)
		unit := d.fetchUnit()
		unitStart := (offset / unit) * unit
		var fetchStart, fetchEnd int64
		var bf *blockFetch
		isLeader := false
		for attempt := 0; ; attempt++ {
			fetchStart = unitStart
			if bitmap != nil {
				// The request may start in a unit that landed and straddle into
				// one that did not: fetch from the first unit that is missing.
				for fetchStart < reqEnd {
					ulen := unit
					if remoteFileSize > 0 && fetchStart+ulen > remoteFileSize {
						ulen = remoteFileSize - fetchStart
					}
					if ulen <= 0 || !bitmap.HasRange(fetchStart, int(ulen)) {
						break
					}
					fetchStart += unit
				}
				if fetchStart >= reqEnd {
					fetchStart = unitStart
				}
			}
			fetchEnd = fetchStart + unit
			if spanEnd := ((reqEnd + unit - 1) / unit) * unit; spanEnd > fetchEnd {
				fetchEnd = spanEnd // The request is always covered.
			}
			if fetchEnd-fetchStart > ra {
				fetchEnd = fetchStart + ra // One gRPC message.
			}
			if remoteFileSize > 0 && fetchEnd > remoteFileSize {
				fetchEnd = remoteFileSize
			}
			if fetchEnd <= fetchStart {
				return 0
			}
			if cacheFD == nil {
				break // No cache file: a plain fetch, nothing to coalesce on.
			}
			// Singleflight over units: lead a fetch over the units nobody owns
			// yet, or join the fetch that owns the unit this request starts in.
			var leader bool
			var from, owned int64
			bf, leader, from, owned = f.beginFetchSpan(fetchStart, fetchEnd, unit, bitmap)
			if leader {
				isLeader = true
				fetchStart, fetchEnd = from, owned
				// A cold first read is where a walk shows: a small file warms
				// its folder's small siblings in one batched request, and on a
				// far link the heads of the bigger files (maybeWarmDir).
				if unitStart == 0 && remoteFileSize > 0 {
					d.maybeWarmDir(path, remoteFileSize)
				}
				break
			}
			settled, err := bf.wait(d.Ctx())
			if !settled {
				return -winfuse.EIO // Context cancelled while waiting.
			}
			// Serve from cache only if the owner actually landed our span. A
			// short range (remote truncation, EOF race, a failed owner) leaves
			// chunks unmarked, so HasRange catches it and we never read a hole.
			if err == nil && bitmap != nil && bitmap.HasRange(offset, want) {
				return d.preadCached(logger(), fd, buff, offset, remoteFileSize)
			}
			// The owner landed a range that does not cover this request, or it
			// failed. What landed is in the bitmap now: recompute and go again,
			// so the missing part is fetched once, registered.
			bf = nil
			if attempt >= 2 {
				break // Repeated failures: fetch unregistered rather than spin.
			}
		}
		fetchLen := fetchEnd - fetchStart

		// A leader must release its waiters on every exit. settle() is idempotent,
		// so the normal finish (below, or in the async writer) wins; this backstop
		// only fires on a panic or an unforeseen early return, so waiters re-fetch
		// instead of hanging until unmount.
		asyncWriterScheduled := false
		if isLeader {
			defer func() {
				if !asyncWriterScheduled {
					f.finishFetch(bf, errBlockFetchIncomplete)
				}
			}()
		}

		// Every demand fetch, at debug: a byte census of a run ("every byte once")
		// needs the ranges, and the slow-wait line below only shows the stalls.
		logger().Debug("on-demand fetch", "start", fetchStart, "len", fetchLen, "key", fetchStart)

		// No fetch onto a disk under the floor: the reader gets ENOSPC now, not
		// a half-written cache file later. The deferred backstop releases any
		// waiters, and each one meets the same guard.
		if !d.fetchAllowed() {
			logger().Debug("on-demand fetch refused, save folder disk is almost full")
			return -winfuse.ENOSPC
		}

		// Retry loop for resilience against transient failures.
		var data []byte
		var readErr error
		waitBegin := time.Now() // The reader is blocked here until the fetch lands.
		var relinkBy time.Time
		for attempt := 0; attempt < 3; attempt++ {
			if d.Ctx().Err() != nil {
				return -winfuse.EIO // The deferred backstop releases any waiters.
			}
			// Read the aligned block from the stream pool with a timeout.
			ctx, cancel := context.WithTimeout(d.Ctx(), 10*time.Second)
			attemptStart := time.Now()
			data, readErr = pool.ReadAt(ctx, fetchStart, fetchLen)
			cancel()

			if readErr == nil {
				d.noteDelivery(len(data), fetchTook.Load()(attemptStart))
				d.paceKernel(f, path)
				break // Success.
			}

			// logger.Warn("Remote read failed, attempting retry", "attempt", attempt+1, "error", readErr)
			f.Download.RecordAttempt()

			// A spent budget still opens one new pool per read: a reconnect
			// may have replaced the link that spent it.
			if !f.Download.CanRetry() && attempt > 0 {
				logger().Error("Max retries exceeded for remote read", "path", path)
				break
			}

			// Try to re-establish the stream pool, on the session's provider.
			gen := d.lanes()
			if prov := d.liveProvider(f); prov != nil {
				// logger.Info("Attempting to re-establish stream pool", "path", path, "attempt", attempt+1)
				streamCtx, streamCancel := context.WithCancel(d.Ctx())
				newPool, openErr := NewStreamPool(prov, streamCtx, fh, path, poolSizeForFile(remoteFileSize))
				if openErr != nil {
					streamCancel()
					logger().Error("Failed to re-establish stream pool", "error", openErr)
					// The link is down and the session still there: a reconnect is at
					// work. A try on the old link does not count.
					if relinkBy.IsZero() {
						relinkBy = time.Now().Add(relinkWait.Load())
					}
					if gen == 0 { // No lanes to watch (tests).
						readRetrySleep.Load()(time.Duration(attempt+1) * 500 * time.Millisecond)
					} else if d.awaitLanes(gen, relinkBy) {
						attempt--
					}
					continue
				}

				// Close old pool (best effort).
				if pool != nil {
					_ = pool.Close()
				}
				if f.StreamCancel != nil {
					f.StreamCancel()
				}

				// Update file with new pool (need lock).
				newPool.gen.Store(gen)
				d.OpenMapLock.Lock()
				f.StreamPool = newPool
				f.StreamCancel = streamCancel
				d.OpenMapLock.Unlock()

				pool = newPool
				continue // The fresh pool is the retry: no backoff before it.
			}

			readRetrySleep.Load()(time.Duration(attempt+1) * 200 * time.Millisecond) // Backoff.
		}
		if readErr == nil && len(data) > 0 {
			f.WireBytes.Add(uint64(len(data)))
			// The bytes are in this process now: it holds (part of) the announced
			// version from here, whatever the cache writer's timing. finishFetch
			// notes the same after the async write; an open for write in between
			// (a read-then-patch pipeline, 5 ms apart on Linux) must not start
			// its session at "never held", or the owner preserves a copy for a
			// plain turn-taking patch.
			f.noteHeld()
		}

		if readErr != nil {
			// Shutting down (unmount/disconnect cancelled FsCtx): stop without a
			// warning, but with an error. 0 is the end of the file to a program,
			// and macFUSE fills a short read with zeros. The deferred backstop
			// releases any waiters.
			if d.Ctx().Err() != nil {
				return -winfuse.EIO
			}
			// The peer genuinely no longer has the file (e.g. git's transient
			// .keep files): surface EOF so callers see an empty/absent file, as
			// before. The proxy maps a gRPC NotFound status to this sentinel.
			// A file that gave bytes before is not such a file: its friend
			// removed it, or restarted and has not listed its files yet. An
			// end in the middle would read as zeros on macFUSE.
			if errors.Is(readErr, types.ErrRemoteFileNotFound) && f.gaveBytes(bitmap) {
				logger().Warn("Remote file not found with a part of it here, returning EIO")
				return -winfuse.EIO
			}
			if errors.Is(readErr, types.ErrRemoteFileNotFound) {
				logger().Warn("Remote file not found, returning EOF", "error", readErr, "path", path)
				return 0
			}
			// Transient fetch failure after exhausting retries (timeout, connection
			// loss, or a server-side I/O error). Return EIO, NOT a short read: a
			// false EOF makes a media player believe the file ended mid-stream. No
			// portable errno asks the kernel or a blocking reader to retry (EAGAIN
			// is for non-blocking fds, EINTR for signals — read(2)), so EIO is the
			// correct cross-platform signal. The deferred backstop releases waiters.
			logger().Warn("Remote read stalled, returning EIO", "error", readErr, "path", path)
			return -winfuse.EIO
		}

		// The reader blocked on this synchronous fetch (a cache miss). At
		// intercontinental RTT this is a user-visible stall; log slow ones at
		// debug so a benchmark can count reader stalls without spamming normal
		// operation. Read-ahead should make these rare on sequential access.
		if waited := time.Since(waitBegin); waited > 50*time.Millisecond {
			logger().Debug("on-demand read blocked on fetch", "offset", offset, "block", unitStart, "waited", waited)
			if waited > SlowFetchNotice {
				d.noteSlowFetch(waited)
			}
		}

		covered := fetchStart <= offset && (fetchEnd >= reqEnd || (remoteFileSize > 0 && fetchEnd >= remoteFileSize))
		if !covered && cacheFD != nil && bitmap != nil {
			// Our range does not cover the request: it starts in a unit that had
			// landed, or it stopped before a unit another fetch owns or that had
			// landed. Land ours, wait for theirs, serve the request from cache.
			// Never a short read mid-file.
			if _, werr := f.markCached(cacheFD, bitmap, data, fetchStart, remoteFileSize); werr != nil {
				if isLeader {
					asyncWriterScheduled = true
					f.finishFetch(bf, werr)
				}
				if errors.Is(werr, errCopyChanged) {
					return d.Read(path, buff, offset, fh) // what the file holds now
				}
				logger().Error("Cache write failed", "error", werr)
				return -winfuse.EIO
			}
			f.noteLanded()
			if isLeader {
				asyncWriterScheduled = true
				f.finishFetch(bf, nil)
			}
			for u := fetchEnd; u < reqEnd; u += unit {
				if other := f.fetchAt(u); other != nil {
					if settled, _ := other.wait(d.Ctx()); !settled {
						return -winfuse.EIO
					}
				}
			}
			if !bitmap.HasRange(offset, len(buff)) {
				// The other fetch failed: fetch the rest of the request ourselves.
				restEnd := ((reqEnd + cs - 1) / cs) * cs
				if remoteFileSize > 0 && restEnd > remoteFileSize {
					restEnd = remoteFileSize
				}
				rctx, rcancel := context.WithTimeout(d.Ctx(), 10*time.Second)
				rest, rerr := pool.ReadAt(rctx, fetchEnd, restEnd-fetchEnd)
				rcancel()
				if rerr != nil || len(rest) == 0 {
					if d.Ctx().Err() != nil {
						return -winfuse.EIO
					}
					logger().Warn("Remote read stalled on the rest of the request, returning EIO", "error", rerr, "path", path)
					return -winfuse.EIO
				}
				f.WireBytes.Add(uint64(len(rest)))
				logger().Debug("on-demand fetch rest", "start", fetchEnd, "len", len(rest))
				if _, werr := f.markCached(cacheFD, bitmap, rest, fetchEnd, remoteFileSize); werr != nil {
					if errors.Is(werr, errCopyChanged) {
						return d.Read(path, buff, offset, fh)
					}
					logger().Error("Cache write failed", "error", werr)
					return -winfuse.EIO
				}
				f.noteLanded()
			}
			return d.preadCached(logger(), fd, buff, offset, remoteFileSize)
		}

		// Serve the requested [offset, offset+len(buff)) slice out of the range.
		sliceOff := offset - fetchStart
		var n int
		if sliceOff >= 0 && sliceOff < int64(len(data)) {
			n = copy(buff, data[sliceOff:])
		}

		// Track download progress and update checksum for the served bytes.
		f.Download.UpdateProgress(offset, n)
		if n > 0 {
			f.Download.UpdateChecksum(buff[:n])
		}

		// Persist the WHOLE range and mark only the chunks fully present in it
		// (handles a short read and the final EOF chunk). Done async, off the read
		// path; CacheWg is waited on in Release() before closing the FD. On a
		// leader this write also releases the waiters, after the bytes are in
		// cache, so a waiter never reads a sparse hole.
		if cacheFD != nil && len(data) > 0 {
			block := data
			base := fetchStart
			fsz := remoteFileSize
			bm := bitmap
			leaderBf := bf
			leader := isLeader
			asyncWriterScheduled = true // The writer now owns releasing waiters.
			f.CacheWg.Add(1)
			go func() {
				defer f.CacheWg.Done()
				if leader {
					// Backstop: release waiters even on panic (settle is idempotent).
					defer f.finishFetch(leaderBf, errBlockFetchIncomplete)
				}
				if _, werr := f.markCached(cacheFD, bm, block, base, fsz); werr != nil {
					if !errors.Is(werr, errCopyChanged) {
						d.readLogger(path, fh, offset).Error("Async cache write failed", "error", werr)
					}
					if leader {
						f.finishFetch(leaderBf, werr)
					}
					return
				}
				f.noteLanded()
				if leader {
					f.finishFetch(leaderBf, nil)
				}
			}()
		}
		// An empty fetch (len(data)==0) caches nothing; the deferred backstop
		// releases waiters, and the bitmap gate makes them re-fetch.

		// logger.Debug("Read completed", "bytes", n, "progress", f.Download.Progress())
		return n
	}

	// Fallback: read directly from local file.
	// If handle was not in the map (ok=false), fd is 0 which is invalid.
	// Go straight to the reopen-by-path fallback in that case.
	n, err := 0, error(nil)
	if ok {
		n, err = platPread(fd, buff, offset)
	} else {
		if d.cacheLacks(path, offset, len(buff)) {
			logger().Debug("Read without a handle hits a part never fetched, returning EIO")
			return -winfuse.EIO
		}
		err = syscall.EBADF
	}
	if err != nil {
		if errors.Is(err, syscall.EBADF) || errors.Is(err, syscall.ENXIO) {
			// d.logger.Warn("EBADF on pread, falling back to reopen", "path", path, "fh", fh)
			cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
			reopenFD, err2 := platOpen(cleanPath, syscall.O_RDONLY, 0)
			if err2 != nil {
				logger().Error("Fallback open failed", "error", err2, "cleanPath", cleanPath)
				return int(convertOsErrToSyscallErrno("open", err2))
			}
			defer func() { _ = platClose(reopenFD) }()
			n2, err2 := platPread(reopenFD, buff, offset)
			if err2 != nil {
				logger().Error("Fallback pread failed", "error", err2)
				return int(convertOsErrToSyscallErrno("pread", err2))
			}
			// d.logger.Info("Fallback read OK", "bytes", n2)
			return n2
		}
		// d.logger.Warn("FUSE Read LOCAL FAILED", "path", path, "error", err)
		logger().Error("Failed to read local file", "error", err)
		return int(convertOsErrToSyscallErrno("pread", err))
	}

	// d.logger.Warn("FUSE Read SUCCESS", "path", path, "bytesRead", n)
	return n
}

func (d *Dir) Removexattr(path string, name string) (errCode int) {
	defer d.recoverPanic("Removexattr", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	// Don't log xattr operations - too frequent
	cleanPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	err := xattr.Remove(cleanPath, name)
	if err != nil {
		return int(convertOsErrToSyscallErrno("remove-xattr", err))
	}

	return 0
}

func (d *Dir) Listxattr(path string, fill func(name string) bool) (errCode int) {
	defer d.recoverPanic("Listxattr", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	// Don't log xattr operations - too frequent
	realPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	res, err := xattr.List(realPath)
	if err != nil {
		return int(convertOsErrToSyscallErrno("list-xattr", err))
	}

	for _, s := range res {
		// Hide quarantine xattr - macOS Gatekeeper blocks FUSE files with this
		if s == "com.apple.quarantine" {
			continue
		}
		fill(s)
	}

	return 0
}

func (d *Dir) Getxattr(path string, name string) (errCode int, data []byte) {
	defer d.recoverPanic("Getxattr", &errCode)
	if e := checkPath(path); e != 0 {
		return e, nil
	}
	// logger := d.logger.With("method", "getxattr", "path", path, "name", name)
	// logger.Debug("Getxattr called")

	// Block quarantine xattr - macOS Gatekeeper checks this and refuses to open
	// files on FUSE mounts if quarantine is present. Return ENODATA to make
	// macOS think the file isn't quarantined.
	if name == "com.apple.quarantine" {
		// logger.Debug("Getxattr blocked quarantine xattr")
		return -int(platENODATA), nil
	}

	realPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	res, err := xattr.Get(realPath, name)
	if err != nil {
		// Only log as warning for unexpected errors (not ENOATTR which is normal)
		// logger.Debug("Getxattr failed", "error", err, "realPath", realPath)
		return int(convertOsErrToSyscallErrno("get-xattr", err)), nil
	}

	// logger.Debug("Getxattr OK", "dataLen", len(res))
	return 0, res
}

func (d *Dir) Setxattr(path string, name string, value []byte, flags int) (errCode int) {
	defer d.recoverPanic("Setxattr", &errCode)
	if e := checkPath(path); e != 0 {
		return e
	}
	if d.ReadOnlyMount() {
		return -winfuse.EROFS
	}
	// Don't log xattr operations - too frequent
	// I do not support flags for this version.
	_ = flags

	realPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))

	err := xattr.Set(realPath, name, value)
	if err != nil {
		return int(convertOsErrToSyscallErrno("set-xattr", err))
	}

	return 0
}

// Non-FUSE helper methods, used for keeping track of sync.

// Notes: I am confident that it is not a good idea to use syscall errors for GRPC called methods.

// targetIdentity returns the announce-visible version of the file at path:
// the newest accepted announcement, raised by a local write when we hold
// authority. 0 = untracked (no identity to conflict with).
func (d *Dir) targetIdentity(path string) int64 {
	d.RemoteFilesLock.RLock()
	f := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	if f == nil {
		d.AfmLock.Lock()
		f = d.AllFileMap[path]
		d.AfmLock.Unlock()
	}
	if f == nil {
		return 0
	}
	f.metaMu.Lock()
	id := f.RemoteMtimeNs
	if f.LocalNewer && f.stat != nil {
		if m := f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec; m > id {
			id = m
		}
	}
	f.metaMu.Unlock()
	return id
}

// swapStamps returns two stamps for a swap-save onto path. base is the
// announce base: the newest version of the target whose bytes this peer held
// or announced, the rule an in-place edit's EditBaseMtimeNs follows.
// targetIdentity overstates it when a peer's swap was accepted here but never
// fetched: the receiver then saw its own version declared as the base and
// replaced it without a conflict copy (ConcurrentSwapSaveCrossing whenever the
// peer's swap landed first). -1 when the target is a peer version this peer
// never held bytes of, as for an edit. seen is the newest stamp this peer has
// seen for the target, held or not: the swap's own stamp must sit above it
// (stampRenamedFile), or the peer whose version this peer accepted rejects
// the save as older and nothing tells either side (gap B, 2026-10-01).
func (d *Dir) swapStamps(path string) (base, seen int64) {
	d.RemoteFilesLock.RLock()
	f := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	if f == nil {
		d.AfmLock.RLock()
		f = d.AllFileMap[path]
		d.AfmLock.RUnlock()
	}
	if f == nil {
		return 0, 0
	}
	f.metaMu.Lock()
	defer f.metaMu.Unlock()
	base = max(f.HeldMtimeNs, f.LastAnnouncedMtimeNs)
	seen = max(f.RemoteMtimeNs, f.LastAnnouncedMtimeNs)
	if f.LocalNewer && f.stat != nil {
		m := f.stat.Mtim.Sec*1e9 + f.stat.Mtim.Nsec
		base = max(base, m)
		seen = max(seen, m)
	}
	if base == 0 && f.RemoteMtimeNs > 0 {
		base = -1
	}
	return base, seen
}

// stampRenamedFile settles the one stamp a file rename announces and stores
// it as the moved object's identity, so the in-memory stat, the last announce
// and the wire agree. st is the disk stat of the renamed file; memNs is the
// identity Write stamped on the moved object, when it is a dirty local file;
// seen is the newest stamp this peer has seen for the target path.
//
// The disk mtime alone is wrong twice. The kernel stamps the working copy
// with its coarse clock, below the in-memory stamp Write took after the pwrite
// (up to one tick, 1 ms on Linux); the retargeted temp ADD then carried the
// higher stamp and the receiver refetched bytes it already had (gap C). And a
// working copy written before a peer version landed carries a time below that
// version; the peer rejects the swap as older while this side has already
// applied the peer's version, and the two diverge until the next edit (gap B,
// main CI run 36870254753). A stamp above both is a fresh version stamp, the
// clock condition every model in tests/model assumes. The caller then gives
// the disk copy this stamp (settleLocalStamp), so the mount, the friend and
// the disk agree, and every later announce clamps to it.
func stampRenamedFile(moved *File, st *winfuse.Stat_t, memNs, seen int64) {
	stamp := max(st.Mtim.Sec*1e9+st.Mtim.Nsec, memNs)
	if stamp <= seen {
		stamp = seen + 1
	}
	ts := winfuse.NewTimespec(time.Unix(0, stamp))
	st.Mtim = ts
	if moved == nil {
		return
	}
	moved.metaMu.Lock()
	if moved.stat != nil {
		moved.stat.Mtim = ts
	}
	moved.LastAnnouncedMtimeNs = stamp
	moved.metaMu.Unlock()
}

// versionFloorLocked returns the newest version stamp of f that this peer
// has seen from the friend, held, or announced. Callers hold f.metaMu.
func versionFloorLocked(f *File) int64 {
	return max(f.RemoteMtimeNs, f.HeldMtimeNs, f.LastAnnouncedMtimeNs, f.EditBaseMtimeNs)
}

// stampAbove returns ns when it is above floor, else floor+1. A friend refuses
// an edit stamped below a version it knows, silently, so a new version always
// goes above every version this peer knows.
func stampAbove(ns, floor int64) int64 {
	if ns <= floor {
		return floor + 1
	}
	return ns
}

// aheadGrain is the coarsest disk time step on the platforms we serve (NTFS
// keeps 100 ns ticks). A stamp that is written to the disk is rounded up to it,
// so the disk keeps the stamp exactly.
const aheadGrain = 100

// keepAheadStamp rounds a stamp that runs ahead of this machine's clock
// up to the disk grain and returns true; it returns false for a stamp the
// clock already reached.
func keepAheadStamp(ns int64) (int64, bool) {
	if ns <= time.Now().UnixNano() {
		return ns, false
	}
	return (ns + aheadGrain - 1) / aheadGrain * aheadGrain, true
}

// settleLocalStamp gives the disk copy of a version this side wrote the stamp
// the mount shows and the friend receives, so a complete file keeps its floor
// across a restart. Only the mtime changes.
func (d *Dir) settleLocalStamp(path string, diskNs, stamp int64) {
	if diskNs == stamp {
		return
	}
	disk := filepath.Clean(filepath.Join(d.LocalDownloadFolder, path))
	if err := os.Chtimes(disk, time.Time{}, time.Unix(0, stamp)); err != nil {
		d.logger.Debug("Could not give the disk copy its announced stamp", "path", path, "error", err)
	}
}

// stampCopyIn raises st, the disk stat of a file copied in without FUSE writes,
// above every version of f known here. A fresh copy keeps its date. Callers
// hold f.metaMu.
func stampCopyIn(f *File, st *winfuse.Stat_t) {
	ns := st.Mtim.Sec*1e9 + st.Mtim.Nsec
	if floor := versionFloorLocked(f); ns <= floor {
		st.Mtim = winfuse.NewTimespec(time.Unix(0, stampAbove(ns, floor)))
		if f.stat != nil {
			f.stat.Mtim = st.Mtim
		}
	}
}

// SwapWouldConflict reports whether a swap or a remove of the friend's for path,
// with the given declared base, would hit a version of this side that it never
// saw (judge). The rename handler must then not clobber the disk before the
// acceptance verdict runs.
func (d *Dir) SwapWouldConflict(path string, baseMtimeNs int64) bool {
	d.RemoteFilesLock.RLock()
	f := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	if f == nil {
		d.AfmLock.RLock()
		local, hasLocal := d.AllFileMap[path]
		d.AfmLock.RUnlock()
		f, _ = d.adoptOwnCopy(path, local, hasLocal)
	}
	return f != nil && d.judge(f, math.MaxInt64, baseMtimeNs).conflict
}

// markLocalGone marks the objects at path: a local unlink or a rename over it
// replaces what is there, so nothing may land there by its name (landWarmFile,
// openCopy), and a fill of it is moot. Each mark happens before the disk changes.
// A rename that failed takes it back.
func (d *Dir) markLocalGone(path string, gone bool) {
	d.RemoteFilesLock.RLock()
	rf := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	d.AfmLock.RLock()
	af := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	for _, f := range []*File{rf, af} {
		if f != nil {
			f.sidecarSave.Lock()
			f.metaMu.Lock()
			f.localGone = gone
			f.metaMu.Unlock()
			f.sidecarSave.Unlock()
			f.StopFill()
		}
	}
}

// LocalAuthority reports whether path is known to the mount and whether this
// peer wrote its content (LocalNewer). Only Write, Truncate, CreateEx and a
// rename of such a file set LocalNewer: a read that makes or fills the cache
// file does not.
func (d *Dir) LocalAuthority(path string) (known, local bool) {
	d.AfmLock.Lock()
	afm := d.AllFileMap[path]
	d.AfmLock.Unlock()
	d.RemoteFilesLock.RLock()
	rf := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	for _, f := range []*File{afm, rf} {
		if f == nil {
			continue
		}
		known = true
		f.metaMu.RLock()
		local = local || f.LocalNewer
		f.metaMu.RUnlock()
	}
	return known, local
}

// conflictNames builds the sibling names for a preserved conflict version:
// report.docx -> report.conflict-20260801-104512-123456789.docx (UTC). The
// nanosecond part keeps the two peers' simultaneous preserves from colliding
// on one name and LWW-fighting each other. Bumps a numeric suffix until the
// real path is free.
func conflictNames(relPath, realPath string) (string, string) {
	now := time.Now()
	stamp := now.UTC().Format("20060102-150405") + "-" + strconv.Itoa(now.Nanosecond())
	ext := filepath.Ext(relPath)
	stem := strings.TrimSuffix(relPath, ext)
	rel := stem + ".conflict-" + stamp + ext
	for i := 2; ; i++ {
		real := filepath.Join(filepath.Dir(realPath), filepath.Base(rel))
		if _, err := os.Lstat(real); os.IsNotExist(err) {
			return rel, real
		}
		rel = stem + ".conflict-" + stamp + "-" + strconv.Itoa(i) + ext
	}
}

// pathIsUnder reports whether p equals base or lies inside base's subtree.
// Rel paths are slash-only on all platforms: use path.*, never filepath.
func pathIsUnder(p, base string) bool {
	p = path.Clean(p)
	base = path.Clean(base)
	return p == base || strings.HasPrefix(p, base+"/")
}

// RekeyChildren re-keys all entries below oldpath after a directory rename.
// Without it the old child keys serve forever. File renames never call it.
func (d *Dir) RekeyChildren(oldpath, newpath string) {
	oldPrefix := oldpath + "/"
	reroot := func(k string) string { return newpath + k[len(oldpath):] }
	realOf := func(nk string) string { return filepath.Clean(filepath.Join(d.LocalDownloadFolder, nk)) }

	d.AfmLock.Lock()
	var fileKeys []string
	for k := range d.AllFileMap {
		if strings.HasPrefix(k, oldPrefix) {
			fileKeys = append(fileKeys, k)
		}
	}
	for _, k := range fileKeys {
		f := d.AllFileMap[k]
		delete(d.AllFileMap, k)
		nk := reroot(k)
		f.RelativePath = nk
		f.Name = getNameFromPath(nk)
		f.RealPathOfFile = realOf(nk)
		d.AllFileMap[nk] = f
	}
	d.AfmLock.Unlock()

	d.RemoteFilesLock.Lock()
	var remoteKeys []string
	for k := range d.RemoteFiles {
		if strings.HasPrefix(k, oldPrefix) {
			remoteKeys = append(remoteKeys, k)
		}
	}
	for _, k := range remoteKeys {
		f := d.RemoteFiles[k]
		delete(d.RemoteFiles, k)
		nk := reroot(k)
		f.RelativePath = nk
		f.Name = getNameFromPath(nk)
		f.RealPathOfFile = realOf(nk)
		d.RemoteFiles[nk] = f
	}
	d.RemoteFilesLock.Unlock()

	d.Adm.Lock()
	var dirKeys []string
	for k := range d.AllDirMap {
		if strings.HasPrefix(k, oldPrefix) {
			dirKeys = append(dirKeys, k)
		}
	}
	for _, k := range dirKeys {
		sub := d.AllDirMap[k]
		delete(d.AllDirMap, k)
		nk := reroot(k)
		sub.RelativePath = nk
		sub.LocalDownloadFolder = realOf(nk)
		d.AllDirMap[nk] = sub
	}
	d.Adm.Unlock()
}

// localDirMove is one local directory rename, kept for the crossing check.
type localDirMove struct {
	oldPath string
	newPath string
	at      time.Time
}

// dirMoveWindow bounds how long a local move counts as concurrent with an
// incoming one. Crossing moves meet within network latency.
const dirMoveWindow = time.Minute

// RecordLocalDirMove notes a kernel-originated directory rename for the
// crossing check. Applied peer moves are never recorded.
func (d *Dir) RecordLocalDirMove(oldpath, newpath string) {
	r := d.Root
	if r == nil {
		return
	}
	r.dirMovesMu.Lock()
	now := time.Now()
	for i := 0; i < len(r.recentDirMoves); {
		if now.Sub(r.recentDirMoves[i].at) > dirMoveWindow {
			r.recentDirMoves = append(r.recentDirMoves[:i], r.recentDirMoves[i+1:]...)
		} else {
			i++
		}
	}
	r.recentDirMoves = append(r.recentDirMoves, localDirMove{oldPath: oldpath, newPath: newpath, at: now})
	r.dirMovesMu.Unlock()
}

// CrossingDirMove reports whether the incoming rename crosses a recent local
// one: mutual nesting or same source. Returns our move for the undo.
func (d *Dir) CrossingDirMove(inOld, inNew string) (bool, string, string) {
	r := d.Root
	if r == nil {
		return false, "", ""
	}
	r.dirMovesMu.Lock()
	defer r.dirMovesMu.Unlock()
	now := time.Now()
	for _, m := range r.recentDirMoves {
		if now.Sub(m.at) > dirMoveWindow {
			continue
		}
		if inOld == m.oldPath && inNew != m.newPath {
			return true, m.newPath, m.oldPath
		}
		if pathIsUnder(path.Dir(inNew), m.oldPath) && pathIsUnder(m.newPath, inOld) {
			return true, m.newPath, m.oldPath
		}
	}
	return false, "", ""
}

// ForgetLocalDirMove drops one recorded move after an undo.
func (d *Dir) ForgetLocalDirMove(newpath string) {
	r := d.Root
	if r == nil {
		return
	}
	r.dirMovesMu.Lock()
	for i := 0; i < len(r.recentDirMoves); i++ {
		if r.recentDirMoves[i].newPath == newpath {
			r.recentDirMoves = append(r.recentDirMoves[:i], r.recentDirMoves[i+1:]...)
			break
		}
	}
	r.dirMovesMu.Unlock()
}

// UndoLocalDirMove reverses a local directory move without an announce: the
// winner skipped our move, so there is nothing to undo on their side.
func (d *Dir) UndoLocalDirMove(movedTo, movedFrom string) error {
	realNew := filepath.Clean(filepath.Join(d.LocalDownloadFolder, movedTo))
	realOld := filepath.Clean(filepath.Join(d.LocalDownloadFolder, movedFrom))
	if err := os.MkdirAll(filepath.Dir(realOld), 0o755); err != nil {
		return err
	}
	if err := platRename(realNew, realOld); err != nil {
		return err
	}
	d.AfmLock.Lock()
	if f, ok := d.AllFileMap[movedTo]; ok {
		delete(d.AllFileMap, movedTo)
		f.RelativePath = movedFrom
		f.Name = getNameFromPath(movedFrom)
		f.RealPathOfFile = realOld
		d.AllFileMap[movedFrom] = f
	}
	d.AfmLock.Unlock()
	d.Adm.Lock()
	if sub, ok := d.AllDirMap[movedTo]; ok {
		delete(d.AllDirMap, movedTo)
		sub.RelativePath = movedFrom
		sub.LocalDownloadFolder = realOld
		d.AllDirMap[movedFrom] = sub
	}
	d.Adm.Unlock()
	d.RemoteFilesLock.Lock()
	if f, ok := d.RemoteFiles[movedTo]; ok {
		delete(d.RemoteFiles, movedTo)
		f.RelativePath = movedFrom
		f.Name = getNameFromPath(movedFrom)
		f.RealPathOfFile = realOld
		d.RemoteFiles[movedFrom] = f
	}
	d.RemoteFilesLock.Unlock()
	d.RekeyChildren(movedTo, movedFrom)
	d.ForgetLocalDirMove(movedTo)
	d.refreshDirStat(path.Dir(movedFrom))
	d.refreshDirStat(path.Dir(movedTo))
	return nil
}

// copyFileContents copies src to dst. Fallback for a failed preserve rename;
// O_EXCL because conflictNames guarantees a free name.
func copyFileContents(src, dst string) error {
	in, err := openFileShared(src, os.O_RDONLY, 0) // both paths are cache-internal
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := openFileShared(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// preserveLoserBytes moves the losing version to the conflict name: rename,
// on failure close handles and retry, then copy. On error the caller refuses.
func (d *Dir) preserveLoserBytes(logger *slog.Logger, relPath, realPath string) (string, string, error) {
	conflictRel, conflictReal := conflictNames(relPath, realPath)
	renErr := os.Rename(realPath, conflictReal)
	if renErr != nil && runtime.GOOS == "windows" {
		clean := filepath.Clean(realPath)
		d.OpenMapLock.Lock()
		for fh, entry := range d.OpenFileHandlers {
			entryPath := filepath.Clean(filepath.Join(d.LocalDownloadFolder, entry.File.RelativePath))
			if entryPath == clean {
				_ = platClose(entry.FD)
				delete(d.OpenFileHandlers, fh)
			}
		}
		d.OpenMapLock.Unlock()
		renErr = os.Rename(realPath, conflictReal)
	}
	if renErr != nil {
		if cpErr := copyFileContents(realPath, conflictReal); cpErr != nil {
			logger.Error("Conflict preserve failed on every route, refusing the acceptance",
				"path", relPath, "renameError", renErr, "copyError", cpErr)
			return "", "", fmt.Errorf("conflict preserve for %s: %w", relPath, renErr)
		}
		logger.Warn("Conflict preserve fell back to a byte copy", "path", relPath, "renameError", renErr)
	}
	return conflictRel, conflictReal, nil
}

// PreserveConflictSiblingForDelete preserves the local version before a peer
// delete that raced a local edit. On error the caller must refuse the delete.
func (d *Dir) PreserveConflictSiblingForDelete(logger *slog.Logger, path string) (string, error) {
	// Same lookup order as SwapWouldConflict.
	d.RemoteFilesLock.RLock()
	f := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	if f == nil {
		d.AfmLock.RLock()
		f = d.AllFileMap[path]
		d.AfmLock.RUnlock()
	}
	if f == nil || f.RealPathOfFile == "" {
		return "", nil
	}
	conflictRel, conflictReal, err := d.preserveLoserBytes(logger, path, f.RealPathOfFile)
	if err != nil {
		return "", err
	}
	_ = os.Remove(BitmapPath(f.RealPathOfFile))
	d.registerConflictCopy(logger, conflictRel, conflictReal)
	logger.Info("Peer delete raced a local edit: version preserved", "path", path, "conflict", conflictRel)
	return conflictRel, nil
}

// UnsyncedConflictSiblings returns the siblings this peer minted and still
// owns (LocalNewer): the set the connect path re-announces. {rel, real} pairs.
func (d *Dir) UnsyncedConflictSiblings() [][2]string {
	var out [][2]string
	d.AfmLock.RLock()
	for k, f := range d.AllFileMap {
		if f == nil || !strings.Contains(getNameFromPath(k), ".conflict-") || d.othersCopy(f) {
			continue
		}
		f.metaMu.Lock()
		mine := f.LocalNewer && f.IsLocalPresent
		f.metaMu.Unlock()
		if mine {
			out = append(out, [2]string{k, f.RealPathOfFile})
		}
	}
	d.AfmLock.RUnlock()
	return out
}

// registerConflictCopy makes a preserved version a normal local file: visible
// in the tree and announced, so both peers end with both versions.
func (d *Dir) registerConflictCopy(logger *slog.Logger, relPath, realPath string) {
	stgo, err := platLstat(realPath)
	if err != nil {
		logger.Warn("Conflict copy vanished before registration", "path", relPath, "error", err)
		return
	}
	st := new(winfuse.Stat_t)
	*st = stgo
	f := &File{
		logger:         logger,
		Name:           getNameFromPath(relPath),
		RelativePath:   relPath,
		RealPathOfFile: realPath,
		StreamProvider: d.OpenStreamProvider(),
		IsLocalPresent: true,
		LocalNewer:     true,
		stat:           st,
	}
	d.AfmLock.Lock()
	d.AllFileMap[relPath] = f
	d.AfmLock.Unlock()
	d.refreshDirStat(filepath.Dir(relPath))
	if d.hasOnLocalChange() {
		d.OnLocalChange(types.FileEvent{Path: relPath, Action: types.AddFile, Attr: types.StatToAttr(&stgo)})
	}
}

// HoldsPeersCopy reports whether path names a file the peer announced and this
// side has not written. A server must not serve that copy back to the peer when
// this side shares its own file of that name.
func (d *Dir) HoldsPeersCopy(path string) bool {
	d.RemoteFilesLock.RLock()
	rf, remote := d.RemoteFiles[path]
	d.RemoteFilesLock.RUnlock()
	if !remote || rf == nil {
		return false
	}
	rf.metaMu.RLock()
	defer rf.metaMu.RUnlock()
	return !rf.LocalNewer
}

func (d *Dir) AddRemoteFile(logger *slog.Logger, path string, name string, stat *winfuse.Stat_t) error {
	return d.AddRemoteFileWithBase(logger, path, name, stat, 0)
}

// AddRemoteFileWithBase is AddRemoteFile plus the announcement's declared base
// (see NotifyRequest.base_mtime_ns). Base 0 means unknown: plain LWW, never a
// conflict copy.
func (d *Dir) AddRemoteFileWithBase(logger *slog.Logger, path string, name string, stat *winfuse.Stat_t, baseMtimeNs int64) error {
	// Normalize to FUSE convention: paths must have leading "/".
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// d.logger.Info("FUSE remote-add", "path", path, "size", stat.Size)

	// A friend's name that folds onto another entry (its own other name, a
	// file of this side, or a folder in the path) would share that entry's
	// disk copy on a disk that ignores case: it stays out of the mount.
	if other, _ := d.caseClash(path, ""); other != "" {
		d.noteCaseClash(path, other)
		return nil
	}
	defer d.caseUnclaim(path)

	// A peer edit of a local file must update the object local reads use.
	// A parallel entry makes reads serve the stale local copy forever.
	d.AfmLock.RLock()
	local, hasLocal := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	local, hasLocal, err := d.adoptForAnnounce(path, local, hasLocal, stat)
	if err != nil {
		logger.Error("Another friend's copy could not be moved aside, so this file stays out", "path", path, "error", err)
		return err
	}

	d.RemoteFilesLock.Lock()
	if _, ok := d.RemoteFiles[path]; !ok && hasLocal {
		d.RemoteFiles[path] = local
	}

	if existing, ok := d.RemoteFiles[path]; ok {
		// Snapshot stat fields under metaMu: Getattr mutates existing.stat in
		// place under the same lock (map lock first, metaMu innermost).
		existing.metaMu.Lock()
		oldSize := existing.stat.Size
		announceAfterFill := existing.AnnounceAfterFill
		existing.metaMu.Unlock()
		sizeChanged := oldSize != stat.Size
		// Copy the size before `existing.stat = stat` aliases it: Getattr
		// mutates existing.stat under metaMu, so later size reads use this
		// copy, never stat.Size.
		newSize := stat.Size

		// Reject stale ADD_FILE only when the incoming mtime is older than
		// what we already have. A debounced notification for a temp file can
		// arrive AFTER a RENAME set the correct size (git index-pack appends
		// 20 bytes between write and rename). But we cannot reject based on
		// size alone: git's HEAD goes from 25 bytes (.invalid placeholder)
		// to 21 bytes (ref: refs/heads/main), so smaller size can be correct.
		incomingMtime := stat.Mtim.Sec*1e9 + stat.Mtim.Nsec
		verdict := d.judge(existing, incomingMtime, baseMtimeNs)
		existingMtime, wasLocalNewer, accepted, conflict := verdict.held, verdict.own, verdict.wins, verdict.conflict
		if fuseOpLog {
			d.logger.Debug("oplog conflict predicate", "path", path, "accepted", accepted,
				"wasLocalNewer", wasLocalNewer, "base", baseMtimeNs, "identity", existingMtime, "conflict", conflict)
		}
		if accepted && d.hasOnLocalChange() {
			// A queued announce for this path describes the replaced content.
			// Its flush-time attr refresh would stamp the PEER'S bytes with a
			// fresh local mtime and bounce them back as a newer edit.
			d.OnLocalChange(types.FileEvent{Path: path, Action: types.CancelPendingNotify})
		}
		existing.metaMu.Lock()
		prevRemoteMtime := existing.RemoteMtimeNs
		if incomingMtime > existing.RemoteMtimeNs {
			existing.RemoteMtimeNs = incomingMtime
		}
		existing.metaMu.Unlock()
		if fuseOpLog {
			d.logger.Debug("oplog AddRemoteFile existing", "path", path, "sizeChanged", sizeChanged,
				"incomingMtime", incomingMtime, "existingMtime", existingMtime)
		}
		existing.metaMu.Lock()
		bmSnap := existing.Bitmap
		existing.metaMu.Unlock()
		if announceAfterFill && !accepted && bmSnap != nil && !bmSnap.IsComplete() && !existing.fillActive.Load() {
			// An edit restored from the sidecar waits for its fill: the
			// peer's announce of the version it started from says the bytes
			// are fetchable again (CHUNK-LEDGER-DESIGN.md 3.3).
			d.startPrefetch(logger, existing, path)
		}
		if sizeChanged && stat.Size < oldSize && bmSnap != nil && bmSnap.Have() > 0 && incomingMtime < existingMtime {
			d.RemoteFilesLock.Unlock()
			return nil
		}
		// The announcement is older than a local write: keep local authority.
		if !accepted && wasLocalNewer {
			d.RemoteFilesLock.Unlock()
			return nil
		}

		// Preserve the loser before the winner clobbers it. A failed preserve
		// refuses the acceptance and rolls back, never silent last-writer-wins.
		var conflictRel, conflictReal string
		if conflict && existing.RealPathOfFile != "" {
			if bmSnap != nil && !bmSnap.IsComplete() {
				// The losing edit was made into a copy with chunks never
				// fetched (A6): the copy keeps the holes. The fill could
				// not complete before the peer's version landed.
				logger.Warn("Conflict copy is incomplete: chunks never fetched", "path", path,
					"missing", bmSnap.Total()-bmSnap.Have(), "of", bmSnap.Total())
			}
			var pErr error
			conflictRel, conflictReal, pErr = d.preserveLoserBytes(logger, path, existing.RealPathOfFile)
			if pErr != nil {
				existing.metaMu.Lock()
				if existing.RemoteMtimeNs == incomingMtime {
					existing.RemoteMtimeNs = prevRemoteMtime
				}
				existing.metaMu.Unlock()
				d.RemoteFilesLock.Unlock()
				return pErr
			}
			_ = os.Remove(BitmapPath(existing.RealPathOfFile))
			if cf, cErr := openFileShared(existing.RealPathOfFile, os.O_CREATE|os.O_WRONLY, 0o644); cErr == nil {
				_ = cf.Truncate(newSize)
				_ = cf.Close()
			}
			logger.Info("Concurrent edit: local version preserved", "path", path, "conflict", conflictRel)
		}

		existing.metaMu.Lock()
		if accepted {
			existing.endEditLocked()
		}
		existing.stat = stat
		captureOriginMeta(existing, stat)
		existing.metaMu.Unlock()

		if sizeChanged {
			// Size changed: cancel old prefetch, reset bitmap, re-download.
			existing.metaMu.Lock()
			existing.NotLocalSynced = true
			existing.metaMu.Unlock()
			existing.Download.Reset(uint64(newSize))
			existing.StopFill()
			// Capture the pre-reset bitmap (hashes to compare) before swapping it,
			// and the fresh live bitmap reads will now use, for async reconcile.
			// Swap under metaMu: Release reads the pointer under the same lock.
			existing.metaMu.Lock()
			oldBitmap := existing.Bitmap
			existing.Bitmap = NewChunkBitmap(newSize)
			existing.Ledger = nil // a new version: the records of the old one are moot
			newBitmap := existing.Bitmap
			existing.metaMu.Unlock()
			// The bytes the edit replaced are on this disk: in place (the
			// truncate below keeps the common prefix) or, after a conflict,
			// at the sibling name. Reconcile proves chunks against them when
			// the old bitmap carries no fingerprints (an author's own file).
			seed := existing.RealPathOfFile
			if conflictRel != "" {
				oldBitmap = nil
				seed = conflictReal
			}
			d.RemoteFilesLock.Unlock()

			// The snapshot, not stat.Size: stat is now aliased to existing.stat, which
			// Getattr may be mutating now that RemoteFilesLock is released.
			existing.sizeCopy(newBitmap, newSize)
			// That preserved the common prefix, so cached prefix bytes still match
			// their stored hashes: re-mark the proven-unchanged chunks present async.
			d.maybeReconcileEdit(path, existing, oldBitmap, newBitmap, oldSize, newSize, seed)

			d.AfmLock.Lock()
			d.AllFileMap[path] = existing
			d.AfmLock.Unlock()
			// Metadata-only on announce. Read streams chunks on-demand; prefetch
			// (if enabled) starts when the file is Opened.
		} else {
			// Same size. By default keep the cache: a duplicate or stale
			// ADD_FILE re-announce must not destroy a completed prefetch. But a
			// genuine in-place edit keeps the byte length while advancing mtime
			// (live collab: "version-one" -> "version-two-x"). When the incoming
			// mtime is newer, the content changed under us — reset the bitmap +
			// cancel any in-flight prefetch so reads re-fetch the new bytes
			// on-demand, mirroring EditRemoteFile. Without this, a peer that
			// already fully cached the file keeps serving stale content.
			var oldBitmap, newBitmap *ChunkBitmap
			var seed string
			if fuseOpLog {
				d.logger.Debug("oplog same-size verdict", "path", path, "reset", incomingMtime > existingMtime)
			}
			switch {
			case incomingMtime > existingMtime:
				existing.metaMu.Lock()
				existing.NotLocalSynced = true
				existing.metaMu.Unlock()
				existing.Download.Reset(uint64(newSize))
				existing.StopFill()
				// In-place edit: same byte length, cache left intact, so prefix bytes
				// still match their stored hashes. Capture for async reconcile.
				existing.metaMu.Lock()
				oldBitmap = existing.Bitmap
				existing.Bitmap = NewChunkBitmap(newSize)
				existing.Ledger = nil // a new version: the records of the old one are moot
				newBitmap = existing.Bitmap
				existing.metaMu.Unlock()
				seed = existing.RealPathOfFile
				if conflictRel != "" {
					oldBitmap = nil
					seed = conflictReal
				}
			case bmSnap != nil && !bmSnap.IsComplete():
				// Same mtime, still incomplete — keep fetching the rest on-demand.
				existing.metaMu.Lock()
				if existing.Bitmap == bmSnap { // not emptied by a program meanwhile
					existing.NotLocalSynced = true
				}
				existing.metaMu.Unlock()
			case bmSnap == nil && (!wasLocalNewer || accepted):
				// The entry was registered from the cache copy on disk (a stat or
				// open before this announce, after a daemon restart) and has no
				// bitmap. Reads of such an entry stream every block and can never
				// mark it: each read re-fetched 16 MiB, a 21 MB clip cost 386 MiB
				// to decode. Attach one, resumed from a sidecar when present; the
				// copy's bytes are fetched once more and cached from then on. A
				// local write that outranked the announce keeps its authority.
				bm := NewChunkBitmap(newSize)
				if bm != nil && existing.RealPathOfFile != "" {
					if loaded, loadErr := LoadChunkBitmap(BitmapPath(existing.RealPathOfFile), newSize); loadErr == nil {
						bm = loaded
					}
				}
				if bm != nil {
					existing.metaMu.Lock()
					if existing.Bitmap == nil && !existing.LocalNewer { // not saved here meanwhile
						existing.Bitmap = bm
						existing.NotLocalSynced = !bm.IsComplete()
					}
					existing.metaMu.Unlock()
				}
			}
			d.RemoteFilesLock.Unlock()
			// No-op unless the in-place reset branch above ran (oldBitmap stays nil for
			// the same-mtime keep-cache path); then re-mark unchanged chunks present.
			// Same size here, so old==new==newSize (the unaliased snapshot, not
			// existing.stat which Getattr may now be mutating).
			d.maybeReconcileEdit(path, existing, oldBitmap, newBitmap, newSize, newSize, seed)
			d.AfmLock.Lock()
			d.AllFileMap[path] = existing
			d.AfmLock.Unlock()
		}
		if conflictRel != "" {
			d.registerConflictCopy(logger, conflictRel, conflictReal)
		}
		if sizeChanged || incomingMtime > existingMtime {
			// The bitmap was reset: the kernel may still hold the old bytes.
			d.invalidateKernelCache(path)
		}
		return nil
	}

	// Auto-create parent directories in the FUSE tree if they don't exist.
	// This handles files from no-FUSE peers (mobile AddFileAs) that send
	// ADD_FILE for "go-fp/examples/client/client.go" without prior ADD_DIR.
	parentDir := filepath.Dir(path)
	if parentDir != "/" && parentDir != "." {
		d.Adm.Lock()
		if _, exists := d.AllDirMap[parentDir]; !exists {
			d.Adm.Unlock()
			// The file's own case check covered its parent folders, and
			// RemoteFilesLock is held here: no second check.
			d.mkdirInternal(parentDir, 0755, false)
		} else {
			d.Adm.Unlock()
		}
	}

	f := &File{
		logger:         d.logger,
		stat:           stat,
		RelativePath:   path,
		IsLocalPresent: false,
		Name:           name,
		NotLocalSynced: true,
		StreamProvider: d.OpenStreamProvider(),
		RealPathOfFile: filepath.Clean(filepath.Join(d.RealPathOfFile, path)),
		Bitmap:         NewChunkBitmap(stat.Size),
		RemoteMtimeNs:  stat.Mtim.Sec*1e9 + stat.Mtim.Nsec,
	}
	if now := d.friendNow.Load(); now != nil {
		f.friend = *now
	}
	captureOriginMeta(f, stat)
	d.RemoteFiles[path] = f
	d.RemoteFilesLock.Unlock()
	// Metadata-only on announce: registered with metadata + bitmap +
	// NotLocalSynced=true above. Read streams chunks on-demand; prefetch (if
	// enabled) starts when the file is Opened.
	if canon := conflictCanonical(path); canon != "" {
		// The peer's version of a file this peer holds: seed the sibling's
		// copy from the canonical, so a read of it fetches only what differs.
		d.seedSiblingFromCanonical(canon, f, stat.Size)
	}
	return nil
}

// startPrefetch pre-allocates the local cache file and launches a background
// goroutine that downloads the file using push-based StreamFile RPC.
func (d *Dir) startPrefetch(logger *slog.Logger, f *File, path string) {
	f.metaMu.RLock()
	bitmap, gone := f.Bitmap, f.localGone
	f.metaMu.RUnlock()
	if bitmap == nil || gone {
		return
	}

	realPath := f.RealPathOfFile
	fileSize := bitmap.FileSize()

	// Resume from a persisted sidecar, only into a bitmap that holds nothing
	// yet: a live bitmap has the chunks a read or a write landed since the
	// last flush, and a sidecar older than those would send the fill over an
	// app's fresh write. A v2 sidecar names the version its bytes came from;
	// one for another version is left to the hash reconcile.
	bmPath := BitmapPath(realPath)
	if info, err := os.Stat(realPath); err == nil && info.Size() == fileSize && bitmap.Have() == 0 {
		if bm, meta, loadErr := LoadSidecar(bmPath, fileSize); loadErr == nil {
			f.metaMu.Lock()
			if f.Bitmap == bitmap && (meta == nil || meta.HeldStamp == 0 || meta.HeldStamp == f.RemoteMtimeNs) {
				f.Bitmap, bitmap = bm, bm
				f.restoreSidecarMetaLocked(meta)
			}
			f.metaMu.Unlock()
		}
	}

	if bitmap.IsComplete() {
		os.Remove(bmPath)
		f.metaMu.Lock()
		if f.Bitmap == bitmap {
			f.NotLocalSynced = false
		}
		f.metaMu.Unlock()
		return
	}

	// Create cache file (empty). Pre-allocation to full size is deferred to
	// prefetchFile or OpenEx to avoid leaving zero-filled files when the
	// prefetch queue is full and the session closes before download starts.
	if err := os.MkdirAll(filepath.Dir(realPath), 0o750); err != nil {
		logger.Warn("Prefetch: failed to create dirs", "path", realPath, "error", err)
	}
	if _, statErr := os.Stat(realPath); os.IsNotExist(statErr) { // #nosec G304
		// Snapshot the mode off f.stat under metaMu (Getattr mutates the struct in
		// place); do NOT hold metaMu across the os.OpenFile below.
		fileMode := os.FileMode(0644)
		f.metaMu.RLock()
		if f.stat != nil {
			fileMode = os.FileMode(f.stat.Mode & 0o777)
		}
		f.metaMu.RUnlock()
		if fileMode == 0 {
			fileMode = 0644
		}
		lf, createErr := openFileShared(realPath, os.O_CREATE|os.O_WRONLY, fileMode)
		if createErr != nil {
			logger.Warn("Prefetch: failed to create cache file", "path", realPath, "error", createErr)
			return
		}
		lf.Close()
	}

	if d.OpenStreamProvider() == nil {
		// No session yet (a write right after a restart): the fill cannot
		// start, and a cancel left behind would stop the announce path from
		// resuming it when the peer's announce arrives.
		logger.Debug("Prefetch: no stream provider yet, the announce resumes the fill", "path", path)
		return
	}
	if !f.fillActive.CompareAndSwap(false, true) {
		return // another caller started one
	}
	ctx, cancel := context.WithCancel(d.Ctx())
	f.metaMu.Lock()
	f.PrefetchCancel = cancel
	f.metaMu.Unlock()

	go d.prefetchFile(ctx, logger, f, path, realPath)
}

// StopFill ends the background fill of f, if one runs.
func (f *File) StopFill() {
	f.metaMu.Lock()
	cancel := f.PrefetchCancel
	f.PrefetchCancel = nil
	f.metaMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// openCopy opens f's copy on disk for the bytes of version bm, at its full
// length. Checked and opened under one hold, like landChunk: a file that a
// program emptied, cut, deleted or replaced meanwhile keeps its length.
func (f *File) openCopy(realPath string, bm *ChunkBitmap) (*os.File, error) {
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	if f.Bitmap != bm || f.localGone {
		return nil, errCopyChanged
	}
	mode := uint32(0o644)
	if f.stat != nil && f.stat.Mode&0o777 != 0 {
		mode = f.stat.Mode & 0o777
	}
	fd, err := openCacheFD(realPath, syscall.O_CREAT|syscall.O_WRONLY, mode)
	if err != nil {
		return nil, err
	}
	lf := os.NewFile(uintptr(fd), realPath)
	if info, statErr := lf.Stat(); statErr == nil && info.Size() < bm.FileSize() {
		_ = lf.Truncate(bm.FileSize())
	}
	return lf, nil
}

// sizeCopy gives f's copy on disk the length of the friend's new version bm. A
// smaller version kept the old tail: the fetch wrote the new bytes over the old ones
// and reads served both ("sphere(3);4]);", 4 Oct). The disk size counts, not the stat:
// a stale stat must not skip it. A file that a program saved, replaced or deleted
// meanwhile keeps its own length.
func (f *File) sizeCopy(bm *ChunkBitmap, size int64) {
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	if f.RealPathOfFile == "" || f.Bitmap != bm || f.LocalNewer || f.localGone {
		return
	}
	info, err := os.Stat(f.RealPathOfFile)
	if err != nil || info.Size() == size {
		return
	}
	if err := os.Truncate(f.RealPathOfFile, size); err != nil {
		f.logger.Warn("Failed to truncate cache file to new size", "path", f.RealPathOfFile, "size", size, "error", err)
	}
}

// prefetchFile uses the push-based StreamFile RPC to download the entire file.
// The server pushes all chunks sequentially without per-chunk round-trips.
// Bitmap coordination with on-demand FUSE Read is unchanged.
func (d *Dir) prefetchFile(ctx context.Context, logger *slog.Logger, f *File, path string, realPath string) {
	f.metaMu.RLock() // an edit swaps the bitmap under metaMu; the fill works on this one
	bitmap := f.Bitmap
	f.metaMu.RUnlock()
	defer func() {
		f.fillActive.Store(false)
		// A cut ended this fill: the edit still waits for the chunks that stay.
		f.metaMu.RLock()
		again := f.AnnounceAfterFill && f.Bitmap != bitmap && writeNeedsFillLocked(f)
		f.metaMu.RUnlock()
		if again && ctx.Err() == nil {
			d.startPrefetch(logger, f, path)
		}
	}()
	if bitmap == nil {
		return
	}

	// Acquire prefetch semaphore — limits concurrent downloads to prevent
	// overwhelming the gRPC connection during large clones (600+ files).
	sem := d.Root.PrefetchSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			return
		}
	}

	logger = logger.With("prefetch", path)

	if !d.fetchAllowed() {
		logger.Warn("Prefetch: save folder disk is almost full, not started")
		return
	}
	fsp := d.OpenStreamProvider()
	if fsp == nil {
		logger.Warn("Prefetch: no stream provider available")
		return
	}

	// Resume from the first missing chunk instead of offset 0.
	startChunk := bitmap.NextMissing(0)
	if startChunk < 0 {
		return
	}
	startOffset := uint64(startChunk) * uint64(bitmap.ChunkSizeBytes())

	// The fill stops a push early when the rest of the file is present, or
	// starts a new one past a long present run; no push outlives the fill.
	var push fillPush
	defer push.close()
	receiver, err := push.open(ctx, fsp, path, startOffset)
	if err != nil {
		logger.Warn("Prefetch: failed to start StreamFile", "error", err)
		f.flushSidecar()
		return
	}
	// From here the push brings every missing chunk in order: read-ahead
	// stands aside where the fill gets there first (fillWillBring), or both
	// fetch the same bytes.
	f.fillHead.Store(int64(startOffset))
	f.fillStreaming.Store(true)
	defer f.fillStreaming.Store(false)

	lf, err := f.openCopy(realPath, bitmap)
	if errors.Is(err, errCopyChanged) {
		return
	}
	if err != nil {
		logger.Warn("Prefetch: failed to open local file", "error", err)
		return
	}
	f.beginDiskWriter()
	// Close and handle rename-on-complete (git .lock -> final path race fix).
	defer func() {
		mine, _ := lf.Stat()
		lf.Close()
		finalPath := realPath
		if bitmap.IsComplete() {
			d.RemoteFilesLock.RLock()
			currentDiskPath := f.RealPathOfFile
			d.RemoteFilesLock.RUnlock()
			if currentDiskPath != realPath {
				// A rename here took the file along, and by now the old name
				// can be another file's: a program that keeps a backup and
				// saves anew lost what it saved to this move.
				at, statErr := os.Stat(realPath)
				if statErr != nil || !os.SameFile(mine, at) {
					finalPath = currentDiskPath
				} else if mkErr := os.MkdirAll(filepath.Dir(currentDiskPath), 0o755); mkErr != nil {
					logger.Warn("Prefetch: failed to create dirs for renamed path",
						"path", currentDiskPath, "error", mkErr)
				} else if rnErr := os.Rename(realPath, currentDiskPath); rnErr != nil {
					logger.Warn("Prefetch: atomic rename failed",
						"from", realPath, "to", currentDiskPath, "error", rnErr)
				} else {
					finalPath = currentDiskPath
				}
			}
		}
		// Prefetch's writer is done, lf closed, file at its final path. The
		// last writer standing applies the origin metadata (endDiskWriter):
		// the on-demand cacheFD can still be landing bytes, and an apply
		// before its final write would get restamped.
		f.endDiskWriter(d, finalPath)
	}()

	heldStamped := false
	cs := int64(bitmap.ChunkSizeBytes())
	for {
		select {
		case <-ctx.Done():
			// logger.Info("Prefetch cancelled", "progress", bitmap.Progress())
			f.flushSidecar()
			return
		default:
		}

		data, offset, _, recvErr := receiver.Recv()
		if recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				break // Stream complete.
			}
			logger.Warn("Prefetch: recv failed", "error", recvErr)
			f.flushSidecar()
			break
		}

		f.WireBytes.Add(uint64(len(data)))
		f.fillHead.Store(int64(offset) + int64(len(data)))
		// Land chunk by chunk, skipping chunks already present: an on-demand
		// read got them, or a local write holds them (fillForWrite), and
		// a block written whole would put the peer's bytes over the app's.
		written, writeErr := f.markCached(lf, bitmap, data, int64(offset), bitmap.FileSize())
		// Every fill message, at debug: what it moved and what it landed (a
		// byte census of a run).
		logger.Debug("fill message", "start", offset, "len", len(data), "written", written)
		if errors.Is(writeErr, errCopyChanged) {
			return
		}
		if writeErr != nil {
			logger.Warn("Prefetch: write failed", "offset", offset, "error", writeErr)
			continue
		}
		if written > 0 {
			if !heldStamped {
				heldStamped = true
				// First landed prefetch bytes: this peer now holds (part of)
				// the announced version (session-base rule, model v3).
				f.metaMu.Lock()
				if f.RemoteMtimeNs > f.HeldMtimeNs {
					f.HeldMtimeNs = f.RemoteMtimeNs
				}
				f.metaMu.Unlock()
			}
			f.Download.UpdateProgress(int64(offset), written)
		}

		// The push sends every byte to EOF, but only the holes are needed. With
		// no hole past it the fill is done; with the next hole beyond a push's
		// flight, a new push starts there.
		at := int64(offset) + int64(len(data))
		next := bitmap.NextMissing(int(at / cs))
		if next < 0 {
			break
		}
		if hole := int64(next) * cs; hole-at > fillSkipMin {
			r, rerr := push.open(ctx, fsp, path, uint64(hole))
			if rerr != nil {
				logger.Warn("Prefetch: failed to restart StreamFile", "offset", hole, "error", rerr)
				f.flushSidecar()
				break
			}
			receiver = r
			f.fillHead.Store(hole)
		}
	}

	if bitmap.IsComplete() {
		// logger.Info("Prefetch complete — all chunks downloaded", "fileSize", bitmap.FileSize())
		f.metaMu.Lock()
		if f.Bitmap != bitmap { // cut, emptied or a newer version since the last chunk
			f.metaMu.Unlock()
			return
		}
		f.NotLocalSynced = false
		announce := f.AnnounceAfterFill
		f.metaMu.Unlock()
		if announce {
			_ = lf.Sync() // the announced bytes are on disk before the peer hears of them
		}
		os.Remove(BitmapPath(realPath))
		if announce && d.hasOnLocalChange() {
			// The edit Release could not announce: its holes are filled now.
			if stgo, statErr := platLstat(realPath); statErr == nil {
				d.announceLocalEdit(f, path, stgo)
			}
		}
	} else {
		// logger.Info("Prefetch finished with gaps", "progress", bitmap.Progress())
		f.flushSidecar()
	}
}

// fillPush is a whole-file fill's StreamFile push in use, and the cancel that
// stops it.
type fillPush struct{ stop context.CancelFunc }

// open stops the push in use, if any, and starts one at offset.
func (p *fillPush) open(ctx context.Context, fsp types.FileStreamProvider, path string, offset uint64) (types.StreamFileReceiver, error) {
	p.close()
	sctx, cancel := context.WithCancel(ctx)
	r, err := fsp.StreamFile(sctx, path, offset)
	if err != nil {
		cancel()
		return nil, err
	}
	p.stop = cancel
	return r, nil
}

// close stops the push in use.
func (p *fillPush) close() {
	if p.stop != nil {
		p.stop()
		p.stop = nil
	}
}

func (d *Dir) EditRemoteFile(logger *slog.Logger, path string, name string, stat *winfuse.Stat_t) error {
	return d.EditRemoteFileWithBase(logger, path, name, stat, 0)
}

// EditRemoteFileWithBase is EditRemoteFile plus the announcement's declared
// base (see NotifyRequest.base_mtime_ns). Base 0 means unknown: plain LWW,
// never a conflict copy.
func (d *Dir) EditRemoteFileWithBase(logger *slog.Logger, path string, name string, stat *winfuse.Stat_t, baseMtimeNs int64) error {
	// Normalize to FUSE convention: paths must have leading "/".
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// d.logger.Info("FUSE remote-edit", "path", path, "size", stat.Size)

	// As in AddRemoteFileWithBase: a name that folds onto another entry stays
	// out.
	if other, _ := d.caseClash(path, ""); other != "" {
		d.noteCaseClash(path, other)
		return nil
	}
	defer d.caseUnclaim(path)

	// A peer edit of a local file must update the object local reads use
	// (same adoption as AddRemoteFileWithBase).
	d.AfmLock.RLock()
	local, hasLocal := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	local, hasLocal, err := d.adoptForAnnounce(path, local, hasLocal, stat)
	if err != nil {
		logger.Error("Another friend's copy could not be moved aside, so this file stays out", "path", path, "error", err)
		return err
	}

	d.RemoteFilesLock.Lock()
	if _, ok := d.RemoteFiles[path]; !ok && hasLocal {
		d.RemoteFiles[path] = local
	}

	f, ok := d.RemoteFiles[path]
	if !ok {
		// LOCAL file edited by remote peer - add to RemoteFiles so we fetch updated version
		// logger.Info("Local file edited by remote, marking for sync", "path", path, "mtime", stat.Mtim.Time())
		newFile := &File{
			logger:         d.logger,
			stat:           stat,
			RelativePath:   path,
			IsLocalPresent: true,
			Name:           name,
			NotLocalSynced: true,
			StreamProvider: d.OpenStreamProvider(),
			RealPathOfFile: filepath.Clean(filepath.Join(d.RealPathOfFile, path)),
			Bitmap:         NewChunkBitmap(stat.Size),
			RemoteMtimeNs:  stat.Mtim.Sec*1e9 + stat.Mtim.Nsec,
		}
		if now := d.friendNow.Load(); now != nil {
			newFile.friend = *now
		}
		captureOriginMeta(newFile, stat)
		d.RemoteFiles[path] = newFile
		d.RemoteFilesLock.Unlock()
		// Ensure AllFileMap points to the same object so OpenEx sees correct state.
		d.AfmLock.Lock()
		d.AllFileMap[path] = newFile
		d.AfmLock.Unlock()
		// Metadata-only — the edited content is fetched on-demand on the next
		// read (or prefetched on Open). Keeps live collab lightweight.
		d.invalidateKernelCache(path)
		return nil
	}

	// Snapshot under metaMu: Getattr mutates f.stat in place under the same lock.
	f.metaMu.Lock()
	oldSize := f.stat.Size
	f.metaMu.Unlock()
	incomingEditMtime := stat.Mtim.Sec*1e9 + stat.Mtim.Nsec
	verdict := d.judge(f, incomingEditMtime, baseMtimeNs)
	conflict := verdict.conflict
	// An equal stamp on a clean copy is taken too: an edit says that the content
	// changed.
	if !verdict.wins && (verdict.own || incomingEditMtime != verdict.held) {
		d.RemoteFilesLock.Unlock()
		return syscall.ECANCELED
	}
	if fuseOpLog {
		d.logger.Debug("oplog conflict predicate (edit)", "path", path,
			"wasLocalNewer", verdict.own, "base", baseMtimeNs, "identity", verdict.held, "conflict", conflict)
	}
	if d.hasOnLocalChange() {
		// A queued announce for this path describes the replaced content. Its
		// flush-time attr refresh would stamp the PEER'S bytes with a fresh
		// local mtime and bounce them back as a newer edit.
		d.OnLocalChange(types.FileEvent{Path: path, Action: types.CancelPendingNotify})
	}
	f.metaMu.Lock()
	prevRemoteMtime := f.RemoteMtimeNs
	if incomingEditMtime > f.RemoteMtimeNs {
		f.RemoteMtimeNs = incomingEditMtime
	}
	f.metaMu.Unlock()

	// Snapshot sizes as unaliased locals before f.stat = stat: afterwards f.stat is
	// the same struct Getattr may mutate, so reading it post-unlock would race.
	newSize := stat.Size

	// Preserve the loser before the winner clobbers it. A failed preserve
	// refuses the acceptance and rolls back, never silent last-writer-wins.
	var conflictRel, conflictReal string
	if conflict && f.RealPathOfFile != "" {
		var pErr error
		conflictRel, conflictReal, pErr = d.preserveLoserBytes(logger, path, f.RealPathOfFile)
		if pErr != nil {
			f.metaMu.Lock()
			if f.RemoteMtimeNs == incomingEditMtime {
				f.RemoteMtimeNs = prevRemoteMtime
			}
			f.metaMu.Unlock()
			d.RemoteFilesLock.Unlock()
			return pErr
		}
		_ = os.Remove(BitmapPath(f.RealPathOfFile))
		if cf, cErr := openFileShared(f.RealPathOfFile, os.O_CREATE|os.O_WRONLY, 0o644); cErr == nil {
			_ = cf.Truncate(newSize)
			_ = cf.Close()
		}
		logger.Info("Concurrent edit: local version preserved", "path", path, "conflict", conflictRel)
	}

	// logger.Info("Remote file edited", "path", path, "mtime", stat.Mtim.Time())
	// Content changed: mark unsynced and reset bitmap + cancel prefetch so reads
	// re-fetch on-demand. The field stores go under metaMu (innermost); the
	// PrefetchCancel/Download/Bitmap resets stay outside it.
	f.metaMu.Lock()
	f.stat = stat
	captureOriginMeta(f, stat)
	f.endEditLocked()
	f.NotLocalSynced = true // Re-fetch the edited bytes on the next read.
	f.metaMu.Unlock()

	f.Download.Reset(uint64(stat.Size))
	f.StopFill()
	// Capture the pre-reset bitmap (hashes to compare) and the fresh live bitmap;
	// the truncate below keeps the common prefix, so its bytes still match their hashes.
	f.metaMu.Lock()
	oldBitmap := f.Bitmap
	f.Bitmap = NewChunkBitmap(stat.Size)
	f.Ledger = nil // a new version: the records of the old one are moot
	newBitmap := f.Bitmap
	f.metaMu.Unlock()
	// The replaced bytes are on this disk, in place or at the sibling name
	// after a conflict: reconcile proves chunks against them when the old
	// bitmap carries no fingerprints.
	seed := f.RealPathOfFile
	if conflictRel != "" {
		oldBitmap = nil
		seed = conflictReal
	}
	d.RemoteFilesLock.Unlock()
	f.sizeCopy(newBitmap, newSize)
	// Re-mark the proven-unchanged chunks present in the background (full reset stands
	// on any failure or ineligibility).
	d.maybeReconcileEdit(path, f, oldBitmap, newBitmap, oldSize, newSize, seed)
	d.AfmLock.Lock()
	d.AllFileMap[path] = f
	d.AfmLock.Unlock()
	if conflictRel != "" {
		d.registerConflictCopy(logger, conflictRel, conflictReal)
	}
	d.invalidateKernelCache(path)
	return nil
}
