// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: The switch: off by default, the caps advertised only once it is
// ABOUTME: on, and the policy for a peer empty while it is off.

package codec

import (
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

func TestSwitch_OffByDefaultAndCapsOnlyWhenOn(t *testing.T) {
	t.Cleanup(func() { SetEnabled(false) })
	SetEnabled(false)
	require.False(t, Enabled())
	bobCaps := []string{"names", "zstd1", "deflate", "zero", "rtc"}
	require.Equal(t, Policy{}, PolicyFor(bobCaps, true), "the switch off here: raw frames for Bob, whatever he decodes")

	SetEnabled(true)
	require.True(t, Enabled())
	for _, c := range Caps() {
		require.Contains(t, session.OwnCaps(), c, "the build advertises what it decodes once the switch is on")
	}
	require.Equal(t, Policy{Peer: Set(0).With(Zstd1).With(Deflate).With(Zero), Phone: true}, PolicyFor(bobCaps, true))
	require.Equal(t, Policy{}, PolicyFor([]string{"names"}, false), "a 0.5.x peer or one with the switch off: raw")
	require.Equal(t, Policy{Peer: Set(0).With(Zstd1)}, PolicyFor([]string{"zstd1"}, false))

	SetEnabled(false)
	require.Equal(t, Policy{}, PolicyFor(bobCaps, false), "off again: raw, the caps already advertised stay until the next start")
}
