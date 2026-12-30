/*
 * fskit_modules_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"errors"
	"strings"
	"testing"
)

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

// A build from source sees neither module (FSKit hides them from a program
// another team signed), so the picker names the product module. On a Mac with
// only the development module, the mount must fall back to its type: before,
// mount -t keibidrop failed and nothing mounted (2026-12-13).
func TestMountFirst_FallsBackToTheOtherModule(t *testing.T) {
	if got := mountTypes(ProductModule); got[0] != "keibidrop" || got[1] != "kfsnull" {
		t.Fatalf("product first: %v", got)
	}
	if got := mountTypes(DevModule); got[0] != "kfsnull" || got[1] != "keibidrop" {
		t.Fatalf("the picked module first: %v", got)
	}
	var tried []string
	onlyDev := func(fsType string) ([]byte, error) {
		tried = append(tried, fsType)
		if fsType == "kfsnull" {
			return nil, nil
		}
		return []byte("mount: exec /Library/Filesystems/keibidrop.fs/Contents/Resources/mount_keibidrop"), errors.New("exit status 72")
	}
	got, failed, err := mountFirst(mountTypes(ProductModule), onlyDev)
	if err != nil || got != "kfsnull" || len(tried) != 2 || len(failed) != 1 || !strings.Contains(failed[0], "-t keibidrop") {
		t.Fatalf("got %q, %v after %v (failed %v); want the development module after one failed try", got, err, tried, failed)
	}
	tried = nil
	if got, _, err := mountFirst(mountTypes(DevModule), onlyDev); err != nil || got != "kfsnull" || len(tried) != 1 {
		t.Fatalf("a module that mounts is not tried again: got %q %v after %v", got, err, tried)
	}
	none := func(fsType string) ([]byte, error) { return []byte("no " + fsType), errors.New("exit status 72") }
	if _, _, err := mountFirst(mountTypes(ProductModule), none); err == nil ||
		!strings.Contains(err.Error(), "-t keibidrop") || !strings.Contains(err.Error(), "-t kfsnull") {
		t.Fatalf("with neither module the error names both tries: %v", err)
	}
}

// A stop must not leave the volume mounted. A plain umount fails while another
// program holds a file on the volume; then the unmount is forced, as the
// macFUSE path always does. Before, the failure was ignored: kd logged the
// unmount as completed and the volume stayed until a person unmounted it.
func TestUnmountForced_ForcesWhenThePlainUnmountFails(t *testing.T) {
	var calls []string
	failingFirst := func(fails int) func(args ...string) error {
		calls = nil
		return func(args ...string) error {
			calls = append(calls, strings.Join(args, " "))
			if len(calls) <= fails {
				return errors.New("exit status 1") // umount: Resource busy
			}
			return nil
		}
	}
	if !unmountForced("/v", failingFirst(0)) || strings.Join(calls, "|") != "/v" {
		t.Fatalf("a volume nobody holds unmounts plainly, once: %v", calls)
	}
	if !unmountForced("/v", failingFirst(1)) || strings.Join(calls, "|") != "/v|-f /v" {
		t.Fatalf("a held volume is unmounted with -f: %v", calls)
	}
	if unmountForced("/v", failingFirst(2)) {
		t.Fatalf("a volume that stays mounted is reported: %v", calls)
	}
}
