// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Round trips per sample class and codec, the raw rule, the memo,
// ABOUTME: the sniff, the decode cap and the alignment with the bitmap chunk.

package codec

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/zeebo/xxh3"
)

// Sample classes: text that shrinks, data that does not, zeros, and a mix.
// KD_CODEC_CORPUS=<dir> with <class>.bin files adds real ones.
func samples(tb testing.TB) map[string][]byte {
	tb.Helper()
	r := rand.New(rand.NewPCG(7, 11))
	random := make([]byte, 2*MaxFrame+777)
	for i := range random {
		random[i] = byte(r.Uint32())
	}
	var text bytes.Buffer
	for i := 0; text.Len() < 2*MaxFrame+100; i++ {
		fmt.Fprintf(&text, "2026-10-31T10:%02d:%02d.%03dZ INFO alice read handle=%d offset=%d size=%d lane=%s\n",
			i/60%60, i%60, i%1000, i%37, (i*4096)%(1<<30), 65536, []string{"tcp", "quic", "bridge"}[i%3])
	}
	var js bytes.Buffer
	js.WriteString("[")
	for i := 0; js.Len() < 2*MaxFrame; i++ {
		fmt.Fprintf(&js, `{"id":%d,"name":"node-%d","edges":[%d,%d,%d],"weight":%.3f},`, i, i*7, i+1, i+2, i*3, float64(i%97)/97)
	}
	js.WriteString("]")
	mixed := append(append([]byte{}, text.Bytes()[:MaxFrame]...), random[:MaxFrame]...)
	out := map[string][]byte{
		"text":   text.Bytes(),
		"json":   js.Bytes(),
		"random": random,
		"zeros":  make([]byte, 3*MaxFrame),
		"mixed":  mixed,
		"short":  []byte("one line\n"),
	}
	if dir := os.Getenv("KD_CODEC_CORPUS"); dir != "" {
		files, _ := filepath.Glob(filepath.Join(dir, "*.bin"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				tb.Fatal(err)
			}
			out["corpus/"+filepath.Base(f)] = b
		}
	}
	return out
}

func frames(b []byte) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		n := min(len(b), MaxFrame)
		out = append(out, b[:n])
		b = b[n:]
	}
	return out
}

var (
	setAll     = Set(0).With(Zstd1).With(Deflate).With(Zero)
	setZstd    = Set(0).With(Zstd1)
	setDeflate = Set(0).With(Deflate)
)

func TestRoundTrip(t *testing.T) {
	for name, data := range samples(t) {
		for _, peer := range []Set{0, setZstd, setDeflate, setAll} {
			t.Run(fmt.Sprintf("%s/%v", name, peer.Names()), func(t *testing.T) {
				m := NewMemo(name, data[:min(64, len(data))])
				dst := make([]byte, 0, Bound)
				got := make([]byte, 0, len(data))
				for _, fr := range frames(data) {
					f, err := Encode(dst, fr, Policy{Peer: peer}, m)
					if err != nil {
						t.Fatal(err)
					}
					if f.Codec != Raw && !peer.Has(f.Codec) {
						t.Fatalf("codec %v not allowed by %v", f.Codec, peer.Names())
					}
					if int(f.RawSize) != len(fr) {
						t.Fatalf("raw_size %d, frame %d", f.RawSize, len(fr))
					}
					if f.Codec == Zstd1 || f.Codec == Deflate {
						if !worthIt(len(f.Data), len(fr)) {
							t.Fatalf("%v kept at %d of %d bytes", f.Codec, len(f.Data), len(fr))
						}
					}
					out, err := Decode(make([]byte, 0, f.RawSize), f)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(out, fr) {
						t.Fatalf("frame differs after %v", f.Codec)
					}
					if xxh3.Hash(out) != xxh3.Hash(fr) {
						t.Fatal("xxh3 differs after decode")
					}
					got = append(got, out...)
				}
				if !bytes.Equal(got, data) {
					t.Fatal("sample differs after the round trip")
				}
			})
		}
	}
}

func TestCodecChoice(t *testing.T) {
	s := samples(t)
	type pickCase struct {
		class string
		peer  Set
		want  ID
	}
	cases := []pickCase{
		{"text", setAll, Zstd1},
		{"text", setDeflate, Deflate},
		{"text", 0, Raw},
		{"json", setZstd, Zstd1},
		{"random", setAll, Raw},
		{"zeros", setAll, Zero},
		{"zeros", setZstd, Zstd1},
		{"zeros", setDeflate, Deflate},
		{"short", setAll, Raw}, // a zstd frame header outlives nine bytes
	}
	testkit.RunTable(t, cases, func(c pickCase) string { return fmt.Sprintf("%s to %v", c.class, c.peer.Names()) },
		func(t *testing.T, c pickCase) error {
			f, err := Encode(nil, frames(s[c.class])[0], Policy{Peer: c.peer}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if f.Codec != c.want {
				t.Errorf("%s with %v: codec %v, want %v", c.class, c.peer.Names(), f.Codec, c.want)
			}
			return nil
		})
	if f, _ := Encode(nil, nil, Policy{Peer: setAll}, nil); f.Codec != Raw || f.RawSize != 0 {
		t.Errorf("empty frame: %+v", f)
	}
}

func TestWorthIt(t *testing.T) {
	if !worthIt(97, 100) || worthIt(98, 100) {
		t.Error("3 percent rule")
	}
	lim := MaxFrame * (100 - minGainPct) / 100
	if !worthIt(lim, MaxFrame) || worthIt(lim+1, MaxFrame) {
		t.Error("3 percent rule at MaxFrame")
	}
	if worthIt(1, 1) || !worthIt(0, 1) {
		t.Error("tiny frames")
	}
}

func TestEncodeAliases(t *testing.T) {
	s := samples(t)
	dst := make([]byte, 0, Bound)
	fr := frames(s["random"])[0]
	f, _ := Encode(dst, fr, Policy{Peer: setAll}, nil)
	if f.Codec != Raw || &f.Data[0] != &fr[0] {
		t.Error("a raw frame must alias src")
	}
	fr = frames(s["text"])[0]
	f, _ = Encode(dst, fr, Policy{Peer: setAll}, nil)
	if f.Codec != Zstd1 || &f.Data[0] != &dst[:1][0] {
		t.Error("a packed frame must land in dst")
	}
	f, _ = Encode(dst, fr, Policy{Peer: setDeflate}, nil)
	if f.Codec != Deflate || &f.Data[0] != &dst[:1][0] {
		t.Error("a deflate frame must land in dst")
	}
	if _, err := Encode(nil, make([]byte, MaxFrame+1), Policy{Peer: setAll}, nil); !errors.Is(err, ErrFrameTooLong) {
		t.Errorf("long frame: %v", err)
	}
}

func TestMemoRawRun(t *testing.T) {
	s := samples(t)
	rnd := frames(s["random"])[0]
	txt := frames(s["text"])[0]
	m := NewMemo("blob.bin", rnd[:64])
	p := Policy{Peer: setAll}
	for i := 1; i < RawRunLimit; i++ {
		if _, err := Encode(nil, rnd, p, m); err != nil || m.Raw() {
			t.Fatalf("parked after %d raw frames", i)
		}
	}
	if f, _ := Encode(nil, txt, p, m); f.Codec != Zstd1 || m.Raw() {
		t.Fatal("a packed frame must reset the run")
	}
	for i := 0; i < RawRunLimit; i++ {
		_, _ = Encode(nil, rnd, p, m)
	}
	if !m.Raw() {
		t.Fatalf("not parked after %d raw frames", RawRunLimit)
	}
	if f, _ := Encode(nil, txt, p, m); f.Codec != Raw {
		t.Fatal("a parked file must stay raw")
	}
	if f, _ := Encode(nil, make([]byte, 4096), p, m); f.Codec != Zero {
		t.Fatal("a zero run is free on a parked file")
	}
	var nilMemo *Memo
	if nilMemo.Raw() {
		t.Fatal("nil memo")
	}
	nilMemo.note(Raw)
}

func TestSniff(t *testing.T) {
	type skipCase struct {
		name string
		head []byte
		skip bool
	}
	cases := []skipCase{
		{"a.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0}, true},
		{"a.zip", []byte("PK\x03\x04junk"), true},
		{"a.docx", []byte("PK\x03\x04junk"), true},
		{"clip.mp4", append([]byte{0, 0, 0, 0x18}, []byte("ftypisom")...), true},
		{"clip.mov", append([]byte{0, 0, 0, 0x08}, []byte("wide")...), true},
		{"photo.jpg", []byte{0xff, 0xd8, 0xff, 0xe1}, true},
		{"a.gif", []byte("GIF89a"), true},
		{"model.gguf", []byte("GGUFxxxx"), true},
		{"ev.E01", []byte("EVF\x09\x0d\x0a\xff\x00\x01"), true},
		{"disk.dmg", []byte("not magic at the head"), true},
		{"DISK.DMG", []byte{}, true},
		{"a.tar.gz", []byte{0x1f, 0x8b, 0x08}, true},
		{"a.zst", []byte{0x28, 0xb5, 0x2f, 0xfd}, true},
		{"a.mkv", []byte{0x1a, 0x45, 0xdf, 0xa3}, true},
		{"song.mp3", []byte("ID3\x04"), true},
		{"notes.txt", []byte("2026-10-31 a line of text"), false},
		{"main.go", []byte("package main\n"), false},
		{"a.pdf", []byte("%PDF-1.7"), false},
		{"a.wav", []byte("RIFF....WAVEfmt "), false},
		{"short", []byte("PK"), false},
		{"", nil, false},
	}
	testkit.RunTable(t, cases, func(c skipCase) string { return c.name },
		func(t *testing.T, c skipCase) error {
			if got := NewMemo(c.name, c.head).Raw(); got != c.skip {
				t.Errorf("%q: skip %v, want %v", c.name, got, c.skip)
			}
			return nil
		})
}

func TestDecodeRefuses(t *testing.T) {
	s := samples(t)
	fr := frames(s["text"])[0][:100000] // under the cap, so one byte more is a length error
	zs, _ := Encode(nil, fr, Policy{Peer: setZstd}, nil)
	df, _ := Encode(nil, fr, Policy{Peer: setDeflate}, nil)
	short := func(f Frame) Frame { f.RawSize--; return f }
	long := func(f Frame) Frame { f.RawSize++; return f }
	type refuseCase struct {
		name string
		f    Frame
		want error
	}
	cases := []refuseCase{
		{"zstd over cap", Frame{Codec: Zstd1, RawSize: MaxFrame + 1, Data: zs.Data}, ErrFrameTooLarge},
		{"raw over cap", Frame{Codec: Raw, RawSize: MaxFrame + 1, Data: make([]byte, MaxFrame+1)}, ErrFrameTooLarge},
		{"zero over cap", Frame{Codec: Zero, RawSize: 1 << 30}, ErrFrameTooLarge},
		{"deflate over cap", Frame{Codec: Deflate, RawSize: MaxFrame + 1, Data: df.Data}, ErrFrameTooLarge},
		{"zstd short", short(zs), ErrRawSize},
		{"zstd long", long(zs), ErrRawSize},
		{"deflate short", short(df), ErrRawSize},
		{"deflate long", long(df), ErrRawSize},
		{"raw short", Frame{Codec: Raw, RawSize: 9, Data: make([]byte, 10)}, ErrRawSize},
		{"zero with data", Frame{Codec: Zero, RawSize: 10, Data: []byte{1}}, ErrRawSize},
		{"unknown id", Frame{Codec: 9, RawSize: 1, Data: []byte{0}}, ErrUnknownCodec},
	}
	testkit.RunTable(t, cases, func(c refuseCase) string { return c.name },
		func(t *testing.T, c refuseCase) error {
			if _, err := Decode(nil, c.f); !errors.Is(err, c.want) {
				t.Errorf("%s: %v, want %v", c.name, err, c.want)
			}
			return nil
		})
	corrupt := Frame{Codec: Zstd1, RawSize: zs.RawSize, Data: append([]byte{}, zs.Data...)}
	for i := range corrupt.Data {
		corrupt.Data[i] ^= 0x5a
	}
	if _, err := Decode(nil, corrupt); err == nil {
		t.Error("a corrupt zstd frame decoded")
	}
	corrupt = Frame{Codec: Deflate, RawSize: df.RawSize, Data: append([]byte{}, df.Data...)}
	for i := range corrupt.Data {
		corrupt.Data[i] ^= 0x5a
	}
	if _, err := Decode(nil, corrupt); err == nil {
		t.Error("a corrupt deflate frame decoded")
	}
	if out, err := Decode(nil, Frame{Codec: Zero, RawSize: 0}); err != nil || len(out) != 0 {
		t.Errorf("empty zero run: %v", err)
	}
	dirty := bytes.Repeat([]byte{0xff}, 100)
	if out, err := Decode(dirty, Frame{Codec: Zero, RawSize: 100}); err != nil || !bytes.Equal(out, make([]byte, 100)) {
		t.Errorf("zero run into a dirty buffer: %v", err)
	}
}

func TestSet(t *testing.T) {
	s := ParseSet([]string{"names", CapZero, "rtc", CapZstd1, CapZstd1})
	if !s.Has(Zstd1) || !s.Has(Zero) || s.Has(Deflate) || s.Has(Raw) || s.Has(ID(200)) {
		t.Errorf("parsed %v", s.Names())
	}
	if got := fmt.Sprint(s.Names()); got != "[zstd1 zero]" {
		t.Errorf("names %s", got)
	}
	if ParseSet(nil) != 0 || ParseSet([]string{"names"}) != 0 {
		t.Error("no codec caps must give the empty set")
	}
	if Set(0).With(Raw) != 0 || Set(0).With(ID(99)) != 0 {
		t.Error("With must ignore raw and unknown ids")
	}
	if Name(Raw) != "raw" || Name(Deflate) != CapDeflate || Name(ID(7)) != "" {
		t.Error("Name")
	}
}

// Encoders and decoders are shared; the pools must hold under parallel use.
func TestConcurrentUse(t *testing.T) {
	s := samples(t)
	err := testkit.GoN(16, func(g int) error {
		peer := setZstd
		if g%2 == 1 {
			peer = setDeflate
		}
		m := NewMemo("shared.log", nil)
		dst := make([]byte, 0, Bound)
		out := make([]byte, 0, MaxFrame)
		for i := 0; i < 20; i++ {
			for _, cls := range []string{"text", "json", "mixed"} {
				fr := frames(s[cls])[i%2]
				f, err := Encode(dst, fr, Policy{Peer: peer}, m)
				if err != nil {
					return err
				}
				got, err := Decode(out, f)
				if err != nil || !bytes.Equal(got, fr) {
					return fmt.Errorf("goroutine %d: %v", g, err)
				}
			}
		}
		return nil
	})()
	if err != nil {
		t.Error(err)
	}
}

// MaxFrame must equal filesystem.ChunkSize, read from its source so this
// package stays free of the filesystem (and cgo) dependency.
func TestMaxFrameMatchesBitmapChunk(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join("..", "filesystem", "download.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var want constant.Value
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, id := range vs.Names {
			if id.Name == "ChunkSize" && i < len(vs.Values) {
				want = constExpr(vs.Values[i])
			}
		}
		return true
	})
	if want == nil {
		t.Fatal("filesystem.ChunkSize not found")
	}
	if got, ok := constant.Int64Val(want); !ok || got != MaxFrame {
		t.Fatalf("filesystem.ChunkSize = %v, MaxFrame = %d", want, MaxFrame)
	}
}

func constExpr(e ast.Expr) constant.Value {
	switch e := e.(type) {
	case *ast.BasicLit:
		return constant.MakeFromLiteral(e.Value, e.Kind, 0)
	case *ast.ParenExpr:
		return constExpr(e.X)
	case *ast.BinaryExpr:
		x, y := constExpr(e.X), constExpr(e.Y)
		if x == nil || y == nil {
			return nil
		}
		switch e.Op {
		case token.SHL:
			s, _ := constant.Uint64Val(y)
			return constant.Shift(x, token.SHL, uint(s))
		default:
			return constant.BinaryOp(x, e.Op, y)
		}
	}
	return nil
}
