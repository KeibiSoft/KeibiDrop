/*
 * fskit_modules.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"errors"
	"fmt"
	"strings"
)

// FSKitModule is one file system module kd can mount through.
type FSKitModule struct {
	ID   string // the module's bundle ID
	Type string // its FSShortName: the type mount -t names
}

var (
	// ProductModule ships inside KeibiDrop.app.
	ProductModule = FSKitModule{ID: "com.keibisoft.keibidrop.fs", Type: "keibidrop"}
	// DevModule is the module a developer builds with keibifs/fskit's Makefile.
	DevModule = FSKitModule{ID: "com.keibisoft.keibifs.null", Type: "kfsnull"}
)

// PickFSKitModule returns the module to mount through and what FSKit reports
// about it: the product module when it is on, the developer's module when only
// it is on or only it is installed, else the product module, so a person is
// asked to switch on the module that ships with the app. It asks FSKit at
// every call, so a module switched on counts at the next mount.
func PickFSKitModule() (FSKitModule, ModuleState) { return pickFSKitModule(FSKitModuleState) }

func pickFSKitModule(state func(bundleID string) ModuleState) (FSKitModule, ModuleState) {
	product := state(ProductModule.ID)
	if product == ModuleOn || product == ModuleUnknown {
		return ProductModule, product // FSKit did not answer: no second wait
	}
	if dev := state(DevModule.ID); dev == ModuleOn || (dev == ModuleOff && product == ModuleAbsent) {
		return DevModule, dev
	}
	return ProductModule, product
}

// mountTypes is the order a mount tries the modules' types in: the picked
// module first, then the other. FSKit lists our modules only to a program
// signed by our team, so to a build from source both look absent, the picker
// names the product module, and only a mount can tell which one is there.
func mountTypes(picked FSKitModule) []string {
	if picked == DevModule {
		return []string{DevModule.Type, ProductModule.Type}
	}
	return []string{ProductModule.Type, DevModule.Type}
}

// mountFirst runs mount with each type in turn and returns the type that
// mounted and the tries that failed before it. When none mounts, the error
// names every try.
func mountFirst(types []string, mount func(fsType string) ([]byte, error)) (string, []string, error) {
	var tries []string
	for _, t := range types {
		out, err := mount(t)
		if err == nil {
			return t, tries, nil
		}
		tries = append(tries, fmt.Sprintf("-t %s: %v: %s", t, err, strings.TrimSpace(string(out))))
	}
	return "", tries, errors.New(strings.Join(tries, "; "))
}

// unmountForced unmounts mountpoint with umount and, when that fails, with
// umount -f. A plain unmount fails while another program holds a file on the
// volume, and a stop must still not leave the volume mounted. The macFUSE
// path forces the unmount from the start.
func unmountForced(mountpoint string, umount func(args ...string) error) bool {
	if umount(mountpoint) == nil {
		return true
	}
	return umount("-f", mountpoint) == nil
}
