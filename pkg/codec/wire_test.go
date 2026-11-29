// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Pack and Unpack on the proto frames: the wire of today when every
// ABOUTME: chunk stays raw, byte-exact round trips otherwise, and the refusals.

package codec

import (
	"testing"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/xxh3"
)

func TestMaxUnpackIsTheLargestResponse(t *testing.T) {
	require.Equal(t, config.GRPCStreamBuffer, MaxUnpack)
}

func TestPack_TodaysWireWhenNothingPacks(t *testing.T) {
	g := testGovernor(newFakeClock(), 8, 0, nil, nil)
	src := samples(t)["random"]
	var nilPacker *Packer
	data, frames := nilPacker.Pack(src, KindBlock)
	require.Nil(t, frames)
	require.Equal(t, &src[0], &data[0], "a nil packer hands the bytes back")
	require.Nil(t, NewPacker(g, Policy{}, "bob.bin", src), "the zero policy is a nil packer")

	pk := NewPacker(g, zstdPeer, "bob.bin", src[:64])
	data, frames = pk.Pack(src, KindBlock)
	require.Nil(t, frames, "random bytes stay raw, so the message is the one a 0.5.x peer reads")
	require.Equal(t, &src[0], &data[0])
	out, err := Unpack(data, frames)
	require.NoError(t, err)
	require.Equal(t, &src[0], &out[0], "and Unpack hands data back as it is")
	require.Equal(t, uint64(0), g.Stats().FramesPacked)
}

func TestPackUnpack_RoundTrips(t *testing.T) {
	g := testGovernor(newFakeClock(), 8, 0, nil, nil)
	s := samples(t)
	block := make([]byte, 0, MaxUnpack)
	for len(block) < MaxUnpack {
		block = append(block, s["text"]...)
	}
	block = block[:MaxUnpack]
	type packCase struct {
		name string
		p    Policy
		src  []byte
		want map[ID]bool // the codecs the frames must use
	}
	cases := []packCase{
		{"text, zstd", zstdPeer, s["text"], map[ID]bool{Zstd1: true}},
		{"text, deflate for a tab", Policy{Peer: Set(0).With(Deflate)}, s["text"], map[ID]bool{Deflate: true}},
		{"zeros", allPeer, s["zeros"], map[ID]bool{Zero: true}},
		{"mixed: text then random", allPeer, s["mixed"], map[ID]bool{Zstd1: true, Raw: true}},
		{"a 16 MiB read-ahead block, 32 frames", zstdPeer, block, map[ID]bool{Zstd1: true}},
		{"one short line", zstdPeer, s["short"], map[ID]bool{Raw: true}},
		{"json with a tiny tail chunk", zstdPeer, s["json"], map[ID]bool{Zstd1: true, Raw: true}},
	}
	testkit.RunTable(t, cases, func(tc packCase) string { return tc.name },
		func(t *testing.T, tc packCase) error {
			pk := NewPacker(g, tc.p, "alice.dat", tc.src[:min(64, len(tc.src))])
			data, frames := pk.Pack(tc.src, KindStream)
			out, err := Unpack(data, frames)
			require.NoError(t, err)
			require.Equal(t, xxh3.Hash(tc.src), xxh3.Hash(out), "byte-exact after the round trip")
			require.Len(t, out, len(tc.src))
			got := map[ID]bool{}
			for _, f := range frames {
				got[ID(f.Codec)] = true
				require.LessOrEqual(t, f.RawSize, uint32(MaxFrame))
			}
			if frames == nil {
				got[Raw] = true
			}
			require.Equal(t, tc.want, got)
			if frames != nil {
				require.Nil(t, data, "a packed message carries frames only")
				require.Equal(t, (len(tc.src)+MaxFrame-1)/MaxFrame, len(frames), "one frame per chunk")
			}
			return nil
		})
}

func TestPack_ReusesItsScratchAcrossMessages(t *testing.T) {
	g := testGovernor(newFakeClock(), 8, 0, nil, nil)
	text := samples(t)["text"]
	pk := NewPacker(g, zstdPeer, "alice.log", text[:64])
	_, frames := pk.Pack(text, KindBlock)
	require.NotNil(t, frames)
	first := &pk.scratch[:1][0]
	require.Equal(t, first, &frames[0].Data[0], "the frames alias the scratch")
	_, frames = pk.Pack(text, KindBlock)
	require.Equal(t, first, &frames[0].Data[0], "the next message lands in the same scratch")
}

// A packer tells the governor how its stream spends its time: the gap
// between messages (the disk read, the Send) against the time inside Pack.
func TestPack_ReportsTheStreamsTimeOutsideTheCodec(t *testing.T) {
	c := newFakeClock()
	c.step = time.Millisecond
	g := testGovernor(c, 8, 0, nil, nil)
	text := samples(t)["text"][:MaxFrame]
	pk := NewPacker(g, zstdPeer, "alice.log", text[:64])
	pk.Pack(text, KindBlock)
	_, known := g.outside.get()
	require.False(t, known, "nothing to report after the first message")
	c.advance(100 * time.Millisecond) // the stream was away for 100 ms
	pk.Pack(text, KindBlock)
	outside, known := g.outside.get()
	require.True(t, known)
	require.Greater(t, outside, 0.9, "a stream that waits in Send is mostly outside the codec")
}

func TestUnpack_CopiesRawFramesOutOfTheMessage(t *testing.T) {
	src := []byte("bob's raw chunk")
	frames := []*bindings.Frame{{Codec: uint32(Raw), RawSize: uint32(len(src)), Data: src}, {Codec: uint32(Zero), RawSize: 4}}
	out, err := Unpack(nil, frames)
	require.NoError(t, err)
	require.Equal(t, append(append([]byte{}, src...), 0, 0, 0, 0), out)
	src[0] = 'B'
	require.Equal(t, byte('b'), out[0], "the result does not alias the message")
}

func TestUnpack_Refuses(t *testing.T) {
	big := make([]*bindings.Frame, 0, 33)
	for i := 0; i < 33; i++ {
		big = append(big, &bindings.Frame{Codec: uint32(Zero), RawSize: MaxFrame})
	}
	type unpackCase struct {
		name   string
		frames []*bindings.Frame
		want   error
	}
	cases := []unpackCase{
		{"raw_size above the chunk", []*bindings.Frame{{Codec: uint32(Zero), RawSize: MaxFrame + 1}}, ErrFrameTooLarge},
		{"more than a response can carry", big, ErrUnpackTooLarge},
		{"an unknown codec", []*bindings.Frame{{Codec: 9, RawSize: 4, Data: []byte("abcd")}}, ErrUnknownCodec},
		{"a raw frame of the wrong length", []*bindings.Frame{{Codec: uint32(Raw), RawSize: 5, Data: []byte("abcd")}}, ErrRawSize},
		{"a zero run with data", []*bindings.Frame{{Codec: uint32(Zero), RawSize: 4, Data: []byte("abcd")}}, ErrRawSize},
		{"a nil frame", []*bindings.Frame{nil}, ErrUnknownCodec},
	}
	testkit.RunTable(t, cases, func(tc unpackCase) string { return tc.name },
		func(t *testing.T, tc unpackCase) error {
			_, err := Unpack(nil, tc.frames)
			require.ErrorIs(t, err, tc.want)
			return nil
		})
	_, err := Unpack(nil, []*bindings.Frame{{Codec: uint32(Zstd1), RawSize: 100, Data: []byte("not zstd at all")}})
	require.Error(t, err, "garbage in a zstd frame")
	out, err := Unpack(nil, big[:32])
	require.NoError(t, err, "exactly a response's worth is fine")
	require.Len(t, out, MaxUnpack)
}
