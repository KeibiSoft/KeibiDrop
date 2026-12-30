//go:build !darwin || !cgo
// +build !darwin !cgo

/*
 * fskit_client_other.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

// FSKitModuleState: there is no FSKit on this platform.
func FSKitModuleState(bundleID string) ModuleState { return ModuleAbsent }

// OpenFSKitSettings: there is no FSKit on this platform.
func OpenFSKitSettings() bool { return false }
