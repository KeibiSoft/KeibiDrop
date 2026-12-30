// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

//go:build !unix && !windows

package codec

import "time"

// processCPU has no process clock here (js/wasm, wasip1): the backstop is
// off and the codec's own count is the only measure.
func processCPU() (time.Duration, bool) { return 0, false }
