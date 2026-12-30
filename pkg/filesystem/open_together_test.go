//go:build !android && !windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Two programs open the same closed file at once: they share one
// ABOUTME: handle, as a later open does, and nothing is left when both close.

package filesystem

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestOpenEx_TwoAtOnceShareOneHandle(t *testing.T) {
	r := newHeldRig(t)
	var streams, asked atomic.Int32
	both := make(chan struct{})
	r.d.SetStreamProvider(func() types.FileStreamProvider {
		// An open asks for the friend's stream once it found the file closed:
		// the first waits here for the second.
		if asked.Add(1) == 2 {
			close(both)
		}
		<-both
		return openStreamsProvider{r.prov, &streams}
	})
	fhs := make([]uint64, 2)
	var opens sync.WaitGroup
	for i := range fhs {
		opens.Add(1)
		go func() {
			defer opens.Done()
			fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
			if rc := r.d.OpenEx("/big.bin", fi); rc != 0 {
				t.Errorf("open %d: %d", i, rc)
			}
			fhs[i] = fi.Fh
		}()
	}
	opens.Wait()
	require.Equal(t, fhs[0], fhs[1], "a file has one handle")
	require.Equal(t, 0, r.d.Release("/big.bin", fhs[0]))
	require.Equal(t, "right", r.read(fhs[1], 0), "the other program reads on")
	r.landed()
	require.Equal(t, 0, r.d.Release("/big.bin", fhs[1]))
	r.requireAllClosed()
	testkit.Eventually(t, 5*time.Second, 10*time.Millisecond, func() bool { return streams.Load() == 0 }, "the streams closed")
}

// The same for a file of this side, which opens without the friend.
func TestOpenEx_ManyAtOnceOnALocalFile(t *testing.T) {
	save := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(save, "mine.txt"), []byte("mine"), 0o600))
	d := newTestDir(save)
	d.SetCtx(t.Context())
	for range 200 {
		var all sync.WaitGroup
		for range 8 {
			all.Add(1)
			go func() {
				defer all.Done()
				fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
				if rc := d.OpenEx("/mine.txt", fi); rc != 0 {
					t.Errorf("open: %d", rc)
					return
				}
				buf := make([]byte, 4)
				if n := d.Read("/mine.txt", buf, 0, fi.Fh); n != 4 || string(buf) != "mine" {
					t.Errorf("read %d bytes %q", n, buf)
				}
				d.Release("/mine.txt", fi.Fh)
			}()
		}
		all.Wait()
	}
	require.Zero(t, len(d.OpenFileHandlers), "handles left in the table")
	require.Zero(t, d.AllFileMap["/mine.txt"].openFileCounter.CountOpenDescriptors())
}

// An open that is still under way when the files are cleared registers on the
// old file. The count that the cleared handles left there kept it from closing.
func TestOpenEx_UnderWayDuringAClear(t *testing.T) {
	r := newHeldRig(t)
	var asked atomic.Int32
	arrived, cleared := make(chan struct{}), make(chan struct{})
	r.d.SetStreamProvider(func() types.FileStreamProvider {
		if asked.Add(1) == 1 { // the first open waits here
			close(arrived)
			<-cleared
		}
		return r.prov
	})
	var late uint64
	done := make(chan struct{})
	go func() {
		defer close(done)
		fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
		if rc := r.d.OpenEx("/big.bin", fi); rc != 0 {
			t.Errorf("the late open: %d", rc)
		}
		late = fi.Fh
	}()
	<-arrived
	early := r.open(os.O_RDONLY)
	r.leave()
	r.comeBack()
	r.open(os.O_RDONLY) // the new session knows the name again
	close(cleared)
	<-done
	for _, fh := range []uint64{early, late, r.d.AllFileMap["/big.bin"].CurrentHandleID} {
		require.Equal(t, 0, r.d.Release("/big.bin", fh))
	}
	r.requireAllClosed()
}
