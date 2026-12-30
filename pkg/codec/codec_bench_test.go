// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Encode and decode MB/s per sample class and codec, one goroutine,
// ABOUTME: 512 KiB frames. KD_CODEC_CORPUS=<dir> adds more sample classes.

package codec

import (
	"sort"
	"testing"
)

func benchClasses(b *testing.B) []string {
	var names []string
	for n := range samples(b) {
		if n != "short" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

func BenchmarkEncode(b *testing.B) {
	s := samples(b)
	for _, cls := range benchClasses(b) {
		for _, peer := range []Set{setZstd, setDeflate} {
			b.Run(cls+"/"+peer.Names()[0], func(b *testing.B) {
				fr := frames(s[cls])
				dst := make([]byte, 0, Bound)
				b.SetBytes(int64(len(s[cls])))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					for _, f := range fr {
						if _, err := Encode(dst, f, Policy{Peer: peer}, nil); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

func BenchmarkDecode(b *testing.B) {
	s := samples(b)
	for _, cls := range benchClasses(b) {
		for _, peer := range []Set{setZstd, setDeflate} {
			b.Run(cls+"/"+peer.Names()[0], func(b *testing.B) {
				var packed []Frame
				for _, f := range frames(s[cls]) {
					fr, _ := Encode(make([]byte, 0, Bound), f, Policy{Peer: peer}, nil)
					packed = append(packed, fr)
				}
				out := make([]byte, 0, MaxFrame)
				b.SetBytes(int64(len(s[cls])))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					for _, f := range packed {
						if _, err := Decode(out, f); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

// The raw path: what a 0.5.x peer or a parked file costs per frame.
func BenchmarkRawPath(b *testing.B) {
	s := samples(b)
	fr := frames(s["text"])
	m := NewMemo("a.zip", []byte("PK\x03\x04"))
	b.SetBytes(int64(len(s["text"])))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, f := range fr {
			if _, err := Encode(nil, f, Policy{Peer: setAll}, m); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkZeroScan(b *testing.B) {
	z := make([]byte, MaxFrame)
	b.SetBytes(MaxFrame)
	for i := 0; i < b.N; i++ {
		if !allZero(z) {
			b.Fatal("not zero")
		}
	}
}
