// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Reads of a file announced before a reconnect fetch on the session's
// ABOUTME: live stream provider, never on the dead one the file got when made.

package filesystem

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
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
