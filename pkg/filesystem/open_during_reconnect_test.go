//go:build !android && !windows

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// While the connection to the friend is replaced, the session is still there
// but no stream opens on it. A file whose wanted part is on this disk must
// still open and read, and a part that is not here must be an error.

package filesystem

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// closingProvider is a session whose connection is being replaced.
type closingProvider struct{ types.FileStreamProvider }

func (closingProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return nil, errors.New("the client connection is closing")
}

func (r *heldRig) replaceConnection() {
	r.d.SetStreamProvider(func() types.FileStreamProvider { return closingProvider{r.prov} })
}

func TestOpenEx_DuringAReconnectServesThePartOnDisk(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	r.landed()
	require.Equal(t, 0, r.d.Release("/big.bin", fh))

	r.replaceConnection()
	fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	require.Equal(t, 0, r.d.OpenEx("/big.bin", fi))
	require.Equal(t, "right", r.read(fi.Fh, 0), "this part is on the disk")
	require.Equal(t, "error", r.read(fi.Fh, 16<<20), "this part was never fetched")

	r.d.SetStreamProvider(func() types.FileStreamProvider { return r.prov })
	require.Equal(t, "right", r.read(fi.Fh, 16<<20), "the same handle reads on after the reconnect")
	require.Equal(t, 0, r.d.Release("/big.bin", fi.Fh))
	r.requireAllClosed()
}

func TestOpenEx_DuringAReconnectWithNothingOnDiskIsAnIOError(t *testing.T) {
	r := newHeldRig(t)
	r.replaceConnection()
	fi := &winfuse.FileInfo_t{Flags: os.O_RDONLY}
	require.Equal(t, -winfuse.EIO, r.d.OpenEx("/big.bin", fi), "the line is down, the permissions are fine")
	r.requireAllClosed()
}

// A program that opens to write needs the friend's bytes around its edit.
func TestOpenEx_DuringAReconnectRefusesAWriter(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	r.landed()
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
	r.replaceConnection()
	fi := &winfuse.FileInfo_t{Flags: os.O_RDWR}
	require.Equal(t, -winfuse.EIO, r.d.OpenEx("/big.bin", fi))
	r.requireAllClosed()
}

// openStreamsProvider counts the streams that are open.
type openStreamsProvider struct {
	types.FileStreamProvider
	open *atomic.Int32
}

type countedStream struct {
	types.RemoteFileStream
	once sync.Once
	open *atomic.Int32
}

func (p openStreamsProvider) OpenRemoteFile(ctx context.Context, inode uint64, path string) (types.RemoteFileStream, error) {
	time.Sleep(5 * time.Millisecond) // the reads below overlap here
	s, err := p.FileStreamProvider.OpenRemoteFile(ctx, inode, path)
	if err != nil {
		return nil, err
	}
	p.open.Add(1)
	return &countedStream{RemoteFileStream: s, open: p.open}, nil
}

func (s *countedStream) Close() error {
	s.once.Do(func() { s.open.Add(-1) })
	return s.RemoteFileStream.Close()
}

// After the reconnect many reads find the handle without a pool at once. All
// get the right bytes, and no pool is left open after the close.
func TestRead_ManyReadsAfterAReconnectShareOnePool(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	r.landed()
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
	r.replaceConnection()
	fh = r.open(os.O_RDONLY)

	var open atomic.Int32
	r.d.SetStreamProvider(func() types.FileStreamProvider { return openStreamsProvider{r.prov, &open} })
	got := make([]string, 16)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = r.read(fh, int64(i)*heldSize/16)
		}()
	}
	wg.Wait()
	for i, g := range got {
		require.Equal(t, "right", g, "read %d", i)
	}
	r.landed()
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
	r.requireAllClosed()
	require.Eventually(t, func() bool { return open.Load() == 0 }, 5*time.Second, 10*time.Millisecond, "streams left open")
}

// The whole-file download that an open starts is not lost when the open came
// during the reconnect: the first read with a stream to the friend starts it.
func TestOpenEx_DuringAReconnectTheFillStartsAfterwards(t *testing.T) {
	r := newHeldRig(t)
	fh := r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	r.landed()
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
	r.d.PrefetchOnOpen = true
	r.replaceConnection()
	fh = r.open(os.O_RDONLY)
	require.Equal(t, "right", r.read(fh, 0))
	r.d.RemoteFilesLock.RLock()
	f := r.d.RemoteFiles["/big.bin"]
	r.d.RemoteFilesLock.RUnlock()
	require.False(t, f.fillActive.Load(), "no fill without a stream")

	r.d.SetStreamProvider(func() types.FileStreamProvider { return r.prov })
	require.Equal(t, "right", r.read(fh, 0))
	require.Eventually(t, f.Bitmap.IsComplete, 10*time.Second, 10*time.Millisecond, "the fill never ran")
	require.Equal(t, 0, r.d.Release("/big.bin", fh))
}
