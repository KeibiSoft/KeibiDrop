// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin

package filesystem

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
	"golang.org/x/sys/unix"
)

// fskitModuleID is the KeibiFS module's bundle ID: the measurement module's
// until the product module has its own.
const fskitModuleID = "com.keibisoft.keibifs.null"

// MacMountBackend returns the backend and hint from the macOS version, FSKit's
// report on our module, macFUSE and KD_FUSE_BACKEND. It asks FSKit at every
// call, so a module switched on counts at the next mount.
func MacMountBackend() (Backend, Hint) {
	major := macOSMajor()
	module := winfuse.ModuleAbsent
	override := os.Getenv(FUSEBackendEnv)
	if major >= 27 && override == "" {
		module = winfuse.FSKitModuleState(fskitModuleID)
	}
	return PickMacBackend(major, runtime.GOARCH == "arm64", module, MacFUSEInstalled(pathExists), override)
}

// macOSMajor returns the major version of macOS ("27.0.1" gives 27), or 0.
// It does not change while the process runs.
var macOSMajor = sync.OnceValue(func() int {
	v, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return 0
	}
	major, _ := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	return major
})

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
