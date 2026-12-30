// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package fuse

import (
	"testing"
	"time"
)

// What the watchdog adds to every file system call: one begin and its end.
// A FUSE round trip costs microseconds; this must stay far below it.
func BenchmarkOpWatchdog_BeginEnd(b *testing.B) {
	w := NewOpWatchdog(10*time.Second, 60*time.Second, nil, nil)
	b.ReportAllocs()
	for b.Loop() {
		w.end(w.begin(opRead))
	}
}

// The same with every core calling at once, as a busy mount does.
func BenchmarkOpWatchdog_BeginEndParallel(b *testing.B) {
	w := NewOpWatchdog(10*time.Second, 60*time.Second, nil, nil)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			w.end(w.begin(opRead))
		}
	})
}

// The baseline: a host without a watchdog.
func BenchmarkOpWatchdog_Nil(b *testing.B) {
	var w *OpWatchdog
	b.ReportAllocs()
	for b.Loop() {
		w.end(w.begin(opRead))
	}
}
