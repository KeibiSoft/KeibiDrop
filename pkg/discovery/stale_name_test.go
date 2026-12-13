package discovery

import (
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A friend restarted: its new daemon beacons a new name from the same address
// while macOS still answers with the old record. The cached record must not
// rename the address, or both sides listen and the connect hangs.
func TestUpsert_CachedRecordKeepsTheBeaconsName(t *testing.T) {
	s := New(26001, slog.Default())
	const addr = "192.168.1.89:26451"
	s.mu.Lock()
	s.upsertBeacon("Hasty Lynx", addr, "", "")
	s.upsertPeerInfo("Zippy Wolf", addr, "", "") // the cached record of the old daemon
	s.mu.Unlock()
	peers := s.Peers()
	require.Len(t, peers, 1)
	require.Equal(t, "Hasty Lynx", peers[0].Name)

	// Without a recent beacon (a peer that only answers mDNS) the answer names
	// it.
	s.mu.Lock()
	s.peers[addr].BeaconAt = time.Now().Add(-2 * peerTimeout)
	s.upsertPeerInfo("Zippy Wolf", addr, "", "")
	s.mu.Unlock()
	require.Equal(t, "Zippy Wolf", s.Peers()[0].Name)
}

// The new daemon's own beacon renames the address at once, even right after the
// old daemon's last beacon.
func TestUpsert_NewBeaconRenamesAtOnce(t *testing.T) {
	s := New(26001, slog.Default())
	const addr = "192.168.1.37:26471"
	s.mu.Lock()
	s.upsertBeacon("Pixel Raccoon", addr, "", "")
	s.upsertBeacon("Plucky Donut", addr, "", "")
	s.mu.Unlock()
	require.Equal(t, "Plucky Donut", s.Peers()[0].Name)
}

// Our own address and port is never a peer, whatever name a cached record gives
// it.
func TestIsOwnAddr(t *testing.T) {
	s := New(26451, slog.Default())
	var own string
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			own = n.IP.String()
			break
		}
	}
	require.NotEmpty(t, own, "no interface address on this machine")
	require.True(t, s.isOwnAddr(own, 26451))
	require.False(t, s.isOwnAddr(own, 26452), "another daemon on this machine, other port")
	require.False(t, s.isOwnAddr("203.0.113.9", 26451), "another machine")
}
