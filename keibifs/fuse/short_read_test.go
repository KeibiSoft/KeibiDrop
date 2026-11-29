//go:build darwin || linux
// +build darwin linux

/*
 * short_read_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"
)

// shrinkFS serves read-only files that can shrink behind the mount. Getattr
// reports statSize, which a shrink sets to 0 or leaves as it was (a file the
// file system still lists at its old size, as a peer's file that is gone).
type shrinkFS struct {
	FileSystemBase
	mu    sync.Mutex
	files map[string]*shrinkFile
}

type shrinkFile struct {
	data     []byte
	statSize int64
}

func (fs *shrinkFS) shrink(path string, keepSize bool) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	f := fs.files[path]
	f.data = nil
	if !keepSize {
		f.statSize = 0
	}
}

func (fs *shrinkFS) Getattr(path string, st *Stat_t, fh uint64) int {
	if path == "/" {
		st.Mode = S_IFDIR | 0o555
		st.Nlink = 2
		return 0
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	f, ok := fs.files[path]
	if !ok {
		return -ENOENT
	}
	st.Mode = S_IFREG | 0o444
	st.Nlink = 1
	st.Size = f.statSize
	return 0
}

func (fs *shrinkFS) Open(path string, flags int) (int, uint64) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if _, ok := fs.files[path]; !ok {
		return -ENOENT, ^uint64(0)
	}
	return 0, 0
}

func (fs *shrinkFS) Read(path string, buff []byte, ofst int64, fh uint64) int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	f, ok := fs.files[path]
	if !ok {
		return -ENOENT
	}
	if ofst >= int64(len(f.data)) {
		return 0
	}
	return copy(buff, f.data[ofst:])
}

func (fs *shrinkFS) Readdir(path string, fill func(string, *Stat_t, int64) bool, ofst int64, fh uint64) int {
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

// firstNonZero returns the index of the first non-zero byte, or -1.
func firstNonZero(b []byte) int {
	for i, c := range b {
		if c != 0 {
			return i
		}
	}
	return -1
}

// readOnce opens a file and returns what one read(2) of 64 KiB gives.
func readOnce(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	n, _ := f.Read(buf)
	return buf[:n]
}

// A read that ends before the size the kernel holds must not hand out bytes the
// file system did not give, and the size must catch up. Here both files empty
// after a 968-byte size, and one keeps reporting 968.
func TestShortRead_NoStaleBytesAndTheSizeCatchesUp(t *testing.T) {
	const n = 968
	marker := bytes.Repeat([]byte("MARKER-B"), (64<<10)/8)
	fs := &shrinkFS{files: map[string]*shrinkFile{
		"/marker": {data: marker, statSize: int64(len(marker))},
		"/honest": {data: bytes.Repeat([]byte{'a'}, n), statSize: n},
		"/keep":   {data: bytes.Repeat([]byte{'a'}, n), statSize: n},
	}}
	mnt := filepath.Join(t.TempDir(), "m")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	host := NewFileSystemHost(fs)
	done := make(chan bool, 1)
	go func() { done <- host.Mount(mnt, testMountOptions()) }()
	deadline := time.Now().Add(10 * time.Second)
	for _, err := os.Stat(filepath.Join(mnt, "honest")); err != nil; _, err = os.Stat(filepath.Join(mnt, "honest")) {
		if time.Now().After(deadline) {
			host.Unmount()
			t.Fatalf("the mount did not serve /honest within 10 s: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer func() {
		host.Unmount()
		<-done
	}()

	for _, name := range []string{"honest", "keep"} {
		if fi, err := os.Stat(filepath.Join(mnt, name)); err != nil || fi.Size() != n {
			t.Fatalf("stat %s before the shrink: %v, %v; want size %d", name, fi, err, n)
		}
	}
	fs.shrink("/honest", false)
	fs.shrink("/keep", true)
	if got, err := os.ReadFile(filepath.Join(mnt, "marker")); err != nil || !bytes.Equal(got, marker) {
		t.Fatalf("read marker: %d bytes, %v", len(got), err)
	}

	for _, name := range []string{"honest", "keep"} {
		got := readOnce(t, filepath.Join(mnt, name))
		if i := firstNonZero(got); i >= 0 {
			end := i + 16
			if end > len(got) {
				end = len(got)
			}
			t.Errorf("%s: a read gave %d bytes with a non-zero byte at %d (% x): bytes the file system did not give",
				name, len(got), i, got[i:end])
		}
	}

	// The honest file says 0 now: stat and read must follow within 2 s.
	var size int64 = -1
	var got []byte
	for deadline = time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		fi, err := os.Stat(filepath.Join(mnt, "honest"))
		if err != nil {
			t.Fatalf("stat honest: %v", err)
		}
		size, got = fi.Size(), readOnce(t, filepath.Join(mnt, "honest"))
		if size == 0 && len(got) == 0 {
			return
		}
	}
	t.Errorf("honest: 2 s after the file emptied, stat says %d and a read gives %d bytes; want 0 and 0", size, len(got))
}
