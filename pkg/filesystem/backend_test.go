// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"fmt"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	winfuse "github.com/KeibiSoft/KeibiDrop/keibifs/fuse"
)

// On macOS 27 and later FSKit is the path, its switch hint comes first, and
// macFUSE is used only quietly; macOS 26 keeps macFUSE.
func TestPickMacBackend(t *testing.T) {
	on, off, absent, unknown := winfuse.ModuleOn, winfuse.ModuleOff, winfuse.ModuleAbsent, winfuse.ModuleUnknown
	type backendCase struct {
		name     string
		major    int
		module   winfuse.ModuleState
		macFUSE  bool
		override string
		backend  Backend
		hint     Hint
	}
	cases := []backendCase{
		{"27, module on", 27, on, false, "", BackendFSKit, HintNone},
		{"27, module on beats macFUSE", 27, on, true, "", BackendFSKit, HintNone},
		{"27, module off, macFUSE works", 27, off, true, "", BackendFUSE, HintEnableModule},
		{"27, module off, no macFUSE", 27, off, false, "", BackendNone, HintEnableModule},
		{"27, no module visible, macFUSE", 27, absent, true, "", BackendFUSE, HintNone},
		{"27, no module visible, nothing", 27, absent, false, "", BackendNone, HintReinstall},
		{"27, FSKit gave no answer", 27, unknown, false, "", BackendNone, HintEnableModule},
		{"28, module on", 28, on, false, "", BackendFSKit, HintNone},
		{"26, macFUSE", 26, absent, true, "", BackendFUSE, HintNone},
		{"26, nothing: the macFUSE hint", 26, absent, false, "", BackendNone, HintInstallMacFUSE},
		{"26, a module never counts", 26, on, false, "", BackendNone, HintInstallMacFUSE},
		{"override fskit", 26, absent, false, "fskit", BackendFSKit, HintNone},
		{"override fuse with macFUSE", 27, on, true, "fuse", BackendFUSE, HintNone},
		{"override fuse without macFUSE", 27, on, false, "fuse", BackendNone, HintInstallMacFUSE},
	}
	testkit.RunTable(t, cases, func(c backendCase) string { return c.name },
		func(t *testing.T, c backendCase) error {
			b, h := PickMacBackend(c.major, c.module, c.macFUSE, c.override)
			if b != c.backend || h != c.hint {
				t.Errorf("%s: PickMacBackend = %q %q, want %q %q", c.name, b, h, c.backend, c.hint)
			}
			return nil
		})
}

// A half-removed macFUSE (the bundle stays, the library is gone) made the app
// offer Teleport and then fail every mount. Only both halves count.
func TestMacFUSEInstalled_NeedsLibraryAndBundle(t *testing.T) {
	type installCase struct {
		lib, bundle, want bool
	}
	cases := []installCase{{true, true, true}, {false, true, false}, {true, false, false}, {false, false, false}}
	testkit.RunTable(t, cases, func(c installCase) string { return fmt.Sprintf("lib %v bundle %v", c.lib, c.bundle) },
		func(t *testing.T, c installCase) error {
			exists := func(p string) bool { return (p == MacFUSELib && c.lib) || (p == MacFUSEBundle && c.bundle) }
			if got := MacFUSEInstalled(exists); got != c.want {
				t.Errorf("lib %v bundle %v: MacFUSEInstalled = %v, want %v", c.lib, c.bundle, got, c.want)
			}
			return nil
		})
}
