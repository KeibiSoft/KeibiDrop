// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package tests

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
)

// TestPair holds two connected KeibiDrop peers for integration testing.
type TestPair struct {
	Alice *common.KeibiDrop
	Bob   *common.KeibiDrop
	Relay *MockRelay

	Cancel context.CancelFunc

	AliceSaveDir string
	BobSaveDir   string
	// A FUSE peer's mount dir is the share folder in its volume
	// (filesystem.SharePath), where the friend's files show.
	AliceMountDir string
	BobMountDir   string

	runWg *sync.WaitGroup // tracks Run() goroutines for clean shutdown
}

// PreConnectFunc runs after both peers are constructed, before Run and the
// room handshake. Tests use it to seed save dirs and set pre-connect flags.
type PreConnectFunc func(alice, bob *common.KeibiDrop, aliceSave, bobSave string)

// SetupPeerPair creates two KeibiDrop instances connected through a mock relay.
// Uses t.TempDir() for all directories, dynamic ports in the 26100-26999 range,
// and ::1 for IPv6 loopback. Returns a fully connected pair ready for file operations.
// testReadAheadMB is the read-ahead window of the test peers. The tests run with it off
// (0) unless KD_TEST_READAHEAD_MB says otherwise; the product's default is 64. One run of
// the suite with KD_TEST_READAHEAD_MB=64 covers the read path people have.
func testReadAheadMB() int {
	mb, _ := strconv.Atoi(os.Getenv("KD_TEST_READAHEAD_MB"))
	return mb
}

func SetupPeerPair(t *testing.T, isFuse bool) *TestPair {
	return SetupPeerPairWithTimeout(t, isFuse, 30*time.Second)
}

// SetupFUSEPeerPair creates a pair where Alice has FUSE and Bob has no-FUSE.
// This avoids the cgofuse limitation where two concurrent mounts in the same
// process race on signal handler registration.
func SetupFUSEPeerPair(t *testing.T, timeout time.Duration) *TestPair {
	return setupPeerPairImpl(t, true, false, timeout, nil)
}

// SetupFUSEPeerPairPreConnect is SetupFUSEPeerPair with a pre-connect hook.
func SetupFUSEPeerPairPreConnect(t *testing.T, timeout time.Duration, pre PreConnectFunc) *TestPair {
	return setupPeerPairImpl(t, true, false, timeout, pre)
}

// SetupPeerPairWithTimeout is like SetupPeerPair but with a custom timeout.
func SetupPeerPairWithTimeout(t *testing.T, isFuse bool, timeout time.Duration) *TestPair {
	return setupPeerPairImpl(t, isFuse, isFuse, timeout, nil)
}

// setupPeerPairImpl is the shared implementation for all peer pair constructors.
func setupPeerPairImpl(t *testing.T, aliceFuse bool, bobFuse bool, timeout time.Duration, pre PreConnectFunc) *TestPair {
	t.Helper()
	if aliceFuse || bobFuse {
		// Without FUSE on this host a FUSE pair waits out the mount timeout and
		// fails. Skip, as every FUSE test does.
		skipIfNoFUSE(t)
	}
	require := require.New(t)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)

	// Start mock relay
	relay := NewMockRelay()

	relayURL, err := url.Parse(relay.URL())
	require.NoError(err)

	// Create temp dirs (auto-cleaned by testing framework)
	aliceSave := t.TempDir()
	bobSave := t.TempDir()

	// WinFSP on Windows requires drive-letter mount points; directory-based
	// reparse-point mounts fail without SeCreateSymbolicLinkPrivilege.
	// Use high letters (K:/L:) that are unlikely to already be assigned.
	var aliceMount, bobMount string
	if runtime.GOOS == "windows" && aliceFuse {
		aliceMount = `K:\`
	} else {
		aliceMount = t.TempDir()
	}
	if runtime.GOOS == "windows" && bobFuse {
		bobMount = `L:\`
	} else {
		bobMount = t.TempDir()
	}

	// Warn level to reduce noise.
	logger := testkit.StdoutLogger(slog.LevelWarn)

	// Allocate ports in the 26000-27000 range (handshake validates this range)
	aliceInPort := getFreePortInRange(t, 26100, 26249)
	aliceOutPort := getFreePortInRange(t, 26250, 26399)
	bobInPort := getFreePortInRange(t, 26400, 26549)
	bobOutPort := getFreePortInRange(t, 26550, 26699)

	// Prefetch mode for tests. Default ON (eager) keeps the suite green; set
	// KEIBIDROP_PREFETCH_ON_OPEN=0 to exercise pure on-demand streaming (now
	// correct for random seeks via chunk-aligned fetch).
	prefetchOnOpen := os.Getenv("KEIBIDROP_PREFETCH_ON_OPEN") != "0"
	// live_collab (macFUSE auto_cache): set KEIBIDROP_LIVE_COLLAB=1 to exercise
	// collab-mode cache coherence (same-size in-place edits seen live) and to
	// benchmark its open-path overhead.
	liveCollab := os.Getenv("KEIBIDROP_LIVE_COLLAB") == "1"

	// Create Alice with ::1 loopback
	kdAlice, err := common.NewKeibiDropWithIP(ctx, logger.With("peer", "alice"),
		aliceFuse, relayURL, aliceInPort, aliceOutPort,
		aliceMount, aliceSave, prefetchOnOpen, true, "::1")
	require.NoError(err)
	kdAlice.AutoCache = liveCollab
	kdAlice.ReadAheadWindowMB = testReadAheadMB()

	// Create Bob with ::1 loopback
	kdBob, err := common.NewKeibiDropWithIP(ctx, logger.With("peer", "bob"),
		bobFuse, relayURL, bobInPort, bobOutPort,
		bobMount, bobSave, prefetchOnOpen, true, "::1")
	require.NoError(err)
	kdBob.AutoCache = liveCollab
	kdBob.ReadAheadWindowMB = testReadAheadMB()

	// Exchange fingerprints
	aliceFp, err := kdAlice.ExportFingerprint()
	require.NoError(err)
	bobFp, err := kdBob.ExportFingerprint()
	require.NoError(err)

	require.NoError(kdAlice.AddPeerFingerprint(bobFp))
	require.NoError(kdBob.AddPeerFingerprint(aliceFp))

	if pre != nil {
		pre(kdAlice, kdBob, aliceSave, bobSave)
	}

	// Start Run() loops (tracked via WaitGroup for clean teardown)
	var runWg sync.WaitGroup
	runWg.Add(2)
	go func() { defer runWg.Done(); kdAlice.Run() }()
	go func() { defer runWg.Done(); kdBob.Run() }()

	// Connect: CreateRoom (Alice) and JoinRoom (Bob) concurrently.
	// CreateRoom registers to relay then waits for inbound handshake.
	// JoinRoom fetches from relay then performs outbound handshake.
	aliceReady := testkit.Go(func() error { return kdAlice.CreateRoom() })

	// Wait until Alice has registered on the relay (replaces time.Sleep)
	WaitForCondition(t, 10*time.Second, 50*time.Millisecond, func() bool {
		return relay.EntryCount() > 0
	}, "waiting for Alice to register on relay")

	bobReady := testkit.Go(func() error { return kdBob.JoinRoom() })

	// Wait for both to complete or timeout
	testkit.Run(t, func() error {
		return fp.Steps(
			func() error { return testkit.WithinCtx(ctx, "Alice CreateRoom", aliceReady) },
			func() error { return testkit.WithinCtx(ctx, "Bob JoinRoom", bobReady) },
		)
	})

	// The Run() goroutine sets the running flag after it receives the Start
	// signal. Wait for both flags: a Stop() before the flag is set is a no-op,
	// and the queued Start then resurrects the session the test believes dead.
	WaitForCondition(t, 5*time.Second, 10*time.Millisecond, func() bool {
		return kdAlice.IsRunning() && kdBob.IsRunning()
	}, "waiting for both peers to be running after setup")

	tp := &TestPair{
		Alice:         kdAlice,
		Bob:           kdBob,
		Relay:         relay,
		Cancel:        cancel,
		AliceSaveDir:  aliceSave,
		BobSaveDir:    bobSave,
		AliceMountDir: shareDir(aliceFuse, aliceMount),
		BobMountDir:   shareDir(bobFuse, bobMount),
		runWg:         &runWg,
	}

	t.Cleanup(tp.Teardown)
	return tp
}

// Teardown cleanly shuts down both peers, unmounts filesystems, and cancels context.
func (tp *TestPair) Teardown() {
	// Step 0: Stop connection resilience (health monitor, reconnect, keepalive)
	// before tearing down connections to prevent noisy reconnection attempts.
	if tp.Alice != nil {
		tp.Alice.StopConnectionResilience()
	}
	if tp.Bob != nil {
		tp.Bob.StopConnectionResilience()
	}

	// Step 1: Clean unmount via KeibiDrop's FS API.
	// This unblocks the blocking Mount() call in the Run() goroutine.
	if tp.Alice != nil && tp.Alice.FS != nil {
		tp.Alice.FS.Unmount()
	}
	if tp.Bob != nil && tp.Bob.FS != nil {
		tp.Bob.FS.Unmount()
	}

	// Step 2: Shutdown permanently stops Run() goroutines.
	if tp.Alice != nil {
		tp.Alice.Shutdown()
	}
	if tp.Bob != nil {
		tp.Bob.Shutdown()
	}

	// Step 3: Wait for Run() goroutines to fully exit.
	// This prevents ghost goroutines from re-mounting after teardown.
	if tp.runWg != nil {
		// A timeout is not a failure here. Teardown proceeds either way.
		_ = testkit.Within(5*time.Second, "peer Run goroutines", func() error { tp.runWg.Wait(); return nil })
	}

	// Step 4: Force unmount as fallback.
	for _, dir := range []string{tp.AliceMountDir, tp.BobMountDir} {
		if dir == "" {
			continue
		}
		forceUnmount(dir)
	}

	// Step 5: Wait for macFUSE to fully release /dev/macfuseN devices.
	// Poll until mount points disappear from `mount` output.
	for _, dir := range []string{tp.AliceMountDir, tp.BobMountDir} {
		if dir != "" {
			waitForUnmount(dir, 5*time.Second)
		}
	}

	if tp.Relay != nil {
		tp.Relay.Close()
	}
}

// forceUnmount best-effort detaches a FUSE/WinFsp mount, cross-platform. On
// Linux a libfuse mount must be released with fusermount(3) — /sbin/umount -f
// (macOS) leaves the mount half-dead ("transport endpoint is not connected"),
// which then fails t.TempDir's RemoveAll. macOS uses /sbin/umount; Windows uses
// WinFsp's fsptool.
func forceUnmount(dir string) {
	dir = volumeOf(dir)
	switch runtime.GOOS {
	case "windows":
		exec.Command(`C:\Program Files (x86)\WinFsp\bin\fsptool-x64.exe`, "unmount", dir).Run() //nolint:errcheck,gosec // best-effort cleanup
	case "linux":
		if exec.Command("fusermount3", "-u", dir).Run() == nil { //nolint:errcheck,gosec // best-effort cleanup
			return
		}
		if exec.Command("fusermount", "-u", dir).Run() == nil { //nolint:errcheck,gosec // best-effort cleanup
			return
		}
		// Lazy detach: a busy or wedged mount otherwise leaves the path
		// hanging every later toucher (stat blocks in the kernel).
		if exec.Command("fusermount3", "-uz", dir).Run() == nil { //nolint:errcheck,gosec // best-effort cleanup
			return
		}
		if exec.Command("fusermount", "-uz", dir).Run() == nil { //nolint:errcheck,gosec // best-effort cleanup
			return
		}
		exec.Command("/sbin/umount", "-f", dir).Run() //nolint:errcheck,gosec // best-effort cleanup
	default: // darwin and others
		exec.Command("/sbin/umount", "-f", dir).Run() //nolint:errcheck,gosec // best-effort cleanup
	}
}

// waitForUnmount polls until the given directory no longer appears as a mount point.
// Handles macOS symlink resolution (/var -> /private/var).
// isFUSEMounted reports whether dir is a live mount point: its device id
// differs from its parent's. Touches only the two paths. A mount-table walk
// (`mount`) blocks on ANY wedged mount in the system, so one zombie mount
// poisoned every later test run; this cannot.
// newMountPoint returns a mountpoint path for a spawned peer. Unix FUSE
// needs the directory to exist; WinFsp requires it to NOT exist (the dir
// materializes at mount time and vanishes at unmount).
// shareDir is where a peer's files show: the share folder in a FUSE peer's
// volume, the given dir for a peer without FUSE.
func shareDir(fuse bool, mount string) string {
	if !fuse {
		return mount
	}
	return filesystem.SharePath(mount)
}

// volumeOf is the volume of a share folder: mount checks and unmounts take the
// volume, while tests read and write in the share.
func volumeOf(dir string) string {
	if filepath.Base(dir) == filesystem.ShareFolder {
		return filepath.Dir(dir)
	}
	return dir
}

func newMountPoint(t *testing.T) string {
	t.Helper()
	mp := filepath.Join(t.TempDir(), "mnt")
	if runtime.GOOS != "windows" {
		require.NoError(t, os.MkdirAll(mp, 0o755))
	}
	return mp
}

func isFUSEMounted(dir string) bool {
	dir = volumeOf(dir)
	// Linux: never stat the mountpoint — stat on a wedged FUSE mount blocks
	// in the kernel (soak captures show cleanup stuck in fstatat for 20 m).
	// /proc/self/mounts touches only procfs.
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile("/proc/self/mounts")
		if err != nil {
			return false
		}
		clean := filepath.Clean(dir)
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[1] == clean {
				return true
			}
		}
		return false
	}
	return isMountedDevStat(dir)
}

func waitForUnmount(dir string, timeout time.Duration) {
	// Windows: WinFSP unmounts synchronously via host.Unmount(); no polling needed.
	if runtime.GOOS == "windows" {
		return
	}
	// A timeout is not a failure here. The caller proceeds either way.
	_ = testkit.Poll(timeout, 200*time.Millisecond, func() bool {
		return !isFUSEMounted(dir)
	}, "unmount of "+dir)
}

// WaitForCondition polls until the condition is true or the timeout expires.
// The name is kept because 80 call sites use it.
func WaitForCondition(t *testing.T, timeout time.Duration, interval time.Duration, condition func() bool, description string) {
	t.Helper()
	testkit.Eventually(t, timeout, interval, condition, description)
}

// WaitForRemoteFile waits until a file name appears in the SyncTracker.RemoteFiles map.
func WaitForRemoteFile(t *testing.T, st *synctracker.SyncTracker, fileName string, timeout time.Duration) {
	t.Helper()
	WaitForCondition(t, timeout, 100*time.Millisecond, func() bool {
		st.RemoteFilesMu.RLock()
		defer st.RemoteFilesMu.RUnlock()
		_, ok := st.RemoteFiles[fileName]
		return ok
	}, "waiting for remote file: "+fileName)
}

// WaitForFileOnMount polls os.Stat until a file appears at the given path.
func WaitForFileOnMount(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	WaitForCondition(t, timeout, 200*time.Millisecond, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, "waiting for file on mount: "+path)
}

// WaitForFileAbsent polls until a file no longer exists at the given path.
func WaitForFileAbsent(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	WaitForCondition(t, timeout, 200*time.Millisecond, func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}, "waiting for file removal at: "+path)
}

// getFreePortInRange finds an available TCP port within [low, high].
// A tcp6-only probe sets V6ONLY and misses IPv4 holders (a daemon on
// 127.0.0.1 kept passing the probe, then the peer under test collided).
// The dual-stack wildcard bind conflicts with any listener on the port;
// the explicit v4-loopback bind covers v6only-configured hosts.
func getFreePortInRange(t *testing.T, low, high int) int {
	t.Helper()
	for port := low; port <= high; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue // port in use
		}
		ln.Close()
		ln4, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue // port in use
		}
		ln4.Close()
		return port
	}
	t.Fatalf("no free port found in range [%d, %d]", low, high)
	return 0
}

// isFUSEPresent checks whether FUSE is available on the current platform.
// Duplicated from cmd/internal/checkfuse (which can't be imported due to Go internal rules).
func isFUSEPresent() bool {
	switch runtime.GOOS {
	case "darwin":
		// KD_FUSE_BACKEND=fskit runs the FUSE tests through FSKit (macOS 27 and
		// later, with the KeibiFS file system module switched on).
		if os.Getenv("KD_FUSE_BACKEND") == "fskit" {
			return true
		}
		// Both halves of macFUSE, as checkfuse checks: the library cgofuse
		// loads and the file system bundle. The bundle alone must skip the FUSE
		// tests, not time them out.
		if exists("/usr/local/lib/libfuse.2.dylib") && exists("/Library/Filesystems/macfuse.fs") {
			return true
		}
	case "linux":
		// Sonames, not the -dev symlinks, and both multiarch tuples: otherwise a libfuse3-only
		// or arm64 host reports no FUSE and every FUSE test silently skips.
		for _, dir := range []string{"/lib/x86_64-linux-gnu", "/usr/lib/x86_64-linux-gnu", "/lib/aarch64-linux-gnu", "/usr/lib/aarch64-linux-gnu", "/lib", "/usr/lib"} {
			for _, lib := range []string{"libfuse3.so.3", "libfuse.so.2"} {
				if exists(dir + "/" + lib) {
					return true
				}
			}
		}
	case "windows":
		for _, p := range []string{
			`C:\Windows\System32\winfsp-x64.dll`,
			`C:\Program Files (x86)\WinFsp\bin\winfsp-x64.dll`,
			`C:\Program Files\WinFsp\bin\winfsp-x64.dll`,
			`C:\Program Files (x86)\WinFsp\bin\winfsp-a64.dll`,
		} {
			if exists(p) {
				return true
			}
		}
	}
	return false
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
