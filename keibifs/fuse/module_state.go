/*
 * module_state.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

// ModuleState is what FSKit reports about a file system module
// (FSClient fetchInstalledExtensions, FSModuleIdentity.isEnabled).
type ModuleState int

const (
	// ModuleUnknown: FSKit did not answer in time.
	ModuleUnknown ModuleState = -1
	// ModuleAbsent: not installed, no FSKit on this system, or not visible
	// to this process. FSKit lists a third-party module only to a caller
	// signed by the same team.
	ModuleAbsent ModuleState = 0
	// ModuleOff: installed, and switched off in System Settings > General >
	// Login Items & Extensions > File System Extensions.
	ModuleOff ModuleState = 1
	// ModuleOn: installed and switched on.
	ModuleOn ModuleState = 2
)

func (s ModuleState) String() string {
	switch s {
	case ModuleOn:
		return "on"
	case ModuleOff:
		return "off"
	case ModuleAbsent:
		return "absent"
	}
	return "unknown"
}
