// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin

package filesystem

import (
	"os"
	"testing"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// The live answer of MacMountBackend on this Mac, for a manual check; it runs
// only with KD_BACKEND_LIVE=1. FSKit shows our module only to a binary signed
// by our team, so a plain test binary sees it as absent.
func TestMacMountBackend_Live(t *testing.T) {
	if os.Getenv("KD_BACKEND_LIVE") != "1" {
		t.Skip("set KD_BACKEND_LIVE=1 for the live check")
	}
	b, h := MacMountBackend()
	t.Logf("macOS %d, module %s, macFUSE %v: backend %q, hint %q",
		macOSMajor(), fskitPickedState(), MacFUSEInstalled(pathExists), b, h)
}

// fskitPickedState is what FSKit reports about the module kd mounts through.
func fskitPickedState() winfuse.ModuleState {
	_, st := winfuse.PickFSKitModule()
	return st
}
