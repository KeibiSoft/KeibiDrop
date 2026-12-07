// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build linux && !android

package filesystem

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// wedgeFS is hangFS, and once a read is stuck, every Getattr blocks too: a
// daemon whose handlers all wait on the lock that the stuck read holds.
type wedgeFS struct {
	hangFS
	readStuck atomic.Bool
}

func (w *wedgeFS) Read(path string, buff []byte, ofst int64, fh uint64) int {
	w.readStuck.Store(true)
	return w.hangFS.Read(path, buff, ofst, fh)
}

func (w *wedgeFS) Getattr(path string, st *winfuse.Stat_t, fh uint64) int {
	if w.readStuck.Load() {
		<-w.release
		return -winfuse.EIO
	}
	return w.hangFS.Getattr(path, st, fh)
}

// The failsafe must not call into the mount that it frees. Here every Getattr
// waits behind the stuck read, so a stat of the mount point waits too. The
// abort must return, and the reader must be freed.
func TestStuckCallReleasesTheMount_GetattrStuckToo(t *testing.T) {
	if testing.Short() {
		t.Skip("mounts a file system")
	}
	release := make(chan struct{})
	mnt := filepath.Join(t.TempDir(), "m")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	host := winfuse.NewFileSystemHost(&wedgeFS{hangFS: hangFS{release: release}})
	type failsafeResult struct {
		err  error
		took time.Duration
	}
	aborted := make(chan failsafeResult, 1)
	host.SetOpWatchdog(winfuse.NewOpWatchdog(100*time.Millisecond, time.Second, nil, func(string, time.Duration) {
		go func() {
			t0 := time.Now()
			err := abortKernelSide(mnt)
			took := time.Since(t0)
			host.Unmount()
			aborted <- failsafeResult{err, took}
		}()
	}))
	served := make(chan bool, 1)
	go func() { served <- host.Mount(mnt, nil) }()
	// Whatever happens below, the stuck handlers return at the end.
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

	// Open, then read, with no stat between them: the read sticks first.
	readErr := make(chan error, 1)
	go func() {
		fh, err := os.Open(f)
		if err == nil {
			_, err = fh.Read(make([]byte, 4096))
			_ = fh.Close()
		}
		readErr <- err
	}()
	deadline := time.After(20 * time.Second)
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("the read of a stuck file returned data")
		}
	case <-deadline:
		t.Fatal("a reader stayed frozen: the failsafe did not release the mount")
	}
	select {
	case r := <-aborted:
		if r.err != nil {
			t.Fatalf("the kernel-side release failed: %v", r.err)
		}
		t.Logf("the kernel-side release, fusermount included, returned after %v", r.took)
	case <-deadline:
		t.Fatal("the failsafe did not return")
	}
}

// The mount list: escapes undone, FUSE mounts only, and the last FUSE mount at
// the path wins, with the device number in the kernel's encoding.
func TestFuseConnectionIn(t *testing.T) {
	list := strings.Join([]string{
		`25 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw`,
		`36 25 0:52 / /tmp/a\040b/m rw,nosuid,nodev,relatime shared:2 - fuse.kd kd rw,user_id=1000,group_id=1000`,
		`37 25 0:53 / /tmp/other rw,relatime - fuse /dev/fuse rw`,
		`38 36 8:2 / /tmp/disk rw,relatime - ext4 /dev/sda2 rw`,
		`39 36 0:60 / /tmp/a\040b/m rw,relatime master:3 - fuse.kd kd rw`,
		`40 25 12:3 / /tmp/blk rw - fuse /dev/x rw`,
	}, "\n")
	for _, c := range []struct {
		path string
		want uint64
		ok   bool
	}{
		{"/tmp/a b/m", 60, true}, // two FUSE mounts there: the top one
		{"/tmp/other", 53, true},
		{"/tmp/blk", 12<<20 | 3, true},
		{"/tmp/disk", 0, false}, // not FUSE
		{"/tmp", 0, false},
	} {
		got, ok, err := fuseConnectionIn(strings.NewReader(list), []string{c.path})
		if err != nil || ok != c.ok || got != c.want {
			t.Errorf("%s: got %d, %v, %v; want %d, %v", c.path, got, ok, err, c.want, c.ok)
		}
	}
}
