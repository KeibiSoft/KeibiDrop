// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !windows

package codec

import "time"

// codecClock times the codec's attempts: time.Now, whose monotonic reading
// moves in nanoseconds here.
func codecClock() func() time.Time { return time.Now }
