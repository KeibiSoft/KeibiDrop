//go:build !darwin || !cgo
// +build !darwin !cgo

/*
 * backend_other_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

// testMountOptions: FUSE is the only backend on this platform.
func testMountOptions() []string { return nil }

// fuseLoadable: the tests on this platform need FUSE, as upstream's do.
func fuseLoadable() bool { return true }
