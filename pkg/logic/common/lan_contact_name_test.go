// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/stretchr/testify/require"
)

// Two named devices pair on the LAN by a typed address, and each saves the
// other under the name its device gives. A device without a name shows the
// start of its code.
func TestLANPair_EachSideSavesTheOthersDeviceName(t *testing.T) {
	if testing.Short() {
		t.Skip("a LAN pair on loopback")
	}
	alice, bob, stop := strangersLAN(t, false)
	defer stop()
	alice.Identity = &identity.DeviceIdentity{Name: "Alice laptop"}
	bob.Identity = &identity.DeviceIdentity{Name: "Bob desk"}
	alice.stampCurrentSession()
	bob.stampCurrentSession()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	aliceListen := testkit.Go(func() error { return alice.ListenLAN(ctx) })
	testkit.Eventually(t, 5*time.Second, 5*time.Millisecond, func() bool { return listenInFlight(alice) }, "alice waits for taps")
	require.NoError(t, bob.SetPeerDirectAddress("::1:"+strconv.Itoa(alice.InboundPort())))
	bobJoin := testkit.Go(bob.JoinRoom)

	ra := waitRequest(t, alice, "alice is asked")
	rb := waitRequest(t, bob, "bob is asked")
	require.NoError(t, alice.AcceptRequest(ra.Fingerprint))
	require.NoError(t, bob.AcceptRequest(rb.Fingerprint))
	requireUpLAN(t, alice, bob, aliceListen, bobJoin)

	saved := func(kd *KeibiDrop, fp string) string {
		if c := kd.AddressBook.Lookup(fp); c != nil {
			return c.Label()
		}
		return ""
	}
	testkit.Eventually(t, 5*time.Second, 10*time.Millisecond, func() bool {
		return saved(alice, ra.Fingerprint) != "" && saved(bob, rb.Fingerprint) != ""
	}, "both sides saved the other")
	require.Equal(t, "Bob desk", saved(alice, ra.Fingerprint), "the listening side")
	require.Equal(t, "Alice laptop", saved(bob, rb.Fingerprint), "the side that typed the address")
}
