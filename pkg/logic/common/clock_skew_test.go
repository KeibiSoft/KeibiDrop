// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The clock_skew event fires once the friend's clock differs by more than
// 2 s, and then only when the estimate moves more than 2 s from the value last
// reported. The state line carries the estimate. A new session starts over.
func TestNoteClockSkew_EventWhenItMovesAndOnTheStateLine(t *testing.T) {
	kd := &KeibiDrop{logger: quietLogger(), wallet: &TokenWallet{}}
	var events []string
	kd.OnEvent = func(e string) { events = append(events, e) }

	st := kd.SessionState()
	require.Nil(t, st.ClockSkewMs, "nothing measured yet")
	b, err := json.Marshal(st)
	require.NoError(t, err)
	require.NotContains(t, string(b), "clock_skew_ms")

	kd.noteClockSkew(1500 * time.Millisecond)
	require.Empty(t, events, "1.5 s is under the step")
	require.EqualValues(t, 1500, *kd.SessionState().ClockSkewMs)

	kd.noteClockSkew(-61 * time.Second)
	kd.noteClockSkew(-60 * time.Second)         // moved 1 s: no event
	kd.noteClockSkew(-58500 * time.Millisecond) // moved 2.5 s: event
	kd.noteClockSkew(10 * time.Millisecond)     // the clock is set right: event
	require.Equal(t, []string{"clock_skew:-61000", "clock_skew:-58500", "clock_skew:10"}, events)

	b, err = json.Marshal(kd.SessionState())
	require.NoError(t, err)
	require.Contains(t, string(b), `"clock_skew_ms":10`)

	kd.resetClockSkew()
	require.Nil(t, kd.SessionState().ClockSkewMs)
	kd.noteClockSkew(-61 * time.Second)
	require.Equal(t, "clock_skew:-61000", events[len(events)-1], "a new session reports again")
}

// The monitor that the resilience layer builds reports its clock estimate.
func TestConfiguredHealthMonitor_ReportsTheClock(t *testing.T) {
	kd := &KeibiDrop{logger: quietLogger(), wallet: &TokenWallet{}}
	hm := kd.newConfiguredHealthMonitor(nil, nil, quietLogger())
	require.NotNil(t, hm.OnClockSkew)
	hm.OnClockSkew(-3 * time.Second)
	skew, ok := kd.ClockSkew()
	require.True(t, ok)
	require.Equal(t, -3*time.Second, skew)
}
