// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

//go:build linux && !android

package codec

import (
	"os"
	"path/filepath"
	"strings"
)

// readPower walks /sys/class/power_supply: a Mains supply that is online means
// mains; a battery with no mains online means battery; nothing readable, as
// on a server or a container, means mains.
func readPower() Power {
	entries, err := os.ReadDir("/sys/class/power_supply")
	if err != nil {
		return PowerMains
	}
	battery := false
	for _, e := range entries {
		dir := filepath.Join("/sys/class/power_supply", e.Name())
		typ, _ := os.ReadFile(filepath.Join(dir, "type"))
		switch strings.TrimSpace(string(typ)) {
		case "Mains", "USB":
			online, _ := os.ReadFile(filepath.Join(dir, "online"))
			if strings.TrimSpace(string(online)) == "1" {
				return PowerMains
			}
		case "Battery":
			battery = true
		}
	}
	if battery {
		return PowerBattery
	}
	return PowerMains
}
