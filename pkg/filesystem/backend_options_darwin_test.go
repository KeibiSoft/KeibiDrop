// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build darwin

package filesystem

import (
	"reflect"
	"testing"
)

// FSKit gets the backend and the mounting user as the owner of every item;
// macFUSE gets no host option, so its mount is the same as before.
func TestBackendMountOptions(t *testing.T) {
	if got, want := backendMountOptions("fskit", 501, 20), []string{"-o", "backend=fskit,uid=501,gid=20"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fskit: %q, want %q", got, want)
	}
	for _, b := range []string{"", "fuse", "macfuse", "FSKIT"} {
		if got := backendMountOptions(b, 501, 20); got != nil {
			t.Fatalf("backend %q: %q, want no host option", b, got)
		}
	}
}
