// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: A phone keeps compression off whatever the process started with: no
// ABOUTME: codec cap, nothing packed; SetCompression is the one way to turn it on.

package mobile

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// The codec package starts the switch on in a process without a config; the
// phone binding turns it off when it loads. Each case is a fresh process,
// because init runs once: no variable (the default) and KD_COMPRESSION=on.
func TestPhone_CompressionStaysOffUntilTheAppTurnsItOn(t *testing.T) {
	if os.Getenv("KD_PHONE_CHILD") == "1" {
		t.Skip("a child runs TestPhone_ChildReport only")
	}
	for _, extra := range [][]string{nil, {"KD_COMPRESSION=on"}} {
		env := []string{"KD_PHONE_CHILD=1"}
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "KD_COMPRESSION=") && !strings.HasPrefix(kv, "KEIBIDROP_COMPRESSION=") {
				env = append(env, kv)
			}
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestPhone_ChildReport$", "-test.count=1") // #nosec G204 -- the test binary itself
		env = append(env, extra...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "PHONE off  | on zstd1,deflate,zero | off \n",
			"at load: off with no codec cap; SetCompression(true) on; SetCompression(false) off again (environment %v)", extra)
	}
}

// TestPhone_ChildReport prints the switch and the codec caps at load, after
// SetCompression(true) and after SetCompression(false).
func TestPhone_ChildReport(t *testing.T) {
	if os.Getenv("KD_PHONE_CHILD") != "1" {
		t.Skip("runs only as a child of TestPhone_CompressionStaysOffUntilTheAppTurnsItOn")
	}
	report := func() string {
		state := "off"
		if codec.Enabled() {
			state = "on"
		}
		own := session.OwnCaps()
		var caps []string
		for _, c := range codec.Caps() {
			if slices.Contains(own, c) {
				caps = append(caps, c)
			}
		}
		return state + " " + strings.Join(caps, ",")
	}
	api := &API{}
	atLoad := report()
	api.SetCompression(true)
	on := report()
	api.SetCompression(false)
	fmt.Printf("PHONE %s | %s | %s\n", atLoad, on, report())
}
