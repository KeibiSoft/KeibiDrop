// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

//go:build windows

package codec

import (
	"syscall"
	"time"
)

// processCPU is this process's kernel plus user CPU time from GetProcessTimes.
// Windows charges it in 15.6 ms ticks, so a share read from it is within about
// ten points.
func processCPU() (time.Duration, bool) {
	var c, e, k, u syscall.Filetime
	h, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0, false
	}
	if err := syscall.GetProcessTimes(h, &c, &e, &k, &u); err != nil {
		return 0, false
	}
	return time.Duration(k.Nanoseconds() + u.Nanoseconds()), true
}
