// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build windows

package codec

import (
	"time"
	"unsafe"
)

var (
	queryPerformanceCounter   = kernel32.NewProc("QueryPerformanceCounter")
	queryPerformanceFrequency = kernel32.NewProc("QueryPerformanceFrequency")
)

// codecClock times the codec's attempts. Go's clock on Windows moves at the
// timer interrupt, often longer than an attempt; the performance counter moves
// in 100 ns or less. time.Now when the counter is not there.
func codecClock() func() time.Time {
	var freq int64
	if r, _, _ := queryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&freq))); r == 0 || freq <= 0 { // #nosec G103 -- the call writes one int64 at that address
		return time.Now
	}
	return func() time.Time {
		var n int64
		_, _, _ = queryPerformanceCounter.Call(uintptr(unsafe.Pointer(&n))) // #nosec G103 -- the same; it cannot fail once the frequency read
		return time.Unix(n/freq, n%freq*int64(time.Second)/freq)
	}
}
