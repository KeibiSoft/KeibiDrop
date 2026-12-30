// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeNet scripts the address reads and records the watcher's actions.
type fakeNet struct {
	reads   [][]netip.Addr // one result per list() call, in order
	failAt  int            // the read with this index fails (-1: none)
	used    []netip.Addr
	calls   []string
	migrate error
}

func addrs(ss ...string) []netip.Addr {
	out := make([]netip.Addr, 0, len(ss))
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func (f *fakeNet) watcher() *netWatcher {
	n := 0
	return &netWatcher{
		list: func() ([]netip.Addr, error) {
			i := n
			n++
			if i == f.failAt {
				return nil, errors.New("no interfaces")
			}
			if i >= len(f.reads) {
				return f.reads[len(f.reads)-1], nil
			}
			return f.reads[i], nil
		},
		inUse:     func() []netip.Addr { return f.used },
		refresh:   func() { f.calls = append(f.calls, "refresh") },
		migrate:   func() error { f.calls = append(f.calls, "migrate"); return f.migrate },
		reconnect: func() { f.calls = append(f.calls, "reconnect") },
		event:     func(e string) { f.calls = append(f.calls, "event:"+e) },
		logf:      func(string, ...any) {},
	}
}

var home = addrs("192.168.1.20", "2001:db8:1::20")

func TestNetWatch_SameAddressesDoNothing(t *testing.T) {
	f := &fakeNet{reads: [][]netip.Addr{home}, failAt: -1, used: addrs("2001:db8:1::20")}
	next := f.watcher().observe(home, func() { t.Fatal("no change, no settle wait") })
	require.Equal(t, home, next)
	require.Empty(t, f.calls)
}

// A VPN or a new IPv6 privacy address: the relay learns it, the session stays.
func TestNetWatch_AnAddedAddressRefreshesTheRelayOnly(t *testing.T) {
	more := addrs("10.8.0.2", "192.168.1.20", "2001:db8:1::20")
	f := &fakeNet{reads: [][]netip.Addr{more, more}, failAt: -1, used: addrs("2001:db8:1::20")}
	next := f.watcher().observe(home, func() {})
	require.Equal(t, more, next)
	require.Equal(t, []string{"event:network_changed", "refresh"}, f.calls)
}

// Wi-Fi to a phone hotspot: the session's address is gone. The relay is
// refreshed first (the announce needs the new address), then the lane moves,
// then the reconnect starts.
func TestNetWatch_TheSessionsAddressGoneMovesAndReconnects(t *testing.T) {
	hotspot := addrs("172.20.10.3", "2001:db8:99::3")
	f := &fakeNet{reads: [][]netip.Addr{hotspot, hotspot}, failAt: -1, used: addrs("2001:db8:1::20", "2001:db8:1::20")}
	next := f.watcher().observe(home, func() {})
	require.Equal(t, hotspot, next)
	require.Equal(t, []string{"event:network_changed", "refresh", "migrate", "reconnect"}, f.calls)
}

// A bridged session over IPv4 behind a NAT loses its private address the same
// way.
func TestNetWatch_AnIPv4SessionAddressGoneReconnects(t *testing.T) {
	other := addrs("192.168.7.40", "2001:db8:1::20")
	f := &fakeNet{reads: [][]netip.Addr{other, other}, failAt: -1, used: addrs("192.168.1.20")}
	f.watcher().observe(home, func() {})
	require.Equal(t, []string{"event:network_changed", "refresh", "migrate", "reconnect"}, f.calls)
}

// The lane cannot move (bridged, or UDP blocked): the reconnect still starts.
func TestNetWatch_AFailedMigrationStillReconnects(t *testing.T) {
	hotspot := addrs("172.20.10.3")
	f := &fakeNet{reads: [][]netip.Addr{hotspot, hotspot}, failAt: -1, used: addrs("192.168.1.20"), migrate: errors.New("no migratable channel")}
	f.watcher().observe(home, func() {})
	require.Equal(t, []string{"event:network_changed", "refresh", "migrate", "reconnect"}, f.calls)
}

// Addresses still moving at the second read: nothing happens yet, and the next
// tick compares against the old set again.
func TestNetWatch_AChangeThatHasNotSettledWaits(t *testing.T) {
	f := &fakeNet{reads: [][]netip.Addr{addrs("172.20.10.3"), addrs("172.20.10.3", "2001:db8:99::3")}, failAt: -1, used: addrs("192.168.1.20")}
	next := f.watcher().observe(home, func() {})
	require.Equal(t, home, next)
	require.Empty(t, f.calls)
}

func TestNetWatch_AReadErrorDoesNothing(t *testing.T) {
	f := &fakeNet{reads: [][]netip.Addr{home}, failAt: 0, used: addrs("192.168.1.20")}
	require.Equal(t, home, f.watcher().observe(home, func() {}))
	f2 := &fakeNet{reads: [][]netip.Addr{addrs("172.20.10.3"), nil}, failAt: 1, used: addrs("192.168.1.20")}
	require.Equal(t, home, f2.watcher().observe(home, func() {}))
	require.Empty(t, f.calls)
	require.Empty(t, f2.calls)
}

// An in-process or loopback session never counts as moved.
func TestNetWatch_ALoopbackSessionNeverMoves(t *testing.T) {
	gone := addrs("172.20.10.3")
	f := &fakeNet{reads: [][]netip.Addr{gone, gone}, failAt: -1, used: addrs("127.0.0.1", "::1")}
	f.watcher().observe(home, func() {})
	require.Equal(t, []string{"event:network_changed", "refresh"}, f.calls)
}

// No session yet (waiting to connect): the relay learns the new address.
func TestNetWatch_NoSessionRefreshesTheRelay(t *testing.T) {
	gone := addrs("172.20.10.3")
	f := &fakeNet{reads: [][]netip.Addr{gone, gone}, failAt: -1}
	f.watcher().observe(home, func() {})
	require.Equal(t, []string{"event:network_changed", "refresh"}, f.calls)
}

func TestListLocalAddrs_SortedUnicastOnly(t *testing.T) {
	got, err := listLocalAddrs()
	if err != nil {
		t.Skip("this machine lists no interfaces:", err)
	}
	for i, a := range got {
		require.False(t, a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast(), "%s", a)
		if i > 0 {
			require.Equal(t, 1, a.Compare(got[i-1]), "sorted and unique")
		}
	}
}
