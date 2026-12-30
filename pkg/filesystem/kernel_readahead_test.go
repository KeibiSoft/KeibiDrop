// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: A program that reads a file in order waits for the bytes it asked
// ABOUTME: for, not for what the kernel wants to have next.

//go:build !android && !windows

package filesystem

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/stretchr/testify/require"
)

// thinLineFS serves one file whose bytes past here have not arrived yet: a read
// that touches them waits for release.
type thinLineFS struct {
	winfuse.FileSystemBase
	size, here int64
	release    chan struct{}
}

func (h *thinLineFS) Getattr(path string, st *winfuse.Stat_t, _ uint64) int {
	switch path {
	case "/":
		st.Mode = winfuse.S_IFDIR | 0o555
	case "/film":
		st.Mode, st.Size = winfuse.S_IFREG|0o444, h.size
	default:
		return -winfuse.ENOENT
	}
	return 0
}

func (h *thinLineFS) Open(string, int) (int, uint64) { return 0, 1 }

func (h *thinLineFS) Read(_ string, buff []byte, ofst int64, _ uint64) int {
	if ofst+int64(len(buff)) > h.here {
		<-h.release
	}
	return len(buff)
}

// macOS reads ahead of a program that reads in order, and doubles the amount
// each time, up to 192 MB (kern.speculative_prefetch_max). macFUSE does that
// inside the program's own read: on a line of 20 Mbit/s one read of a film took
// 28 s while its bytes were long there (2026-12-30).
func TestMount_AReadDoesNotWaitForWhatTheKernelReadsAhead(t *testing.T) {
	if testing.Short() {
		t.Skip("mounts a file system")
	}
	if runtime.GOOS == "darwin" && !MacFUSEInstalled(func(p string) bool { _, err := os.Stat(p); return err == nil }) {
		t.Skip("needs macFUSE")
	}
	const mb = 1 << 20
	fs := &thinLineFS{size: 512 * mb, here: 40 * mb, release: make(chan struct{})}
	mnt := filepath.Join(t.TempDir(), "m")
	require.NoError(t, os.Mkdir(mnt, 0o755))
	host := winfuse.NewFileSystemHost(fs)
	mounted := testkit.Go(func() error {
		_, err := hostMount(func() bool { return host.Mount(mnt, getMountOptions(false)) })
		return err
	})
	film := filepath.Join(mnt, "film")
	if err := testkit.Poll(20*time.Second, 20*time.Millisecond, func() bool { _, err := os.Stat(film); return err == nil }, "the mount"); err != nil {
		t.Skipf("no FUSE mount can be made here: %v", err)
	}
	t.Cleanup(func() {
		host.Unmount()
		require.NoError(t, mounted())
	})
	t.Cleanup(func() { close(fs.release) }) // before the unmount: a held read keeps it busy
	f, err := os.Open(film)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, testkit.Within(20*time.Second, "the first 32 MB, which are all here", func() error {
		buf := make([]byte, mb)
		for i := range 32 {
			if _, err := f.ReadAt(buf, int64(i)*mb); err != nil {
				return err
			}
		}
		return nil
	}))
}
