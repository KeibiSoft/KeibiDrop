//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package filesystem

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

type FS struct {
	logger *slog.Logger

	OnLocalChange      func(event types.FileEvent)
	OpenStreamProvider func() types.FileStreamProvider
	// OnSlowFetch fires when one demand fetch held a reader for longer than
	// SlowFetchNotice. The session decides what that means for its link.
	OnSlowFetch func(waited time.Duration)
	// LinkRTT is the session's round-trip time, 0 while unknown. The warm
	// batch scales its heads by it (warm_siblings.go).
	LinkRTT func() time.Duration
	// LaneGen is the session's lane generation: it changes when a lane comes
	// up or goes down, and an open pool moves to the current lanes on its next
	// read.
	LaneGen *atomic.Uint64
	// OnLowDisk fires once per crossing when the save folder's disk drops under
	// LowDiskFloor (low true) or has space again (low false).
	OnLowDisk func(low bool, free uint64)
	// OnCaseClash fires once per name that stays out of the mount because an
	// entry differs from it only by case and the save folder ignores case.
	OnCaseClash func(path, existing string)

	// Collab sync options (set from env before Mount).
	PrefetchOnOpen    bool   // If true, Open() fetches the whole file and writes it to local disk.
	PrefetchAutoMB    int    // Files at or above this many MB prefetch on open (0=off; PrefetchOnOpen forces any size).
	ReadAheadWindowMB int    // MB cap for predictive sequential read-ahead (0=off). Each Dir converts it to blocks.
	PushOnWrite       bool   // If true, Write() pushes deltas to the peer asynchronously.
	AutoCache         bool   // If true (live_collab), add macFUSE auto_cache so a peer's same-size in-place edit shows live. Costs mmap-write integrity (git) on macOS; no-op on Linux/Windows.
	OnRootReady       func() // Runs inside Mount once the root exists, before FUSE serves it. The daemon folds pre-mount announces into the tree here.
	MountReadOnly     bool   // If true, every mutating FUSE op returns EROFS. Peer updates still apply.
	PreserveMetadata  bool   // If true, apply the origin's mode and times to files saved on disk when their content completes.

	// TieBreakPeerWins: on an exact stamp tie with a dirty local write the
	// peer wins. Set from the fingerprint order at each handshake.
	TieBreakPeerWins atomic.Bool

	// host and root are published by Mount and cleared by Unmount while other
	// goroutines (Run, teardown, gRPC handlers) read them, so access is atomic.
	host atomic.Pointer[winfuse.FileSystemHost]
	root atomic.Pointer[Dir]
	// hostDone closes when that host's FUSE loop returns.
	hostDone atomic.Pointer[chan struct{}]

	// refresher tells the file manager about peer changes while mounted.
	refresher atomic.Pointer[fileManagerRefresher]

	// ctxMu guards ctx/cancel. CancelInFlight and ClearFiles rebuild the pair
	// from RPC and teardown goroutines while Mount and Unmount read it. Never
	// hold ctxMu across a blocking call.
	ctxMu  sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc

	mountPoint string

	// cacheOwnerFP is the actual fingerprint of the peer whose files are
	// cached/shown. A connection to a different peer drops the cache first, so
	// one peer's artifacts never leak to the next. The same peer on reconnect
	// or resume keeps the cache: no re-fetch, files still there.
	cacheOwnerFP string
	// cacheOwner is that peer's tag, which its copies on disk carry.
	cacheOwner   FriendTag
	cacheOwnerMu sync.Mutex
}

// NewBareRoot builds a minimal root over saveDir: the one unit-test scaffold
// for every package. testkit cannot host it (import cycle via its users).
func NewBareRoot(saveDir string) *Dir {
	d := &Dir{
		RelativePath:        "/",
		RealPathOfFile:      saveDir,
		LocalDownloadFolder: saveDir,
		IsLocalPresent:      true,
		OpenMapLock:         sync.RWMutex{},
		OpenFileHandlers:    make(map[uint64]*HandleEntry),
		Adm:                 sync.RWMutex{},
		AllDirMap:           make(map[string]*Dir),
		AfmLock:             sync.RWMutex{},
		AllFileMap:          make(map[string]*File),
		RemoteFilesLock:     sync.RWMutex{},
		RemoteFiles:         make(map[string]*File),
		PrefetchSem:         make(chan struct{}, 8),
		logger:              slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
	}
	d.Root = d
	return d
}

func NewFS(logger *slog.Logger) *FS {
	ctx, cancel := context.WithCancel(context.Background())
	return &FS{
		logger: logger,
		ctx:    ctx,
		cancel: cancel,
	}
}

// Root returns the mounted root dir, or nil while unmounted.
func (fs *FS) Root() *Dir {
	return fs.root.Load()
}

// SetRoot publishes the root dir. Mount sets it in production; tests use it
// to wire a hand-built tree.
func (fs *FS) SetRoot(root *Dir) {
	fs.root.Store(root)
}

// Mount blocks for the lifetime of the FUSE session. It returns an error at
// once if the mount point is invalid or host.Mount() fails. On success it
// returns nil only after a clean unmount.
func (fs *FS) Mount(mountPoint string, isSecond bool, downloadPath string) error {
	fs.logger.Warn("FUSE Mount starting",
		"mountPoint", mountPoint,
		"downloadPath", downloadPath,
		"isSecond", isSecond)

	cleanMountPoint := filepath.Clean(mountPoint)

	// Clean up stale FUSE mounts from a previous crash.
	if runtime.GOOS != "windows" {
		if _, err := os.Stat(cleanMountPoint); err == nil {
			// Read the directory as a probe. A "device not configured" failure
			// means a stale FUSE mount that needs a force-unmount.
			if _, readErr := os.ReadDir(cleanMountPoint); readErr != nil {
				fs.logger.Warn("Stale FUSE mount detected, force-unmounting",
					"mountPoint", cleanMountPoint, "error", readErr)
				if runtime.GOOS == "darwin" {
					_ = exec.Command("diskutil", "unmount", "force", cleanMountPoint).Run() // #nosec G204 -- mount point from config
				} else {
					_ = exec.Command("fusermount", "-u", cleanMountPoint).Run() // #nosec G204 -- mount point from config
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
	}

	// On Windows, normalize drive-letter mount points for WinFSP:
	//   "K:."  (filepath.Clean("K:"))  -> "K:"
	//   "K:\"  (filepath.Clean("K:\")) -> "K:"
	// WinFSP expects a bare drive letter without a trailing separator.
	if runtime.GOOS == "windows" && len(cleanMountPoint) >= 2 && cleanMountPoint[1] == ':' {
		stripped := cleanMountPoint[:2]
		if len(cleanMountPoint) == 3 && (cleanMountPoint[2] == '.' || cleanMountPoint[2] == '\\' || cleanMountPoint[2] == '/') {
			cleanMountPoint = stripped
		}
	}
	if cleanMountPoint == "" || cleanMountPoint == "." {
		fs.logger.Warn("FUSE Mount failed - invalid mount point", "mountPoint", mountPoint)
		return fmt.Errorf("invalid mount point %q", mountPoint)
	}

	// WinFSP rejects an existing mount path. Remove a stale empty dir left by a
	// crash or an older build. os.Remove only deletes an empty dir, so no data is lost.
	if isWindowsDirMountPoint(runtime.GOOS, cleanMountPoint) {
		if fi, statErr := os.Stat(cleanMountPoint); statErr == nil && fi.IsDir() {
			_ = os.Remove(cleanMountPoint)
		}
	}

	root := &Dir{
		logger: fs.logger.With("mount", "root"),
		Inode:  0,
		Name:   "",

		RelativePath:   "/",
		RealPathOfFile: downloadPath,

		IsLocalPresent: true,
		PeerLastEdit:   0,
		Parent:         nil,

		LocalDownloadFolder: filepath.Clean(downloadPath),

		OpenMapLock:      sync.RWMutex{},
		OpenFileHandlers: make(map[uint64]*HandleEntry),

		Adm:       sync.RWMutex{},
		AllDirMap: make(map[string]*Dir),

		AfmLock:    sync.RWMutex{},
		AllFileMap: make(map[string]*File),

		PrefetchOnOpen:        fs.PrefetchOnOpen,
		PrefetchAutoMB:        fs.PrefetchAutoMB,
		ReadAheadWindowBlocks: readAheadWindowBlocks(fs.ReadAheadWindowMB),
		PushOnWrite:           fs.PushOnWrite,
		MountReadOnly:         fs.MountReadOnly,
		PreserveMetadata:      fs.PreserveMetadata,

		RemoteFilesLock: sync.RWMutex{},
		RemoteFiles:     make(map[string]*File),

		PrefetchSem: make(chan struct{}, 8), // Maximum 8 concurrent prefetches.

		warmDirs: make(map[string]time.Time),
	}

	root.Root = root
	fs.cacheOwnerMu.Lock()
	if fs.cacheOwnerFP != "" {
		root.setFriend(fs.cacheOwner)
	}
	fs.cacheOwnerMu.Unlock()
	root.TieBreakPeerWins.Store(fs.TieBreakPeerWins.Load())
	root.warmDisabled = os.Getenv("KEIBIDROP_WARM_SIBLINGS") == "0"
	root.warmHeadsOn = os.Getenv("KEIBIDROP_WARM_HEADS") == "1"
	root.SetCallbacks(fs.OnLocalChange, fs.OpenStreamProvider)
	root.SetOnSlowFetch(fs.OnSlowFetch)
	root.SetLinkRTT(fs.LinkRTT)
	root.SetLaneGen(fs.LaneGen)
	root.SetOnLowDisk(fs.OnLowDisk)
	root.SetOnCaseClash(fs.OnCaseClash)
	fs.ctxMu.Lock()
	ctx := fs.ctx
	fs.ctxMu.Unlock()
	root.SetCtx(ctx)
	fs.root.Store(root)
	// The root exists now and nothing serves it yet: fold in what arrived before
	// the mount (announces land in the tracker while Root() is nil).
	if fs.OnRootReady != nil {
		fs.OnRootReady()
	}

	host := winfuse.NewFileSystemHost(root)
	host.SetOpWatchdog(fs.newOpWatchdog()) // no call keeps a program frozen (stuck_mount.go)
	host.SetCapReaddirPlus(true)
	host.SetUseIno(true)
	hostDone := make(chan struct{})
	fs.hostDone.Store(&hostDone)
	fs.host.Store(host)
	fs.mountPoint = cleanMountPoint

	// Its own context: CancelInFlight replaces fs.ctx while the mount stays.
	// A platform without a file manager refresh starts nothing.
	if flush := fs.platformRefresh(SharePath(cleanMountPoint)); flush != nil {
		refresh := newFileManagerRefresher(flush)
		refresh.logger = fs.logger
		refreshCtx, stopRefresh := context.WithCancel(context.Background())
		defer stopRefresh()
		go refresh.run(refreshCtx)
		fs.refresher.Store(refresh)
		defer fs.refresher.CompareAndSwap(refresh, nil)
		if runtime.GOOS == "windows" {
			// WinFsp frees the volume right after Destroy, and a notify still
			// running then uses it. Destroy stops the refresher first.
			root.SetOnDestroy(func() {
				stopRefresh()
				select {
				case <-refresh.done:
				case <-time.After(refreshStopWait):
					fs.logger.Warn("File manager refresh still running at unmount")
				}
			})
		}
	}

	// The shared files show under the root's one folder on every platform
	// (share.go), so the volume root never changes after the mount.
	opts := append(getMountOptions(fs.AutoCache), "-o", "topfolder="+ShareFolder)

	// The host's Notify drops the kernel's caches of a path a friend changed or
	// removed, on a backend that implements it (FSKit); kernel_cache.go falls
	// back to libfuse for changes when it reports false.
	setKernelNotify(host)
	defer setKernelNotify(nil)
	setKernelTop("/" + ShareFolder)
	defer setKernelTop("")

	if runtime.GOOS == "darwin" && !mountsThroughFSKit(opts) {
		root.mountedAt = SharePath(cleanMountPoint)
	}

	fs.logger.Warn("FUSE Mount calling host.Mount", "cleanMountPoint", cleanMountPoint, "opts", opts)
	ok, err := hostMount(func() bool { return host.Mount(cleanMountPoint, opts) })
	close(hostDone)
	if err != nil || !ok {
		// Reset host/Root so IsMounted() reports false. Otherwise a failed mount
		// leaves them set. The next reconnect then takes the "already mounted,
		// waiting" branch, never retries, and hangs the mount permanently.
		fs.host.Store(nil)
		fs.root.Store(nil)
	}
	if err != nil {
		fs.logger.Error("FUSE library not loadable", "mountPoint", cleanMountPoint, "error", err)
		return fmt.Errorf("FUSE mount failed for %s: %w. %s", cleanMountPoint, err, fuseInstallHint())
	}
	if !ok {
		fs.logger.Error("FUSE Mount failed", "mountPoint", cleanMountPoint)
		return fmt.Errorf("FUSE mount failed for %s: %s", cleanMountPoint, fuseMountHint(runtime.GOOS, mountsThroughFSKit(opts)))
	}
	// The host returned: the volume is gone, whether by Unmount or from outside
	// (a Finder eject, diskutil). Drop the root like Unmount does, so IsMounted
	// reports the truth and the run loop can mount again.
	fs.root.Store(nil)
	fs.logger.Warn("FUSE Mount completed", "mountPoint", cleanMountPoint)
	return nil
}

// hostMount runs mount, which blocks for the life of the host, and returns a
// panic from it as an error. cgofuse panics with "cannot find FUSE" when it
// cannot dlopen the FUSE library: not installed, or refused by the hardened
// runtime. Unrecovered, that panic ends the whole app with SIGABRT (seen
// 2026-10-20 on a Mac with SIP on, issue #241). As an error the session goes
// on without the folder.
func hostMount(mount func() bool) (ok bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return mount(), nil
}

// fuseMountHint tells a person what to do when the driver refused the mount.
// The desktop shows it in a notification, so the macOS line is for someone
// who has never heard of FUSE: with macFUSE the usual cause is its system
// extension still blocked after the install (seen 2026-10-20); with FSKit it
// is our module switched off or missing.
func fuseMountHint(goos string, fskit bool) string {
	switch goos {
	case "darwin":
		if fskit {
			return "Switch KeibiDrop on in System Settings, General, Login Items & Extensions, File System Extensions. If KeibiDrop is not in that list, install it again"
		}
		return "macOS blocked the macFUSE driver. Open System Settings, Privacy & Security, click Allow next to macFUSE, then restart your Mac"
	case "windows":
		return "ensure WinFSP is installed and the mount point does not already exist, or run with KD_NO_FUSE=1"
	default:
		return "ensure user_allow_other is set in /etc/fuse.conf, or run with KD_NO_FUSE=1"
	}
}

// mountsThroughFSKit reports whether the mount options select the FSKit
// backend (backendMountOptions on macOS).
func mountsThroughFSKit(opts []string) bool {
	for _, o := range opts {
		if strings.HasPrefix(o, "backend=fskit") {
			return true
		}
	}
	return false
}

// fuseInstallHint tells a person what to do when the FUSE library itself
// could not be loaded.
func fuseInstallHint() string {
	switch runtime.GOOS {
	case "darwin":
		return "Install macFUSE from macfuse.github.io, then connect again"
	case "windows":
		return "Install WinFsp from winfsp.dev, then connect again"
	default:
		return "Install FUSE (for example: sudo apt install fuse3), then connect again"
	}
}

// isWindowsDirMountPoint reports whether p is a Windows directory mount path, not a drive ("K:").
func isWindowsDirMountPoint(goos, p string) bool {
	return goos == "windows" && (len(p) != 2 || p[1] != ':')
}

// hostLoopEndWait bounds the wait for the FUSE loop after the unmount. A process
// still inside a lazily detached Linux mount keeps the loop serving it.
const hostLoopEndWait = 3 * time.Second

func (fs *FS) Unmount() {
	host := fs.host.Load()
	fs.logger.Warn("FUSE Unmount starting", "hostNil", host == nil)
	if host == nil {
		fs.logger.Warn("FUSE Unmount skipped - host is nil")
		return
	}

	fs.ctxMu.Lock()
	cancel := fs.cancel
	fs.ctxMu.Unlock()
	cancel()

	// Read before the host stops: Mount clears fs.root when the host returns,
	// and on Linux that can come before host.Unmount returns.
	root := fs.root.Load()
	if root != nil {
		fs.drainInFlightOperations()
	}

	done := make(chan struct{})
	go func() {
		host.Unmount()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		fs.logger.Warn("FUSE Unmount timed out, force-unmounting", "mountPoint", fs.mountPoint)
		fs.forceUnmount()
		<-done
	}
	// On Linux host.Unmount is a lazy detach: the loop still serves queued
	// calls, and a late Release writes its sidecar. Flush after the loop ends.
	if p := fs.hostDone.Load(); p != nil {
		select {
		case <-*p:
		case <-time.After(hostLoopEndWait):
			fs.logger.Warn("FUSE loop still running after unmount", "mountPoint", fs.mountPoint)
		}
	}
	if root != nil {
		// Every copy with chunks missing, not only the sidecars that wait on
		// their timer: the next start would take one without a sidecar for a
		// local file, holes included.
		root.flushSidecarsOfCopies()
	}
	fs.root.Store(nil)
	fs.logger.Warn("FUSE Unmount completed")
}

// RefreshCallbacks updates the Root's callbacks to match the FS-level ones.
// Call it after setupFilesystem re-wires OnLocalChange/OpenStreamProvider,
// so the persistent Root uses the new session's gRPC client.
func (fs *FS) RefreshCallbacks() {
	root := fs.root.Load()
	if root == nil {
		return
	}
	root.SetCallbacks(fs.OnLocalChange, fs.OpenStreamProvider)
	root.SetOnSlowFetch(fs.OnSlowFetch)
	root.SetLinkRTT(fs.LinkRTT)
	root.SetLaneGen(fs.LaneGen)
	root.SetOnLowDisk(fs.OnLowDisk)
	root.SetOnCaseClash(fs.OnCaseClash)
	fs.ctxMu.Lock()
	ctx := fs.ctx
	fs.ctxMu.Unlock()
	root.SetCtx(ctx)
}

// IsMounted reports whether the FUSE host is active.
func (fs *FS) IsMounted() bool {
	return fs.host.Load() != nil && fs.root.Load() != nil
}

// ClearFiles cancels in-flight operations and forgets the peer's files, for a
// switch to a different peer (EnsurePeerScope). What this side wrote stays known:
// forgotten, a file of the next peer under the same name would overwrite it. The
// mount stays alive, so the next session reuses it (cgofuse allows only one mount
// per process). A disconnect uses CancelInFlight: the same peer finds its files, and
// programs keep the files they have open.
func (fs *FS) ClearFiles() {
	fs.ctxMu.Lock()
	cancel := fs.cancel
	fs.ctxMu.Unlock()
	cancel()
	root := fs.root.Load()
	if root != nil {
		fs.drainInFlightOperations()
		// A stat or open before the friend's next announce knows a cache copy
		// by its sidecar alone: without one it is a local file, holes included.
		root.flushSidecarsOfCopies()
		root.AfmLock.Lock()
		own := make(map[string]*File)
		for path, f := range root.AllFileMap {
			if f.wroteHere() {
				own[path] = f
			}
		}
		root.AllFileMap = own
		root.AfmLock.Unlock()
		root.Adm.Lock()
		root.AllDirMap = make(map[string]*Dir)
		root.Adm.Unlock()
		root.RemoteFilesLock.Lock()
		root.RemoteFiles = make(map[string]*File)
		root.RemoteFilesLock.Unlock()
		root.OpenMapLock.Lock()
		root.holdHandlesLocked()
		root.OpenFileHandlers = make(map[uint64]*HandleEntry)
		root.OpenMapLock.Unlock()
	}
	// Fresh context for the next session.
	fs.ctxMu.Lock()
	fs.ctx, fs.cancel = context.WithCancel(context.Background())
	ctx := fs.ctx
	fs.ctxMu.Unlock()
	if root != nil {
		root.SetCtx(ctx)
	}
}

// CancelInFlight cancels in-flight reads/prefetches and resets the FUSE
// context. It preserves the cached file view (maps + bitmaps). Use it on a
// disconnect from a peer that may reconnect or resume: the same peer finds
// its files still there and resumes on-demand with no re-fetch. The full
// ClearFiles wipe is only for a switch to a different peer (see EnsurePeerScope).
func (fs *FS) CancelInFlight() {
	fs.ctxMu.Lock()
	cancel := fs.cancel
	fs.ctxMu.Unlock()
	cancel()
	root := fs.root.Load()
	if root != nil {
		fs.drainInFlightOperations()
	}
	// Fresh context so the next session's reads do not start cancelled.
	fs.ctxMu.Lock()
	fs.ctx, fs.cancel = context.WithCancel(context.Background())
	ctx := fs.ctx
	fs.ctxMu.Unlock()
	if root != nil {
		root.SetCtx(ctx)
	}
}

// EnsurePeerScope binds the cached file view to a peer identity. A different
// peer than the cached one drops the cache first, so one peer's artifacts
// never leak to the next. The same peer (reconnect or later session) keeps
// the cache with no re-fetch. The first peer adopts the empty cache without
// a clear. Repeat calls are idempotent and cheap. fp is the peer's actual
// verified fingerprint, so this is correct in TOFU mode too, and tag is what its
// copies on disk carry (friend_scope.go). It returns the peer whose files went.
func (fs *FS) EnsurePeerScope(fp string, tag FriendTag) (left string) {
	if fp == "" {
		return "" // Unknown identity: never risk a spurious wipe.
	}
	fs.cacheOwnerMu.Lock()
	defer fs.cacheOwnerMu.Unlock()
	if fs.cacheOwnerFP != fp {
		if left = fs.cacheOwnerFP; left != "" {
			fs.ClearFiles() // Different peer: drop the previous peer's view.
		}
		fs.cacheOwnerFP = fp
	}
	fs.cacheOwner = tag
	if root := fs.root.Load(); root != nil {
		root.setFriend(tag)
	}
	return left
}

// SetTieBreakPeerWins records the tie rank: a later root inherits it, a
// mounted root updates in place.
func (fs *FS) SetTieBreakPeerWins(peerWins bool) {
	fs.TieBreakPeerWins.Store(peerWins)
	if root := fs.root.Load(); root != nil {
		root.TieBreakPeerWins.Store(peerWins)
	}
}

func (fs *FS) forceUnmount() {
	mp := fs.mountPoint
	if mp == "" {
		return
	}
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("diskutil", "unmount", "force", mp).Run() // #nosec G204
	case "linux":
		_ = exec.Command("fusermount", "-u", mp).Run() // #nosec G204
	case "windows":
		// WinFsp cleans up via host.Unmount(). No force path is needed.
	}
}

// drainInFlightOperations cancels all prefetch goroutines and closes all
// stream pools on open file handles. Pending FUSE Read/Open handlers then
// unblock at once instead of waiting for gRPC timeouts.
func (fs *FS) drainInFlightOperations() {
	root := fs.root.Load()
	if root == nil {
		return
	}

	// 1. Cancel all prefetch goroutines (they hold PrefetchSem slots and
	//    stream from the peer via gRPC).
	root.AfmLock.RLock()
	for _, f := range root.AllFileMap {
		f.StopFill()
	}
	root.AfmLock.RUnlock()

	// 2. Close all stream pools on open file handles. An in-flight
	//    pool.ReadAt() call inside a FUSE Read handler then fails at once
	//    instead of blocking on the 10s timeout.
	root.OpenMapLock.Lock()
	for _, entry := range root.OpenFileHandlers {
		if entry.File != nil {
			if entry.File.StreamPool != nil {
				_ = entry.File.StreamPool.Close()
				entry.File.StreamPool = nil
			}
			if entry.File.StreamCancel != nil {
				entry.File.StreamCancel()
				entry.File.StreamCancel = nil
			}
		}
	}
	root.OpenMapLock.Unlock()

	fs.logger.Warn("FUSE drainInFlightOperations completed")
}

// OpenShared opens path with FILE_SHARE_DELETE on Windows so a long-lived
// writer handle does not block rename or unlink of the file (plain os.OpenFile
// passes no delete sharing). Unix behaves like os.OpenFile.
func OpenShared(path string, flags int, mode uint32) (*os.File, error) {
	fd, err := platOpen(path, flags, mode)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// PendingAnnounceSuperseded reports that path's queued ADD announce describes
// bytes whose authority was lost to an acceptance: no open edit session and
// LocalNewer cleared. The CancelPendingNotify fast path usually wins the race;
// this state check closes it when the flush fires first (CI-speed runners
// bounced the peer's own bytes back as a newer edit and diverged).
func (d *Dir) PendingAnnounceSuperseded(path string) bool {
	d.AfmLock.RLock()
	f := d.AllFileMap[path]
	d.AfmLock.RUnlock()
	if f == nil {
		return false
	}
	f.metaMu.RLock()
	defer f.metaMu.RUnlock()
	return !f.LocalNewer && !f.NotRemoteSynced
}

// RenameShared renames with the platform strategy platRename implements:
// POSIX-semantics replace plus copy fallback on Windows, plain rename on
// unix. Receive-path disk moves need it for the same reason the FUSE Rename
// does — pinned cache handles.
func RenameShared(oldpath, newpath string) error {
	return platRename(oldpath, newpath)
}
