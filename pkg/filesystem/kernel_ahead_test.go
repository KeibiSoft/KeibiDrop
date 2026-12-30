// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: Which files go without the kernel's read-ahead: a big one of the
// ABOUTME: friend's, for as long as it loads over a slow line.

//go:build !android && !windows

package filesystem

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/stretchr/testify/require"
)

// kernelLog records what the kernel was told: "off /vol/big.bin".
type kernelLog struct {
	mu   sync.Mutex
	said []string
	fail error
}

func (k *kernelLog) tell(path string, on bool) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.said = append(k.said, map[bool]string{true: "on ", false: "off "}[on]+filepath.ToSlash(path))
	return k.fail
}

func (k *kernelLog) set(fail error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.fail = fail
}

func (k *kernelLog) is(t *testing.T, what string, want ...string) {
	t.Helper()
	testkit.Eventually(t, 5*time.Second, 2*time.Millisecond, func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return len(k.said) >= len(want)
	}, what)
	k.mu.Lock()
	defer k.mu.Unlock()
	require.Equal(t, append([]string{}, want...), append([]string{}, k.said...), what)
}

// newKernelRig is a friend's file of size on a volume whose kernel reads ahead,
// over a line that is known to be slow.
func newKernelRig(t *testing.T, size int64) (*Dir, string, *kernelLog) {
	t.Helper()
	k := &kernelLog{}
	testkit.Swap(t, switchKernel, k.tell)
	testkit.Swap(t, fetchTook, func(time.Time) time.Duration { return time.Second })
	d, save, _, _ := newFillDir(t, size)
	d.mountedAt = "/vol"
	d.linkRate.Store(2 << 20)
	return d, save, k
}

// quietFor opens path, reads from it and keeps it open for a moment: the kernel is
// told nothing beyond said.
func (k *kernelLog) quietFor(t *testing.T, d *Dir, path, what string, said ...string) {
	t.Helper()
	fh := openPath(t, d, path, os.O_RDONLY)
	require.Positive(t, d.Read(path, make([]byte, 4096), 0, fh))
	time.Sleep(20 * time.Millisecond)
	k.is(t, what, said...)
	require.Equal(t, 0, d.Release(path, fh))
}

func openPath(t *testing.T, d *Dir, path string, flags int) (fh uint64) {
	t.Helper()
	fi := &winfuse.FileInfo_t{Flags: flags}
	require.Equal(t, 0, d.OpenEx(path, fi))
	return fi.Fh
}

func readAll(t *testing.T, d *Dir, path string, fh uint64, size int64) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for off := int64(0); off < size; off += int64(len(buf)) {
		require.Positive(t, d.Read(path, buf, off, fh))
	}
}

// While parts are missing, once and not per open. It comes back as soon as the
// last part is here, for the program that has the file open.
func TestKernelAhead_OffWhileAFriendsFileLoads(t *testing.T) {
	const size = int64(24 << 20)
	d, _, k := newKernelRig(t, size)
	fh := openPath(t, d, "/big.bin", os.O_RDONLY)
	k.is(t, "a part is missing", "off /vol/big.bin")
	second := openPath(t, d, "/big.bin", os.O_RDONLY)
	readAll(t, d, "/big.bin", fh, size)
	k.is(t, "all here, still open", "off /vol/big.bin", "on /vol/big.bin")
	require.Equal(t, 0, d.Release("/big.bin", second))
	require.Equal(t, 0, d.Release("/big.bin", fh))
	k.quietFor(t, d, "/big.bin", "an open of a file that is whole", "off /vol/big.bin", "on /vol/big.bin")
}

// macFUSE forgets the switch when the last program closes the file: a film that
// was closed and opened again stood still for 14 s (2026-12-30).
func TestKernelAhead_OffAgainAtTheNextOpen(t *testing.T) {
	d, _, k := newKernelRig(t, 24<<20)
	fh := openPath(t, d, "/big.bin", os.O_RDONLY)
	k.is(t, "the first open", "off /vol/big.bin")
	second := openPath(t, d, "/big.bin", os.O_RDONLY)
	require.Equal(t, 0, d.Release("/big.bin", fh))
	third := openPath(t, d, "/big.bin", os.O_RDONLY)
	time.Sleep(20 * time.Millisecond)
	k.is(t, "one program always had it open", "off /vol/big.bin")
	require.Equal(t, 0, d.Release("/big.bin", second))
	require.Equal(t, 0, d.Release("/big.bin", third))
	fh = openPath(t, d, "/big.bin", os.O_RDONLY)
	k.is(t, "after the last close", "off /vol/big.bin", "off /vol/big.bin")
	require.Equal(t, 0, d.Release("/big.bin", fh))
}

// Nothing has to be taken back for a file that got whole while nobody had it open,
// or that a program saved anew.
func TestKernelAhead_AClosedFileNeedsNothing(t *testing.T) {
	const size = int64(24 << 20)
	for name, whole := range map[string]func(*testing.T, *Dir, *File){
		"the rest came": func(_ *testing.T, _ *Dir, f *File) {
			f.Bitmap.SetRange(0, int(size))
			f.flushSidecar()
		},
		"saved here": func(t *testing.T, d *Dir, _ *File) {
			fi := &winfuse.FileInfo_t{Flags: os.O_RDWR | os.O_CREATE}
			require.Equal(t, 0, d.CreateEx("/new", 0o644, fi))
			require.Equal(t, 5, d.Write("/new", []byte("saved"), 0, fi.Fh))
			require.Equal(t, 0, d.Release("/new", fi.Fh))
			require.Equal(t, 0, d.Rename("/new", "/big.bin"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, k := newKernelRig(t, size)
			d.RemoteFilesLock.RLock()
			f := d.RemoteFiles["/big.bin"]
			d.RemoteFilesLock.RUnlock()
			fh := openPath(t, d, "/big.bin", os.O_RDONLY)
			k.is(t, "a part is missing", "off /vol/big.bin")
			require.Equal(t, 0, d.Release("/big.bin", fh))
			whole(t, d, f)
			k.quietFor(t, d, "/big.bin", "the kernel had its read-ahead back with the last close", "off /vol/big.bin")
		})
	}
}

// A small file is here before the kernel reads far, and an own file is whole.
func TestKernelAhead_StaysOnForTheRest(t *testing.T) {
	d, save, k := newKernelRig(t, kernelAheadLimit)
	require.NoError(t, os.WriteFile(filepath.Join(save, "mine.bin"), make([]byte, 24<<20), 0o644))
	for _, p := range []string{"/big.bin", "/mine.bin"} {
		k.quietFor(t, d, p, "no file needs it")
	}
}

// The first fetch of a mount tells how fast the line is. On a fast one a program
// that reads in small pieces needs the kernel's read-ahead from the start.
func TestKernelAhead_TheFirstFetchTellsTheLine(t *testing.T) {
	for _, c := range []struct {
		name string
		took time.Duration // for 2 MB
		want []string
	}{{"slow", time.Second, []string{"off /vol/big.bin"}}, {"gigabit, shared by two", 36 * time.Millisecond, nil}} {
		t.Run(c.name, func(t *testing.T) {
			d, _, k := newKernelRig(t, 24<<20)
			testkit.Swap(t, fetchTook, func(time.Time) time.Duration { return c.took })
			d.linkRate.Store(0)
			fh := openPath(t, d, "/big.bin", os.O_RDONLY)
			time.Sleep(20 * time.Millisecond)
			k.is(t, "nothing is known at the open")
			require.Positive(t, d.Read("/big.bin", make([]byte, 4096), 0, fh))
			time.Sleep(20 * time.Millisecond)
			k.is(t, "after the first fetch", c.want...)
			require.Equal(t, 0, d.Release("/big.bin", fh))
		})
	}
}

// The switch can fail, for example when the file is gone again.
func TestKernelAhead_AFailedSwitchIsTriedAgain(t *testing.T) {
	d, _, k := newKernelRig(t, 24<<20)
	k.set(errors.New("no such file"))
	fh := openPath(t, d, "/big.bin", os.O_RDONLY)
	k.is(t, "the first open", "off /vol/big.bin")
	d.RemoteFilesLock.RLock()
	f := d.RemoteFiles["/big.bin"]
	d.RemoteFilesLock.RUnlock()
	testkit.Eventually(t, 5*time.Second, 2*time.Millisecond, func() bool { return !f.kernelAhead.off.Load() }, "the failed switch")
	k.set(nil)
	require.Positive(t, d.Read("/big.bin", make([]byte, 4096), 0, fh))
	k.is(t, "the next fetch", "off /vol/big.bin", "off /vol/big.bin")
	require.Equal(t, 0, d.Release("/big.bin", fh))
}
