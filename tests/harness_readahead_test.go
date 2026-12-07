// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The suite runs with read-ahead off unless KD_TEST_READAHEAD_MB is set. This pins the
// ABOUTME: switch, so a run with the product's 64 MiB window covers the read path people have.

package tests

import (
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

func TestHarness_ReadAheadFollowsTheEnvironment(t *testing.T) {
	type windowCase struct {
		name string
		env  string
		want int
	}
	cases := []windowCase{
		{"not set: off, as the tests always ran", "", 0},
		{"the product's window", "64", 64},
		{"not a number: off", "many", 0},
	}
	testkit.RunTable(t, cases, func(c windowCase) string { return c.name }, func(t *testing.T, c windowCase) error {
		t.Setenv("KD_TEST_READAHEAD_MB", c.env)
		tp := SetupPeerPair(t, false)
		return fp.All(
			fp.Equal("the helper", testReadAheadMB(), c.want),
			fp.Equal("alice's window", tp.Alice.ReadAheadWindowMB, c.want),
			fp.Equal("bob's window", tp.Bob.ReadAheadWindowMB, c.want),
		)
	})
}
