// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
//
// ABOUTME: Per-file memory for the encoder: the magic-byte sniff at open and
// ABOUTME: the raw run that parks a file on raw frames for the session.

package codec

import (
	"bytes"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// Memo is what the frames of one file taught the encoder on one stream (a
// Read stream, a StreamFile call, one file of a batch); nil-safe. It keeps the
// sniff, the raw run, the trial, and the file's encode rate and ratio as an EWMA.
type Memo struct {
	skip   atomic.Bool
	tried  atomic.Bool // the trial is spent; see trial
	rawRun atomic.Int32
	rate   ewma // encode bytes per second on this file
	ratio  ewma // packed over raw on this file, 1 for an attempt that stayed raw
}

// NewMemo sniffs the first bytes of a file, 64 are enough. A format that
// never shrinks parks the file on raw frames; the name covers formats whose
// magic sits at the end (dmg).
func NewMemo(name string, head []byte) *Memo {
	m := &Memo{}
	if sniffSkip(name, head) {
		m.skip.Store(true)
	}
	return m
}

// Raw reports whether every frame of the file goes raw.
func (m *Memo) Raw() bool {
	return m != nil && m.skip.Load()
}

// note records what one frame got. RawRunLimit raw frames in a row park the
// file; a packed frame resets the run; a zero run says nothing.
func (m *Memo) note(id ID) {
	if m == nil {
		return
	}
	switch id {
	case Raw:
		if m.rawRun.Add(1) >= RawRunLimit {
			m.skip.Store(true)
		}
	case Zstd1, Deflate:
		m.rawRun.Store(0)
	}
}

// Rate returns what the file's attempts taught: encode bytes per second and
// the packed share of raw. known is false until an attempt was timed (a
// sniffed file never attempts) and on a nil memo.
func (m *Memo) Rate() (encBps, ratio float64, known bool) {
	if m == nil {
		return 0, 0, false
	}
	encBps, known = m.rate.get()
	ratio, _ = m.ratio.get()
	return encBps, ratio, known
}

// trial claims the one attempt the process prior cannot stop, once per memo.
// It stays spent when the clock could not time the attempt, so it never
// repeats; a nil memo has no file to count it for.
func (m *Memo) trial() bool {
	return m != nil && m.tried.CompareAndSwap(false, true)
}

// ownRatio is the ratio the file's attempts taught, timed or not: an attempt
// the clock read as zero time still says how well the file packs.
func (m *Memo) ownRatio() (float64, bool) {
	if m == nil {
		return 0, false
	}
	return m.ratio.get()
}

// learn records one attempt: n raw bytes packed to packed bytes in d. A raw
// outcome records a ratio of 1. The ratio needs no clock; the rate needs d.
func (m *Memo) learn(n, packed int, d time.Duration) {
	if m == nil || n == 0 {
		return
	}
	m.ratio.add(float64(packed) / float64(n))
	if d > 0 {
		m.rate.add(float64(n) / d.Seconds())
	}
}

// ewmaWeight is the share a new observation gets; four observations move the
// average most of the way to a new regime, which a file's frames are.
const ewmaWeight = 0.25

// ewma is a lock-free exponentially weighted average of float64 samples. The
// first sample sets it; a lost race between two writers costs one sample.
type ewma struct {
	bits atomic.Uint64 // math.Float64bits of the average
	set  atomic.Bool
}

func (e *ewma) add(v float64) {
	if !e.set.Load() {
		e.bits.Store(math.Float64bits(v))
		e.set.Store(true)
		return
	}
	cur := math.Float64frombits(e.bits.Load())
	e.bits.Store(math.Float64bits(cur + ewmaWeight*(v-cur)))
}

func (e *ewma) get() (float64, bool) {
	if !e.set.Load() {
		return 0, false
	}
	return math.Float64frombits(e.bits.Load()), true
}

// Formats that never shrink: compressed containers, coded media, packed
// models, evidence images. A miss costs one zstd attempt on each frame, so
// the list stays short and certain.
var magics = []struct {
	off int
	sig []byte
}{
	{0, []byte("PK\x03\x04")}, {0, []byte("PK\x05\x06")}, {0, []byte("PK\x07\x08")}, // zip and its families
	{0, []byte{0x1f, 0x8b}},                                  // gzip
	{0, []byte{0x28, 0xb5, 0x2f, 0xfd}},                      // zstd
	{0, []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}},              // xz
	{0, []byte("BZh")},                                       // bzip2
	{0, []byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}},            // 7z
	{0, []byte("Rar!\x1a\x07")},                              // rar
	{0, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}}, // png
	{0, []byte{0xff, 0xd8, 0xff}},                            // jpeg
	{0, []byte("GIF8")},                                      // gif
	{8, []byte("WEBP")}, {8, []byte("AVI ")},                 // riff: webp, avi
	{4, []byte("ftyp")}, {4, []byte("moov")}, {4, []byte("mdat")}, {4, []byte("wide")}, // mp4, mov, m4a, heic
	{0, []byte{0x1a, 0x45, 0xdf, 0xa3}},      // mkv, webm
	{0, []byte("fLaC")}, {0, []byte("OggS")}, // flac, ogg
	{0, []byte("ID3")}, {0, []byte{0xff, 0xfb}}, {0, []byte{0xff, 0xf3}}, {0, []byte{0xff, 0xf2}}, // mp3
	{0, []byte("GGUF")},                                                                                 // gguf
	{0, []byte("EVF\x09\x0d\x0a\xff\x00")}, {0, []byte("LVF\x09\x0d\x0a\xff\x00")}, {0, []byte("EVF2")}, // e01, l01, ex01
}

var skipExt = map[string]bool{".dmg": true}

func sniffSkip(name string, head []byte) bool {
	for _, m := range magics {
		end := m.off + len(m.sig)
		if len(head) >= end && bytes.Equal(head[m.off:end], m.sig) {
			return true
		}
	}
	return skipExt[strings.ToLower(filepath.Ext(name))]
}
