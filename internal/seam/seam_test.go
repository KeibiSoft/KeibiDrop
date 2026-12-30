// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package seam

import (
	"sync"
	"testing"
	"time"
)

func TestValue_LoadsWhatWasStored(t *testing.T) {
	s := New(15 * time.Second)
	if got := s.Load(); got != 15*time.Second {
		t.Fatalf("Load = %v, want 15s", got)
	}
	s.Store(time.Millisecond)
	if got := s.Load(); got != time.Millisecond {
		t.Fatalf("Load after Store = %v, want 1ms", got)
	}
}

func TestValue_ZeroLoadsTheZeroValue(t *testing.T) {
	var s Value[func() int]
	if s.Load() != nil {
		t.Fatal("a zero Value must load a nil func")
	}
}

// Under -race: stores while other goroutines load are not a data race.
func TestValue_StoreWhileOthersLoad(t *testing.T) {
	s := New([]string{"example.com"})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 1000 {
				_ = len(s.Load())
			}
		})
	}
	for i := range 1000 {
		s.Store([]string{"example.com", "example.org"}[:1+i%2])
	}
	wg.Wait()
}
