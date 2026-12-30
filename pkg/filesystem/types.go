//go:build !android

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package filesystem

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/zeebo/xxh3"
)

// HandleEntry maps an opaque FUSE handle ID to the kernel fd and File metadata.
// Handle IDs only increase and never repeat, so a kernel fd number reused after
// close() causes no race.
type HandleEntry struct {
	FD   int // Kernel file descriptor for syscalls.
	File *File
	// more counts the opens that share this handle beyond the first, less the
	// releases. File's counter covers every handle of the file, not this one.
	more atomic.Int32
}

// opens is the number of opens of this handle not released yet.
func (e *HandleEntry) opens() int32 { return 1 + e.more.Load() }

var nextHandleID atomic.Uint64

func allocHandleID() uint64 {
	return nextHandleID.Add(1)
}

// DownloadState tracks download progress for resume after reconnect.
type DownloadState struct {
	TotalSize       atomic.Uint64 // Expected total bytes from peer.
	BytesDownloaded atomic.Uint64 // Bytes successfully written to local cache.
	LastReadOffset  atomic.Int64  // Last successfully read offset.
	StartedAt       atomic.Int64  // Unix nano when download started.
	LastSuccessAt   atomic.Int64  // Unix nano of last successful read.
	AttemptCount    atomic.Int32  // Reconnection attempts since last success.
	MaxRetries      int           // Maximum retries before the download stops (default 5).

	// Checksum state uses xxHash3 (~30GB/s, non-cryptographic).
	// It verifies download integrity, not security. The data is already authenticated.
	hasher   *xxh3.Hasher
	hasherMu sync.Mutex
}

// Reset clears download state for a new download.
func (ds *DownloadState) Reset(totalSize uint64) {
	ds.TotalSize.Store(totalSize)
	ds.BytesDownloaded.Store(0)
	ds.LastReadOffset.Store(0)
	ds.StartedAt.Store(time.Now().UnixNano())
	ds.LastSuccessAt.Store(time.Now().UnixNano())
	ds.AttemptCount.Store(0)

	ds.hasherMu.Lock()
	ds.hasher = xxh3.New()
	ds.hasherMu.Unlock()
}

// UpdateProgress records successful read progress and updates the checksum.
func (ds *DownloadState) UpdateProgress(offset int64, bytesRead int) {
	ds.BytesDownloaded.Add(uint64(bytesRead))
	newOffset := offset + int64(bytesRead)
	// Advance LastReadOffset only if the new offset is larger.
	for {
		current := ds.LastReadOffset.Load()
		if newOffset <= current {
			break
		}
		if ds.LastReadOffset.CompareAndSwap(current, newOffset) {
			break
		}
	}
	ds.LastSuccessAt.Store(time.Now().UnixNano())
	ds.AttemptCount.Store(0) // Reset retry count on success.
}

// UpdateChecksum adds data to the running checksum.
// Pass bytes in receive order, not offset order.
func (ds *DownloadState) UpdateChecksum(data []byte) {
	ds.hasherMu.Lock()
	if ds.hasher != nil {
		_, _ = ds.hasher.Write(data)
	}
	ds.hasherMu.Unlock()
}

// Checksum returns the current xxHash3 checksum of received data.
func (ds *DownloadState) Checksum() uint64 {
	ds.hasherMu.Lock()
	defer ds.hasherMu.Unlock()
	if ds.hasher == nil {
		return 0
	}
	return ds.hasher.Sum64()
}

// CanRetry reports whether the download can try another reconnect.
func (ds *DownloadState) CanRetry() bool {
	maxRetries := ds.MaxRetries
	if maxRetries == 0 {
		maxRetries = 5 // Default.
	}
	return int(ds.AttemptCount.Load()) < maxRetries
}

// RecordAttempt increments the retry counter.
func (ds *DownloadState) RecordAttempt() int32 {
	return ds.AttemptCount.Add(1)
}

// Progress returns download completion percentage (0-100).
func (ds *DownloadState) Progress() float64 {
	total := ds.TotalSize.Load()
	if total == 0 {
		return 0
	}
	return float64(ds.BytesDownloaded.Load()) / float64(total) * 100
}

// IsComplete reports whether all bytes are downloaded.
func (ds *DownloadState) IsComplete() bool {
	total := ds.TotalSize.Load()
	return total > 0 && ds.BytesDownloaded.Load() >= total
}

// Mapping model: the mounted filesystem is visible at "mountedPath".
// A shared file maps to a File{} that points to the source path, like a symlink.
// A shared folder maps to a Dir{}. Children of the source directory map to
// entries inside the Dir{}. The peer cannot navigate outside the mapped folder.

// The hierarchy is a tree, not a flat map. Tree lookups cost more.
// Root -> Dir -> Dir -> File
//    | -> File
//    | -> Dir -> File

type Dir struct {
	logger *slog.Logger

	Inode uint64 `json:"inode"` // Inodes must be unique and never reused.
	Name  string `json:"name"`

	RelativePath   string `json:"relativePath"`      // Path relative to the mount root.
	RealPathOfFile string `json:"pathOnLocalSystem"` // Path on the local system.

	PeerLastEdit   uint64 `json:"peerLastEdit"`
	IsLocalPresent bool   `json:"isLocalPresent"`

	// CreatedHere: this side's mkdir made the folder from nothing; a friend's
	// ADD_DIR or a Getattr clears it. The notify worker drops both notifies of
	// a folder removed while unsent.
	CreatedHere bool

	LocalDownloadFolder string // Folder that stores files downloaded from the peer.

	Parent *Dir
	Root   *Dir

	OpenFileHandlers map[uint64]*HandleEntry
	OpenMapLock      sync.RWMutex
	// heldHandles are the handles ClearFiles dropped while programs had them
	// open (held_handles.go). Guarded by OpenMapLock.
	heldHandles map[uint64]*heldHandle

	Adm       sync.RWMutex
	AllDirMap map[string]*Dir

	AfmLock    sync.RWMutex
	AllFileMap map[string]*File

	stat *winfuse.Stat_t

	// onLocalChange and openStreamProvider live on the ROOT dir. Reconnect
	// re-publishes them via SetCallbacks while FUSE threads read them, so
	// access is atomic. Child dirs route through Root; the OnLocalChange and
	// OpenStreamProvider methods wrap the loads.
	onLocalChange      atomic.Pointer[func(event types.FileEvent)]
	openStreamProvider atomic.Pointer[func() types.FileStreamProvider]
	linkRTT            atomic.Pointer[func() time.Duration]
	laneGen            atomic.Pointer[atomic.Uint64] // the session's lane generation (SetLaneGen)
	// onSlowFetch is the session's ear for a demand fetch that held a reader
	// for seconds (SlowFetchNotice). Root-only and atomic like the two above.
	onSlowFetch atomic.Pointer[func(waited time.Duration)]
	// onDestroy runs in Destroy, before the host frees the volume. Root-only.
	onDestroy atomic.Pointer[func()]
	// renamed holds the names this side renamed a file away from a moment
	// ago, so a friend's late announce of one is known (renamed_away.go).
	// removedHere holds the names this side removed a file from, for the
	// same reason. Both are bounded (recent_names.go). Root-only, under
	// renamedMu.
	renamedMu   sync.Mutex
	renamed     recentNames[renamedAway]
	removedHere recentNames[removedFile]
	// disk is the free-space guard of the save folder (disk_guard.go). Root-only.
	disk diskGuard
	// caseIdx keeps names that differ only by case out of a save folder that
	// ignores case (case_clash.go). Root-only.
	caseIdx caseIndex

	// Collab sync options (propagated from FS).
	PrefetchOnOpen bool // If true, Open() fetches the whole file and writes it to local disk.
	PrefetchAutoMB int  // Files at or above this many MB prefetch on open (0=off).
	PushOnWrite    bool // If true, Write() pushes deltas to the peer asynchronously.
	MountReadOnly  bool // Set on the ROOT dir: local mutating FUSE ops return EROFS.
	// PreserveMetadata is set on the ROOT dir: when a remote file's content
	// completes on disk, apply the origin's mode and times to the saved file.
	PreserveMetadata bool
	// friendNow, ROOT only: the friend whose files the mount shows, nil before
	// the first session (friend_scope.go).
	friendNow atomic.Pointer[FriendTag]

	// TieBreakPeerWins, ROOT only: on an exact stamp tie with a dirty local
	// write the peer wins. Atomic: reconnects update it under readers.
	TieBreakPeerWins atomic.Bool

	// Recent local directory renames, ROOT only, for the crossing check
	// (mv A B/ against mv B A/).
	dirMovesMu     sync.Mutex
	recentDirMoves []localDirMove

	// ReadAheadWindowBlocks caps predictive sequential read-ahead. Sequential
	// reads fetch up to this many ReadAheadBlock-sized blocks ahead of the read
	// head, so a high-RTT link does not stall at each block boundary. The in-use
	// window self-tunes by hit/miss feedback and never exceeds this cap. A slow
	// consumer (e.g. video) settles well below it. 0 = off (pure on-demand).
	// The value comes from config read_ahead_window_mb.
	ReadAheadWindowBlocks int

	// raPrefetchCalls counts read-ahead prefetch calls for observability: one per
	// span the window fetches (a whole block on a fast link, windowSpan), not one
	// per read. Tests assert the count stays proportional to blocks, not to the
	// number of small reads.
	raPrefetchCalls atomic.Int64

	// linkRate is what the link delivers to one fetch, in bytes per second: a
	// running average of the fetches that landed (noteDelivery), kept on the
	// root. windowSpan sizes the read-ahead spans from it. 0 until a fetch of
	// at least rateSampleMin has landed.
	linkRate atomic.Uint64

	// mountedAt, ROOT only: the shared folder on a volume whose kernel reads ahead
	// without a useful limit (macFUSE), "" on every other. Set before the mount.
	mountedAt string

	RemoteFilesLock sync.RWMutex
	RemoteFiles     map[string]*File

	// PrefetchSem limits concurrent prefetch goroutines. Without a limit, a large
	// clone (600+ files) opens 600+ parallel StreamFile gRPC streams and
	// overwhelms the connection.
	PrefetchSem chan struct{}

	// Sibling warming state, on the ROOT dir. warmMu guards warmDirs: a key is
	// present with a zero time while a warm batch for that directory is in
	// flight, and with a future time while in cooldown after a failure.
	// batchUnsupported latches when the peer lacks ReadBatch. warmDisabled is
	// the KEIBIDROP_WARM_SIBLINGS=0 kill switch, warmHeadsOn the
	// KEIBIDROP_WARM_HEADS=1 opt-in. lastColdDir and lastColdAt spot a walk.
	warmMu           sync.Mutex
	warmDirs         map[string]time.Time
	lastColdDir      string
	lastColdAt       time.Time
	batchUnsupported atomic.Bool
	warmDisabled     bool
	warmHeadsOn      bool
	warmBatches      atomic.Int64
	warmFiles        atomic.Int64
	warmHeads        atomic.Int64

	// fsCtx is the live FUSE context, on the ROOT dir. Disconnect swaps it via
	// SetCtx while FUSE threads read it, so access is atomic. FS.Unmount()
	// cancels it to unblock FUSE handlers stuck on gRPC.
	fsCtx atomic.Pointer[context.Context]
}

// ReadOnlyMount reports the root's read-only flag. Mutating FUSE ops check it
// and return EROFS; peer-driven updates (*FromPeer, remote add) bypass it.
func (d *Dir) ReadOnlyMount() bool {
	r := d.Root
	if r == nil {
		r = d
	}
	return r.MountReadOnly
}

// PreserveMeta reports the root's preserve-metadata flag. Download-completion
// paths check it before applying the origin's mode and times to saved files.
func (d *Dir) PreserveMeta() bool {
	r := d.Root
	if r == nil {
		r = d
	}
	return r.PreserveMetadata
}

// Ctx returns the live FUSE context from the root. Disconnect swaps it, so do
// not cache the returned context across sessions.
func (d *Dir) Ctx() context.Context {
	r := d.Root
	if r == nil {
		r = d
	}
	if p := r.fsCtx.Load(); p != nil {
		return *p
	}
	return context.Background()
}

// SetCtx publishes a fresh FUSE context. Call it on the root.
func (d *Dir) SetCtx(ctx context.Context) {
	d.fsCtx.Store(&ctx)
}

// OnLocalChange reports a local file event to the session. It routes through
// the root's atomically published callback and does nothing while no session
// callback is wired.
func (d *Dir) OnLocalChange(event types.FileEvent) {
	r := d.Root
	if r == nil {
		r = d
	}
	if p := r.onLocalChange.Load(); p != nil && *p != nil {
		(*p)(event)
	}
}

// SetOnLocalChange publishes the local-change callback. Call it on the root.
func (d *Dir) SetOnLocalChange(fn func(event types.FileEvent)) {
	d.onLocalChange.Store(&fn)
}

// hasOnLocalChange reports whether a local-change callback is currently
// published on the root.
func (d *Dir) hasOnLocalChange() bool {
	r := d.Root
	if r == nil {
		r = d
	}
	p := r.onLocalChange.Load()
	return p != nil && *p != nil
}

// OpenStreamProvider returns the current session's stream provider, or nil
// while no session factory is wired. It routes through the root's atomically
// published factory.
func (d *Dir) OpenStreamProvider() types.FileStreamProvider {
	r := d.Root
	if r == nil {
		r = d
	}
	if p := r.openStreamProvider.Load(); p != nil && *p != nil {
		return (*p)()
	}
	return nil
}

// liveProvider returns the session's current provider, or the file's own when
// no session is wired (tests). A reconnect closes the clients of the provider
// a File got when it was made.
func (d *Dir) liveProvider(f *File) types.FileStreamProvider {
	if p := d.OpenStreamProvider(); p != nil {
		return p
	}
	return f.StreamProvider
}

// StreamProviderFn returns the published factory itself, for callers that
// wrap and restore it (tests).
func (d *Dir) StreamProviderFn() func() types.FileStreamProvider {
	r := d.Root
	if r == nil {
		r = d
	}
	if p := r.openStreamProvider.Load(); p != nil {
		return *p
	}
	return nil
}

// SetStreamProvider publishes the stream-provider factory. Call it on the root.
func (d *Dir) SetStreamProvider(fn func() types.FileStreamProvider) {
	d.openStreamProvider.Store(&fn)
}

// SetCallbacks publishes both session callbacks. Call it on the root.
func (d *Dir) SetCallbacks(onLocalChange func(event types.FileEvent), provider func() types.FileStreamProvider) {
	d.SetOnLocalChange(onLocalChange)
	d.SetStreamProvider(provider)
}

// SetLaneGen publishes the session's lane generation. Call it on the root.
func (d *Dir) SetLaneGen(g *atomic.Uint64) { d.laneGen.Store(g) }

// lanes reads the session's lane generation, 0 while none is wired.
func (d *Dir) lanes() uint64 {
	r := d.Root
	if r == nil {
		r = d
	}
	if g := r.laneGen.Load(); g != nil {
		return g.Load()
	}
	return 0
}

// SetLinkRTT publishes the session's round-trip time. Call it on the root.
func (d *Dir) SetLinkRTT(fn func() time.Duration) {
	d.linkRTT.Store(&fn)
}

// LinkRTT is the session's round-trip time, 0 while unknown or unset.
func (d *Dir) LinkRTT() time.Duration {
	r := d.Root
	if r == nil {
		r = d
	}
	if p := r.linkRTT.Load(); p != nil && *p != nil {
		return (*p)()
	}
	return 0
}

// SetOnSlowFetch publishes the slow-fetch report. Call it on the root.
func (d *Dir) SetOnSlowFetch(fn func(waited time.Duration)) {
	d.onSlowFetch.Store(&fn)
}

// SetOnDestroy sets what Destroy runs. Call it on the root before the mount.
func (d *Dir) SetOnDestroy(fn func()) {
	d.onDestroy.Store(&fn)
}

// noteSlowFetch reports a demand fetch that held a reader for waited. It
// routes through the root and does nothing while no session listens.
func (d *Dir) noteSlowFetch(waited time.Duration) {
	r := d.Root
	if r == nil {
		r = d
	}
	if p := r.onSlowFetch.Load(); p != nil && *p != nil {
		(*p)(waited)
	}
}

type File struct {
	logger *slog.Logger

	Inode           uint64 `json:"inode"` // Inodes must be unique and never reused.
	CurrentHandleID uint64 // Opaque FUSE handle ID for the currently-open fd.
	Name            string `json:"name"`

	RelativePath string `json:"relativePath"` // Path relative to the mount root.

	RealPathOfFile string // Path on the local system.

	Parent *Dir
	Root   *Dir

	LastEditTime uint64 `json:"lastEdit"` // Use time.Now().UnixNano().
	CreatedTime  uint64 `json:"createdAt"`

	PeerLastEdit   uint64 `json:"peerLastEdit"`
	IsLocalPresent bool   `json:"isLocalPresent"`

	NotLocalSynced  bool
	NotRemoteSynced bool

	LocalNewer bool

	HadEdits bool

	// friend is who announced the file this is a copy of (friend_scope.go);
	// zero for a file of this side. Guarded by metaMu.
	friend FriendTag

	// RemoteMtimeNs is the newest peer-announced mtime (UnixNano). Only
	// notifications set it, under RemoteFilesLock. Local ops overwrite
	// stat.Mtim and must not join the staleness comparison.
	RemoteMtimeNs int64

	// Origin metadata captured when an announce's stat is adopted, guarded by
	// metaMu. Getattr mutates f.stat from the local partial file during a
	// download, so these keep the origin's values for preserve_metadata.
	OriginMode    uint32
	OriginAtimeNs int64
	OriginMtimeNs int64

	// diskWriters counts open write handles on the saved file (on-demand
	// cacheFD, prefetch fd), guarded by metaMu. The two download paths land
	// bytes concurrently; preserve_metadata applies when the last one ends,
	// or a late write restamps the restored times (see endDiskWriter).
	diskWriters int

	// CreatedHere: CreateEx made this file from nothing. Until its announce is
	// queued the friend cannot know it, so its delete may be dropped; a rename
	// clears it. Guarded by metaMu.
	CreatedHere bool

	// EditBaseMtimeNs is max(HeldMtimeNs, LastAnnouncedMtimeNs), snapshotted
	// at the first dirtying op of an edit session under metaMu. The announce
	// carries it so the receiver can prove a concurrent edit: a base below the
	// version the receiver holds means the edit never saw that version.
	EditBaseMtimeNs int64

	// HeldMtimeNs is the newest version stamp whose BYTES are materialized
	// locally: own announces, landed fetches, and the startup scan raise it;
	// a metadata-only accept does not. The session base uses it, so an
	// announce can never claim a version this peer never held. Model v3
	// proves the rule: a blind overwrite then loses the base comparison and
	// the receiver preserves the only copy of the victim bytes.
	HeldMtimeNs int64

	// LastAnnouncedMtimeNs is the mtime of our newest announce for this file,
	// guarded by metaMu. RemoteMtimeNs records only the peer's announcements,
	// so without this an owner-side base degrades to unknown and a conflict on
	// its own file cannot be proved.
	LastAnnouncedMtimeNs int64

	// AnnounceAfterFill is set by Release when the edited file still has
	// chunks never fetched (A6, swap-save-stamps 2026-10-01): the announce
	// would present the holes as content, so it waits for the background
	// fill, which announces on completion. Guarded by metaMu.
	AnnounceAfterFill bool

	// LastNotifiedSize is the file size last sent to the peer in ADD_FILE. It
	// prevents duplicate same-size notifications during a file copy.
	LastNotifiedSize int64

	// PeerStoppedSharing is set when the friend removes the file; with open
	// handles the last Release finishes the remove. Atomic: the writer holds
	// AfmLock or RemoteFilesLock, readers hold none.
	PeerStoppedSharing atomic.Bool
	// localGone: a local unlink or a rename over this object's path replaced
	// it, so nothing may land there by its name (markLocalGone). Guarded by
	// metaMu.
	localGone bool
	// sidecarSave is held while the sidecar is written, and while its file is
	// renamed, emptied or replaced: no record is left beside another file.
	// Comes before metaMu.
	sidecarSave sync.Mutex

	openFileCounter OpenFileCounter
	kernelAhead     kernelAhead // kernel_ahead.go

	StreamProvider types.FileStreamProvider
	StreamPool     *StreamPool        // Pool of parallel gRPC streams for on-demand reads.
	StreamCancel   context.CancelFunc // Cancel function for the stream context.
	CacheFD        *os.File           // Persistent cache file descriptor for on-demand writes (closeCache).
	CacheWg        landings           // In-flight async cache writes. Release waits for them.

	// fetchMu guards inflight: in-flight read-ahead block fetches keyed by block
	// start offset. Concurrent reads of the same block coalesce onto the leader's
	// single fetch instead of each pulling the whole block over the network.
	fetchMu  sync.Mutex
	inflight map[int64]*blockFetch

	// Predictive read-ahead detector state, guarded by raMu. raMu is a leaf lock:
	// hold it only for these field updates, never across I/O or another lock.
	//
	// CRITICAL: FUSE delivers the reads of one sequential scan in parallel across
	// worker threads, so they arrive here out of order. A stride test against the
	// previous read sees constant backward jumps and classifies every read as a
	// seek, so read-ahead never fires. The detector instead tracks the read head
	// as a high-water mark (raHeadOffset = max end offset seen). It classifies
	// each read by distance from that mark: within +/- a window the read belongs
	// to the current stream (parallel laggards included); far away it is a real
	// seek. The test does not depend on arrival order.
	//
	// raStreamActive: a stream is established (false on a fresh file or right
	// after a seek). raStreamBytes: bytes read since the stream began (reset on
	// seek). The thumbnail gate fires read-ahead only after real consumption
	// passes a threshold, so a scattered probe, which advances the head but reads
	// almost nothing, never prefetches. raHeadOffset: the stream's leading edge
	// (high-water mark). raWindowBlocks: blocks to keep ahead (1 after a seek,
	// primed to the cap on a confirmed stream). raPrefetchedTo: the prefetch
	// frontier (next block index not yet prefetched). Read-ahead fires at most
	// once per block the head crosses, not on every small read.
	raMu           sync.Mutex
	raStreamActive bool
	raStreamBytes  int64
	raHeadOffset   int64
	raWindowBlocks int
	raPrefetchedTo int64
	raPrefetching  bool               // A sequential prefetch goroutine is in flight (one per file).
	raPrimed       bool               // The stream's first window is out; reset when a stream starts.
	raCancel       context.CancelFunc // Cancels the in-flight prefetch range. Called on a seek.
	raHoldUntil    int64              // Unix ns: after a failed window, no refill before this.

	// Download resumption state.
	Download DownloadState
	// WireBytes counts the bytes received from the peer for this file on every
	// lane (demand, read-ahead, prefetch, sibling warm). A test reads it to
	// prove a change moved only what differs; Download.BytesDownloaded counts
	// served and prefetched bytes and misses the read-ahead lane.
	WireBytes atomic.Uint64

	// Bitmap tracks which 512 KiB chunks are downloaded from the remote peer.
	// It is nil for local-origin files and empty files (size=0).
	Bitmap *ChunkBitmap

	// reconcileGate is open (not nil) while the background reconcile of a
	// remote edit re-marks the unchanged chunks (reconcile_gate.go); a read
	// that misses waits on it. Guarded by reconcileMu.
	reconcileMu   sync.Mutex
	reconcileGate chan struct{}

	// Ledger is the per-chunk version state of a cache copy (chunk_ledger.go):
	// made at the first local write into one, restored from a v2 sidecar, nil
	// for a local-origin file. Guarded by metaMu like Bitmap; reset with it.
	Ledger *ChunkLedger

	// PrefetchCancel cancels the background prefetch goroutine for this file
	// (StopFill). Guarded by metaMu.
	PrefetchCancel context.CancelFunc
	// fillActive is set while a prefetchFile goroutine runs. The gates that
	// start a fill (Release, OpenEx, the announce resume) read it, so a fill
	// that ended short of complete (the link dropped) can be started again:
	// a cancel func left behind kept the deferred announce waiting for ever.
	fillActive atomic.Bool
	// fillDue: an open during a reconnect could not start the fill; the first
	// read that opens a stream to the friend does.
	fillDue atomic.Bool
	// fillStreaming is set while a prefetchFile goroutine receives its push,
	// and fillHead is how far it got, so read-ahead stands aside where the fill
	// arrives first. A fill that waits for a slot is not streaming.
	fillStreaming atomic.Bool
	fillHead      atomic.Int64

	// sidecarTimer coalesces .kdbitmap writes after on-demand landings (sidecar.go).
	sidecarMu    sync.Mutex
	sidecarTimer *time.Timer

	stat *winfuse.Stat_t

	// metaMu guards the File's mutable metadata. Concurrent FUSE ops reach that
	// metadata through different map locks (AllFileMap/AfmLock vs
	// OpenFileHandlers/OpenMapLock), so those locks do not mutually exclude.
	// Guarded: the *stat struct (Getattr mutates it in place while Read/OpenEx
	// read Size/Mode) and the sync-state bools IsLocalPresent/LocalNewer/
	// NotLocalSynced/NotRemoteSynced/HadEdits. The race detector confirms this.
	// Lock order: metaMu is innermost. Take it after any map lock. Never take a
	// map lock while holding metaMu; this prevents deadlock.
	metaMu sync.RWMutex
}

func (f *File) NotifyPeer() {}

// CountOpenDescriptors returns the number of open file handles.
func (f *File) CountOpenDescriptors() uint64 {
	return f.openFileCounter.CountOpenDescriptors()
}

// Create a single OpenFileCounter at filesystem setup (the mount command).
// The package does not enforce this: it keeps no package globals; state
// passes down the call chain from the program entrypoint.

// landings counts the writes of fetched bytes that are under way. New ones may start
// while somebody waits: reads and writes of one file run side by side. A
// sync.WaitGroup panics then ("reused before previous Wait has returned"), and a
// write of the app failed with EIO.
type landings struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed when n comes to zero; nil while nobody waits
}

func (l *landings) Add(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n += n; l.n == 0 && l.idle != nil {
		close(l.idle)
		l.idle = nil
	}
}

func (l *landings) Done() { l.Add(-1) }

// Wait returns when no write is under way, now or at some moment after the call.
func (l *landings) Wait() {
	l.mu.Lock()
	if l.n == 0 {
		l.mu.Unlock()
		return
	}
	if l.idle == nil {
		l.idle = make(chan struct{})
	}
	idle := l.idle
	l.mu.Unlock()
	<-idle
}

// OpenFileCounter counts open file handles.
// Each Create and Open call must have a matching Release call.
type OpenFileCounter struct {
	mu      sync.Mutex
	counter uint64
}

func (ofc *OpenFileCounter) Open() {
	ofc.mu.Lock()
	defer ofc.mu.Unlock()
	ofc.counter++
}

// OpenIfActive increments the count and returns true only if it was already >0.
// This prevents reuse of a handle whose last Release runs teardown.
func (ofc *OpenFileCounter) OpenIfActive() bool {
	ofc.mu.Lock()
	defer ofc.mu.Unlock()
	if ofc.counter == 0 {
		return false
	}
	ofc.counter++
	return true
}

func (ofc *OpenFileCounter) Release() uint64 {
	ofc.mu.Lock()
	defer ofc.mu.Unlock()
	if ofc.counter == 0 {
		return 0
	}

	ofc.counter--
	return ofc.counter
}

// Reset drops the count: the handle it counted is gone.
func (ofc *OpenFileCounter) Reset() {
	ofc.mu.Lock()
	defer ofc.mu.Unlock()
	ofc.counter = 0
}

func (ofc *OpenFileCounter) CountOpenDescriptors() uint64 {
	ofc.mu.Lock()
	defer ofc.mu.Unlock()
	return ofc.counter
}
