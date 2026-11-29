// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package wallclock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Now runs ahead of the system clock by the offset, never behind it.
func TestNow_RunsAheadByTheOffset(t *testing.T) {
	t.Cleanup(func() { setOffset(0) })
	setOffset(0)
	require.WithinDuration(t, time.Now(), Now(), time.Second)

	setOffset(time.Minute)
	require.Equal(t, time.Minute, Offset())
	require.WithinDuration(t, time.Now().Add(time.Minute), Now(), time.Second)

	setOffset(-time.Minute)
	require.Zero(t, Offset(), "an offset below zero is taken as zero")
}
