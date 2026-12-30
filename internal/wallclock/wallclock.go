// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package wallclock is the clock that version and heartbeat stamps read. A
// debug build can run it ahead (KD_CLOCK_OFFSET_MS) to test skewed clocks; a
// release build reads the system clock.
package wallclock

import (
	"sync/atomic"
	"time"
)

var offset atomic.Int64 // nanoseconds, never negative

// Now is the system clock plus the offset.
func Now() time.Time { return time.Now().Add(Offset()) }

// Offset is how far Now runs ahead of the system clock.
func Offset() time.Duration { return time.Duration(offset.Load()) }

// setOffset sets the offset; a value below zero is taken as zero. Only a
// debug build and the tests call it.
func setOffset(d time.Duration) {
	if d < 0 {
		d = 0
	}
	offset.Store(int64(d))
}
