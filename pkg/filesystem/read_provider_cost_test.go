// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: A read that needs no new pool must not ask the session for a stream
// ABOUTME: provider: the engine's factory takes its lock and allocates per call.

package filesystem

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

const providerCostSize = 8 * ChunkSize

// openHandleWithPool is an on-demand file with an open pool: every chunk but the
// last is cached. factoryCalls counts calls to a session factory that locks and
// allocates, as the engine's openStreamProvider does.
func openHandleWithPool(tb testing.TB) (root *Dir, fh uint64, content []byte, factoryCalls *atomic.Int64) {
	tb.Helper()
	content = makePattern(providerCostSize)
	saveDir := tb.TempDir()
	cacheFD, err := os.OpenFile(filepath.Join(saveDir, "cache.bin"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = cacheFD.Close() })
	if _, err := cacheFD.WriteAt(content, 0); err != nil {
		tb.Fatal(err)
	}
	root = &Dir{RelativePath: "/", LocalDownloadFolder: saveDir, OpenFileHandlers: make(map[uint64]*HandleEntry)}
	root.Root = root
	root.logger = nopLogger()
	root.SetCtx(context.Background())

	factoryCalls = new(atomic.Int64)
	var mu sync.Mutex
	root.SetStreamProvider(func() types.FileStreamProvider {
		factoryCalls.Add(1)
		mu.Lock()
		defer mu.Unlock()
		return &countingProvider{content: content}
	})

	bm := NewChunkBitmap(providerCostSize)
	for i := 0; i < bm.Total()-1; i++ {
		bm.Set(i)
	}
	prov := &countingProvider{content: content}
	pool, err := NewStreamPool(prov, context.Background(), 1, "/f.bin", 1)
	if err != nil {
		tb.Fatal(err)
	}
	f := &File{
		logger: nopLogger(), Root: root, Parent: root,
		NotLocalSynced: true, Bitmap: bm, CacheFD: cacheFD,
		StreamProvider: prov, StreamPool: pool,
		stat: &winfuse.Stat_t{Size: providerCostSize},
	}
	fh = allocHandleID()
	root.OpenFileHandlers[fh] = &HandleEntry{FD: int(cacheFD.Fd()), File: f}
	root.SetLaneGen(new(atomic.Uint64)) // the lane check runs on every read
	return root, fh, content, factoryCalls
}

// Cached reads and a miss served by the open pool build no provider.
func TestRead_OpenPoolReadsBuildNoProvider(t *testing.T) {
	root, fh, _, calls := openHandleWithPool(t)
	buf := make([]byte, 128*1024)
	for off := int64(0); off < 6*ChunkSize; off += int64(len(buf)) {
		if n := root.Read("/f.bin", buf, off, fh); n != len(buf) {
			t.Fatalf("cached read at %d returned %d", off, n)
		}
	}
	if n := root.Read("/f.bin", buf, 7*ChunkSize, fh); n != len(buf) {
		t.Fatalf("miss on the open pool returned %d", n)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("reads on an open pool asked the session for a provider %d times, want 0", got)
	}
}

// BenchmarkRead_OpenPoolCachedHit is the per-read cost of a cached read on an
// open pool, with the session factory wired.
func BenchmarkRead_OpenPoolCachedHit(b *testing.B) {
	root, fh, _, calls := openHandleWithPool(b)
	buf := make([]byte, 128*1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if n := root.Read("/f.bin", buf, int64(i%24)*int64(len(buf)), fh); n != len(buf) {
			b.Fatalf("read returned %d", n)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(calls.Load())/float64(b.N), "factory-calls/op")
}

// A cached read on an open pool allocates nothing: no logger, no provider.
func TestRead_CachedHitAllocatesNothing(t *testing.T) {
	root, fh, _, _ := openHandleWithPool(t)
	buf := make([]byte, 128*1024)
	if n := root.Read("/f.bin", buf, 0, fh); n != len(buf) {
		t.Fatalf("warm-up read returned %d", n)
	}
	allocs := testing.AllocsPerRun(200, func() {
		if n := root.Read("/f.bin", buf, ChunkSize, fh); n != len(buf) {
			t.Fatalf("cached read returned %d", n)
		}
	})
	if allocs != 0 {
		t.Fatalf("a cached read allocates %.1f objects, want 0", allocs)
	}
}

// A line Read logs still names the read: method, path, handle and offset.
func TestRead_LogLineCarriesTheReadIdentity(t *testing.T) {
	var out bytes.Buffer
	root, fh, _, _ := fileMadeBeforeReconnect(t, true, nil) // dead pool, no live provider: the read fails and logs
	root.logger = slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	buf := make([]byte, 256*1024)
	const off = 3 * ChunkSize
	if n := root.Read("/f.bin", buf, off, fh); n != -winfuse.EIO {
		t.Fatalf("Read returned %d, want -EIO", n)
	}
	line := ""
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, "Remote read stalled, returning EIO") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no EIO line in the log:\n%s", out.String())
	}
	for _, want := range []string{"method=read", "path=/f.bin", fmt.Sprintf("fh=%d", fh), fmt.Sprintf("offset=%d", off)} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line lacks %q: %s", want, line)
		}
	}
}
