// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package proto

import (
	"errors"
	"fmt"
	"testing"
)

// The table is KeibiDrop kd's (cmd/kd/agent.go, docs/kd-agent-guide.md): one
// script branches on both tools the same way.
func TestExitCodes_AreKdsTable(t *testing.T) {
	want := map[Code]int{OK: 0, Internal: 1, NotConnected: 2, Timeout: 3, NotFound: 4, Invalid: 5, Busy: 6, Refused: 7, Unsupported: 8}
	for c, n := range want {
		if got := ExitCode(c); got != n {
			t.Errorf("ExitCode(%s) = %d, want %d", c, got, n)
		}
	}
	if ExitCode("something new") != 1 {
		t.Error("an unknown code must be internal")
	}
}

func TestCodeOf_SeesThroughWrapping(t *testing.T) {
	err := fmt.Errorf("while polling: %w", Errorf(Timeout, "late"))
	if CodeOf(err) != Timeout || CodeOf(nil) != OK || CodeOf(errors.New("plain")) != Internal {
		t.Fatal("CodeOf")
	}
}
