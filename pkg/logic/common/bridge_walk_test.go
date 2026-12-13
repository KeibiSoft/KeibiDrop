// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Tests for the bridge walk: a failed dial takes the next bridge on
// ABOUTME: the relay's list, a spent list falls back to the base as before, and a
// ABOUTME: waiting creator adopts the pair's pick on its per-round refresh and
// ABOUTME: closes the leg parked on the old bridge.
package common

import (
	"encoding/json"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/KeibiSoft/KeibiDrop/pkg/config"
)

// allowLoopbackBridgeHints lets the hint allowlist accept this host's loopback
// for one test, so a stand-in relay can steer the engine to bridges it runs.
func allowLoopbackBridgeHints(t *testing.T) {
	t.Helper()
	testkit.Swap(t, bridgeHintApexes, []string{"127.0.0.1"})
}

// A bridge leg that a test does not join can check a hint while the test
// swaps the allowlist. Under -race a plain write in the swap fails this test.
func TestAllowLoopbackBridgeHints_SwapWhileALegChecksAHint(t *testing.T) {
	checked := make(chan struct{})
	go func() {
		_ = validBridgeHintAddr("bridge.keibidrop.com:26600")
		close(checked)
	}()
	allowLoopbackBridgeHints(t)
	<-checked
}

// listenPeerRange opens a loopback listener on a port the hint allowlist
// accepts, from the top of the peer range down so the fixed ports other tests
// bind near its bottom are left alone.
func listenPeerRange(t *testing.T) net.Listener {
	t.Helper()
	for port := config.MaxPeerPort; port > config.MaxPeerPort-200; port-- {
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			return ln
		}
	}
	t.Fatal("no free port at the top of the peer range")
	return nil
}

// deadPeerRangeAddrs are n distinct peer-range addresses nothing listens on,
// so a dial is refused at once. They come from a band listenPeerRange never
// uses, so a live bridge opened later cannot land on one of them.
func deadPeerRangeAddrs(t *testing.T, n int) []string {
	t.Helper()
	var lns []net.Listener
	for port := config.MaxPeerPort - 300; port > config.MaxPeerPort-500 && len(lns) < n; port-- {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		// A port that answers is not dead. On Windows a bind to 127.0.0.1 works
		// next to another process listening on the wildcard address, which then
		// answers the "dead" address; only a dial sees it.
		if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			_ = c.Close()
			continue
		}
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			lns = append(lns, ln)
		}
	}
	require.Len(t, lns, n, "free ports in the peer range")
	addrs := make([]string, 0, n)
	for _, ln := range lns {
		addrs = append(addrs, ln.Addr().String())
		require.NoError(t, ln.Close())
	}
	return addrs
}

// A port another listener holds on the wildcard address answers on loopback, so
// it is never handed out as dead.
func TestDeadPeerRangeAddrs_SkipsAPortAWildcardListenerHolds(t *testing.T) {
	port := config.MaxPeerPort - 300
	held, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
	if err == nil {
		defer held.Close()
		go func() {
			for {
				c, err := held.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
	}
	// Else another process holds the port already, as a stray listener does:
	// that is the very case, so the check below runs either way.
	for _, a := range deadPeerRangeAddrs(t, 3) {
		c, err := net.DialTimeout("tcp", a, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			t.Fatalf("%s answers a dial: it is not dead", a)
		}
	}
}

// A failed dial on the relay's pick takes the next bridge in the same attempt.
// The walk stands on the bridge that answered, so the other leg dials it too.
func TestDialBridgeDir_WalksTheRelaysList(t *testing.T) {
	allowLoopbackBridgeHints(t)
	creator, _ := rendezvousPair(t)
	live := newTokenBridgeOn(t, creator, listenPeerRange(t))
	dead := deadPeerRangeAddrs(t, 1)[0]
	kd, _ := rendezvousKD(t, creator, dead) // the configured bridge, the base, is the dead one too
	kd.prepareBridgePolicy(kd.logger)
	kd.acceptBridgeHint(dead, []string{dead, live.addr}, kd.logger)
	require.Equal(t, []string{dead, live.addr}, kd.BridgeList())

	c1, err := kd.dialBridgeDir("pair1", kd.logger)
	require.NoError(t, err, "the second bridge on the list answers")
	defer c1.Close()
	leg1, err := live.take(live.pair1, "pair1")
	require.NoError(t, err)
	defer leg1.Close()
	require.Equal(t, live.addr, kd.effectiveBridgeAddr(), "the walk stands on the bridge that answered")
	require.False(t, kd.bridgeFellBack.Load(), "the list found the bridge, not the base fallback")

	// The second leg of the same connect dials the same bridge, no failed dial
	// first.
	c2, err := kd.dialBridgeDir("pair2", kd.logger)
	require.NoError(t, err)
	defer c2.Close()
	leg2, err := live.take(live.pair2, "pair2")
	require.NoError(t, err)
	defer leg2.Close()
	require.Equal(t, []string{dead, live.addr}, kd.BridgeList(), "the list is the connect's, unchanged by the walk")
}

// After the last entry of the list the dial falls back to the base address, as
// it did before the list existed, and that failover sticks.
func TestDialBridgeDir_SpentListFallsBackToTheBase(t *testing.T) {
	allowLoopbackBridgeHints(t)
	creator, _ := rendezvousPair(t)
	base := newTokenBridgeOn(t, creator, listenPeerRange(t))
	dead := deadPeerRangeAddrs(t, 2)
	kd, _ := rendezvousKD(t, creator, base.addr)
	kd.prepareBridgePolicy(kd.logger) // the base is the live one
	kd.acceptBridgeHint(dead[0], dead, kd.logger)
	require.Equal(t, dead[0], kd.BridgeAddr)

	_, err := kd.dialBridgeDir("pair1", kd.logger)
	require.Error(t, err, "both bridges on the list refuse the dial")
	require.False(t, kd.bridgeFellBack.Load())
	require.Equal(t, dead[0], kd.effectiveBridgeAddr(), "spent, the walk leaves the pick in place for the base fallback")

	c, err := kd.dialBridgeDir("pair1", kd.logger)
	require.NoError(t, err, "after the list, the base bridge as before")
	defer c.Close()
	leg, err := base.take(base.pair1, "pair1")
	require.NoError(t, err)
	defer leg.Close()
	require.True(t, kd.bridgeFellBack.Load(), "the failover to the base sticks")
	require.Equal(t, base.addr, kd.effectiveBridgeAddr())
}

// A waiting creator refreshes its registration once per round and adopts the
// pair's pick from it: it dials that bridge in the next round and closes the
// leg parked on its own pick.
func TestCreateRoom_RefreshAdoptsThePairsPickAndClosesTheParkedLeg(t *testing.T) {
	allowLoopbackBridgeHints(t)
	testkit.Swap(t, bridgeRoundWait, time.Second)

	creator, _ := rendezvousPair(t)
	own := newTokenBridgeOn(t, creator, listenPeerRange(t))  // the creator's own pick
	pair := newTokenBridgeOn(t, creator, listenPeerRange(t)) // the pair's pick, from the joiner's fetch
	kd, _ := rendezvousKD(t, creator, own.addr)
	kd.relayClient = http.DefaultClient
	kd.markInboundBlocked() // bridge-only rounds, as on a blocked network

	// The stand-in relay answers the first registration with the creator's own
	// pick and every refresh with the pair's. It lacks every other route.
	var registers atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/register" {
			http.NotFound(w, r)
			return
		}
		ans := EncryptedRegistration{Bridge: own.addr, Bridges: []string{own.addr, pair.addr}}
		if registers.Add(1) > 1 {
			ans = EncryptedRegistration{Bridge: pair.addr, Bridges: []string{pair.addr, own.addr}}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(ans)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	kd.RelayEndoint = u

	wait := joinOnce(kd.CreateRoom)
	t.Cleanup(func() {
		kd.NotifyDisconnect()
		_ = wait()
	})

	// Round 0 parks a leg on the creator's own pick.
	parked, err := own.take(own.pair1, "pair1 on the creator's own pick")
	require.NoError(t, err)
	defer parked.Close()

	// The refresh after the empty round brings the pair's pick, and the next
	// round dials it at once.
	leg, err := pair.take(pair.pair1, "pair1 on the pair's pick")
	require.NoError(t, err)
	defer leg.Close()
	require.Equal(t, pair.addr, kd.BridgeAddr)
	require.Equal(t, []string{pair.addr, own.addr}, kd.BridgeList())
	require.GreaterOrEqual(t, registers.Load(), int32(2), "the creator refreshed its registration between rounds")

	// The leg parked on the old bridge was closed with the change of pick, not
	// left for a joiner who dials the new one: the bridge reads EOF.
	_ = parked.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = parked.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the leg parked on the old bridge stayed open")
}
