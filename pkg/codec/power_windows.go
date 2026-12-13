// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

//go:build windows

package codec

import (
	"syscall"
	"unsafe"
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	getSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")
)

// systemPowerStatus mirrors SYSTEM_POWER_STATUS. ACLineStatus is 0 on battery,
// 1 on mains, 255 when unknown.
type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

// readPower asks GetSystemPowerStatus; mains when the call fails or the
// line status is unknown.
func readPower() Power {
	var st systemPowerStatus
	r, _, _ := getSystemPowerStatus.Call(uintptr(unsafe.Pointer(&st)))
	if r == 0 || st.ACLineStatus != 0 {
		return PowerMains
	}
	return PowerBattery
}
