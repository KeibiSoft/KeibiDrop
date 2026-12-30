//go:build darwin || linux
// +build darwin linux

/*
 * topfolder_mount_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"testing"
	"time"
)

// lateFS is a folder whose files appear behind the mount.
type lateFS struct {
	FileSystemBase
	mu    sync.Mutex
	files map[string][]byte
}

func (fs *lateFS) add(path string, data []byte) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.files[path] = data
}

func (fs *lateFS) Getattr(path string, st *Stat_t, fh uint64) int {
	if path == "/" {
		st.Mode, st.Nlink = S_IFDIR|0o755, 2
		return 0
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	data, ok := fs.files[path]
	if !ok {
		return -ENOENT
	}
	st.Mode, st.Nlink, st.Size = S_IFREG|0o444, 1, int64(len(data))
	return 0
}

func (fs *lateFS) Readdir(path string, fill func(string, *Stat_t, int64) bool, ofst int64, fh uint64) int {
	fill(".", nil, 0)
	fill("..", nil, 0)
	fs.mu.Lock()
	names := make([]string, 0, len(fs.files))
	for p := range fs.files {
		names = append(names, p[1:])
	}
	fs.mu.Unlock()
	sort.Strings(names)
	for _, n := range names {
		fill(n, nil, 0)
	}
	return 0
}

// A name a friend makes after this side looked it up and missed must show: the
// host maps the notified path under the top folder and drops that folder's
// cached names.
func TestTopFolder_NameAfterAFailedLookupShows(t *testing.T) {
	fs := &lateFS{files: map[string][]byte{"/early": []byte("e")}}
	mnt := filepath.Join(t.TempDir(), "m")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	host := NewFileSystemHost(fs)
	done := make(chan bool, 1)
	opts := append(testMountOptions(), "-o", "topfolder=Teleport")
	go func() { done <- host.Mount(mnt, opts) }()
	early := filepath.Join(mnt, "Teleport", "early")
	deadline := time.Now().Add(10 * time.Second)
	for _, err := os.Stat(early); err != nil; _, err = os.Stat(early) {
		if time.Now().After(deadline) {
			host.Unmount()
			t.Fatalf("the mount did not serve Teleport/early within 10 s: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer func() {
		host.Unmount()
		<-done
	}()

	ents, err := os.ReadDir(mnt)
	if err != nil || len(ents) != 1 || ents[0].Name() != "Teleport" {
		t.Errorf("the volume root lists %v, %v; want Teleport only", ents, err)
	}
	// The kernel refuses it from the root's mode (EACCES) before the host does
	// (EPERM).
	if err := os.Mkdir(filepath.Join(mnt, "x"), 0o755); !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) {
		t.Errorf("mkdir in the volume root: %v; want EPERM or EACCES", err)
	}

	late := filepath.Join(mnt, "Teleport", "late")
	if _, err := os.Stat(late); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat Teleport/late before it exists: %v; want ENOENT", err)
	}
	fs.add("/late", []byte("hi"))
	host.Notify("/late", NOTIFY_CREATE)
	for deadline = time.Now().Add(2 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		fi, err := os.Stat(late)
		if err == nil && fi.Size() == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("2 s after the file system made /late and notified it, stat Teleport/late: %v, %v", fi, err)
		}
	}
}
