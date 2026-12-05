//go:build darwin && cgo
// +build darwin,cgo

/*
 * fskit_client.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

/*
#cgo darwin LDFLAGS: -framework Foundation
#include <stdlib.h>

int kfs_module_state(const char *id);   // fskit_client_darwin.m
int kfs_open_extensions_settings(void); // fskit_client_darwin.m
*/
import "C"

import "unsafe"

// FSKitModuleState returns what FSKit reports about the file system module
// with the given bundle ID. It can take up to 5 s, when FSKit does not answer.
func FSKitModuleState(bundleID string) ModuleState {
	cs := C.CString(bundleID)
	defer C.free(unsafe.Pointer(cs))
	return ModuleState(C.kfs_module_state(cs))
}

// OpenFSKitSettings opens System Settings at the File System Extensions list,
// where the user switches a module on (macOS 27 and later). It returns false
// when it could not.
func OpenFSKitSettings() bool { return C.kfs_open_extensions_settings() == 1 }
