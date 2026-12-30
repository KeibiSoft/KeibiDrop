// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"github.com/KeibiSoft/KeibiDrop/pkg/types"
)

// A read that misses while a remote edit's reconcile runs waits for it, then
// serves the kept chunks from the cache copy with no fetch.
func TestRead_AMissWaitsForTheReconcile(t *testing.T) {
	content := makePattern(2 * ReadAheadBlock)
	root, fh, prov, cleanup := newReadAheadFile(t, content)
	defer cleanup()
	root.ReadAheadWindowBlocks = 0
	f := root.OpenFileHandlers[fh].File

	gate := f.beginReconcile()
	waiting := make(chan struct{}, 1)
	reconcileWaitHook = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	defer func() { reconcileWaitHook = nil }()

	off := int64(ReadAheadBlock) + 4096 // inside the second block
	buf := make([]byte, 64*1024)
	done := make(chan int, 1)
	go func() { done <- root.Read("/f.bin", buf, off, fh) }()
	if err := testkit.Within(5*time.Second, "the read waiting or returning", func() error {
		select {
		case <-waiting:
			return nil
		case n := <-done:
			return fmt.Errorf("the read returned %d without waiting for the reconcile", n)
		}
	}); err != nil {
		t.Fatal(err)
	}

	// What the reconcile leaves: the unchanged bytes in the cache copy, marked.
	if _, err := f.CacheFD.WriteAt(content, 0); err != nil {
		t.Fatal(err)
	}
	for c := 0; c < f.Bitmap.Total(); c++ {
		f.Bitmap.Set(c)
	}
	f.endReconcile(gate)

	if n := <-done; n != len(buf) {
		t.Fatalf("read returned %d, want %d", n, len(buf))
	}
	if !bytes.Equal(buf, content[off:off+int64(len(buf))]) {
		t.Fatal("the bytes read differ from the file")
	}
	if got := prov.reads.Load(); got != 0 {
		t.Fatalf("%d network fetches, want 0: the read did not use the reconciled chunks", got)
	}
}

// A reconcile that never ends only delays a read by reconcileWaitMax; the read
// then fetches as before and returns the right bytes.
func TestRead_AStuckReconcileOnlyDelays(t *testing.T) {
	saved := reconcileWaitMax
	reconcileWaitMax = 50 * time.Millisecond
	defer func() { reconcileWaitMax = saved }()

	content := makePattern(ReadAheadBlock)
	root, fh, prov, cleanup := newReadAheadFile(t, content)
	defer cleanup()
	root.ReadAheadWindowBlocks = 0
	f := root.OpenFileHandlers[fh].File
	gate := f.beginReconcile()
	defer f.endReconcile(gate)

	buf := make([]byte, 64*1024)
	start := time.Now()
	if n := root.Read("/f.bin", buf, 0, fh); n != len(buf) {
		t.Fatalf("read returned %d, want %d", n, len(buf))
	}
	if waited := time.Since(start); waited < reconcileWaitMax {
		t.Fatalf("the read went out after %v, before the %v bound", waited, reconcileWaitMax)
	}
	if !bytes.Equal(buf, content[:len(buf)]) {
		t.Fatal("the bytes read differ from the file")
	}
	if prov.reads.Load() == 0 {
		t.Fatal("the read never fetched")
	}
}

// gatedHashingProvider answers GetChunkHashes only once the test releases it,
// so the reconcile job is provably in flight while the test looks.
type gatedHashingProvider struct {
	*hashingProvider
	release chan struct{}
}

func (p *gatedHashingProvider) GetChunkHashes(ctx context.Context, path string, cs, from, count uint64) (types.ChunkHashReceiver, error) {
	<-p.release
	return p.hashingProvider.GetChunkHashes(ctx, path, cs, from, count)
}

// The edit site opens the gate when it spawns the reconcile, and the job
// closes it when it ends, with the kept chunks marked by then.
func TestMaybeReconcileEdit_OpensTheGateUntilTheJobEnds(t *testing.T) {
	size := reconcileSize()
	hashes := map[int]uint64{}
	for c := 0; c < reconcileChunks; c++ {
		hashes[c] = uint64(0x900 + c)
	}
	prov := &gatedHashingProvider{hashingProvider: &hashingProvider{peerHashes: hashes}, release: make(chan struct{})}
	d := newReconcileDir(prov)
	f := &File{logger: nopLogger(), Root: d, stat: &winfuse.Stat_t{Size: size}}
	newBitmap := NewChunkBitmap(size)
	f.Bitmap = newBitmap

	d.maybeReconcileEdit("/gate.bin", f, makeOldBitmap(size, hashes), newBitmap, size, size, "")
	f.reconcileMu.Lock()
	gate := f.reconcileGate
	f.reconcileMu.Unlock()
	if gate == nil {
		t.Fatal("no gate while the reconcile is in flight")
	}
	close(prov.release)
	if err := testkit.Within(5*time.Second, "the reconcile closing its gate", func() error { <-gate; return nil }); err != nil {
		t.Fatal(err)
	}
	if !newBitmap.Has(reconcileChunks - 1) {
		t.Fatal("the gate closed before the kept chunks were marked")
	}
	f.reconcileMu.Lock()
	left := f.reconcileGate
	f.reconcileMu.Unlock()
	if left != nil {
		t.Fatal("the gate is still set after the job ended")
	}
}
