// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"fmt"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
)

// The LAN interface wins over virtual ones whatever order the system lists them
// in: a Windows Hyper-V switch (WSL, Docker Desktop) listed first must not be
// the address KeibiDrop shows or advertises.
func TestChooseLANIface_TheLANBeatsVirtualSwitches(t *testing.T) {
	type ifaceCase struct {
		names []string
		want  string
	}
	cases := []ifaceCase{
		{[]string{"vEthernet (WSL (Hyper-V firewall))", "Ethernet"}, "Ethernet"},
		{[]string{"vEthernet (Default Switch)", "Wi-Fi"}, "Wi-Fi"},
		{[]string{"vEthernet (WSL)", "WLAN"}, "WLAN"},
		{[]string{"Bluetooth Network Connection", "VirtualBox Host-Only Network", "VMware Network Adapter VMnet8", "Ethernet 2"}, "Ethernet 2"},
		{[]string{"utun3", "awdl0", "en0"}, "en0"},
		{[]string{"docker0", "eth0"}, "eth0"},
		{[]string{"veth12ab", "virbr0", "eno1"}, "eno1"},
		// Only virtual interfaces: the first one, as before.
		{[]string{"vEthernet (WSL)"}, "vEthernet (WSL)"},
	}
	testkit.RunTable(t, cases, func(c ifaceCase) string { return strings.Join(c.names, ", ") },
		func(t *testing.T, c ifaceCase) error {
			i := chooseLANIface(c.names)
			require.GreaterOrEqual(t, i, 0, "names %v", c.names)
			require.Equal(t, c.want, c.names[i], "names %v", c.names)
			return nil
		})
	require.Equal(t, -1, chooseLANIface(nil))
}

// The discovery address skips the same Windows virtual adapters: a Hyper-V
// switch holds a private 172.x address that IsPrivate accepts.
func TestIsVirtualIface_WindowsSwitchesAndAdapters(t *testing.T) {
	for _, n := range []string{"vEthernet (WSL (Hyper-V firewall))", "vEthernet (Default Switch)",
		"VirtualBox Host-Only Network", "VMware Network Adapter VMnet1", "Bluetooth Network Connection"} {
		require.True(t, isVirtualIface(n), n)
	}
	for _, n := range []string{"Ethernet", "Ethernet 2", "Wi-Fi", "WLAN", "en0", "eth0"} {
		require.False(t, isVirtualIface(n), n)
	}
}

// The address shown for a friend is the private IPv4 with the port: any OS on
// the LAN can dial it, while a link-local zone names this machine's interface.
// It parses back as a direct address.
func TestShareableLANAddress_TheIPv4AnyOSCanDial(t *testing.T) {
	linkLocal := func(port int) (string, error) { return fmt.Sprintf("fe80::1%%Ethernet:%d", port), nil }

	got, err := shareableLANAddress("192.168.0.35", 26471, linkLocal)
	require.NoError(t, err)
	require.Equal(t, "192.168.0.35:26471", got)
	ip, zone, port, err := ParsePeerDirectAddress(got)
	require.NoError(t, err)
	require.Equal(t, "192.168.0.35", ip)
	require.Equal(t, "", zone)
	require.Equal(t, 26471, port)

	// No private IPv4: the link-local address stays the answer.
	got, err = shareableLANAddress("", 26471, linkLocal)
	require.NoError(t, err)
	require.Equal(t, "fe80::1%Ethernet:26471", got)
}

// On a NAS br0 is the LAN bridge with the address friends reach, so it wins
// over container and VM networks. Docker's bridges (docker0, br-<id>) and
// libvirt's (virbr0) stay virtual.
func TestIsVirtualIface_ANASBridgeIsTheLAN(t *testing.T) {
	require.False(t, isVirtualIface("br0"), "br0 is the LAN bridge on a NAS")
	for _, n := range []string{"docker0", "br-3f2a9c1d7e5b", "virbr0", "veth1a2b"} {
		require.True(t, isVirtualIface(n), n)
	}
	names := []string{"docker0", "veth1a2b", "br0"}
	require.Equal(t, "br0", names[chooseLANIface(names)], "the NAS's LAN bridge, not a container network")
}
