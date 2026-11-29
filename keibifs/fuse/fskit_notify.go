//go:build darwin && cgo
// +build darwin,cgo

package fuse

import (
	"os"
	pathpkg "path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/internal/fskit"
	"github.com/KeibiSoft/KeibiDrop/keibifs/wire"
)

// On macOS 27 a module drops what the kernel cached of an item with
// setCacheStateForItem. The module keeps one WaitInvalidate long poll in
// flight, which holds one region slot; its answer carries the queued items.

// FSKit's values for setCacheStateForItem (FSVolumeDataCacheHandler.h).
const (
	coherencyActionInvalidate = 2 // FSKernelCacheCoherencyActionInvalidate
	coherencyActionRevoke     = 4 // FSKernelCacheCoherencyActionRevoke
	coherencyTypeReadCache    = 1 // FSKernelCacheCoherencyTypeReadCache
	cacheModeReadWithCache    = 1 // FSDataCacheModeReadWithCache
	notifyTimeout             = 2 * time.Second
)

// packArgs packs one setCacheStateForItem call as WaitInvalidate.Action, with
// read caching kept.
func packArgs(action uint32) uint32 {
	return action | coherencyTypeReadCache<<8 | cacheModeReadWithCache<<16
}

// notifyMode is what happened to an item behind the volume.
type notifyMode int

const (
	modeChange  notifyMode = iota // its data or attributes changed
	modeRevoke                    // it is gone
	modeNewName                   // a name came: an item still under it can be a leftover
	modePurge                     // a directory whose entries changed (a name came or went)
)

// notifyCalls is the coherency rule: a changed file gets Invalidate, then
// Revoke; a gone item or a file under a new name gets Revoke. A folder gets
// Invalidate where that purges, as a Revoke can hit a folder in use.
func notifyCalls(isDir bool, mode notifyMode, override uint32, invalidatePurges bool) []uint32 {
	inval, revoke := packArgs(coherencyActionInvalidate), packArgs(coherencyActionRevoke)
	switch {
	case override != 0:
		return []uint32{override}
	case mode == modeRevoke:
		return []uint32{revoke}
	case mode == modeNewName && !isDir:
		return []uint32{revoke}
	case mode == modeChange && isDir:
		return []uint32{inval}
	case isDir && invalidatePurges: // a new name, or changed entries
		return []uint32{inval}
	case mode == modeNewName: // a directory, where only Revoke purges
		return []uint32{revoke}
	}
	return []uint32{inval, revoke}
}

// invalidatePurges reports whether Invalidate alone drops a folder's cached
// names at once, also while a process holds it: macOS 27.2 and later.
// Re-measure with kfsinvalidate -negative before moving the boundary.
var invalidatePurges = sync.OnceValue(func() bool {
	v, err := syscall.Sysctl("kern.osproductversion")
	return err != nil || invalidatePurgesOn(v)
})

// invalidatePurgesOn is invalidatePurges for a product version. An unreadable
// version takes the 27.2 rule: its failure is a stale listing, milder than
// ESTALE on a folder in use.
func invalidatePurgesOn(version string) bool {
	parts := strings.SplitN(strings.TrimSpace(version), ".", 3)
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return true
	}
	minor := 0
	if len(parts) > 1 {
		minor, _ = strconv.Atoi(parts[1])
	}
	return major > 27 || (major == 27 && minor >= 2)
}

// invalidation is one item whose kernel caches the module must drop, and the
// channel its errno goes to.
type invalidation struct {
	id     uint64
	args   uint32 // as WaitInvalidate.Action: action | type<<8 | mode<<16
	result chan int32
}

// invalidations connects Notify to the module's long poll.
type invalidations struct {
	queue    chan *invalidation
	stop     chan struct{}
	stopOnce sync.Once
	mu       sync.Mutex
	inflight *invalidation            // sent to the module, its errno not back yet
	queued   map[invKey]*invalidation // in the queue, not yet taken by the module
	override uint32                   // KEIBIFS_INVALIDATE: one call instead of the rule; 0 for the rule
}

// invKey names one setCacheStateForItem call: an item and its arguments.
type invKey struct {
	id   uint64
	args uint32
}

func newInvalidations() *invalidations {
	return &invalidations{
		queue:    make(chan *invalidation, 256),
		stop:     make(chan struct{}),
		queued:   map[invKey]*invalidation{},
		override: overrideArgs(os.Getenv("KEIBIFS_INVALIDATE")),
	}
}

// overrideArgs packs KEIBIFS_INVALIDATE ("action,type,mode", FSKit's values),
// an experiment switch that replaces the coherency rule with that one call. It
// returns 0, the rule, for anything else.
func overrideArgs(s string) uint32 {
	p := strings.Split(s, ",")
	if len(p) != 3 {
		return 0
	}
	var v [3]uint32
	for i := range p {
		n, err := strconv.ParseUint(strings.TrimSpace(p[i]), 10, 8)
		if err != nil {
			return 0
		}
		v[i] = uint32(n)
	}
	return v[0] | v[1]<<8 | v[2]<<16
}

// close makes the poll answer ECANCELED from now on: the volume goes away. It
// also answers ECANCELED to the item in flight and to every queued one, so no
// Notify waits out its timeout.
func (q *invalidations) close() {
	q.stopOnce.Do(func() {
		close(q.stop)
		q.mu.Lock()
		if q.inflight != nil {
			q.inflight.result <- int32(syscall.ECANCELED)
			q.inflight = nil
		}
		q.mu.Unlock()
		for {
			select {
			case inv := <-q.queue:
				q.mu.Lock()
				delete(q.queued, invKey{inv.id, inv.args})
				q.mu.Unlock()
				inv.result <- int32(syscall.ECANCELED)
			default:
				return
			}
		}
	})
}

// isLongPoll reports a request that the serving thread must not answer
// inline: its answer waits for the next Notify.
func isLongPoll(s *fskit.Slot) bool { return s.Op() == wire.OpWaitInvalidate }

// waitInvalidate answers the module's long poll. It hands the errno of the
// previous item to its Notify, then waits for the next item or for the end.
func (b *bridge) waitInvalidate(s *fskit.Slot, used *int) int32 {
	var in wire.WaitInvalidateIn
	in.Decode(s.Req, s.Var)
	q := b.inval
	q.mu.Lock()
	prev := q.inflight
	q.inflight = nil
	q.mu.Unlock()
	if prev != nil {
		prev.result <- int32(in.DoneErr) // buffered: never blocks
	}
	select {
	case inv := <-q.queue:
		q.mu.Lock()
		delete(q.queued, invKey{inv.id, inv.args})
		q.inflight = inv
		q.mu.Unlock()
		out := wire.WaitInvalidateOut{Item: wire.ItemID(inv.id), Action: inv.args}
		out.Encode(s.Resp, s.Var, used)
		return 0
	case <-q.stop:
		return int32(syscall.ECANCELED)
	}
}

// idOf returns the item ID that FSKit holds for path, walking its names from
// the root, and false when FSKit holds no item for it.
func (t *nodes) idOf(path string) (uint64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	id := uint64(rootID)
	for _, name := range strings.Split(path, "/") {
		if name == "" {
			continue
		}
		next, ok := t.byName[nameKey{parent: id, name: name}]
		if !ok {
			return 0, false
		}
		id = next
	}
	n, ok := t.byID[id]
	return id, ok && n.live
}

// notifyFSKit asks the kernel to drop what it cached of p. A gone or new name
// revokes p's item and purges the parent's names; anything else is a change.
// False when a call on p's item did not apply.
func (host *FileSystemHost) notifyFSKit(p string, action uint32) bool {
	ok := host.notifyFSKitItem(p, action)
	if namesChange(action) {
		host.purgeDirsFSKit([]string{pathpkg.Dir(p)})
	}
	return ok
}

// namesChange reports whether the NOTIFY_* bits say a name came or went, so
// that the parent directory's cached names change.
func namesChange(action uint32) bool {
	return action&(NOTIFY_UNLINK|NOTIFY_RMDIR|NOTIFY_CREATE|NOTIFY_MKDIR) != 0
}

// notifyFSKitItem is notifyFSKit without the parent purge: the calls on p's
// own item only.
func (host *FileSystemHost) notifyFSKitItem(p string, action uint32) bool {
	if !namesChange(action) {
		return host.notifyErrno(p, modeChange) == 0
	}
	mode := modeNewName
	if action&(NOTIFY_UNLINK|NOTIFY_RMDIR) != 0 {
		mode = modeRevoke // gone (also when a new item took the name since)
	}
	rc := host.notifyErrno(p, mode)
	return rc == 0 || rc == int(syscall.ENOENT)
}

// purgeDirsFSKit purges each directory's cached names once (notifyCalls,
// modePurge), best effort.
func (host *FileSystemHost) purgeDirsFSKit(dirs []string) {
	for _, d := range dirs {
		host.notifyErrno(d, modePurge)
	}
}

// NotifyErrno is Notify with the reason on an FSKit mount: 0, ENOENT (no item),
// ENODEV (not mounted), ENOSYS (FUSE), EAGAIN (queue full), ETIMEDOUT (no
// answer in 2 s), else the errno of the first call that failed.
func (host *FileSystemHost) NotifyErrno(path string) int {
	return host.notifyErrno(host.outerPath(path), modeChange)
}

// notifyErrno is NotifyErrno for what happened to the item (notifyMode).
func (host *FileSystemHost) notifyErrno(path string, mode notifyMode) int {
	b := host.mnt.Load()
	if b == nil && host.loadFuse() != nil {
		return int(syscall.ENOSYS)
	}
	if b == nil || b.inval == nil {
		return int(syscall.ENODEV)
	}
	id, ok := b.nodes.idOf(path)
	if !ok {
		return int(syscall.ENOENT)
	}
	_, _, isDir, _ := b.nodes.info(id)
	for _, args := range notifyCalls(isDir, mode, b.inval.override, invalidatePurges()) {
		if rc := b.notifyID(id, args); rc != 0 {
			return rc
		}
	}
	return 0
}

// notifyID has the module make one setCacheStateForItem call (args as
// WaitInvalidate.Action) on item id and returns its errno, as NotifyErrno does.
func (b *bridge) notifyID(id uint64, args uint32) int {
	select {
	case <-b.inval.stop:
		return int(syscall.ENODEV) // the volume is going away
	default:
	}
	q := b.inval
	k := invKey{id, args}
	q.mu.Lock()
	if _, ok := q.queued[k]; ok {
		// The same call is queued and not yet taken by the module, so it has
		// still to run and covers this one: a burst of new names in one folder
		// revokes the folder once, not once per name.
		q.mu.Unlock()
		atomic.AddInt64(&b.stats.invMerged, 1)
		return 0
	}
	inv := &invalidation{id: id, args: args, result: make(chan int32, 1)}
	q.queued[k] = inv
	q.mu.Unlock()
	select {
	case q.queue <- inv:
		atomic.AddInt64(&b.stats.invSent, 1)
	default:
		q.mu.Lock()
		delete(q.queued, k)
		q.mu.Unlock()
		return int(syscall.EAGAIN)
	}
	t := time.NewTimer(notifyTimeout)
	defer t.Stop()
	select {
	case rc := <-inv.result:
		return int(rc)
	case <-b.inval.stop:
		return int(syscall.ENODEV)
	case <-t.C:
		return int(syscall.ETIMEDOUT)
	}
}
