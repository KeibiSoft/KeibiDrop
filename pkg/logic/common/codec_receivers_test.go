// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The decode side of the wire codec in the receivers:
// ABOUTME: packed frames land byte-exact, a bad frame fails the transfer and
// ABOUTME: keeps the partial state.

package common

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// fixtureGovernor packs every fixture frame whatever the tests before left on
// the process-wide governor: on Default, under -race, its CPU guard sent the
// fixtures raw (experiments/2026-12-06-codec-race-order).
var fixtureGovernor = codec.NewPinnedGovernor()

var aliceDecodes = codec.Policy{Peer: codec.Set(0).With(codec.Zstd1).With(codec.Zero)}

// tenMiBLog is 10 MiB of log lines, so that every chunk packs.
func tenMiBLog() []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < 10<<20; i++ {
		fmt.Fprintf(&b, "2026-11-07T10:%02d:%02d.%03dZ INFO bob read handle=%d offset=%d size=%d lane=%s\n",
			i/60%60, i%60, i%1000, i%37, (i*4096)%(1<<30), 65536, []string{"tcp", "quic", "bridge"}[i%3])
	}
	return b.Bytes()[:10<<20]
}

// packedFramesOf is framesOf as a sender with the codec on streams them: one
// packer per file, one Pack per message.
func packedFramesOf(data []byte, from, to uint64) []*bindings.StreamFileResponse {
	pk := codec.NewPacker(fixtureGovernor, aliceDecodes, "bob.log", data[:64])
	var out []*bindings.StreamFileResponse
	for off := from; off < to; off += uint64(config.BlockSize) {
		end := min(off+uint64(config.BlockSize), to)
		msg := make([]byte, end-off)
		copy(msg, data[off:end]) // the packer's frames alias its scratch until sent, so each message gets its own bytes
		d, frames := pk.Pack(msg, codec.KindStream)
		for _, f := range frames {
			f.Data = append([]byte(nil), f.Data...)
		}
		out = append(out, &bindings.StreamFileResponse{Data: d, Frames: frames, Offset: off, TotalSize: uint64(len(data))})
	}
	return out
}

func TestPullFile_PackedStreamLandsByteExact(t *testing.T) {
	data := tenMiBLog()
	cli := &scriptedStreamCli{script: func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		return packedFramesOf(data, start, uint64(len(data))), nil
	}}
	frames := packedFramesOf(data, 0, uint64(len(data)))
	require.NotEmpty(t, frames[0].Frames, "the fixture is packed")
	require.Empty(t, frames[0].Data)
	kd, dst, _ := newPullTestKD(t, cli, "bob.log", len(data))
	require.NoError(t, kd.PullFile("bob.log", dst))
	requireComplete(t, kd, "bob.log", dst, data)
	require.Greater(t, codec.Default().Stats().DecodeFrames, uint64(0), "the receiver decoded packed frames")
}

// A frame that does not unpack (a wrong raw_size, garbage in a zstd frame)
// fails the pull like a link fault: the partial file and its sidecar stay,
// nothing is reported saved.
func TestPullFile_BadFrameFailsAndKeepsThePartial(t *testing.T) {
	data := tenMiBLog()
	cli := &scriptedStreamCli{script: func(_ int, start uint64) ([]*bindings.StreamFileResponse, error) {
		frames := packedFramesOf(data, start, uint64(len(data)))
		frames[1].Frames[2].Data = []byte("not zstd")
		return frames, nil
	}}
	kd, dst, _ := newPullTestKD(t, cli, "bob.log", len(data))
	err := kd.PullFile("bob.log", dst)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrIncompleteTransfer, "a bad frame is a transport fault, not a changed file")
	bm := loadSidecar(t, dst, len(data))
	require.Equal(t, 1, bm.Have(), "the first message landed, the second did not")
	require.True(t, kd.PartialDownload(dst))
	kd.SyncTracker.LocalFilesMu.RLock()
	_, saved := kd.SyncTracker.LocalFiles["bob.log"]
	kd.SyncTracker.LocalFilesMu.RUnlock()
	require.False(t, saved)
}

// fakeCodecReadStream answers the bidi Read stream from a script per request.
type fakeCodecReadStream struct {
	grpc.ClientStream
	answer func(*bindings.ReadRequest) *bindings.ReadResponse
	next   *bindings.ReadResponse
}

func (s *fakeCodecReadStream) Send(req *bindings.ReadRequest) error {
	s.next = s.answer(req)
	return nil
}
func (s *fakeCodecReadStream) Recv() (*bindings.ReadResponse, error) {
	if s.next == nil {
		return nil, io.EOF
	}
	r := s.next
	s.next = nil
	return r, nil
}
func (s *fakeCodecReadStream) CloseSend() error { return nil }

// The on-demand receiver: a probe that arrives as frames is handed to the
// filesystem as the bytes it asked for, and one that arrives as data as is.
func TestRemoteFileStream_ReadAtUnpacksFrames(t *testing.T) {
	data := tenMiBLog()
	pk := codec.NewPacker(fixtureGovernor, aliceDecodes, "bob.log", data[:64])
	stream := &fakeCodecReadStream{answer: func(req *bindings.ReadRequest) *bindings.ReadResponse {
		d, frames := pk.Pack(data[req.Offset:req.Offset+uint64(req.Size)], codec.KindProbe)
		return &bindings.ReadResponse{Data: d, Frames: frames}
	}}
	rfs := NewImplRemoteFileStream(stream, 7, "bob.log")
	got, err := rfs.ReadAt(context.Background(), 0, filesystem.ProbeFetch)
	require.NoError(t, err)
	require.Equal(t, data[:filesystem.ProbeFetch], got)
	got, err = rfs.ReadAt(context.Background(), 3<<20, 1<<20)
	require.NoError(t, err)
	require.Equal(t, data[3<<20:4<<20], got)

	raw := &fakeCodecReadStream{answer: func(req *bindings.ReadRequest) *bindings.ReadResponse {
		return &bindings.ReadResponse{Data: data[req.Offset : req.Offset+uint64(req.Size)]}
	}}
	got, err = NewImplRemoteFileStream(raw, 7, "bob.log").ReadAt(context.Background(), 0, 4096)
	require.NoError(t, err)
	require.Equal(t, data[:4096], got)

	bad := &fakeCodecReadStream{answer: func(*bindings.ReadRequest) *bindings.ReadResponse {
		return &bindings.ReadResponse{Frames: []*bindings.Frame{{Codec: 9, RawSize: 4, Data: []byte("abcd")}}}
	}}
	_, err = NewImplRemoteFileStream(bad, 7, "bob.log").ReadAt(context.Background(), 0, 4)
	require.ErrorIs(t, err, codec.ErrUnknownCodec)
}

type fakeBatchStream struct {
	grpc.ClientStream
	msgs []*bindings.ReadBatchResponse
}

func (s *fakeBatchStream) Recv() (*bindings.ReadBatchResponse, error) {
	if len(s.msgs) == 0 {
		return nil, io.EOF
	}
	m := s.msgs[0]
	s.msgs = s.msgs[1:]
	return m, nil
}

func TestBatchFrameReceiver_UnpacksFrames(t *testing.T) {
	data := tenMiBLog()[:300<<10]
	pk := codec.NewPacker(fixtureGovernor, aliceDecodes, "bob.log", data[:64])
	d, frames := pk.Pack(data, codec.KindBatch)
	require.Empty(t, d)
	r := &implBatchFrameReceiver{stream: &fakeBatchStream{msgs: []*bindings.ReadBatchResponse{
		{Path: "bob.log", Data: d, Frames: frames, TotalSize: uint64(len(data)), FileDone: true},
		{Path: "raw.bin", Data: []byte("raw"), TotalSize: 3, FileDone: true},
	}}}
	f, err := r.Recv()
	require.NoError(t, err)
	require.Equal(t, data, f.Data)
	require.True(t, f.FileDone)
	f, err = r.Recv()
	require.NoError(t, err)
	require.Equal(t, []byte("raw"), f.Data)
	_, err = r.Recv()
	require.ErrorIs(t, err, io.EOF)
}

type fakeStreamFileStream struct {
	grpc.ClientStream
	msgs []*bindings.StreamFileResponse
}

func (s *fakeStreamFileStream) Recv() (*bindings.StreamFileResponse, error) {
	if len(s.msgs) == 0 {
		return nil, io.EOF
	}
	m := s.msgs[0]
	s.msgs = s.msgs[1:]
	return m, nil
}

// The prefetch receiver the FUSE side uses.
func TestStreamFileReceiver_UnpacksFrames(t *testing.T) {
	data := tenMiBLog()
	r := &implStreamFileReceiver{stream: &fakeStreamFileStream{msgs: packedFramesOf(data, 0, uint64(len(data)))}}
	got := make([]byte, len(data))
	for {
		d, off, total, err := r.Recv()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.Equal(t, uint64(len(data)), total)
		copy(got[off:], d)
	}
	require.Equal(t, data, got)
}
