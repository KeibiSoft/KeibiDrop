// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// stuckStream is a request on the wire to a friend that stopped reading: ReadAt
// holds the stream's lock and waits until the stream's own context ends, as a
// gRPC Send waits under flow control; Close needs that lock, as CloseSend needs
// sendMu in ImplRemoteFileStream.
type stuckStream struct {
	ctx     context.Context
	mu      sync.Mutex
	entered chan struct{}
	once    sync.Once
}

func (s *stuckStream) ReadAt(context.Context, int64, int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.once.Do(func() { close(s.entered) })
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *stuckStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return nil
}

type stuckProvider struct {
	mu      sync.Mutex
	streams []*stuckStream
}

func (p *stuckProvider) OpenRemoteFile(ctx context.Context, _ uint64, _ string) (types.RemoteFileStream, error) {
	s := &stuckStream{ctx: ctx, entered: make(chan struct{})}
	p.mu.Lock()
	p.streams = append(p.streams, s)
	p.mu.Unlock()
	return s, nil
}

func (p *stuckProvider) StreamFile(context.Context, string, uint64) (types.StreamFileReceiver, error) {
	return nil, errors.New("not used here")
}

// Closing a pool never waits on the network, whatever lock its caller holds.
// Rename and the unmount drain close pools under OpenMapLock; a Close that
// waited on a stuck request would hold that lock, and every FUSE call needing it
// would freeze behind it. The caller here does not cancel the pool's parent
// context first: the pool must not depend on that.
func TestStreamPool_CloseNeverWaitsOnAStuckRequest(t *testing.T) {
	prov := &stuckProvider{}
	pool, err := NewStreamPool(prov, context.Background(), 1, "/f", 1)
	require.NoError(t, err)
	readDone := make(chan struct{})
	go func() {
		_, _ = pool.ReadAt(context.Background(), 0, 4096)
		close(readDone)
	}()
	<-prov.streams[0].entered

	var openMap sync.Mutex // stands for Dir.OpenMapLock around Close
	closed := make(chan struct{})
	go func() {
		openMap.Lock()
		_ = pool.Close()
		openMap.Unlock()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waited on a request stuck on the network, holding its caller's lock")
	}
	select {
	case <-readDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the stuck request did not end when the pool closed")
	}
}
