/*
 * backend_test.go
 *
 * Copyright 2026 KeibiSoft S.R.L.
 * SPDX-License-Identifier: AGPL-3.0-only
 */

package fuse

import (
	"reflect"
	"testing"
)

func TestParseMountOptions(t *testing.T) {
	cases := []struct {
		name    string
		opts    []string
		backend string
		access  bool
		rest    []string
	}{
		{"none", nil, "", false, nil},
		{"fuse options pass unchanged", []string{"-o", "ro,volname=x", "/mnt"}, "", false, []string{"-o", "ro,volname=x", "/mnt"}},
		{"escaped comma unchanged", []string{"-o", `volname=a\,b`}, "", false, []string{"-o", `volname=a\,b`}},
		{"a list of host options only is dropped", []string{"-o", "backend=fskit"}, "fskit", false, nil},
		{"mixed list keeps the others in order", []string{"-d", "-o", "ro,backend=fskit,fskit_access,allow_other", "/mnt"},
			"fskit", true, []string{"-d", "-o", "ro,allow_other", "/mnt"}},
		{"joined form", []string{"-obackend=fskit"}, "fskit", false, nil},
		{"joined form keeps the others", []string{"-oro,backend=fuse"}, "fuse", false, []string{"-o", "ro"}},
		{"dangling -o passes", []string{"-o"}, "", false, []string{"-o"}},
		{"access alone", []string{"-o", "fskit_access"}, "", true, nil},
	}
	for _, c := range cases {
		got := parseMountOptions(c.opts)
		if got.backend != c.backend || got.fskitAccess != c.access || !reflect.DeepEqual(got.rest, c.rest) {
			t.Errorf("%s: parseMountOptions(%q) = {%q %v %q}, want {%q %v %q}",
				c.name, c.opts, got.backend, got.fskitAccess, got.rest, c.backend, c.access, c.rest)
		}
	}
}

// macFUSE's uid=N and gid=N name the owner every FSKit item reports. They stay
// in the options, so FUSE applies them as it always has.
func TestParseMountOptions_Owner(t *testing.T) {
	for _, c := range []struct {
		opts     []string
		uid, gid int64
		rest     []string
	}{
		{nil, -1, -1, nil},
		{[]string{"-o", "backend=fskit,uid=501,gid=20"}, 501, 20, []string{"-o", "uid=501,gid=20"}},
		{[]string{"-o", "uid=501", "-o", "gid=20"}, 501, 20, []string{"-o", "uid=501", "-o", "gid=20"}},
		{[]string{"-o", "uid=x,gid=-1"}, -1, -1, []string{"-o", "uid=x,gid=-1"}},
		{[]string{"-o", "uidx=1"}, -1, -1, []string{"-o", "uidx=1"}},
	} {
		got := parseMountOptions(c.opts)
		if got.uid != c.uid || got.gid != c.gid || !reflect.DeepEqual(got.rest, c.rest) {
			t.Errorf("parseMountOptions(%q) = uid %d gid %d rest %q, want uid %d gid %d rest %q",
				c.opts, got.uid, got.gid, got.rest, c.uid, c.gid, c.rest)
		}
	}
}
