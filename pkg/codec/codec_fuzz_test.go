// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Fuzz targets: the decoder never panics and never returns a length
// ABOUTME: other than raw_size; every frame the encoder makes decodes back.

package codec

import (
	"bytes"
	"errors"
	"testing"
)

func FuzzDecode(f *testing.F) {
	text := bytes.Repeat([]byte("alice reads, bob serves; "), 400)
	for _, peer := range []Set{setZstd, setDeflate, setAll} {
		fr, _ := Encode(nil, text, Policy{Peer: peer}, nil)
		f.Add(uint32(fr.Codec), fr.RawSize, fr.Data)
	}
	f.Add(uint32(Zero), uint32(4096), []byte{})
	f.Add(uint32(Raw), uint32(3), []byte("abc"))
	f.Add(uint32(Zstd1), uint32(MaxFrame+1), []byte{0x28, 0xb5, 0x2f, 0xfd})
	f.Add(uint32(Deflate), uint32(100), []byte{0x01, 0x00, 0x00, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, codec, rawSize uint32, data []byte) {
		out, err := Decode(nil, Frame{Codec: ID(codec), RawSize: rawSize, Data: data})
		switch {
		case rawSize > MaxFrame:
			if !errors.Is(err, ErrFrameTooLarge) {
				t.Fatalf("raw_size %d over the cap: %v", rawSize, err)
			}
		case err == nil && len(out) != int(rawSize):
			t.Fatalf("codec %d: %d bytes for raw_size %d", codec, len(out), rawSize)
		case err == nil && ID(codec) > Zero:
			t.Fatalf("unknown codec %d decoded", codec)
		}
	})
}

func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte("package main\n\nfunc main() {}\n"), uint8(setAll))
	f.Add(make([]byte, 9000), uint8(setAll))
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, uint8(setDeflate))
	f.Add([]byte{}, uint8(setZstd))
	f.Fuzz(func(t *testing.T, data []byte, peer uint8) {
		if len(data) > MaxFrame {
			data = data[:MaxFrame]
		}
		p := Policy{Peer: Set(peer) & setAll}
		m := NewMemo("fuzz.bin", data[:min(64, len(data))])
		fr, err := Encode(nil, data, p, m)
		if err != nil {
			t.Fatal(err)
		}
		if fr.Codec != Raw && !p.Peer.Has(fr.Codec) {
			t.Fatalf("codec %v outside %v", fr.Codec, p.Peer.Names())
		}
		out, err := Decode(nil, fr)
		if err != nil {
			t.Fatalf("%v: %v", fr.Codec, err)
		}
		if !bytes.Equal(out, data) {
			t.Fatalf("%v: round trip differs", fr.Codec)
		}
	})
}
