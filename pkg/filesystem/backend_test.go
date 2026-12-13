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
		name         string
		major        int
		appleSilicon bool
		module       winfuse.ModuleState
		macFUSE      bool
		override     string
		backend      Backend
		hint         Hint
	}
	const intel, silicon = false, true
	cases := []backendCase{
		{"27, module on", 27, intel, on, false, "", BackendFSKit, HintNone},
		{"27, module on beats macFUSE", 27, intel, on, true, "", BackendFSKit, HintNone},
		{"27, module off, macFUSE works", 27, intel, off, true, "", BackendFUSE, HintEnableModule},
		{"27, module off, no macFUSE", 27, intel, off, false, "", BackendNone, HintEnableModule},
		{"27, no module visible, macFUSE", 27, intel, absent, true, "", BackendFUSE, HintNone},
		{"27, no module visible, nothing", 27, intel, absent, false, "", BackendNone, HintReinstall},
		{"27, FSKit gave no answer", 27, intel, unknown, false, "", BackendNone, HintEnableModule},
		{"28, module on", 28, intel, on, false, "", BackendFSKit, HintNone},
		{"26, macFUSE", 26, intel, absent, true, "", BackendFUSE, HintNone},
		{"26, nothing: the macFUSE hint", 26, intel, absent, false, "", BackendNone, HintInstallMacFUSE},
		{"26, a module never counts", 26, intel, on, false, "", BackendNone, HintInstallMacFUSE},
		{"override fskit", 26, intel, absent, false, "fskit", BackendFSKit, HintNone},
		{"override fuse with macFUSE", 27, intel, on, true, "fuse", BackendFUSE, HintNone},
		{"override fuse without macFUSE", 27, intel, on, false, "fuse", BackendNone, HintInstallMacFUSE},
		// Apple Silicon: FSKit by default when macFUSE is not installed. A
		// build from source is ad-hoc signed, so FSClient hides the module
		// (absent or unknown) though it is on; only a module FSKit reports off
		// stops FSKit. With macFUSE installed, a hidden module keeps macFUSE:
		// the release carries no module yet and must not lose its folder.
		{"silicon 27, module on", 27, silicon, on, false, "", BackendFSKit, HintNone},
		{"silicon 27, module hidden from a source build", 27, silicon, absent, false, "", BackendFSKit, HintNone},
		{"silicon 27, module hidden, macFUSE installed", 27, silicon, absent, true, "", BackendFUSE, HintNone},
		{"silicon 27, no answer, macFUSE installed", 27, silicon, unknown, true, "", BackendFUSE, HintEnableModule},
		{"silicon 27, module on beats macFUSE", 27, silicon, on, true, "", BackendFSKit, HintNone},
		{"silicon 27, FSKit gave no answer", 27, silicon, unknown, false, "", BackendFSKit, HintNone},
		{"silicon 27, module off, macFUSE works", 27, silicon, off, true, "", BackendFUSE, HintEnableModule},
		{"silicon 27, module off, nothing", 27, silicon, off, false, "", BackendNone, HintEnableModule},
		{"silicon 28, module hidden", 28, silicon, absent, false, "", BackendFSKit, HintNone},
		{"silicon 26, macFUSE", 26, silicon, absent, true, "", BackendFUSE, HintNone},
		{"silicon, override fuse with macFUSE", 27, silicon, on, true, "fuse", BackendFUSE, HintNone},
	}
	testkit.RunTable(t, cases, func(c backendCase) string { return c.name },
		func(t *testing.T, c backendCase) error {
			b, h := PickMacBackend(c.major, c.appleSilicon, c.module, c.macFUSE, c.override)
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
