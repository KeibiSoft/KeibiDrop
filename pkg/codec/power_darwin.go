// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

//go:build darwin && !ios

package codec

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// readPower asks pmset: "Now drawing from 'Battery Power'" or "'AC Power'".
// Mains when the tool is missing or answers something else. It runs in a
// goroutine the governor starts once per powerEvery, never on the encode path.
func readPower() Power {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "pmset", "-g", "batt").Output()
	if err != nil {
		return PowerMains
	}
	if strings.Contains(string(out), "'Battery Power'") {
		return PowerBattery
	}
	return PowerMains
}
