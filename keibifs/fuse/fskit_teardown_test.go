//go:build darwin && cgo
// +build darwin,cgo

/*
 * fskit_teardown_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockFS serves one file whose Read waits until release is closed.
type blockFS struct {
	FileSystemBase
	entered chan struct{} // closed when the first Read starts
	release chan struct{}
	once    sync.Once
}

func (fs *blockFS) Getattr(path string, st *Stat_t, fh uint64) int {
	switch path {
	case "/":
		st.Mode, st.Nlink = S_IFDIR|0o755, 2
	case "/f":
		st.Mode, st.Nlink, st.Size = S_IFREG|0o444, 1, 10
	default:
		return -ENOENT
	}
	return 0
}

func (fs *blockFS) Open(path string, flags int) (int, uint64) { return 0, 0 }

func (fs *blockFS) Read(path string, buff []byte, ofst int64, fh uint64) int {
	fs.once.Do(func() { close(fs.entered) })
	<-fs.release
	if ofst >= 10 {
		return 0
	}
	return copy(buff, "0123456789"[ofst:])
}

func (fs *blockFS) Readdir(path string, fill func(string, *Stat_t, int64) bool, ofst int64, fh uint64) int {
	fill(".", nil, 0)
	fill("..", nil, 0)
	fill("f", nil, 0)
	return 0
}

// A request still inside the file system when the volume goes away answers into
// the shared region, so the region must stay mapped until it is done.
func TestFSKitTeardown_WaitsForARequestInsideTheFileSystem(t *testing.T) {
	if !strings.Contains(strings.Join(testMountOptions(), " "), "backend="+backendFSKit) {
		t.Skip("the shared region is FSKit's; KEIBIFS_TEST_BACKEND=fskit runs this on a Mac with FUSE")
	}
	fs := &blockFS{entered: make(chan struct{}), release: make(chan struct{})}
	mnt := filepath.Join(t.TempDir(), "m")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	host := NewFileSystemHost(fs)
	done := make(chan bool, 1)
	go func() { done <- host.Mount(mnt, testMountOptions()) }()
	defer exec.Command("/sbin/umount", "-f", mnt).Run() //nolint:errcheck // the volume outlives a stopped host
	deadline := time.Now().Add(10 * time.Second)
	for _, err := os.Stat(filepath.Join(mnt, "f")); err != nil; _, err = os.Stat(filepath.Join(mnt, "f")) {
		if time.Now().After(deadline) {
			host.Unmount()
			t.Fatalf("the mount did not serve /f within 10 s: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	b := host.mnt.Load()
	if b == nil {
		t.Fatal("no FSKit bridge behind the mount")
	}

	go func() { _, _ = os.ReadFile(filepath.Join(mnt, "f")) }() // its Read waits in the file system
	select {
	case <-fs.entered:
	case <-time.After(10 * time.Second):
		close(fs.release)
		t.Fatal("the read did not reach the file system within 10 s")
	}
	b.region.Stop() // the volume goes away, as at a deactivate, with the read still inside
	time.Sleep(time.Second)
	close(fs.release) // the late reply
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Mount did not return within 10 s after the last request was answered")
	}
}
