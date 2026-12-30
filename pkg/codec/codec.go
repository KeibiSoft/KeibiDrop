// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: Wire codec for file frames: raw, zstd level 1, deflate level 1 or
// ABOUTME: a zero run. One frame per 512 KiB bitmap chunk, above gRPC.

// Package codec packs the bytes of one bitmap chunk for the wire and unpacks
// them on arrival, above gRPC. The Governor decides per frame whether packing
// pays, and the switch says whether this process packs at all.
package codec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"

	"github.com/klauspost/compress/flate"
	"github.com/klauspost/compress/zstd"
)

// ID names the codec that packed a frame. The numbers are on the wire.
type ID uint32

const (
	Raw     ID = 0 // data is the chunk
	Zstd1   ID = 1 // zstd, fastest level, for desktops
	Deflate ID = 2 // deflate level 1, for browser tabs
	Zero    ID = 3 // a run of zero bytes, length only
)

// Cap strings, one per codec a peer decodes. A peer advertises them once its
// decode side is wired; none is bound into the key.
const (
	CapZstd1   = "zstd1"
	CapDeflate = "deflate"
	CapZero    = "zero"
)

// MaxFrame is the largest raw payload of one frame: the bitmap chunk size
// (filesystem.ChunkSize), so a frame decodes into exactly one chunk.
const MaxFrame = 512 * 1024

// Bound is a dst capacity that holds any encode attempt without growth.
const Bound = MaxFrame + MaxFrame/8 + 1024

// A frame stays raw unless the codec saves at least minGainPct of it.
const minGainPct = 3

// RawRunLimit raw frames in a row and the file stays raw for the session.
const RawRunLimit = 8

var (
	ErrFrameTooLong  = errors.New("codec: frame longer than MaxFrame")
	ErrFrameTooLarge = errors.New("codec: raw_size above MaxFrame")
	ErrRawSize       = errors.New("codec: frame decodes to a different length")
	ErrUnknownCodec  = errors.New("codec: unknown codec id")
)

// Frame is one wire frame. Data aliases the caller's buffers; see Encode.
type Frame struct {
	Codec   ID
	RawSize uint32
	Data    []byte
}

// Set is the codecs one peer decodes. Raw needs no entry.
type Set uint8

// Has reports whether id is in the set. Raw is never "in" a set.
func (s Set) Has(id ID) bool {
	return id != Raw && id <= Zero && s&(1<<id) != 0
}

// With returns the set with id added.
func (s Set) With(id ID) Set {
	if id == Raw || id > Zero {
		return s
	}
	return s | 1<<id
}

var capNames = map[string]ID{CapZstd1: Zstd1, CapDeflate: Deflate, CapZero: Zero}

// ParseSet reads the codec caps out of a peer's cap list; other caps are
// ignored.
func ParseSet(caps []string) Set {
	var s Set
	for _, c := range caps {
		if id, ok := capNames[c]; ok {
			s = s.With(id)
		}
	}
	return s
}

// Names lists the caps of a set in id order.
func (s Set) Names() []string {
	var out []string
	for _, id := range []ID{Zstd1, Deflate, Zero} {
		if s.Has(id) {
			out = append(out, Name(id))
		}
	}
	return out
}

// Name is the cap string of a codec; "raw" for Raw, "" for an unknown id.
func Name(id ID) string {
	switch id {
	case Raw:
		return "raw"
	case Zstd1:
		return CapZstd1
	case Deflate:
		return CapDeflate
	case Zero:
		return CapZero
	}
	return ""
}

// Policy is what the encoder may send to one peer. The zero value sends raw
// frames only: a 0.5.x peer, no caps, or the switch off. Phone caps the
// governor at BudgetPhone for that peer.
type Policy struct {
	Peer  Set
	Phone bool
}

// Encode packs src (at most MaxFrame bytes) for a peer, with dst as scratch.
// Data aliases src for a raw frame and dst for a packed one, nil for a zero
// run. One attempt at most; raw when it saves under minGainPct.
func Encode(dst, src []byte, p Policy, m *Memo) (Frame, error) {
	n := len(src)
	if n > MaxFrame {
		return Frame{}, ErrFrameTooLong
	}
	raw := Frame{Codec: Raw, RawSize: uint32(n), Data: src}
	if n == 0 || p.Peer == 0 {
		return raw, nil
	}
	if p.Peer.Has(Zero) && allZero(src) {
		return Frame{Codec: Zero, RawSize: uint32(n)}, nil
	}
	if m.Raw() {
		return raw, nil
	}
	var (
		out []byte
		id  ID
	)
	switch {
	case p.Peer.Has(Zstd1):
		out = zstdEncoder().EncodeAll(src, dst[:0])
		id = Zstd1
	case p.Peer.Has(Deflate):
		out = deflateEncode(dst[:0], src)
		id = Deflate
	default:
		return raw, nil
	}
	if !worthIt(len(out), n) {
		m.note(Raw)
		return raw, nil
	}
	m.note(id)
	return Frame{Codec: id, RawSize: uint32(n), Data: out}, nil
}

// worthIt applies the minimum gain: packed must be at least minGainPct
// smaller than raw.
func worthIt(packed, raw int) bool {
	return packed*100 <= raw*(100-minGainPct)
}

// Decode unpacks f into dst when it can. RawSize is checked against MaxFrame
// before any allocation, and another decoded length is an error. A raw frame's
// result aliases f.Data.
func Decode(dst []byte, f Frame) ([]byte, error) {
	n := int(f.RawSize)
	if n > MaxFrame {
		return nil, ErrFrameTooLarge
	}
	switch f.Codec {
	case Raw:
		if len(f.Data) != n {
			return nil, ErrRawSize
		}
		return f.Data, nil
	case Zero:
		if len(f.Data) != 0 {
			return nil, ErrRawSize
		}
		dst = grow(dst, n)[:n]
		clear(dst)
		return dst, nil
	case Zstd1:
		out, err := zstdDecoder().DecodeAll(f.Data, grow(dst, n))
		if err != nil {
			return nil, fmt.Errorf("codec: zstd: %w", err)
		}
		if len(out) != n {
			return nil, ErrRawSize
		}
		return out, nil
	case Deflate:
		return inflate(grow(dst, n), f.Data, n)
	}
	return nil, ErrUnknownCodec
}

func grow(b []byte, n int) []byte {
	if cap(b) < n {
		return make([]byte, 0, n)
	}
	return b[:0]
}

func allZero(b []byte) bool {
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// The zstd encoder and decoder bound their concurrency to GOMAXPROCS. A frame
// is one chunk, so the decoder refuses a frame that claims more.
var (
	zstdOnce sync.Once
	zstdEnc  *zstd.Encoder
	zstdDec  *zstd.Decoder
)

func zstdInit() {
	n := runtime.GOMAXPROCS(0)
	var err error
	zstdEnc, err = zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(n),
		zstd.WithWindowSize(MaxFrame),
		zstd.WithEncoderCRC(false)) // the chunk xxh3 above covers integrity
	if err != nil {
		panic(err)
	}
	zstdDec, err = zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(n),
		zstd.WithDecoderMaxMemory(MaxFrame),
		zstd.WithDecoderMaxWindow(MaxFrame))
	if err != nil {
		panic(err)
	}
}

func zstdEncoder() *zstd.Encoder {
	zstdOnce.Do(zstdInit)
	return zstdEnc
}

func zstdDecoder() *zstd.Decoder {
	zstdOnce.Do(zstdInit)
	return zstdDec
}

// pool keeps at most GOMAXPROCS idle objects; a burst above that allocates
// and drops.
type pool[T any] struct {
	ch chan T
	mk func() T
}

func newPool[T any](mk func() T) *pool[T] {
	return &pool[T]{ch: make(chan T, runtime.GOMAXPROCS(0)), mk: mk}
}

func (p *pool[T]) get() T {
	select {
	case v := <-p.ch:
		return v
	default:
		return p.mk()
	}
}

func (p *pool[T]) put(v T) {
	select {
	case p.ch <- v:
	default:
	}
}

var (
	deflaters = newPool(func() *flate.Writer {
		w, err := flate.NewWriter(io.Discard, 1)
		if err != nil {
			panic(err)
		}
		return w
	})
	inflaters = newPool(func() io.ReadCloser { return flate.NewReader(nil) })
)

// sliceWriter appends to a slice; it never fails.
type sliceWriter struct{ b []byte }

func (s *sliceWriter) Write(p []byte) (int, error) {
	s.b = append(s.b, p...)
	return len(p), nil
}

func deflateEncode(dst, src []byte) []byte {
	w := deflaters.get()
	sw := &sliceWriter{b: dst}
	w.Reset(sw)
	_, _ = w.Write(src)
	_ = w.Close()
	deflaters.put(w)
	return sw.b
}

func inflate(dst, data []byte, n int) ([]byte, error) {
	r := inflaters.get()
	defer inflaters.put(r)
	if err := r.(flate.Resetter).Reset(bytes.NewReader(data), nil); err != nil {
		return nil, fmt.Errorf("codec: deflate: %w", err)
	}
	dst = dst[:n]
	if _, err := io.ReadFull(r, dst); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return nil, ErrRawSize // fewer bytes than raw_size
		}
		return nil, fmt.Errorf("codec: deflate: %w", err)
	}
	var one [1]byte
	switch _, err := io.ReadFull(r, one[:]); {
	case err == nil:
		return nil, ErrRawSize
	case !errors.Is(err, io.EOF):
		return nil, fmt.Errorf("codec: deflate: %w", err)
	}
	return dst, nil
}
