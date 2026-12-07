// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// StreamFile and the size of what it sends: a small file must not cost the
// read buffer of a large one.

//go:build !android

package service

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
)

// smallFileSvc serves one file of size bytes as "small.bin".
func smallFileSvc(t testing.TB, size int) (*KeibidropServiceImpl, []byte) {
	t.Helper()
	body := testkit.RandBytes(t, size)
	path := filepath.Join(t.TempDir(), "small.bin")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return newTestSvc(t, path, "small.bin"), body
}

// copyStream keeps the size of each frame and, when keep is set, a copy of its bytes. The
// handler reuses its buffer for the next frame, as it may: a real stream has serialized the
// message when Send returns.
type copyStream struct {
	testkit.Stream[struct{}, *bindings.StreamFileResponse]
	keep  bool
	sizes []int
	bytes int
	got   []byte
}

func (s *copyStream) Send(m *bindings.StreamFileResponse) error {
	s.sizes = append(s.sizes, len(m.Data))
	s.bytes += len(m.Data)
	if s.keep {
		s.got = append(s.got, m.Data...)
	}
	return nil
}

// streamOnce streams the file once and returns the number of bytes the peer would get.
func streamOnce(svc *KeibidropServiceImpl) (int, error) {
	stream := &copyStream{}
	err := svc.StreamFile(&bindings.StreamFileRequest{Path: "small.bin"}, stream)
	return stream.bytes, err
}

// StreamFile sized its read buffer at config.BlockSize (4 MiB) for every file. A burst of 300
// files of 64 KiB then allocated 1.2 GB on the serving side, the collector ran through the
// whole burst, and every pull during a collection took twice as long (measured 2026-12-06:
// 2.41 ms per file with the collector on, 1.65 ms with it off).
func TestStreamFile_ASmallFileDoesNotAllocateABlock(t *testing.T) {
	const size = 64 << 10
	svc, _ := smallFileSvc(t, size)
	testkit.Run(t, func() error {
		if _, err := streamOnce(svc); err != nil { // the first call pays for one-time setup
			return err
		}
		const runs = 20
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		sent := 0
		for range runs {
			n, err := streamOnce(svc)
			if err != nil {
				return err
			}
			sent += n
		}
		runtime.ReadMemStats(&after)
		perFile := (after.TotalAlloc - before.TotalAlloc) / runs
		t.Logf("one %d KiB file: %d KiB allocated", size>>10, perFile>>10)
		return fp.All(
			fp.Equal("bytes sent", sent, runs*size),
			fp.True("a 64 KiB file allocates far less than one 4 MiB block", perFile < config.BlockSize/8),
		)
	})
}

// A file larger than one block still goes out in whole blocks.
func TestStreamFile_ALargeFileStillGoesOutInBlocks(t *testing.T) {
	const size = config.BlockSize + 123
	svc, body := smallFileSvc(t, size)
	testkit.Run(t, func() error {
		stream := &copyStream{keep: true}
		if err := svc.StreamFile(&bindings.StreamFileRequest{Path: "small.bin"}, stream); err != nil {
			return err
		}
		return fp.All(
			fp.Len("frames", stream.sizes, 2),
			fp.Equal("first frame is one block", stream.sizes[0], config.BlockSize),
			fp.Equal("the second frame is the rest", stream.sizes[1], 123),
			fp.BytesEqual("the bytes", stream.got, body),
		)
	})
}

func BenchmarkStreamFile_SmallFile(b *testing.B) {
	svc, _ := smallFileSvc(b, 64<<10)
	b.SetBytes(64 << 10)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := streamOnce(svc); err != nil {
			b.Fatal(err)
		}
	}
}
