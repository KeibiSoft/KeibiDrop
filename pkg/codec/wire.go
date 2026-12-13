// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: The wire helpers: a Packer per open file for the handlers and
// ABOUTME: Unpack for the receivers, on the proto Frame of keibidrop.proto.

package codec

import (
	"errors"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
)

// MaxUnpack bounds the raw bytes one message's frames may claim: the largest
// response on the wire, a 16 MiB read-ahead block (config.GRPCStreamBuffer),
// is 32 chunks. Checked before any allocation.
const MaxUnpack = 32 * MaxFrame

var ErrUnpackTooLarge = errors.New("codec: frames claim more than MaxUnpack")

// Packer packs the messages of one open file for one peer, on one stream's
// goroutine. A nil Packer packs raw at no cost, as for the zero policy.
type Packer struct {
	g       *Governor
	p       Policy
	m       *Memo
	scratch []byte
	lastEnd time.Time // when the previous Pack returned; see Governor.noteStream
}

// NewPacker builds the packer for one open file: name and head (the first 64
// bytes) go to the sniff. Nil for the zero policy. A nil governor means the
// process one.
func NewPacker(g *Governor, p Policy, name string, head []byte) *Packer {
	if p.Peer == 0 {
		return nil
	}
	if g == nil {
		g = Default()
	}
	return &Packer{g: g, p: p, m: NewMemo(name, head)}
}

// Pack frames src, one frame per MaxFrame chunk. When every chunk stays raw it
// returns src and no frames, which a 0.5.x peer reads; else data is nil. The
// frames alias src and the scratch until the message is sent.
func (pk *Packer) Pack(src []byte, kind Kind) (data []byte, frames []*bindings.Frame) {
	if pk == nil || len(src) == 0 {
		return src, nil
	}
	start := pk.g.now()
	defer func() {
		end := pk.g.now()
		if !pk.lastEnd.IsZero() {
			pk.g.noteStream(start.Sub(pk.lastEnd), end.Sub(start))
		}
		pk.lastEnd = end
	}()
	// Room for every attempt without growth: the message, and what an attempt on its
	// largest frame may add. Bound is that margin for a full frame; a 64 KiB file needs
	// 73 KiB, not 641.
	if need := len(src) + min(len(src), MaxFrame)/8 + 1024; cap(pk.scratch) < need {
		pk.scratch = make([]byte, 0, need)
	}
	fr := make([]Frame, 0, (len(src)+MaxFrame-1)/MaxFrame)
	used, packed := 0, false
	for off := 0; off < len(src); off += MaxFrame {
		end := min(off+MaxFrame, len(src))
		f, err := pk.g.Encode(pk.scratch[used:used], src[off:end], pk.p, pk.m, kind)
		if err != nil {
			return src, nil
		}
		if f.Codec != Raw {
			packed = true
			used += len(f.Data)
		}
		fr = append(fr, f)
	}
	if !packed {
		return src, nil
	}
	frames = make([]*bindings.Frame, len(fr))
	for i, f := range fr {
		frames[i] = &bindings.Frame{Codec: uint32(f.Codec), RawSize: f.RawSize, Data: f.Data}
	}
	return nil, frames
}

// Unpack returns data as it is when the message has no frames, else the frames
// decoded in order. Sizes are checked before any allocation; a wrong length or
// an unknown codec is an error.
func Unpack(data []byte, frames []*bindings.Frame) ([]byte, error) {
	if len(frames) == 0 {
		return data, nil
	}
	total := 0
	for _, f := range frames {
		if f == nil {
			return nil, ErrUnknownCodec
		}
		if f.RawSize > MaxFrame {
			return nil, ErrFrameTooLarge
		}
		total += int(f.RawSize)
		if total > MaxUnpack {
			return nil, ErrUnpackTooLarge
		}
	}
	out := make([]byte, total)
	g := Default()
	used := 0
	for _, f := range frames {
		n := int(f.RawSize)
		res, err := g.Decode(out[used:used:used+n], Frame{Codec: ID(f.Codec), RawSize: f.RawSize, Data: f.Data})
		if err != nil {
			return nil, err
		}
		if n > 0 && &res[0] != &out[used] { // a raw frame aliases the message
			copy(out[used:used+n], res)
		}
		used += n
	}
	return out, nil
}
