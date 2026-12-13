/*
 * fskit_modules.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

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
