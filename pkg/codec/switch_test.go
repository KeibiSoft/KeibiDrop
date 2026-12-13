// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: The switch: on at start unless the environment says off, the caps
// ABOUTME: advertised only while it is on, the policy for a peer empty off.

package codec

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// swapSwitch sets the process switch for one test and puts the old state back.
func swapSwitch(t *testing.T, on bool) {
	t.Helper()
	old := Enabled()
	SetEnabled(on)
	t.Cleanup(func() { SetEnabled(old) })
}

// advertised lists the codec caps the next handshake carries, in Caps order.
func advertised() []string {
	own := session.OwnCaps()
	var out []string
	for _, c := range Caps() {
		if slices.Contains(own, c) {
			out = append(out, c)
		}
	}
	return out
}

func TestSwitch_CapsFollowTheSwitch(t *testing.T) {
	swapSwitch(t, true)
	require.Equal(t, Caps(), advertised(), "the build advertises what it decodes while the switch is on")
	bobCaps := []string{"names", "zstd1", "deflate", "zero", "rtc"}
	require.Equal(t, Policy{Peer: Set(0).With(Zstd1).With(Deflate).With(Zero), Phone: true}, PolicyFor(bobCaps, true))
	require.Equal(t, Policy{}, PolicyFor([]string{"names"}, false), "a 0.5.x peer or one with the switch off: raw")
	require.Equal(t, Policy{Peer: Set(0).With(Zstd1)}, PolicyFor([]string{"zstd1"}, false))

	SetEnabled(false)
	require.False(t, Enabled())
	require.Empty(t, advertised(), "off withdraws the codec caps from the next handshake")
	require.Contains(t, session.OwnCaps(), session.CapNames, "the other caps stay")
	require.Equal(t, Policy{}, PolicyFor(bobCaps, true), "the switch off here: raw frames for Bob, whatever he decodes")

	SetEnabled(true)
	require.Equal(t, Caps(), advertised(), "on again: advertised again")
}

// A process without a config starts with the switch on and the caps
// advertised; KD_COMPRESSION=off or KEIBIDROP_COMPRESSION=off starts it off.
// Each case is a fresh process, because init reads the environment once.
func TestSwitch_StartsOnUnlessTheEnvironmentSaysOff(t *testing.T) {
	if os.Getenv("KD_SWITCH_CHILD") == "1" {
		t.Skip("a child runs TestSwitch_ChildReport only")
	}
	for _, c := range []struct {
		env  []string
		want string
	}{
		{nil, "on zstd1,deflate,zero"},
		{[]string{"KD_COMPRESSION=off"}, "off "},
		{[]string{"KEIBIDROP_COMPRESSION=0"}, "off "},
		{[]string{"KD_COMPRESSION=false"}, "off "},
		{[]string{"KD_COMPRESSION=on"}, "on zstd1,deflate,zero"},
	} {
		env := []string{"KD_SWITCH_CHILD=1"}
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "KD_COMPRESSION=") && !strings.HasPrefix(kv, "KEIBIDROP_COMPRESSION=") {
				env = append(env, kv)
			}
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestSwitch_ChildReport$", "-test.count=1") // #nosec G204 -- the test binary itself
		env = append(env, c.env...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.Contains(t, string(out), "SWITCH "+c.want+"\n", "environment %v", c.env)
	}
}

// TestSwitch_ChildReport prints the switch and the codec caps as init left
// them. The test above runs it in a fresh process.
func TestSwitch_ChildReport(t *testing.T) {
	if os.Getenv("KD_SWITCH_CHILD") != "1" {
		t.Skip("runs only as a child of TestSwitch_StartsOnUnlessTheEnvironmentSaysOff")
	}
	state := "off"
	if Enabled() {
		state = "on"
	}
	fmt.Printf("SWITCH %s %s\n", state, strings.Join(advertised(), ","))
}
