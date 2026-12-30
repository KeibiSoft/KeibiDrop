// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build debug

package wallclock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOffsetFromEnv(t *testing.T) {
	require.Equal(t, 60*time.Second, offsetFromEnv("60000"))
	require.Zero(t, offsetFromEnv(""))
	require.Zero(t, offsetFromEnv("-5000"), "a clock that runs behind is not simulated")
	require.Zero(t, offsetFromEnv("abc"))
}
