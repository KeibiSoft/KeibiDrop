// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Reads of a file announced before a reconnect fetch on the session's
// ABOUTME: live stream provider, never on the dead one the file got when made.

package filesystem

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
	"github.com/stretchr/testify/require"
)

// errClientClosing is what grpc-go returns on a ClientConn that was closed.
var errClientClosing = errors.New("rpc error: code = Canceled desc = grpc: the client connection is closing")

// deadProvider is the provider a File got before a reconnect: the reconnect
// closed its gRPC clients, so every open fails.
type deadProvider struct{}

func (deadProvider) OpenRemoteFile(context.Context, uint64, string) (types.RemoteFileStream, error) {
	return nil, errClientClosing
}

func (deadProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, errClientClosing
}

// deadStream is a stream of a pool opened before the reconnect.
type deadStream struct{}

func (deadStream) ReadAt(context.Context, int64, int64) ([]byte, error) { return nil, errClientClosing }
func (deadStream) Close() error                                         { return nil }

const reconnectTestSize = 8 * ChunkSize

// fileMadeBeforeReconnect is an on-demand file announced before a reconnect:
// its own provider is dead. withPool gives it the open handle's pool from
// before the reconnect. live, when set, is the session's provider after it.
func fileMadeBeforeReconnect(t *testing.T, withPool bool, live types.FileStreamProvider) (*Dir, uint64, *File, []byte) {
	t.Helper()
	content := makePattern(reconnectTestSize)
	root, fh, cleanup := newReadAheadFileWith(t, reconnectTestSize, deadProvider{})
	t.Cleanup(cleanup)
	f := root.OpenFileHandlers[fh].File
	if withPool {
		f.StreamPool = &StreamPool{
			streams:  []types.RemoteFileStream{deadStream{}},
			size:     1,
			provider: deadProvider{},
			ctx:      context.Background(),
			path:     "/f.bin",
		}
	}
	if live != nil {
		root.SetStreamProvider(func() types.FileStreamProvider { return live })
	}
	return root, fh, f, content
}

func requireServed(t *testing.T, root *Dir, fh uint64, content []byte) {
	t.Helper()
	const off = 3 * ChunkSize
	buf := make([]byte, 256*1024)
	n := root.Read("/f.bin", buf, off, fh)
	if n != len(buf) {
		t.Fatalf("Read returned %d, want %d bytes (negative is an errno)", n, len(buf))
	}
	if !bytes.Equal(buf, content[off:off+len(buf)]) {
		t.Fatal("Read served bytes that are not the file's")
	}
}

// The pool of an open handle died with the old connection. The retry must
// open the new pool on the session's provider: the file's own provider holds
// the closed clients ("the client connection is closing").
func TestRead_DeadPoolReopensOnTheLiveProvider(t *testing.T) {
	live := &countingProvider{content: makePattern(reconnectTestSize)}
	root, fh, _, content := fileMadeBeforeReconnect(t, true, live)
	requireServed(t, root, fh, content)
}

// A handle with no pool makes one on the first miss. It must make it on the
// session's provider too.
func TestRead_LazyPoolOpensOnTheLiveProvider(t *testing.T) {
	live := &countingProvider{content: makePattern(reconnectTestSize)}
	root, fh, _, content := fileMadeBeforeReconnect(t, false, live)
	requireServed(t, root, fh, content)
}

// The retry budget went on the dead link (five failed fetches in a row while
// the session was down). A read after the reconnect must still try one pool
// on the new link instead of failing for good.
func TestRead_SpentRetryBudgetStillTriesTheNewLink(t *testing.T) {
	live := &countingProvider{content: makePattern(reconnectTestSize)}
	root, fh, f, content := fileMadeBeforeReconnect(t, true, live)
	f.Download.AttemptCount.Store(5)
	requireServed(t, root, fh, content)
	if got := f.Download.AttemptCount.Load(); got != 0 {
		t.Fatalf("retry budget after a served fetch = %d, want 0", got)
	}
}

// No pool and no way to open one (the session is gone): a miss must fail,
// never serve the zeros of the sparse cache file as the file's bytes.
func TestRead_MissWithNoLinkIsEIONotZeros(t *testing.T) {
	root, fh, _, _ := fileMadeBeforeReconnect(t, false, nil)
	buf := make([]byte, 256*1024)
	if n := root.Read("/f.bin", buf, 3*ChunkSize, fh); n != -winfuse.EIO {
		t.Fatalf("Read returned %d, want -EIO", n)
	}
}

// After a pool opens again, the retry runs at once: the read in flight when a
// reconnect lands waits for one fetch, not for a backoff before it.
func TestRead_RetryOnAFreshPoolDoesNotWait(t *testing.T) {
	var slept []time.Duration
	prev := readRetrySleep.Load()
	readRetrySleep.Store(func(d time.Duration) { slept = append(slept, d) })
	t.Cleanup(func() { readRetrySleep.Store(prev) })
	live := &countingProvider{content: makePattern(reconnectTestSize)}
	root, fh, _, content := fileMadeBeforeReconnect(t, true, live)
	requireServed(t, root, fh, content)
	if len(slept) != 0 {
		t.Fatalf("the retry slept %v before using the fresh pool", slept)
	}
}

// relinkingFile is an on-demand file whose link is down while a reconnect is at
// work: the session is still there, its clients are closed. back runs in place
// of each pause of a waiting read, with their number so far and the call that
// lands the reconnect.
func relinkingFile(t *testing.T, back func(pauses int, land func())) (*Dir, uint64, []byte, *int) {
	t.Helper()
	root, fh, _, content := fileMadeBeforeReconnect(t, true, nil)
	var lanes atomic.Uint64
	lanes.Store(1)
	root.SetLaneGen(&lanes)
	var link types.FileStreamProvider = deadProvider{}
	root.SetStreamProvider(func() types.FileStreamProvider { return link })
	pauses := new(int)
	testkit.Swap(t, readRetrySleep, func(time.Duration) {
		*pauses++
		back(*pauses, func() { link = &countingProvider{content: content}; lanes.Add(1) })
	})
	return root, fh, content, pauses
}

// A reconnect takes a second or more from another continent. The read made three
// tries in three seconds, opened the stream on the new link at the third, and
// failed without using it: a copy over a 1.3 s blip ended with an I/O error
// (Singapore, 2026-12-30).
func TestRead_WaitsForTheReconnect(t *testing.T) {
	root, fh, content, pauses := relinkingFile(t, func(n int, land func()) {
		if n == 40 {
			land()
		}
	})
	requireServed(t, root, fh, content)
	require.Equal(t, 40, *pauses, "served as soon as the link is back")
}

// The QUIC lane goes down with the link, which is a lane change as well. It
// brings no link, so the wait goes on.
func TestRead_WaitsThroughALaneChangeThatBringsNoLink(t *testing.T) {
	var root *Dir
	root, fh, content, _ := relinkingFile(t, func(n int, land func()) {
		switch {
		case n%10 == 0 && n < 50:
			root.laneGen.Load().Add(1)
		case n == 55:
			land()
		}
	})
	requireServed(t, root, fh, content)
}

// A link that stays down is an error in the end, well inside the time a call
// may take (macDaemonTimeoutSeconds), also when lanes come and go meanwhile.
func TestRead_ALinkThatStaysDownIsAnErrorInTime(t *testing.T) {
	testkit.Swap(t, relinkWait, 50*time.Millisecond)
	var root *Dir
	root, fh, _, _ := relinkingFile(t, func(n int, _ func()) {
		time.Sleep(time.Millisecond)
		if n%5 == 0 {
			root.laneGen.Load().Add(1)
		}
	})
	require.NoError(t, testkit.Within(5*time.Second, "the read", func() error {
		require.Equal(t, -winfuse.EIO, root.Read("/f.bin", make([]byte, 4096), 3*ChunkSize, fh))
		return nil
	}))
}

// The friend said goodbye, or the session ended: there is no link to wait for.
func TestRead_AnEndedSessionEndsTheWait(t *testing.T) {
	ctx, end := context.WithCancel(t.Context())
	root, fh, _, pauses := relinkingFile(t, func(n int, _ func()) {
		if n == 3 {
			end()
		}
	})
	root.SetCtx(ctx)
	require.Equal(t, -winfuse.EIO, root.Read("/f.bin", make([]byte, 4096), 3*ChunkSize, fh))
	require.Equal(t, 3, *pauses)
}
