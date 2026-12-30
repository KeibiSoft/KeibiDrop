// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build (darwin || linux) && !android && cgo

package filesystem

/*
#include <dlfcn.h>
#include <stdlib.h>

// libfuse 2 and 3 both start struct fuse_context with the struct fuse pointer.
struct kd_fuse_context { void *fuse; };
typedef struct kd_fuse_context *(*kd_get_context_fn)(void);
typedef int (*kd_invalidate_path_fn)(void *, const char *);

// kd_libfuse returns the libfuse that cgofuse loaded. It loads no other.
static void *kd_libfuse(void) {
#if defined(__APPLE__)
	const char *names[] = {"/usr/local/lib/libfuse.2.dylib", "/usr/local/lib/libosxfuse.2.dylib",
		"/usr/local/lib/libfuse-t.dylib", 0};
#else
	const char *names[] = {"libfuse.so.2", "libfuse3.so.3", 0};
#endif
	for (int i = 0; names[i]; i++) {
		void *h = dlopen(names[i], RTLD_NOW | RTLD_NOLOAD);
		if (h) return h;
	}
	return 0;
}

// The mount's struct fuse and fuse_invalidate_path, returned by value: Go
// passes no pointer of its own to C.
typedef struct { void *self; void *inval; } kd_handles;

// kd_kernel_cache_handles gives the mount's handles. Call it on a FUSE
// thread: fuse_get_context is valid only there. macFUSE and libfuse 3 have
// fuse_invalidate_path; libfuse 2 on Linux has none.
static kd_handles kd_kernel_cache_handles(void) {
	kd_handles out = {0, 0};
	void *h = kd_libfuse();
	if (!h) return out;
	kd_get_context_fn get = (kd_get_context_fn)dlsym(h, "fuse_get_context");
	struct kd_fuse_context *c = get ? get() : 0;
	out.self = c ? c->fuse : 0;
	out.inval = dlsym(h, "fuse_invalidate_path");
	dlclose(h); // cgofuse holds its own reference to the library.
	return out;
}

static int kd_invalidate_path(void *inval, void *self, const char *path) {
	return ((kd_invalidate_path_fn)inval)(self, path);
}
*/
import "C"

import (
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	pathpkg "path"
	"sync"
	"unsafe"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// kernelCache drops the kernel's cached pages of a path a friend changed.
// macFUSE keeps the pages of a file whose size did not change, and ignores
// KeepCache=false, so without this a same-length change (git's 41-byte refs)
// is never seen. Linux drops the pages at each open (KeepCache=false). One
// mount per process (cgofuse), so one set of handles.
var kernelCache struct {
	mu     sync.RWMutex
	self   unsafe.Pointer // the mount's struct fuse; nil when not mounted
	inval  unsafe.Pointer // fuse_invalidate_path; nil when libfuse has none
	notify kernelNotifier // the host; nil when not mounted
	top    string         // "/" + the share folder libfuse sees the files under; "" for none
}

// kernelNotifier is the mount's host. NotifyItem drops what the kernel holds of
// one path; PurgeDirs drops the cached names of folders, once per batch.
type kernelNotifier interface {
	NotifyItem(path string, action uint32) bool
	PurgeDirs(dirs []string)
}

// setKernelNotify gives invalidateKernelCache and the kernel push the host (nil
// forgets it). FSKit drops kernel caches through Notify; FUSE's Notify reports
// false, and libfuse does the work.
func setKernelNotify(n kernelNotifier) {
	kernelCache.mu.Lock()
	kernelCache.notify = n
	kernelCache.mu.Unlock()
}

// setKernelTop gives the libfuse fallback the share folder ("/Teleport", or ""
// for none): libfuse takes the volume's paths, and the share folder is a level
// above the file system's "/" (share.go). The host maps its own notify calls.
func setKernelTop(top string) {
	kernelCache.mu.Lock()
	kernelCache.top = top
	kernelCache.mu.Unlock()
}

// volumePathLocked is a path of the file system as the volume shows it. The
// caller holds kernelCache.mu.
func volumePathLocked(path string) string {
	switch top := kernelCache.top; {
	case top == "" || path == "":
		return path
	case path == "/":
		return top
	default:
		return top + path
	}
}

// captureKernelCache keeps the handles for invalidateKernelCache. Init calls
// it on a FUSE thread.
func (d *Dir) captureKernelCache() {
	h := C.kd_kernel_cache_handles()
	self, inval := unsafe.Pointer(h.self), unsafe.Pointer(h.inval)
	kernelCache.mu.Lock()
	kernelCache.self, kernelCache.inval = self, inval
	kernelCache.mu.Unlock()
	// libfuse's handles only: FSKit has none and drops its caches through the
	// host's notifier (setKernelNotify) instead.
	d.logger.Info("Kernel cache invalidation through libfuse", "available", self != nil && inval != nil)
}

// releaseKernelCache forgets the handles before the host frees the mount. It
// waits for an invalidation in progress.
func (d *Dir) releaseKernelCache() {
	kernelCache.mu.Lock()
	kernelCache.self, kernelCache.inval = nil, nil
	kernelCache.mu.Unlock()
}

// invalidateKernelCache makes the next read of path reach Read. It runs on its
// own goroutine with no lock of the caller held: the kernel can wait for a
// read of the same file in progress.
func (d *Dir) invalidateKernelCache(path string) {
	go func() {
		kernelCache.mu.RLock()
		defer kernelCache.mu.RUnlock()
		if n := kernelCache.notify; n != nil && n.NotifyItem(path, winfuse.NOTIFY_UTIME|winfuse.NOTIFY_TRUNCATE) {
			if fuseOpLog {
				d.logger.Debug("oplog kernel invalidate", "path", path, "via", "host notify")
			}
			return
		}
		rc, ok := kernelFallback.Load()(volumePathLocked(path))
		if ok && fuseOpLog {
			d.logger.Debug("oplog kernel invalidate", "path", path, "rc", rc)
		}
	}()
}

// libfuseInvalidateLocked runs fuse_invalidate_path when this libfuse has it,
// so the next access asks the file system again. The caller holds
// kernelCache.mu. rc -ENOENT means the kernel never looked the path up.
func libfuseInvalidateLocked(path string) (rc int, ok bool) {
	if kernelCache.self == nil || kernelCache.inval == nil {
		return 0, false
	}
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	return int(C.kd_invalidate_path(kernelCache.inval, kernelCache.self, cpath)), true
}

// kernelFallback is libfuseInvalidateLocked; a test replaces it.
var kernelFallback = seam.New(libfuseInvalidateLocked)

// kernelChange is one change pushed to the kernel: a path and its NOTIFY_*
// action (refresh.go notifyAction).
type kernelChange struct {
	path   string
	action uint32
}

// kernelPush queues changes for the kernel; pushKernelWork sends them in order.
// Queueing never blocks or drops: on FSKit an unpushed change stays stale for
// good.
var kernelPush struct {
	mu      sync.Mutex
	pending []kernelChange
	index   map[string]int // path -> its place in pending
	running bool           // a pushKernelWork goroutine owns the queue
}

// pushKernelChange tells the kernel what a friend did to path. FSKit expires
// nothing it caches, so every remote change comes here. Queued changes to one
// path merge their action bits, so a remove then a create keeps both.
func pushKernelChange(path string, action uint32) {
	kernelPush.mu.Lock()
	defer kernelPush.mu.Unlock()
	if i, ok := kernelPush.index[path]; ok {
		kernelPush.pending[i].action |= action
	} else {
		if kernelPush.index == nil {
			kernelPush.index = map[string]int{}
		}
		kernelPush.index[path] = len(kernelPush.pending)
		kernelPush.pending = append(kernelPush.pending, kernelChange{path, action})
	}
	if !kernelPush.running {
		kernelPush.running = true
		go pushKernelWork()
	}
}

// pushKernelWork sends the queued changes in order. Each batch sends every
// path's calls, then purges each parent of a new or gone name once.
func pushKernelWork() {
	for {
		kernelPush.mu.Lock()
		batch := kernelPush.pending
		kernelPush.pending, kernelPush.index = nil, nil
		if len(batch) == 0 {
			kernelPush.running = false
			kernelPush.mu.Unlock()
			return
		}
		kernelPush.mu.Unlock()
		kernelCache.mu.RLock()
		if n := kernelCache.notify; n != nil {
			var parents []string
			seen := map[string]bool{}
			for _, c := range batch {
				// A FUSE host declines: a removed name would stay cached until
				// its entry expires, so it takes the libfuse fallback.
				if !n.NotifyItem(c.path, c.action) && c.action&(winfuse.NOTIFY_UNLINK|winfuse.NOTIFY_RMDIR) != 0 {
					kernelFallback.Load()(volumePathLocked(c.path))
				}
				if c.action&(winfuse.NOTIFY_CREATE|winfuse.NOTIFY_MKDIR|winfuse.NOTIFY_UNLINK|winfuse.NOTIFY_RMDIR) != 0 {
					if dir := pathpkg.Dir(c.path); !seen[dir] {
						seen[dir] = true
						parents = append(parents, dir)
					}
				}
			}
			if len(parents) > 0 {
				n.PurgeDirs(parents)
			}
		}
		kernelCache.mu.RUnlock()
	}
}
