// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
// ABOUTME: Tests for auto_connect_peer — contact resolution and the connect watchdog.
// ABOUTME: Covers unknown-contact rejection, backoff retry, and rearm after teardown.

package common

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/stretchr/testify/require"
)

// newBareKD builds a KeibiDrop with a discard logger and nothing else, for
// tests that exercise a single method without the full NewKeibiDrop startup
// path. Each option sets one field, so a test states only what it depends on.
//
// Not named newTestKD: types_test.go already defines newTestKD(t) for the
// real NewKeibiDrop constructor, a different, heavier helper used elsewhere
// in this package.
func newBareKD(opts ...func(*KeibiDrop)) *KeibiDrop {
	kd := &KeibiDrop{logger: testkit.DiscardLogger()}
	for _, o := range opts {
		o(kd)
	}
	return kd
}

// relayedBy gives an engine a relay that answer speaks for.
func relayedBy(t *testing.T, answer http.HandlerFunc) func(*KeibiDrop) {
	t.Helper()
	srv := httptest.NewServer(answer)
	t.Cleanup(srv.Close)
	relay, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return func(kd *KeibiDrop) { kd.RelayEndoint, kd.relayClient = relay, srv.Client() }
}

func newAutoConnectTestKD(t *testing.T) *KeibiDrop {
	t.Helper()
	ab, err := identity.LoadAddressBook(t.TempDir(), nil) // no file yet: empty book
	require.NoError(t, err)
	require.NoError(t, ab.Add("dataset-box", peerCodeN(1)))
	kd := newBareKD()
	kd.AddressBook = ab
	return kd
}

func TestResolveContact_ByNameAndFingerprint(t *testing.T) {
	kd := newAutoConnectTestKD(t)

	fp, err := kd.ResolveContact("dataset-box")
	require.NoError(t, err)
	require.Equal(t, peerCodeN(1), fp)

	fp, err = kd.ResolveContact("DATASET-BOX") // case-insensitive name
	require.NoError(t, err)
	require.Equal(t, peerCodeN(1), fp)

	fp, err = kd.ResolveContact(peerCodeN(1)) // fingerprint form
	require.NoError(t, err)
	require.Equal(t, peerCodeN(1), fp)
}

func TestResolveContact_RejectsUnknown(t *testing.T) {
	kd := newAutoConnectTestKD(t)
	_, err := kd.ResolveContact("stranger")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not a saved contact")
}

func TestResolveContact_RejectsIncognito(t *testing.T) {
	kd := newBareKD()
	_, err := kd.ResolveContact("anyone")
	require.Error(t, err)
	require.Contains(t, err.Error(), "persistent identity")
}

func TestStartAutoConnect_EmptyIsNoop(t *testing.T) {
	kd := newBareKD()
	require.NoError(t, kd.StartAutoConnect(context.Background()))
}

// fastTuning keeps watchdog tests in milliseconds.
var fastTuning = autoConnectTuning{
	poll:           2 * time.Millisecond,
	initialBackoff: 2 * time.Millisecond,
	maxBackoff:     10 * time.Millisecond,
	rearmGrace:     20 * time.Millisecond,
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timeout: " + msg)
}

// TestAutoConnectLoop_RetriesUntilPeerAppears is the offline-then-appears case:
// dials fail while the peer is away, then one succeeds and the loop goes idle.
func TestAutoConnectLoop_RetriesUntilPeerAppears(t *testing.T) {
	kd := newBareKD()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dials atomic.Int32
	var running atomic.Bool
	dial := func() error {
		n := dials.Add(1)
		if n < 3 {
			return errors.New("peer offline")
		}
		running.Store(true)
		return nil
	}

	done := make(chan struct{})
	go func() {
		kd.autoConnectLoop(ctx, fastTuning, dial, running.Load, func() bool { return false })
		close(done)
	}()

	waitFor(t, 2*time.Second, func() bool { return dials.Load() == 3 && running.Load() }, "three dials then success")
	// Idle while running: no further dials.
	time.Sleep(20 * fastTuning.poll)
	require.Equal(t, int32(3), dials.Load())

	cancel()
	<-done
}

// A friend that is online but connected with someone else can be free at any
// moment: the pause between dials stays at its first value. For any other
// failure it doubles.
func TestAutoConnectLoop_ABusyFriendIsAskedAgainSoon(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		soon bool
	}{{"online, with no room", fmt.Errorf("dial: %w", errOnlineNoRoom), true}, {"offline", ErrPeerNotOnRelay, false}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tun := fastTuning
			tun.initialBackoff, tun.maxBackoff = time.Millisecond, time.Hour
			var dials atomic.Int32
			dial := func() error { dials.Add(1); return tc.err }
			done := make(chan struct{})
			go func() {
				defer close(done)
				newBareKD().autoConnectLoop(ctx, tun, dial, func() bool { return false }, func() bool { return false })
			}()
			// Doubled from 1 ms, the twelfth dial comes after 2 s.
			err := testkit.Poll(time.Second, time.Millisecond, func() bool { return dials.Load() >= 12 }, "twelve dials")
			require.Equal(t, tc.soon, err == nil, "%d dials in a second", dials.Load())
			cancel()
			<-done
		})
	}
}

func TestNoRoomYet_OnlyWhenTheRelaySeesTheFriend(t *testing.T) {
	kd, rel := newPresenceKD(t)
	noRoom := fmt.Errorf("%w after 34 attempts", ErrPeerNotOnRelay)
	require.Equal(t, noRoom, kd.noRoomYet(gatePeerFP, noRoom), "away: the pause may grow")
	rel.present.Store(true)
	err := kd.noRoomYet(gatePeerFP, noRoom)
	require.ErrorIs(t, err, errOnlineNoRoom)
	require.ErrorIs(t, err, ErrPeerNotOnRelay)
	busy := fmt.Errorf("call: %w", ErrFriendBusy)
	require.Equal(t, busy, kd.noRoomYet(gatePeerFP, busy), "an own device that says busy knocks when it is free")
	require.NoError(t, kd.noRoomYet(gatePeerFP, nil))
}

// TestAutoConnectLoop_RearmsAfterTeardown: after a session existed and went
// away with no reconnect in progress, the loop waits the grace and dials again.
func TestAutoConnectLoop_RearmsAfterTeardown(t *testing.T) {
	kd := newBareKD()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dials atomic.Int32
	var running atomic.Bool
	dial := func() error {
		dials.Add(1)
		running.Store(true)
		return nil
	}

	done := make(chan struct{})
	go func() {
		kd.autoConnectLoop(ctx, fastTuning, dial, running.Load, func() bool { return false })
		close(done)
	}()

	waitFor(t, 2*time.Second, func() bool { return dials.Load() == 1 }, "first dial")
	waitFor(t, 2*time.Second, running.Load, "session up")

	// Peer disconnects for good: session gone, no reconnect running.
	running.Store(false)
	waitFor(t, 2*time.Second, func() bool { return dials.Load() == 2 }, "re-dial after rearm grace")

	cancel()
	<-done
}

// TestAutoConnectLoop_DefersToReconnectManager: while reconnect owns the
// session the watchdog must not dial, even past the rearm grace.
func TestAutoConnectLoop_DefersToReconnectManager(t *testing.T) {
	kd := newBareKD()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dials atomic.Int32
	var running, reconnecting atomic.Bool
	dial := func() error {
		dials.Add(1)
		running.Store(true)
		return nil
	}

	done := make(chan struct{})
	go func() {
		kd.autoConnectLoop(ctx, fastTuning, dial, running.Load, reconnecting.Load)
		close(done)
	}()

	waitFor(t, 2*time.Second, func() bool { return dials.Load() == 1 }, "first dial")

	// Transient drop: reconnect machinery takes over.
	reconnecting.Store(true)
	running.Store(false)
	time.Sleep(5 * fastTuning.rearmGrace)
	require.Equal(t, int32(1), dials.Load(), "watchdog must not dial while reconnect is busy")

	// Reconnect finishes the recovery itself.
	running.Store(true)
	reconnecting.Store(false)
	time.Sleep(10 * fastTuning.poll)
	require.Equal(t, int32(1), dials.Load())

	cancel()
	<-done
}

// A peer that said goodbye leaves no reconnect to defer to: the loop redials
// on the next poll instead of sitting out the rearm grace, and a new session
// clears the flag.
func TestAutoConnectLoop_RedialsAtOnceAfterPeerGoodbye(t *testing.T) {
	kd := newBareKD()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dials atomic.Int32
	var running atomic.Bool
	dial := func() error {
		dials.Add(1)
		running.Store(true)
		return nil
	}
	slow := fastTuning
	slow.rearmGrace = 5 * time.Second

	done := make(chan struct{})
	go func() {
		kd.autoConnectLoop(ctx, slow, dial, running.Load, func() bool { return false })
		close(done)
	}()

	waitFor(t, 2*time.Second, func() bool { return dials.Load() == 1 }, "first dial")
	waitFor(t, 2*time.Second, running.Load, "session up")

	kd.peerSaidGoodbye.Store(true)
	running.Store(false)
	waitFor(t, time.Second, func() bool { return dials.Load() == 2 }, "re-dial without the rearm grace")
	waitFor(t, time.Second, func() bool { return !kd.peerSaidGoodbye.Load() }, "new session clears the goodbye flag")

	cancel()
	<-done
}

// The goodbye arrives a moment before the session ends. Polls that land in that
// gap see the session still running; they must not clear the goodbye, or the
// loop waits the full rearm grace (measured on the box: 95 s instead of 8).
func TestAutoConnectLoop_GoodbyeSurvivesPollsBeforeTheSessionEnds(t *testing.T) {
	kd := newBareKD()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dials atomic.Int32
	var running atomic.Bool
	dial := func() error {
		dials.Add(1)
		running.Store(true)
		return nil
	}
	slow := fastTuning
	slow.rearmGrace = 5 * time.Second

	done := make(chan struct{})
	go func() {
		kd.autoConnectLoop(ctx, slow, dial, running.Load, func() bool { return false })
		close(done)
	}()
	waitFor(t, 2*time.Second, running.Load, "session up")

	kd.peerSaidGoodbye.Store(true)
	time.Sleep(20 * slow.poll) // many running polls between the goodbye and the end
	require.True(t, kd.peerSaidGoodbye.Load(), "a running poll must not swallow the goodbye")
	running.Store(false)
	waitFor(t, time.Second, func() bool { return dials.Load() == 2 }, "re-dial without the rearm grace")

	cancel()
	<-done
}

// TestAutoConnectLoop_DefersWhileAnotherConnectRuns: a dial refused because a
// connect is already in flight (a click, an agent) is not a failed dial. The
// loop polls again at once and the backoff does not grow, so the redial after
// that connect ends is not held for minutes.
func TestAutoConnectLoop_DefersWhileAnotherConnectRuns(t *testing.T) {
	kd := newBareKD()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tun := autoConnectTuning{
		poll:           2 * time.Millisecond,
		initialBackoff: 100 * time.Millisecond,
		maxBackoff:     400 * time.Millisecond,
		rearmGrace:     20 * time.Millisecond,
	}
	var dials atomic.Int32
	var running atomic.Bool
	dial := func() error {
		if dials.Add(1) <= 5 {
			return ErrConnectInProgress
		}
		running.Store(true)
		return nil
	}

	done := make(chan struct{})
	start := time.Now()
	go func() {
		kd.autoConnectLoop(ctx, tun, dial, running.Load, func() bool { return false })
		close(done)
	}()

	waitFor(t, 2*time.Second, running.Load, "the dial after the refusals succeeds")
	// Five refusals on the backoff would have cost 100+200+400+400+400 ms.
	require.Less(t, time.Since(start), 500*time.Millisecond, "refusals must not grow the backoff")
	require.Equal(t, int32(6), dials.Load())

	cancel()
	<-done
}

// TestStartAutoConnect_OneLoopThatAnnouncesItsEnd: a second arm while one
// runs starts no second loop, and when the loop ends with its context it
// says so and drops the armed flag, so the state line and a later re-arm see
// the truth. On 0.4.8 the desktop app's first disconnect ended the loop
// silently and the flag kept promising "will keep trying".
func TestStartAutoConnect_OneLoopThatAnnouncesItsEnd(t *testing.T) {
	var logs bytes.Buffer
	kd := newAutoConnectTestKD(t)
	kd.logger = testkit.Logger(&logs, slog.LevelDebug)
	kd.AutoConnectPeer = "dataset-box"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	require.NoError(t, kd.StartAutoConnect(ctx))
	require.NoError(t, kd.StartAutoConnect(ctx), "a second arm is a no-op, not an error")
	require.True(t, kd.AutoConnectArmed())

	cancel()
	waitFor(t, 2*time.Second, func() bool { return !kd.AutoConnectArmed() }, "the loop drops the armed flag when it ends")
	out := logs.String()
	require.Equal(t, 1, strings.Count(out, "Auto-connect armed"), "one loop per process")
	require.Contains(t, out, "Auto-connect already armed")
	require.Contains(t, out, "Auto-connect watchdog stopped")
}

// TestAutoConnectLoop_PausedUntilASessionExists: a person who cancelled the
// watchdog's dial has spoken. The loop does not redial until a session exists
// again, and then follows the next drop as before.
func TestAutoConnectLoop_PausedUntilASessionExists(t *testing.T) {
	kd := newBareKD()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dials atomic.Int32
	var running atomic.Bool
	dial := func() error {
		dials.Add(1)
		running.Store(true)
		return nil
	}
	kd.autoConnectArmed.Store(true)
	kd.PauseAutoConnect()
	require.True(t, kd.autoConnectPaused.Load())

	done := make(chan struct{})
	go func() {
		kd.autoConnectLoop(ctx, fastTuning, dial, running.Load, func() bool { return false })
		close(done)
	}()

	time.Sleep(30 * fastTuning.poll)
	require.Zero(t, dials.Load(), "paused: no dial without a session")

	// A manual connect made a session: the pause lifts, the drop is followed.
	running.Store(true)
	waitFor(t, 2*time.Second, func() bool { return !kd.autoConnectPaused.Load() }, "a session lifts the pause")
	running.Store(false)
	waitFor(t, 2*time.Second, func() bool { return dials.Load() == 1 }, "redial after the rearm grace")

	cancel()
	<-done
}

// TestSaveContact_OwnDeviceArmsAutoConnect: a device saved as the person's own
// (an invite answered or joined as "mine") arms the auto-connect watchdog when
// no peer is chosen and none is armed, as SetContactTrust does (the last three
// cases). A friend never arms it, a chosen peer is kept, and a friend paired
// again stays a friend. Before
// this, two own devices paired by an invite did not come back after either
// one restarted, until a person ran quick-connect (2026-12-13).
func TestSaveContact_OwnDeviceArmsAutoConnect(t *testing.T) {
	type armCase struct {
		name     string
		existing string // the trust of a contact saved before; "" for none
		trust    string // the trust the pairing saves
		chosen   string // AutoConnectPeer before the save
		wantPeer string // AutoConnectPeer after the save; "fp" is the paired device
		armed    bool
		viaTrust bool // a friend set to trust instead of a pairing (SetContactTrust)
	}
	cases := []armCase{
		{"own device paired by invite", "", identity.TrustMine, "", "fp", true, false},
		{"a friend never arms", "", identity.TrustFriend, "", "", false, false},
		{"a chosen peer is kept", "", identity.TrustMine, "dataset-box", "dataset-box", false, false},
		{"own device paired again", identity.TrustMine, identity.TrustMine, "", "fp", true, false},
		{"a friend paired as mine stays a friend", identity.TrustFriend, identity.TrustMine, "", "", false, false},
		{"a friend set to mine arms", "", identity.TrustMine, "", "fp", true, true},
		{"a contact set to friend does not arm", "", identity.TrustFriend, "", "", false, true},
		{"set to mine keeps a chosen peer", "", identity.TrustMine, "dataset-box", "dataset-box", false, true},
	}
	testkit.RunTable(t, cases, func(c armCase) string { return c.name }, func(t *testing.T, c armCase) error {
		// saveContact saves the book, so it needs a sealing key.
		dir := t.TempDir()
		key, err := identity.GenerateMasterKey()
		require.NoError(t, err)
		src, err := identity.NewMasterKeySource(identity.KeySourceOpts{ConfigDir: dir, ExternalMaster: key})
		require.NoError(t, err)
		ab, err := identity.LoadAddressBook(dir, src)
		require.NoError(t, err)
		require.NoError(t, ab.Add("dataset-box", peerCodeN(1)))
		kd := newBareKD()
		kd.AddressBook = ab
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		kd.parentCtx = ctx
		kd.AutoConnectPeer = c.chosen
		fp := peerCodeN(7)
		if c.existing != "" {
			require.NoError(t, kd.AddressBook.AddContact(identity.Contact{Fingerprint: fp, Trust: c.existing}))
		}
		if c.viaTrust {
			require.NoError(t, kd.AddressBook.AddContact(identity.Contact{Fingerprint: fp, Trust: identity.TrustFriend}))
			require.NoError(t, kd.SetContactTrust(fp, c.trust))
		} else {
			require.NoError(t, kd.saveContact(fp, "", "laptop", "", c.trust))
		}
		want := c.wantPeer
		if want == "fp" {
			want = fp
		}
		require.Equal(t, want, kd.AutoConnectPeer)
		require.Equal(t, c.armed, kd.AutoConnectArmed())
		cancel()
		waitFor(t, 2*time.Second, func() bool { return !kd.AutoConnectArmed() }, "the loop ends with its context")
		return nil
	})
}

// TestArmAutoConnectAtStart: at start, the configured peer wins; with none,
// the one own device saved is the target, so own devices paired on a build
// that never armed them come back after a restart. Two own devices, a
// blocked one, or only friends: nothing is guessed. A configured peer that is
// not saved is an error, as before.
func TestArmAutoConnectAtStart(t *testing.T) {
	mine := func(n byte) identity.Contact {
		return identity.Contact{Name: fmt.Sprintf("own-%d", n), Fingerprint: peerCodeN(n), Trust: identity.TrustMine}
	}
	friend := func(n byte) identity.Contact {
		return identity.Contact{Name: fmt.Sprintf("friend-%d", n), Fingerprint: peerCodeN(n), Trust: identity.TrustFriend}
	}
	blocked := mine(3)
	blocked.BlockedAt = time.Now()
	type startCase struct {
		name       string
		configured string
		contacts   []identity.Contact
		wantPeer   string
		armed      bool
		wantErr    bool
	}
	cases := []startCase{
		{"the configured peer wins", "friend-2", []identity.Contact{mine(1), friend(2)}, "friend-2", true, false},
		{"none configured: the one own device", "", []identity.Contact{mine(1), friend(2)}, peerCodeN(1), true, false},
		{"two own devices: no guess", "", []identity.Contact{mine(1), mine(4)}, "", false, false},
		{"a blocked own device does not count", "", []identity.Contact{blocked}, "", false, false},
		{"one own device next to a blocked one", "", []identity.Contact{mine(1), blocked}, peerCodeN(1), true, false},
		{"only friends: nothing", "", []identity.Contact{friend(2)}, "", false, false},
		{"a configured peer that is not saved", "nobody", []identity.Contact{mine(1)}, "nobody", false, true},
	}
	testkit.RunTable(t, cases, func(c startCase) string { return c.name }, func(t *testing.T, c startCase) error {
		ab, err := identity.LoadAddressBook(t.TempDir(), nil)
		require.NoError(t, err)
		for _, ct := range c.contacts {
			require.NoError(t, ab.AddContact(ct))
		}
		kd := newBareKD()
		kd.AddressBook = ab
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err = kd.ArmAutoConnectAtStart(ctx, c.configured)
		require.Equal(t, c.wantErr, err != nil, "error: %v", err)
		require.Equal(t, c.wantPeer, kd.AutoConnectPeer)
		require.Equal(t, c.armed, kd.AutoConnectArmed())
		cancel()
		waitFor(t, 2*time.Second, func() bool { return !kd.AutoConnectArmed() }, "the loop ends with its context")
		return nil
	})
}
