// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// pushRecorder serves StreamFile as the real server does, one config.BlockSize
// message per Recv from the start offset to EOF, and records where each push
// started and how many bytes all pushes delivered.
type pushRecorder struct {
	content   []byte
	mu        sync.Mutex
	starts    []uint64
	delivered atomic.Int64
}

func (p *pushRecorder) OpenRemoteFile(_ context.Context, _ uint64, _ string) (types.RemoteFileStream, error) {
	return &slowStream{content: p.content}, nil
}

func (p *pushRecorder) StreamFile(ctx context.Context, _ string, startOffset uint64) (types.StreamFileReceiver, error) {
	p.mu.Lock()
	p.starts = append(p.starts, startOffset)
	p.mu.Unlock()
	return &recordedPush{p: p, ctx: ctx, offset: startOffset}, nil
}

type recordedPush struct {
	p      *pushRecorder
	ctx    context.Context
	offset uint64
}

func (r *recordedPush) Recv() ([]byte, uint64, uint64, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	size := uint64(len(r.p.content))
	if r.offset >= size {
		return nil, 0, 0, io.EOF
	}
	end := min(r.offset+uint64(config.BlockSize), size)
	data, at := r.p.content[r.offset:end], r.offset
	r.offset = end
	r.p.delivered.Add(int64(len(data)))
	return data, at, size, nil
}

// fillWithHoles sets up a cached remote file whose chunks are all present
// except holes (their bytes on disk are zeros), runs the fill, and returns the
// recorder once the fill has finished.
func fillWithHoles(t *testing.T, fileSize int64, holes ...int) *pushRecorder {
	t.Helper()
	saveDir := t.TempDir()
	content := makePattern(int(fileSize))
	prov := &pushRecorder{content: content}
	root := &Dir{
		RelativePath:        "/",
		RealPathOfFile:      saveDir,
		LocalDownloadFolder: saveDir,
		IsLocalPresent:      true,
		OpenFileHandlers:    make(map[uint64]*HandleEntry),
		AllDirMap:           make(map[string]*Dir),
		AllFileMap:          make(map[string]*File),
		RemoteFiles:         make(map[string]*File),
		PrefetchSem:         make(chan struct{}, 8),
	}
	root.Root = root
	root.logger = nopLogger()
	root.SetCtx(context.Background())
	root.SetStreamProvider(func() types.FileStreamProvider { return prov })

	path := "/held.bin"
	stat := &winfuse.Stat_t{Size: fileSize, Mode: 0o644 | winfuse.S_IFREG}
	if err := root.AddRemoteFile(root.logger, path, "held.bin", stat); err != nil {
		t.Fatalf("AddRemoteFile: %v", err)
	}
	root.RemoteFilesLock.RLock()
	f := root.RemoteFiles[path]
	root.RemoteFilesLock.RUnlock()

	// The copy on disk holds the file except the holes, and the bitmap says so.
	disk := bytes.Clone(content)
	cs := int64(ChunkSize)
	isHole := map[int]bool{}
	for _, h := range holes {
		isHole[h] = true
		clear(disk[int64(h)*cs : min(int64(h+1)*cs, fileSize)])
	}
	realPath := filepath.Clean(filepath.Join(saveDir, path))
	if err := os.WriteFile(realPath, disk, 0o644); err != nil {
		t.Fatalf("write the cached copy: %v", err)
	}
	for c := 0; c < f.Bitmap.Total(); c++ {
		if !isHole[c] {
			f.Bitmap.Set(c)
		}
	}

	root.startPrefetch(root.logger, f, path)
	waitFor(t, 5*time.Second, func() bool { return f.Bitmap.IsComplete() && !f.fillActive.Load() })
	got, err := os.ReadFile(realPath)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("the filled copy differs from the source (err %v)", err)
	}
	return prov
}

// A fill receives the holes, not the file: a run of present chunks longer than
// a push's flight starts a new push at the next hole, and with no hole left the
// fill stops.
func TestPrefetchFile_SkipsLongPresentRuns(t *testing.T) {
	MiB := int64(1 << 20)
	fileSize := 64 * MiB
	block := int64(config.BlockSize)
	prov := fillWithHoles(t, fileSize, 2, 120) // holes at 1 MiB and 60 MiB
	if want := []uint64{uint64(MiB), uint64(60 * MiB)}; len(prov.starts) != 2 || prov.starts[0] != want[0] || prov.starts[1] != want[1] {
		t.Fatalf("pushes started at %v, want %v", prov.starts, want)
	}
	if d := prov.delivered.Load(); d != 2*block {
		t.Fatalf("pushes delivered %d bytes, want %d: one message per hole", d, 2*block)
	}
}

// A gap shorter than a push can have in flight is cheaper to receive than to
// skip: the push goes on, and it stops once nothing is missing.
func TestPrefetchFile_StopsWhenNothingIsMissing(t *testing.T) {
	MiB := int64(1 << 20)
	fileSize := 64 * MiB
	block := int64(config.BlockSize)
	prov := fillWithHoles(t, fileSize, 2, 30) // holes at 1 MiB and 15 MiB
	if len(prov.starts) != 1 || prov.starts[0] != uint64(MiB) {
		t.Fatalf("pushes started at %v, want one at 1 MiB", prov.starts)
	}
	// [1, 5), [5, 9), [9, 13), [13, 17) MiB: the last one lands the second
	// hole.
	if d := prov.delivered.Load(); d != 4*block {
		t.Fatalf("the push delivered %d bytes, want %d (up to the last hole, not to EOF)", d, 4*block)
	}
}
