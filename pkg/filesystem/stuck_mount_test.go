// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// hangFS serves one file whose every read blocks until release closes: a call
// stuck in the file system process, the case the failsafe exists for.
type hangFS struct {
	winfuse.FileSystemBase
	release chan struct{}
}

func (h *hangFS) Getattr(path string, st *winfuse.Stat_t, fh uint64) int {
	switch path {
	case "/":
		st.Mode = winfuse.S_IFDIR | 0o555
		return 0
	case "/f":
		st.Mode = winfuse.S_IFREG | 0o444
		st.Size = 4096
		return 0
	}
	return -winfuse.ENOENT
}

func (h *hangFS) Open(path string, flags int) (int, uint64) { return 0, 1 }

func (h *hangFS) Read(path string, buff []byte, ofst int64, fh uint64) int {
	<-h.release
	return -winfuse.EIO
}

// A read stuck in the file system process must not freeze the program that made
// it: past the abort age the watchdog releases the mount in the kernel, and the
// read fails instead of waiting forever. The test runs where a FUSE mount can be
// made: macFUSE or FSKit, Linux FUSE, WinFsp.
func TestStuckCallReleasesTheMount(t *testing.T) {
	if testing.Short() {
		t.Skip("mounts a file system")
	}
	if runtime.GOOS == "windows" {
		t.Skip("WinFsp frees a stuck caller only when the handler returns: needs the host to answer by the deadline (not built yet)")
	}
	// cgofuse mounts with macFUSE here and panics without it ("cannot find
	// FUSE"), and a Mac on macOS 27 has FSKit only unless someone installs it.
	if runtime.GOOS == "darwin" && !MacFUSEInstalled(func(p string) bool { _, err := os.Stat(p); return err == nil }) {
		t.Skip("needs macFUSE: daemon_timeout is the macFUSE release this test proves")
	}
	release := make(chan struct{})
	mnt := filepath.Join(t.TempDir(), "m")
	if runtime.GOOS != "windows" { // WinFsp creates its mount point
		if err := os.Mkdir(mnt, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	host := winfuse.NewFileSystemHost(&hangFS{release: release})
	aborted := make(chan string, 1)
	// The failsafe reports here and the test logs it: its goroutine can end
	// after the test, and a t.Logf after the end panics.
	released := make(chan string, 1)
	host.SetOpWatchdog(winfuse.NewOpWatchdog(100*time.Millisecond, time.Second, nil, func(op string, _ time.Duration) {
		aborted <- op
		go func() {
			t0 := time.Now()
			kerr := abortKernelSide(mnt)
			ok := host.Unmount()
			released <- fmt.Sprintf("failsafe for %q: kernel-side release err=%v, host.Unmount=%v, took %v", op, kerr, ok, time.Since(t0))
		}()
	}))
	// macFUSE: the kernel's daemon_timeout is what frees a stuck caller there (a
	// forced unmount from this process does not), so the test mounts with it, short.
	var opts []string
	if runtime.GOOS == "darwin" {
		opts = []string{"-o", "daemon_timeout=2"}
	}
	served := make(chan bool, 1)
	go func() { served <- host.Mount(mnt, opts) }()
	// Whatever happens below, the stuck handler returns at the end, so a failed
	// release cannot leave a process waiting on this mount.
	t.Cleanup(func() {
		close(release)
		host.Unmount()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
		}
	})

	f := filepath.Join(mnt, "f")
	up := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(f); err == nil {
			up = true
			break
		}
		select {
		case <-served:
			t.Skip("no FUSE mount can be made here")
		default:
		}
	}
	if !up {
		t.Skip("the test mount did not come up")
	}

	readErr := make(chan error, 1)
	go func() {
		_, err := os.ReadFile(f)
		readErr <- err
	}()
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("the read of a stuck file returned data")
		}
		t.Logf("the stuck read failed with %v instead of waiting", err)
	case <-time.After(20 * time.Second):
		fired := "no"
		select {
		case op := <-aborted:
			fired = op
			aborted <- op
		default:
		}
		backend, _ := MacMountBackend()
		t.Fatalf("a reader stayed frozen on a stuck call: the failsafe did not release the mount (fired: %s, backend %q)", fired, backend)
	}
	if runtime.GOOS == "darwin" {
		return // the kernel's daemon_timeout freed it
	}
	select {
	case op := <-aborted:
		if op != "read" {
			t.Fatalf("the failsafe fired for %q, want the stuck read", op)
		}
	default:
		t.Fatal("the read failed, but not through the failsafe")
	}
	select {
	case s := <-released:
		t.Log(s)
	case <-time.After(10 * time.Second):
		t.Fatal("the failsafe did not return")
	}
}
