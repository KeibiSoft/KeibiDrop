// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The kernel's read-ahead on a real macFUSE volume: none for a friend's
// ABOUTME: film that is loading, the usual one for every other file.

package filesystem

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

const mib = 1 << 20

// waitForMount skips the test on a Mac that can make no mount.
func waitForMount(t *testing.T, file string) {
	t.Helper()
	if err := testkit.Poll(20*time.Second, 20*time.Millisecond, func() bool { _, err := os.Stat(file); return err == nil }, "the mount"); err != nil {
		t.Skipf("no FUSE mount can be made here: %v", err)
	}
}

func skipWithoutMacFUSE(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("mounts a file system")
	}
	if !MacFUSEInstalled(func(p string) bool { _, err := os.Stat(p); return err == nil }) {
		t.Skip("needs macFUSE")
	}
}

// thinLine is a friend whose bytes past here have not arrived yet.
type thinLine struct {
	*fillProvider
	here    int64
	arrived chan struct{}
}

type thinStream struct {
	types.RemoteFileStream
	p    *thinLine
	open context.Context // a close of the file ends the reads of its stream
}

func (p *thinLine) OpenRemoteFile(ctx context.Context, h uint64, path string) (types.RemoteFileStream, error) {
	s, err := p.fillProvider.OpenRemoteFile(ctx, h, path)
	return &thinStream{s, p, ctx}, err
}

func (s *thinStream) ReadAt(ctx context.Context, off, n int64) ([]byte, error) {
	if off+n > s.p.here {
		select {
		case <-s.p.arrived:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.open.Done():
			return nil, s.open.Err()
		}
	}
	return s.RemoteFileStream.ReadAt(ctx, off, n)
}

// A film from a friend on a slow line: a program that reads it in order waits for
// the bytes it asked for, and not for what the kernel wants to have next. One read
// took 28 s on a line of 20 Mbit/s while its bytes were long there (2026-12-30).
func TestMount_AReadDoesNotWaitForWhatTheKernelReadsAhead(t *testing.T) {
	skipWithoutMacFUSE(t)
	const size = 512 * mib
	testkit.Swap(t, fetchTook, func(time.Time) time.Duration { return time.Second }) // 2 MB each
	line := &thinLine{&fillProvider{size: size}, 40 * mib, make(chan struct{})}
	fs := NewFS(testkit.DiscardLogger())
	fs.ReadAheadWindowMB = 64
	fs.OpenStreamProvider = func() types.FileStreamProvider { return line }
	fs.OnRootReady = func() {
		require.NoError(t, fs.Root().AddRemoteFile(fs.logger, "/film.bin", "film.bin", remoteStat(size, time.Now().Add(-time.Hour))))
	}
	mnt, save := filepath.Join(t.TempDir(), "m"), t.TempDir()
	require.NoError(t, os.Mkdir(mnt, 0o755))
	ended := testkit.Go(func() error { return fs.Mount(mnt, false, save) })
	film := filepath.Join(SharePath(mnt), "film.bin")
	waitForMount(t, film)
	t.Cleanup(func() {
		fs.Unmount()
		require.NoError(t, ended())
	})
	t.Cleanup(func() { close(line.arrived) }) // before the unmount: a held read keeps it busy
	for round := range 3 {                    // closed and opened again: macFUSE forgets the switch then
		require.NoError(t, testkit.Within(30*time.Second, fmt.Sprintf("open %d: the first 32 MB, which are all here", round+1), func() error {
			f, err := os.Open(film)
			if err != nil {
				return err
			}
			defer f.Close()
			buf := make([]byte, mib)
			for off := int64(0); off < 32*mib; off += mib {
				if _, err := f.ReadAt(buf, off); err != nil {
					return err
				}
				if buf[0] != fillByte(off) {
					return fmt.Errorf("wrong byte at %d", off)
				}
			}
			return nil
		}))
	}
}

// countingFS serves two files of zeros and counts what the kernel asks of them.
type countingFS struct {
	winfuse.FileSystemBase
	asked [2]atomic.Int64
}

func (c *countingFS) which(path string) int { return map[string]int{"/a": 0, "/b": 1}[path] }

func (c *countingFS) Getattr(path string, st *winfuse.Stat_t, _ uint64) int {
	switch path {
	case "/":
		st.Mode = winfuse.S_IFDIR | 0o555
	case "/a", "/b":
		st.Mode, st.Size = winfuse.S_IFREG|0o444, 64*mib
	default:
		return -winfuse.ENOENT
	}
	return 0
}

func (c *countingFS) Open(string, int) (int, uint64) { return 0, 1 }

func (c *countingFS) Read(path string, buff []byte, _ int64, _ uint64) int {
	c.asked[c.which(path)].Add(1)
	return len(buff)
}

// A program that reads in small pieces needs the kernel's read-ahead: without it
// each piece is a call to us. The switch is for one file, for a program that has
// it open already, and back.
func TestKernelReadAhead_IsSwitchedForOneFile(t *testing.T) {
	skipWithoutMacFUSE(t)
	fs := &countingFS{}
	mnt := filepath.Join(t.TempDir(), "m")
	require.NoError(t, os.Mkdir(mnt, 0o755))
	host := winfuse.NewFileSystemHost(fs)
	ended := testkit.Go(func() error {
		_, err := hostMount(func() bool { return host.Mount(mnt, getMountOptions(false)) })
		return err
	})
	waitForMount(t, filepath.Join(mnt, "a"))
	t.Cleanup(func() {
		host.Unmount()
		require.NoError(t, ended())
	})
	const pieces = 4 * mib / 4096
	var open [2]*os.File
	for i, name := range []string{"a", "b"} {
		f, err := os.Open(filepath.Join(mnt, name))
		require.NoError(t, err)
		defer f.Close()
		open[i] = f
	}
	// calls reads the next 4 MB in pieces of 4 KB and says how often we were asked.
	next := [2]int64{}
	calls := func(file int) int64 {
		before, buf := fs.asked[file].Load(), make([]byte, 4096)
		for range pieces {
			_, err := open[file].ReadAt(buf, next[file])
			require.NoError(t, err)
			next[file] += 4096
		}
		return fs.asked[file].Load() - before
	}
	require.Less(t, calls(0), int64(pieces/10), "as macOS does it")
	require.NoError(t, kernelReadAhead(filepath.Join(mnt, "a"), false))
	next[0] = 32 * mib // past what was read ahead before
	require.EqualValues(t, pieces, calls(0), "switched off: every piece is a call")
	require.Less(t, calls(1), int64(pieces/10), "the other file")
	require.NoError(t, kernelReadAhead(filepath.Join(mnt, "a"), true))
	require.Less(t, calls(0), int64(pieces/10), "switched back on")

	require.NoError(t, kernelReadAhead(filepath.Join(mnt, "a"), false))
	next[0] = 48 * mib
	require.EqualValues(t, pieces, calls(0), "switched off again")
	require.NoError(t, open[0].Close())
	f, err := os.Open(filepath.Join(mnt, "a"))
	require.NoError(t, err)
	defer f.Close()
	open[0], next[0] = f, 56*mib
	require.Less(t, calls(0), int64(pieces/10), "macFUSE forgets it with the last close (forgetKernelAhead)")
}
