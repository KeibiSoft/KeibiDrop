// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The encode side of the wire codec in the handlers: a
// ABOUTME: peer that decodes gets packed frames, every other peer today's wire.

//go:build !android

package service

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/filesystem"
	synctracker "github.com/KeibiSoft/KeibiDrop/pkg/sync-tracker"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/xxh3"
)

// aliceLog is 5 MiB of log lines: two StreamFile messages and a tail, ten
// bitmap chunks, every one of which packs.
func aliceLog() []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < 5<<20; i++ {
		fmt.Fprintf(&b, "2026-11-07T10:%02d:%02d.%03dZ INFO alice read handle=%d offset=%d size=%d lane=%s\n",
			i/60%60, i%60, i%1000, i%37, (i*4096)%(1<<30), 65536, []string{"tcp", "quic", "bridge"}[i%3])
	}
	return b.Bytes()[:5<<20]
}

// bobClip is 3 MiB that looks like an mp4 (the ftyp atom) over random bytes:
// the sniff parks it and every frame stays raw.
func bobClip() []byte {
	b := make([]byte, 3<<20)
	for i := range b {
		b[i] = byte(i*7919 + i>>8)
	}
	copy(b, []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
	return b
}

// recording keeps its own copy of every message: the handler's frames alias
// the packer's scratch and its buffer until Send returns (gRPC marshals in
// Send), and the next message overwrites both.
type recording[Req any, Resp interface {
	*bindings.ReadResponse | *bindings.StreamFileResponse | *bindings.ReadBatchResponse
}] struct {
	testkit.Stream[Req, Resp]
}

func cloneFrames(fr []*bindings.Frame) []*bindings.Frame {
	if fr == nil {
		return nil
	}
	out := make([]*bindings.Frame, len(fr))
	for i, f := range fr {
		out[i] = &bindings.Frame{Codec: f.Codec, RawSize: f.RawSize, Data: append([]byte(nil), f.Data...)}
	}
	return out
}

func (r *recording[Req, Resp]) Send(resp Resp) error {
	switch m := any(resp).(type) {
	case *bindings.ReadResponse:
		c := &bindings.ReadResponse{Data: append([]byte(nil), m.Data...), Frames: cloneFrames(m.Frames)}
		return r.Stream.Send(any(c).(Resp))
	case *bindings.StreamFileResponse:
		c := &bindings.StreamFileResponse{Data: append([]byte(nil), m.Data...), Frames: cloneFrames(m.Frames), Offset: m.Offset, TotalSize: m.TotalSize}
		return r.Stream.Send(any(c).(Resp))
	case *bindings.ReadBatchResponse:
		c := &bindings.ReadBatchResponse{Path: m.Path, Offset: m.Offset, Data: append([]byte(nil), m.Data...), Frames: cloneFrames(m.Frames), TotalSize: m.TotalSize, FileDone: m.FileDone, ErrCode: m.ErrCode}
		return r.Stream.Send(any(c).(Resp))
	}
	return r.Stream.Send(resp)
}

func codecSvc(t *testing.T, name string, content []byte, p codec.Policy) *KeibidropServiceImpl {
	t.Helper()
	// These tests check packing, not the CPU guard: a pinned governor packs
	// whatever else the test process is doing.
	prev := packerGovernor.Load()
	packerGovernor.Store(codec.NewPinnedGovernor())
	t.Cleanup(func() { packerGovernor.Store(prev) })
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, content, 0o644))
	svc := newTestSvc(t, path, name)
	if p.Peer != 0 {
		svc.PeerCodec = func() codec.Policy { return p }
	}
	return svc
}

var bobDecodes = codec.Policy{Peer: codec.Set(0).With(codec.Zstd1).With(codec.Deflate).With(codec.Zero)}

// The on-demand Read: a probe (2 MiB) and a read-ahead block pack for a
// peer that decodes; the bytes round trip through Unpack byte-exact.
func TestRead_PacksForAPeerThatDecodes(t *testing.T) {
	log := aliceLog()
	svc := codecSvc(t, "alice.log", log, bobDecodes)
	stream := &recording[*bindings.ReadRequest, *bindings.ReadResponse]{}
	stream.Requests = []*bindings.ReadRequest{
		{Path: "alice.log", Offset: 0, Size: filesystem.ProbeFetch},
		{Path: "alice.log", Offset: filesystem.ProbeFetch, Size: uint32(len(log) - filesystem.ProbeFetch)},
	}
	require.NoError(t, svc.Read(stream))
	require.Len(t, stream.Sent, 2)
	var got []byte
	for i, resp := range stream.Sent {
		require.Empty(t, resp.Data, "message %d carries frames, not data", i)
		require.NotEmpty(t, resp.Frames)
		for _, f := range resp.Frames {
			require.Equal(t, uint32(codec.Zstd1), f.Codec)
			require.LessOrEqual(t, f.RawSize, uint32(codec.MaxFrame))
		}
		out, err := codec.Unpack(resp.Data, resp.Frames)
		require.NoError(t, err)
		got = append(got, out...)
	}
	require.Equal(t, len(log), len(got))
	require.Equal(t, xxh3.Hash(log), xxh3.Hash(got), "byte-exact after the round trip")
	require.Equal(t, 4, len(stream.Sent[0].Frames), "a 2 MiB probe is four frames")
	require.Equal(t, 6, len(stream.Sent[1].Frames), "the 3 MiB block is six")
}

// Without a policy (a 0.5.x peer, the switch off on either side, a test
// without the engine) the message is today's: data, no frames.
func TestRead_TodaysWireWithoutAPolicy(t *testing.T) {
	log := aliceLog()
	svc := codecSvc(t, "alice.log", log, codec.Policy{})
	stream := &testkit.Stream[*bindings.ReadRequest, *bindings.ReadResponse]{
		Requests: []*bindings.ReadRequest{{Path: "alice.log", Offset: 0, Size: filesystem.ProbeFetch}},
	}
	require.NoError(t, svc.Read(stream))
	require.Len(t, stream.Sent, 1)
	require.Nil(t, stream.Sent[0].Frames)
	require.Equal(t, log[:filesystem.ProbeFetch], stream.Sent[0].Data)
}

// A sniffed format (Bob's clip) parks on raw: today's wire even for a peer
// that decodes, so a media file costs the codec nothing.
func TestRead_SniffedMediaStaysOnTodaysWire(t *testing.T) {
	clip := bobClip()
	svc := codecSvc(t, "bob.mp4", clip, bobDecodes)
	stream := &testkit.Stream[*bindings.ReadRequest, *bindings.ReadResponse]{
		Requests: []*bindings.ReadRequest{{Path: "bob.mp4", Offset: 0, Size: uint32(len(clip))}},
	}
	require.NoError(t, svc.Read(stream))
	require.Len(t, stream.Sent, 1)
	require.Nil(t, stream.Sent[0].Frames)
	require.Equal(t, clip, stream.Sent[0].Data)
}

func TestStreamFile_PacksEveryMessageForAPeerThatDecodes(t *testing.T) {
	log := aliceLog()
	svc := codecSvc(t, "alice.log", log, bobDecodes)
	stream := &recording[struct{}, *bindings.StreamFileResponse]{}
	require.NoError(t, svc.StreamFile(&bindings.StreamFileRequest{Path: "alice.log"}, stream))
	require.Len(t, stream.Sent, 2, "4 MiB messages: one full, one tail")
	got := make([]byte, len(log))
	for _, resp := range stream.Sent {
		require.Empty(t, resp.Data)
		require.NotEmpty(t, resp.Frames)
		require.Equal(t, uint64(len(log)), resp.TotalSize)
		out, err := codec.Unpack(resp.Data, resp.Frames)
		require.NoError(t, err)
		copy(got[resp.Offset:], out)
	}
	require.Equal(t, xxh3.Hash(log), xxh3.Hash(got))
	require.Equal(t, config.BlockSize/codec.MaxFrame, len(stream.Sent[0].Frames), "eight frames per 4 MiB message")

	raw := codecSvc(t, "alice.log", log, codec.Policy{})
	stream = &recording[struct{}, *bindings.StreamFileResponse]{}
	require.NoError(t, raw.StreamFile(&bindings.StreamFileRequest{Path: "alice.log"}, stream))
	require.Nil(t, stream.Sent[0].Frames, "no policy: today's wire")
	require.Equal(t, log[:config.BlockSize], stream.Sent[0].Data)
}

func TestReadBatch_PacksPerFileFrame(t *testing.T) {
	dir := t.TempDir()
	log := aliceLog()[:700<<10] // two frames: a full one and a 188 KiB tail
	clip := bobClip()[:100<<10]
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.log"), log, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.mp4"), clip, 0o644))
	svc := codecSvc(t, "a.log", log, bobDecodes)
	svc.SyncTracker.LocalFiles["a.log"].RealPathOfFile = filepath.Join(dir, "a.log")
	svc.SyncTracker.LocalFiles["b.mp4"] = &synctracker.File{Name: "b.mp4", RelativePath: "b.mp4", RealPathOfFile: filepath.Join(dir, "b.mp4")}
	stream := &recording[struct{}, *bindings.ReadBatchResponse]{}
	require.NoError(t, svc.ReadBatch(&bindings.ReadBatchRequest{Paths: []string{"a.log", "b.mp4"}}, stream))
	require.Len(t, stream.Sent, 3, "two frames of the log, one of the clip")
	gotLog := make([]byte, len(log))
	for _, resp := range stream.Sent[:2] {
		require.Equal(t, "a.log", resp.Path)
		require.Empty(t, resp.Data)
		require.Len(t, resp.Frames, 1, "a batch frame is one chunk")
		out, err := codec.Unpack(resp.Data, resp.Frames)
		require.NoError(t, err)
		copy(gotLog[resp.Offset:], out)
	}
	require.Equal(t, log, gotLog)
	require.True(t, stream.Sent[1].FileDone)
	require.Equal(t, "b.mp4", stream.Sent[2].Path)
	require.Nil(t, stream.Sent[2].Frames, "the clip is sniffed: today's wire")
	require.Equal(t, clip, stream.Sent[2].Data)
}

// The policy is read once per opened file, so a stream that opened under one
// policy keeps it; a probe of a file whose first bytes are zeros still sends
// a zero run (length only) for a peer that decodes it.
func TestRead_ZeroRunIsLengthOnly(t *testing.T) {
	zeros := make([]byte, 2<<20)
	svc := codecSvc(t, "sparse.img", zeros, bobDecodes)
	stream := &testkit.Stream[*bindings.ReadRequest, *bindings.ReadResponse]{
		Requests: []*bindings.ReadRequest{{Path: "sparse.img", Offset: 0, Size: uint32(len(zeros))}},
	}
	require.NoError(t, svc.Read(stream))
	require.Len(t, stream.Sent[0].Frames, 4)
	for _, f := range stream.Sent[0].Frames {
		require.Equal(t, uint32(codec.Zero), f.Codec)
		require.Empty(t, f.Data)
		require.Equal(t, uint32(codec.MaxFrame), f.RawSize)
	}
	out, err := codec.Unpack(nil, stream.Sent[0].Frames)
	require.NoError(t, err)
	require.Equal(t, zeros, out)
}

// A head (max_file_bytes): each file stops at its first head bytes, the last
// frame says file_done, every frame carries the whole size so the caller
// knows it holds a head, and a file shorter than the head goes whole.
func TestReadBatch_HeadsStopAtMaxFileBytes(t *testing.T) {
	dir := t.TempDir()
	log := aliceLog()[:1500<<10] // three 512 KiB frames whole; the head is two
	clip := bobClip()[:100<<10]
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.log"), log, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.mp4"), clip, 0o644))
	svc := codecSvc(t, "a.log", log, codec.Policy{})
	svc.SyncTracker.LocalFiles["a.log"].RealPathOfFile = filepath.Join(dir, "a.log")
	svc.SyncTracker.LocalFiles["b.mp4"] = &synctracker.File{Name: "b.mp4", RelativePath: "b.mp4", RealPathOfFile: filepath.Join(dir, "b.mp4")}
	stream := &recording[struct{}, *bindings.ReadBatchResponse]{}
	const head = 1 << 20
	require.NoError(t, svc.ReadBatch(&bindings.ReadBatchRequest{Paths: []string{"a.log", "b.mp4"}, MaxFileBytes: head}, stream))
	require.Len(t, stream.Sent, 3, "two frames of the log's head, one of the clip")
	var got []byte
	for i, resp := range stream.Sent[:2] {
		require.Equal(t, "a.log", resp.Path)
		require.Equal(t, uint64(len(got)), resp.Offset)
		require.Equal(t, uint64(len(log)), resp.TotalSize, "the whole size, so the caller knows it is a head")
		require.Equal(t, i == 1, resp.FileDone)
		got = append(got, resp.Data...)
	}
	require.Equal(t, log[:head], got)
	require.Equal(t, "b.mp4", stream.Sent[2].Path)
	require.Equal(t, clip, stream.Sent[2].Data, "a file shorter than the head goes whole")
	require.True(t, stream.Sent[2].FileDone)
}
