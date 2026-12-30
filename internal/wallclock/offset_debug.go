// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build debug

package wallclock

import (
	"os"
	"strconv"
	"time"
)

// A debug build runs the clock ahead by KD_CLOCK_OFFSET_MS milliseconds. Only
// ahead: a save raises its announce to the disk mtime from the system clock,
// which would undo a clock that runs behind.
func init() {
	setOffset(offsetFromEnv(os.Getenv("KD_CLOCK_OFFSET_MS")))
}

func offsetFromEnv(v string) time.Duration {
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil || ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}
