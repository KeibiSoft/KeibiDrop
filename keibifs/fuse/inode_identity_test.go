//go:build darwin || linux
// +build darwin linux

/*
 * inode_identity_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// sameInoFS serves read-only files that all report one inode number.
type sameInoFS struct {
	FileSystemBase
	files map[string][]byte
}

func (fs *sameInoFS) Getattr(path string, st *Stat_t, fh uint64) int {
	if path == "/" {
		*st = Stat_t{Mode: S_IFDIR | 0o755, Nlink: 2, Ino: 1}
		return 0
	}
	b, ok := fs.files[path]
	if !ok {
		return -ENOENT
	}
	*st = Stat_t{Mode: S_IFREG | 0o644, Nlink: 1, Size: int64(len(b)), Ino: 77}
	return 0
}

func (fs *sameInoFS) Open(path string, flags int) (int, uint64) {
	if _, ok := fs.files[path]; !ok {
		return -ENOENT, ^uint64(0)
	}
	return 0, 0
}

func (fs *sameInoFS) Read(path string, buff []byte, ofst int64, fh uint64) int {
	b := fs.files[path]
	if ofst >= int64(len(b)) {
		return 0
	}
	return copy(buff, b[ofst:])
}

func (fs *sameInoFS) Readdir(path string, fill func(string, *Stat_t, int64) bool, ofst int64, fh uint64) int {
	fill(".", nil, 0)
	fill("..", nil, 0)
	names := make([]string, 0, len(fs.files))
	for p := range fs.files {
		names = append(names, p[1:])
	}
	sort.Strings(names)
	for _, n := range names {
		fill(n, nil, 0)
	}
	return 0
}

// Two different files that report one inode number (SetUseIno) each read their
// own bytes and size: the host and the kernel keep them apart.
func TestSameInodeNumber_TwoFilesKeepTheirOwnBytes(t *testing.T) {
	fs := &sameInoFS{files: map[string][]byte{
		"/a": []byte("alpha"),
		"/b": []byte("bravo, a longer file than a"),
	}}
	mnt := filepath.Join(t.TempDir(), "m")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	host := NewFileSystemHost(fs)
	host.SetUseIno(true)
	done := make(chan bool, 1)
	go func() { done <- host.Mount(mnt, testMountOptions()) }()
	deadline := time.Now().Add(10 * time.Second)
	for _, err := os.Stat(filepath.Join(mnt, "a")); err != nil; _, err = os.Stat(filepath.Join(mnt, "a")) {
		if time.Now().After(deadline) {
			host.Unmount()
			t.Fatalf("the mount did not serve /a within 10 s: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer func() {
		host.Unmount()
		<-done
	}()
	for _, name := range []string{"a", "b", "a"} {
		want := fs.files["/"+name]
		got, err := os.ReadFile(filepath.Join(mnt, name))
		if err != nil || string(got) != string(want) {
			t.Fatalf("read %s: %q, %v; want %q", name, got, err, want)
		}
		fi, err := os.Stat(filepath.Join(mnt, name))
		if err != nil || fi.Size() != int64(len(want)) {
			t.Fatalf("stat %s: size %v, %v; want %d", name, fi.Size(), err, len(want))
		}
	}
}
