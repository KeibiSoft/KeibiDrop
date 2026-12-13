//go:build darwin && cgo
// +build darwin,cgo

package fuse

import (
	"fmt"
	"math/bits"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/KeibiSoft/KeibiDrop/keibifs/internal/fskit"
)

// With "-o backend=fskit" a FileSystemHost mounts through FSKit: the KeibiFS
// module forwards every call to this process through App Group shared memory.
// The module must be switched on in System Settings.

const (
	appGroup  = "74WXJSBRUQ.keibifs" // the module's App Group entitlement: team ID plus name
	serveSpin = 20 * time.Microsecond
	// handlerWait bounds the teardown's wait for requests still being answered.
	handlerWait = 5 * time.Second
)

var mountSeq uint32

// fskitMounts counts the FSKit mounts this process serves. FSKit calls carry
// no caller identity to this process, so while one is served Getcontext gives
// the process's own uid and gid: the mount belongs to the user who mounted it.
var fskitMounts atomic.Int32

// fuseLoads tells, once per process, whether a FUSE library can be loaded.
// cgofuse caches only a successful load, so without this a Mac without FUSE
// retried its dlopen paths on every Getcontext.
var fuseLoads = sync.OnceValue(func() bool { return 0 != c_hostFuseInit() })

// backendContext is Getcontext's answer when the call has no FUSE context:
// while an FSKit mount is served, or when FUSE cannot be loaded at all (so a
// process on a Mac without macFUSE never loads or calls libfuse for it).
func backendContext() (uid uint32, gid uint32, pid int, ok bool) {
	if 0 == fskitMounts.Load() && fuseLoads() {
		return 0, 0, 0, false
	}
	return uint32(os.Getuid()), uint32(os.Getgid()), 0, true
}

// bridge serves one FSKit mount: requests from the region, answered through
// the file system's FileSystemInterface.
type bridge struct {
	host       *FileSystemHost
	fs         FileSystemInterface
	nodes      *nodes
	region     *fskit.Region
	mountpoint string
	source     string
	done       chan struct{}
	mu         sync.Mutex
	gen        uint64
	inline     int // dispatch: 0 a goroutine per request, 1 always inline, 2 inline when alone
	counting   bool
	stats      bridgeStats
	spin       time.Duration  // how long the server spins for the next request before parking
	inval      *invalidations // Notify's queue to the module's long poll (macOS 27)
	handlers   sync.WaitGroup // requests answered on their own goroutines (spawn)
	grant      uint32         // the coherency type the module grants on open (macOS 27)
	uid, gid   int64          // -o uid=N, gid=N: the owner every item reports; -1 to report the file system's
}

// serve takes waiting requests and answers them. KEIBIFS_DISPATCH picks
// "goroutine" (the default), "inline", which stalls a method that uses its own
// mount, or "auto", inline while only one request waits.
func (b *bridge) serve() {
	defer close(b.done)
	switch os.Getenv("KEIBIFS_DISPATCH") {
	case "inline":
		b.inline = 1
	case "auto":
		b.inline = 2
	default:
		b.inline = 0
	}
	for {
		ready := b.region.Take(b.spin)
		if ready&fskit.Stop != 0 {
			return
		}
		if b.inline == 1 || b.inline == 2 && ready&(ready-1) == 0 {
			for ; ready != 0; ready &= ready - 1 {
				s := b.region.Slot(bits.TrailingZeros64(ready))
				if isLongPoll(s) {
					// Its answer waits for the next Notify: never on this
					// thread.
					b.spawn(s)
					continue
				}
				b.handle(s)
			}
			continue
		}
		for ; ready != 0; ready &= ready - 1 {
			b.spawn(b.region.Slot(bits.TrailingZeros64(ready)))
		}
	}
}

// spawn answers s on its own goroutine. The teardown waits for it before the
// region goes away: serve returns at Stop while such a request can still be
// inside the file system, and its reply writes into the region.
func (b *bridge) spawn(s *fskit.Slot) {
	b.handlers.Add(1)
	go func() {
		defer b.handlers.Done()
		b.handle(s)
	}()
}

// waitHandlers waits up to d for the requests still being answered; false
// when some still run after d.
func (b *bridge) waitHandlers(d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		b.handlers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// beat stamps the region's heartbeat every 100 ms while the mount is served,
// so the module can tell a live host from a dead one (kfs_shm.h, liveness).
func (b *bridge) beat() {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		b.region.Beat()
		select {
		case <-b.done:
			return
		case <-t.C:
		}
	}
}

// splitMount finds the mount point in the arguments when it is not given,
// as cgofuse allows, and drops the options FSKit has no use for.
func splitMount(mountpoint string, opts []string) string {
	if mountpoint != "" {
		return mountpoint
	}
	for i := 0; i < len(opts); i++ {
		switch o := opts[i]; {
		case o == "-o":
			i++
		case strings.HasPrefix(o, "-"):
		default:
			mountpoint = o
		}
	}
	return mountpoint
}

// mountSource is the module's mount source for region id: the module opens
// the region named in its last path component, and "+access" makes it check
// access on every call instead of the kernel (fskit_access).
func mountSource(dir, id string, access bool) string {
	src := id + "+bridge"
	if access {
		src += "+access"
	}
	return filepath.Join(dir, "keibifs", src)
}

// mountBackend mounts through FSKit and serves until an Unmount, umount(8) or a
// signal. It returns false if the mount fails, as when the module is off.
func (host *FileSystemHost) mountBackend(mountpoint string, o mountOptions) bool {
	if o.backend != backendFSKit {
		fmt.Fprintf(os.Stderr, "cgofuse: unknown backend %q\n", o.backend)
		return false
	}
	mountpoint = splitMount(mountpoint, o.rest)
	if mountpoint == "" {
		return false
	}
	if abs, err := filepath.Abs(mountpoint); err == nil {
		mountpoint = abs
	}
	id := fmt.Sprintf("%x%x", os.Getpid()&0xffffff, atomic.AddUint32(&mountSeq, 1)&0xff)
	region, err := fskit.Create(appGroup + "/" + id)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cgofuse: shared memory:", err)
		return false
	}
	b := &bridge{host: host, fs: host.fsop, nodes: newNodes(), region: region, mountpoint: mountpoint,
		source: mountSource(os.TempDir(), id, o.fskitAccess), done: make(chan struct{}),
		counting: os.Getenv("KEIBIFS_STATS") == "1", spin: serveSpin, inval: newInvalidations(),
		grant: coherencyTypeReadCache, uid: o.uid, gid: o.gid}
	if us, err := strconv.Atoi(os.Getenv("KEIBIFS_SPIN_US")); err == nil && us >= 0 {
		b.spin = time.Duration(us) * time.Microsecond
	}
	host.mnt.Store(b)
	fskitMounts.Add(1)
	defer func() {
		region.MarkDead() // a module thread still waiting gets ENOTCONN, not a wedge
		// A request still inside the file system answers into the region:
		// end the long poll, wait for the others, and unmap only then. After
		// the wait the region stays mapped, a leak instead of a crash.
		b.inval.close()
		if b.waitHandlers(handlerWait) {
			region.Close()
		} else {
			fmt.Fprintln(os.Stderr, "cgofuse: FSKit requests still running at unmount; the region stays mapped")
		}
		os.Remove(b.source)
		fskitMounts.Add(-1)
		host.mnt.Store(nil)
	}()
	if err := os.MkdirAll(b.source, 0o700); err != nil {
		return false
	}
	host.fsop.Init()
	go b.beat()
	go b.serve()
	module, _ := PickFSKitModule()
	mounted, failed, err := mountFirst(mountTypes(module), func(fsType string) ([]byte, error) {
		return exec.Command("/sbin/mount", "-t", fsType, b.source, mountpoint).CombinedOutput()
	})
	if err == nil && len(failed) > 0 {
		fmt.Fprintf(os.Stderr, "cgofuse: mounted through %s; %s\n", mounted, strings.Join(failed, "; "))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "cgofuse: mount: %v\n", err)
		region.Stop()
		<-b.done
		host.fsop.Destroy()
		return false
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		select {
		case <-sig:
			host.Unmount()
		case <-b.done:
		}
	}()
	<-b.done
	signal.Stop(sig)
	host.fsop.Destroy()
	return true
}

// unmountFSKit unmounts an FSKit mount (Unmount, when host.mnt is set).
func (host *FileSystemHost) unmountFSKit() bool {
	b := host.mnt.Load()
	if b == nil {
		return false
	}
	return unmountForced(b.mountpoint, func(args ...string) error {
		out, err := exec.Command("/sbin/umount", args...).CombinedOutput()
		if err != nil {
			fmt.Fprintf(os.Stderr, "cgofuse: umount %s: %v: %s\n", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return err
	})
}
