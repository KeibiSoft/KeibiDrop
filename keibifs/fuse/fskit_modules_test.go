/*
 * fskit_modules_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import "testing"

// The product module wins when it is on; the developer's module serves a Mac
// where only it is on or only it is installed; otherwise the person is asked
// about the product module. A product module FSKit did not answer about costs
// no second wait.
func TestPickFSKitModule(t *testing.T) {
	cases := []struct {
		name         string
		product, dev ModuleState
		want         FSKitModule
		wantState    ModuleState
		wantAsks     int
	}{
		{"product on", ModuleOn, ModuleOn, ProductModule, ModuleOn, 1},
		{"no answer about the product", ModuleUnknown, ModuleOn, ProductModule, ModuleUnknown, 1},
		{"only the developer's module on", ModuleOff, ModuleOn, DevModule, ModuleOn, 2},
		{"only the developer's module, off", ModuleAbsent, ModuleOff, DevModule, ModuleOff, 2},
		{"both off: ask about the product", ModuleOff, ModuleOff, ProductModule, ModuleOff, 2},
		{"neither installed", ModuleAbsent, ModuleAbsent, ProductModule, ModuleAbsent, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			asks := 0
			got, st := pickFSKitModule(func(id string) ModuleState {
				asks++
				if id == ProductModule.ID {
					return c.product
				}
				return c.dev
			})
			if got != c.want || st != c.wantState || asks != c.wantAsks {
				t.Fatalf("got %v %v after %d asks, want %v %v after %d", got, st, asks, c.want, c.wantState, c.wantAsks)
			}
		})
	}
}
