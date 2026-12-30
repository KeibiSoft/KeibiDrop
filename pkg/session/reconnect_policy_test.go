// ABOUTME: Tests the reconnect transport ordering: PreferDirect gates direct-first,
// ABOUTME: and a failed direct attempt flips later attempts to bridge-first. The first attempt starts at once.
package session

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

func newPolicyTestManager() *ReconnectManager {
	return NewReconnectManager(nil, testkit.DiscardLogger())
}

func TestUseBridgeFirst(t *testing.T) {
	dial := func(string) (net.Conn, error) { return nil, fmt.Errorf("test dial") }

	cases := []struct {
		name         string
		bridge       string
		dial         func(string) (net.Conn, error)
		preferDirect func() bool
		fellBack     bool
		want         bool
	}{
		{name: "no bridge configured", want: false},
		{name: "bridge without dial func", bridge: "b:26600", want: false},
		{name: "bridge, no policy (legacy)", bridge: "b:26600", dial: dial, want: true},
		{name: "bridge, prefers direct", bridge: "b:26600", dial: dial, preferDirect: func() bool { return true }, want: false},
		{name: "bridge, policy says bridge", bridge: "b:26600", dial: dial, preferDirect: func() bool { return false }, want: true},
		{name: "direct already failed this outage", bridge: "b:26600", dial: dial, preferDirect: func() bool { return true }, fellBack: true, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPolicyTestManager()
			r.BridgeAddr = tc.bridge
			r.DialBridge = tc.dial
			r.PreferDirect = tc.preferDirect
			r.fallbackToBridge.Store(tc.fellBack)
			if got := r.useBridgeFirst(); got != tc.want {
				t.Fatalf("useBridgeFirst() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDirectFailureFlipsToBridge(t *testing.T) {
	r := newPolicyTestManager()
	r.session = &Session{logger: testkit.DiscardLogger()}
	r.BridgeAddr = "b:26600"
	dialed := 0
	r.DialBridge = func(string) (net.Conn, error) {
		dialed++
		return nil, fmt.Errorf("bridge down in test")
	}
	r.PreferDirect = func() bool { return true }

	// No cached peer, no relay lookup: the direct attempt fails without the
	// bridge being touched, and flags the next attempt for bridge-first.
	if err := r.reconnectAsInitiator(); err == nil {
		t.Fatal("expected the direct attempt to fail")
	}
	if dialed != 0 {
		t.Fatalf("bridge dialed during the direct attempt (%d times)", dialed)
	}
	if !r.fallbackToBridge.Load() {
		t.Fatal("direct failure did not flag bridge-first")
	}

	if err := r.reconnectAsInitiator(); err == nil {
		t.Fatal("expected the bridge attempt to fail with the stub dialer")
	}
	if dialed == 0 {
		t.Fatal("second attempt did not use the bridge")
	}
}

// The first reconnect attempt starts at once. A reset leg is known dead, and
// the old 1 s wait before the first attempt was a second of every blip.
func TestReconnect_FirstAttemptStartsAtOnce(t *testing.T) {
	r := newPolicyTestManager()
	r.session = &Session{logger: testkit.DiscardLogger()}
	r.MaxAttempts = 1
	started := make(chan struct{}, 1)
	r.RelayRefresh = func() error {
		select {
		case started <- struct{}{}:
		default:
		}
		return nil
	}
	r.OnDisconnect()
	defer r.Stop()
	select {
	case <-started:
	case <-time.After(500 * time.Millisecond): // half the old first wait
		t.Fatal("the first reconnect attempt waited")
	}
}

// The initiator dials 200 ms after its attempt starts, not 1 s: the responder
// starts at once too, and its listener queues an early dial.
func TestReconnect_InitiatorDialsSoon(t *testing.T) {
	r := newPolicyTestManager()
	r.session = &Session{logger: testkit.DiscardLogger(), OwnFingerprint: "aaa"}
	r.session.SetExpectedPeerFingerprint("bbb") // the lower fingerprint initiates
	r.MaxAttempts = 1
	r.BridgeAddr = "b:26600"
	var refreshed time.Time
	r.RelayRefresh = func() error { refreshed = time.Now(); return nil }
	dialed := make(chan time.Duration, 1)
	r.DialBridge = func(string) (net.Conn, error) {
		select {
		case dialed <- time.Since(refreshed):
		default:
		}
		return nil, fmt.Errorf("bridge down in test")
	}
	r.OnDisconnect()
	defer r.Stop()
	select {
	case gap := <-dialed:
		if gap >= 700*time.Millisecond {
			t.Fatalf("the initiator waited %v before its dial", gap)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the initiator never dialed")
	}
}
