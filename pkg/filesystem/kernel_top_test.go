//go:build (darwin || linux) && !android && cgo

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package filesystem

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// libfuse knows only the volume's paths, so with the share folder on its
// fallback must get "/Teleport/a". Both callers: the push of a declined remove
// and the invalidation after an edit.
func TestKernelFallback_TakesTheVolumePathUnderTheShareFolder(t *testing.T) {
	var mu sync.Mutex
	var fell []string
	testkit.Swap(t, kernelFallback, func(p string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		fell = append(fell, p)
		return 0, true
	})
	defer setKernelNotify(nil)
	defer setKernelTop("")

	setKernelTop("/" + ShareFolder)
	setKernelNotify(funcNotifier{item: func(string, uint32) bool { return false }}) // a FUSE host
	pushKernelChange("/a/gone.txt", winfuse.NOTIFY_UNLINK)
	waitKernelPushIdle(t)
	(&Dir{}).invalidateKernelCache("/b/edited.txt")
	want := []string{"/Teleport/a/gone.txt", "/Teleport/b/edited.txt"}
	got := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), fell...)
	}
	if err := testkit.Poll(2*time.Second, 10*time.Millisecond, func() bool { return reflect.DeepEqual(got(), want) },
		"the libfuse fallback"); err != nil {
		t.Fatalf("libfuse fallback got %v, want %v", got(), want)
	}

	setKernelTop("") // no share folder: the file system's paths as they are
	mu.Lock()
	fell = nil
	mu.Unlock()
	pushKernelChange("/c.txt", winfuse.NOTIFY_UNLINK)
	waitKernelPushIdle(t)
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(fell, []string{"/c.txt"}) {
		t.Fatalf("without a share folder the fallback got %v, want [/c.txt]", fell)
	}
}
