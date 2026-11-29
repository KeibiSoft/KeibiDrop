// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func kdlink(t *testing.T, stdin string, args ...string) (code int, out string, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(args, strings.NewReader(stdin), &o, &e)
	return code, o.String(), e.String()
}

func TestJSON_OkAndErrorShapes_WithKdsExitCodes(t *testing.T) {
	t.Setenv("KDLINK_HOME", t.TempDir())
	code, out, _ := kdlink(t, "", "--json", "version")
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil || code != 0 || v["ok"] != true {
		t.Fatalf("version: %d %q", code, out)
	}
	if code, out, _ := kdlink(t, "", "--json", "frobnicate"); code != 8 || !strings.Contains(out, `"code":"unsupported"`) {
		t.Fatalf("unknown command: %d %q", code, out)
	}
	if code, _, errOut := kdlink(t, "", "read"); code != 4 || !strings.Contains(errOut, "not set up") {
		t.Fatalf("read before setup: %d %q", code, errOut)
	}
}

// Two peers share one folder, as two machines share it through KeibiDrop.
func TestPeers_SetupSendReadCheck(t *testing.T) {
	shared := t.TempDir()
	alice, bob := t.TempDir(), t.TempDir()

	t.Setenv("KDLINK_HOME", alice)
	if code, out, e := kdlink(t, "", "setup", "peer", "--shared", shared, "--name", "alice"); code != 0 || !strings.Contains(out, "peer alice ready") {
		t.Fatalf("setup alice: %d %q %q", code, out, e)
	}
	if code, _, e := kdlink(t, "hi", "send", "hello", "-"); code != 4 || !strings.Contains(e, "no other peer") {
		t.Fatalf("send with no other peer: %d %q", code, e)
	}

	t.Setenv("KDLINK_HOME", bob)
	if code, _, e := kdlink(t, "", "setup", "peer", "--shared", shared, "--name", "bob"); code != 0 {
		t.Fatalf("setup bob: %s", e)
	}

	t.Setenv("KDLINK_HOME", alice)
	if code, out, e := kdlink(t, "the body\n", "send", "hello over KeibiDrop", "-"); code != 0 || !strings.HasPrefix(out, "sent ") {
		t.Fatalf("send: %d %q %q", code, out, e)
	}
	if code, out, _ := kdlink(t, "", "check"); code != 0 || !strings.Contains(out, "peer bob: 1 unread") {
		t.Fatalf("check: %d %q", code, out)
	}

	t.Setenv("KDLINK_HOME", bob)
	if code, out, _ := kdlink(t, "", "read"); code != 0 || !strings.Contains(out, "hello over KeibiDrop") || !strings.Contains(out, "the body") {
		t.Fatalf("read: %d %q", code, out)
	}
	if _, err := os.Stat(filepath.Join(shared, "bob", "read")); err != nil {
		t.Fatal(err)
	}
}

// A home whose role is not peer is refused with the setup line, and commands
// kdlink does not have are refused.
func TestHome_NotAPeerIsRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KDLINK_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"role":"driver","workers":[{"name":"win"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, e := kdlink(t, "", "read"); code != 8 || !strings.Contains(e, "this home is not set up as a peer; run: kdlink setup peer") {
		t.Fatalf("a home that is not a peer: %d %q", code, e)
	}
	for _, cmd := range []string{"sh", "job", "put", "get", "collector", "worker", "ping", "agent"} {
		if code, _, _ := kdlink(t, "", cmd); code != 8 {
			t.Fatalf("%s is still a command: %d", cmd, code)
		}
	}
	if code, _, e := kdlink(t, "", "setup", "driver"); code != 5 || !strings.Contains(e, "setup peer") {
		t.Fatalf("setup driver: %d %q", code, e)
	}
}

// The Makefile sets KeibiDrop's version; a plain go build says dev.
func TestVersion_DefaultsToDev(t *testing.T) {
	t.Setenv("KDLINK_HOME", t.TempDir())
	if code, out, _ := kdlink(t, "", "version"); code != 0 || strings.TrimSpace(out) != "kdlink dev" {
		t.Fatalf("version: %d %q", code, out)
	}
}
