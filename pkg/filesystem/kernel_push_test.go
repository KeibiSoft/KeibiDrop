// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build (darwin || linux) && !android && cgo

package filesystem

import (
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// Every peer change reaches the kernel push in order, PeerChanged never waits,
// and changes queued for one path merge: a remove then an add keeps both, an
// add then an edit stays an add.
func TestPeerChanged_PushesEveryChangeInOrder(t *testing.T) {
	var mu sync.Mutex
	var got []kernelChange
	entered := make(chan struct{}, 16)
	gate := make(chan struct{})
	setKernelNotify(funcNotifier{item: func(p string, a uint32) bool {
		entered <- struct{}{}
		<-gate
		mu.Lock()
		got = append(got, kernelChange{p, a})
		mu.Unlock()
		return true
	}})
	defer setKernelNotify(nil)

	fs := newTestFS()
	fs.root.Store(&Dir{logger: fs.logger})
	fs.PeerChanged("/a", PeerAdded)
	// The push is busy with /a, held at the gate.
	if err := testkit.Within(5*time.Second, "the push calling the kernel hook", func() error { <-entered; return nil }); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	fs.PeerChanged("/b", PeerRemoved)
	fs.PeerChanged("/b", PeerAdded)
	fs.PeerChanged("/c", PeerAdded)
	fs.PeerChanged("/c", PeerEdited)
	fs.PeerChanged("/d", PeerDirRemoved)
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("PeerChanged waited %v for a busy kernel push", d)
	}
	close(gate)
	waitKernelPushIdle(t)
	want := []kernelChange{
		{"/a", winfuse.NOTIFY_CREATE},
		{"/b", winfuse.NOTIFY_UNLINK | winfuse.NOTIFY_CREATE},
		{"/c", winfuse.NOTIFY_CREATE | winfuse.NOTIFY_TRUNCATE | winfuse.NOTIFY_UTIME},
		{"/d", winfuse.NOTIFY_RMDIR},
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pushed %#v, want %#v", got, want)
	}
}

// Nothing is pushed while nothing is mounted.
func TestPeerChanged_NoPushWithoutAMount(t *testing.T) {
	var calls atomic.Int32
	setKernelNotify(funcNotifier{item: func(string, uint32) bool { calls.Add(1); return true }})
	defer setKernelNotify(nil)
	newTestFS().PeerChanged("/a", PeerAdded)
	// A push starts its worker before PeerChanged returns, and the worker
	// calls the hook before it stops: no wait is needed to see one.
	kernelPush.mu.Lock()
	queued, running := len(kernelPush.pending), kernelPush.running
	kernelPush.mu.Unlock()
	if n := calls.Load(); n != 0 || queued != 0 || running {
		t.Fatalf("without a mount: %d calls, %d queued, worker running %v; want none", n, queued, running)
	}
}

// funcNotifier is a kernelNotifier from functions, for tests.
type funcNotifier struct {
	item  func(path string, action uint32) bool
	purge func(dirs []string)
}

func (n funcNotifier) NotifyItem(path string, action uint32) bool { return n.item(path, action) }

func (n funcNotifier) PurgeDirs(dirs []string) {
	if n.purge != nil {
		n.purge(dirs)
	}
}

// waitKernelPushIdle waits until the push worker has drained the queue.
func waitKernelPushIdle(t *testing.T) {
	t.Helper()
	testkit.Eventually(t, 5*time.Second, 10*time.Millisecond, func() bool {
		kernelPush.mu.Lock()
		defer kernelPush.mu.Unlock()
		return !kernelPush.running
	}, "the kernel push to finish")
}

// A burst of new and gone names purges each parent once per batch, while every
// path still gets its own call. Edits purge no parent.
func TestPeerChanged_PurgesEachParentOncePerBatch(t *testing.T) {
	var mu sync.Mutex
	items := 0
	var purges [][]string
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	setKernelNotify(funcNotifier{
		item: func(p string, _ uint32) bool {
			mu.Lock()
			first := items == 0
			items++
			mu.Unlock()
			if first {
				entered <- struct{}{}
				<-gate
			}
			return true
		},
		purge: func(dirs []string) {
			mu.Lock()
			purges = append(purges, append([]string(nil), dirs...))
			mu.Unlock()
		},
	})
	defer setKernelNotify(nil)

	fs := newTestFS()
	fs.root.Store(&Dir{logger: fs.logger})
	fs.PeerChanged("/burst/f00", PeerAdded)
	// The first batch is held at the gate.
	if err := testkit.Within(5*time.Second, "the push calling the kernel hook", func() error { <-entered; return nil }); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 50; i++ {
		fs.PeerChanged(fmt.Sprintf("/burst/f%02d", i), PeerAdded)
	}
	fs.PeerChanged("/other/gone", PeerRemoved)
	fs.PeerChanged("/other/kept", PeerEdited)
	close(gate)
	waitKernelPushIdle(t)

	mu.Lock()
	defer mu.Unlock()
	if items != 53 {
		t.Fatalf("%d item calls, want 53 (one per path)", items)
	}
	want := [][]string{{"/burst"}, {"/burst", "/other"}}
	if !reflect.DeepEqual(purges, want) {
		t.Fatalf("purges %v, want %v (each parent once per batch)", purges, want)
	}
}

// On macFUSE the host's NotifyItem does nothing, so a remove it declines takes
// the libfuse fallback; a create or an edit does not. FSKit takes every change
// and never needs it.
func TestPushKernelChange_RemoveFallsBackWhenNotifyDeclines(t *testing.T) {
	var mu sync.Mutex
	var fell []string
	testkit.Swap(t, kernelFallback, func(p string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		fell = append(fell, p)
		return 0, true
	})
	defer setKernelNotify(nil)

	setKernelNotify(funcNotifier{item: func(string, uint32) bool { return false }}) // a FUSE host
	pushKernelChange("/gone.txt", winfuse.NOTIFY_UNLINK)
	pushKernelChange("/gone-dir", winfuse.NOTIFY_RMDIR)
	pushKernelChange("/new.txt", winfuse.NOTIFY_CREATE)
	pushKernelChange("/edited.txt", winfuse.NOTIFY_UTIME|winfuse.NOTIFY_TRUNCATE)
	waitKernelPushIdle(t)
	mu.Lock()
	got := append([]string(nil), fell...)
	fell = nil
	mu.Unlock()
	if want := []string{"/gone.txt", "/gone-dir"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fallback for %v, want %v", got, want)
	}

	setKernelNotify(funcNotifier{item: func(string, uint32) bool { return true }}) // FSKit takes it
	pushKernelChange("/gone2.txt", winfuse.NOTIFY_UNLINK)
	waitKernelPushIdle(t)
	mu.Lock()
	defer mu.Unlock()
	if len(fell) != 0 {
		t.Fatalf("fallback with a host that took the change: %v", fell)
	}
}
