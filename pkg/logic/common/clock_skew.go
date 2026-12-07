// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"fmt"
	"time"
)

// clockSkewStep is how far the clock estimate must move from the value last
// reported before the clock_skew event fires. The first report is measured
// from zero, so the first event fires when the clocks differ by more than this.
const clockSkewStep = 2 * time.Second

// noteClockSkew takes the health monitor's estimate, this clock minus the
// friend's: file versions carry the writer's time, so skewed clocks misorder
// edits. "clock_skew:<ms>" fires on a move past clockSkewStep from the last.
func (kd *KeibiDrop) noteClockSkew(skew time.Duration) {
	kd.clockSkew.Store(int64(skew))
	kd.clockSkewKnown.Store(true)

	kd.clockSkewMu.Lock()
	moved := (skew - kd.clockSkewReported).Abs() > clockSkewStep
	if moved {
		kd.clockSkewReported = skew
	}
	kd.clockSkewMu.Unlock()
	if !moved {
		return
	}
	ms := skew.Milliseconds()
	if skew.Abs() > clockSkewStep {
		kd.logger.Warn("This clock differs from the friend's, edit order can be wrong", "skew_ms", ms)
	} else {
		kd.logger.Info("This clock agrees with the friend's again", "skew_ms", ms)
	}
	kd.emitEvent(fmt.Sprintf("clock_skew:%d", ms))
}

// resetClockSkew forgets the estimate when a session starts or ends.
func (kd *KeibiDrop) resetClockSkew() {
	kd.clockSkewKnown.Store(false)
	kd.clockSkew.Store(0)
	kd.clockSkewMu.Lock()
	kd.clockSkewReported = 0
	kd.clockSkewMu.Unlock()
}

// ClockSkew returns this clock minus the friend's. It returns false until the
// heartbeats of the session have measured it.
func (kd *KeibiDrop) ClockSkew() (time.Duration, bool) {
	return time.Duration(kd.clockSkew.Load()), kd.clockSkewKnown.Load()
}
