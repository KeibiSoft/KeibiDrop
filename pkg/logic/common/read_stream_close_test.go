// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Closing a read stream while a fetch is in flight on it is safe:
// ABOUTME: gRPC forbids CloseSend at the same time as Send on one stream.

package common

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
)

// closeRaceStream writes Send and CloseSend to one plain field, so the race
// detector reports the two when they are not serialized.
type closeRaceStream struct {
	grpc.ClientStream
	sending chan struct{} // Send says it runs, then goes on
	lastOp  string
	next    *bindings.ReadResponse
}

func (s *closeRaceStream) Send(req *bindings.ReadRequest) error {
	s.sending <- struct{}{}
	s.lastOp = "send"
	s.next = &bindings.ReadResponse{Data: make([]byte, req.Size)}
	return nil
}

func (s *closeRaceStream) Recv() (*bindings.ReadResponse, error) {
	if s.next == nil {
		return nil, io.EOF
	}
	return s.next, nil
}

func (s *closeRaceStream) CloseSend() error {
	s.lastOp = "close"
	return nil
}

// A pool closes a lane that a fetch may be using: the lanes of a failed
// fetch, a pool retired after a lane change. Run with -race: it reports
// Close and Send at the same time.
func TestRemoteFileStream_CloseDuringAFetchIsSafe(t *testing.T) {
	st := &closeRaceStream{sending: make(chan struct{})}
	rfs := NewImplRemoteFileStream(st, 1, "/f.bin")
	done := make(chan error, 1)
	go func() {
		_, err := rfs.ReadAt(context.Background(), 0, 4)
		done <- err
	}()
	<-st.sending // the fetch is in Send
	require.NoError(t, rfs.Close())
	require.NoError(t, <-done, "a fetch that sent before the close gets its reply")
}
