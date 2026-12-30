// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: Busy, like a phone call: an answer or a knock during a session hears
// ABOUTME: busy, and the caller's connect ends at once instead of at its timeout.

package common

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/stretchr/testify/require"
)

// knockRelay is a relay with the knock route only. POST keeps one knock per
// token. GET returns the knocks for its tokens; with none, it answers {} at
// once for the first answerEmpty polls, then holds until a knock comes or the
// request ends. Every GET's tokens go to polls.
type knockRelay struct {
	srv         *httptest.Server
	mu          sync.Mutex
	knocks      map[string]string
	changed     chan struct{}
	answerEmpty int
	polls       chan []string
}

func newKnockRelay(t *testing.T) *knockRelay {
	t.Helper()
	r := &knockRelay{knocks: map[string]string{}, changed: make(chan struct{}), polls: make(chan []string, 16)}
	r.srv = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *knockRelay) serve(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/knock" {
		w.WriteHeader(http.StatusOK)
		return
	}
	bearer := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	if req.Method == http.MethodPost {
		var body struct {
			Blob string `json:"blob"`
		}
		_ = json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&body)
		r.mu.Lock()
		r.knocks[bearer] = body.Blob
		close(r.changed)
		r.changed = make(chan struct{})
		r.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		return
	}
	tokens := strings.Split(bearer, ",")
	r.polls <- tokens
	for {
		r.mu.Lock()
		out := map[string]map[string]string{}
		for _, t := range tokens {
			if b, ok := r.knocks[t]; ok {
				out[t] = map[string]string{"blob": b}
				delete(r.knocks, t)
			}
		}
		empty := len(out) == 0 && r.answerEmpty > 0
		if empty {
			r.answerEmpty--
		}
		changed := r.changed
		r.mu.Unlock()
		if len(out) > 0 || empty {
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		select {
		case <-changed:
		case <-req.Context().Done():
			return
		}
	}
}

// knock returns the intent of the knock waiting from one code to another.
func (r *knockRelay) knock(t *testing.T, from, to string) string {
	t.Helper()
	var blob string
	require.NoError(t, testkit.Poll(5*time.Second, time.Millisecond, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		blob = r.knocks[knockToken(t, from, to)]
		return blob != ""
	}, "a knock on the relay"))
	key, err := crypto.DeriveKnockKey(from, to)
	require.NoError(t, err)
	ct, err := base64.RawURLEncoding.DecodeString(blob)
	require.NoError(t, err)
	plain, err := crypto.Decrypt(key, ct)
	require.NoError(t, err)
	var k knockBlob
	require.NoError(t, json.Unmarshal(plain, &k))
	return k.Intent
}

func (r *knockRelay) nextPoll(t *testing.T, what string) []string {
	t.Helper()
	var tokens []string
	require.NoError(t, testkit.Within(5*time.Second, what, func() error {
		tokens = <-r.polls
		return nil
	}))
	return tokens
}

func knockToken(t *testing.T, from, to string) string {
	t.Helper()
	tok, err := crypto.DeriveKnockToken(from, to)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(tok)
}

var (
	codeAlice = peerCodeN(40)
	codeBob   = peerCodeN(50)
	codeCarol = peerCodeN(60)
	codeDan   = peerCodeN(70)
)

// busyKD is a device with its own code, saved contacts (name, code) and the
// relay.
func busyKD(t *testing.T, r *knockRelay, own string, contacts ...string) *KeibiDrop {
	t.Helper()
	dir := t.TempDir()
	key, err := identity.GenerateMasterKey()
	require.NoError(t, err)
	src, err := identity.NewMasterKeySource(identity.KeySourceOpts{ConfigDir: dir, ExternalMaster: key})
	require.NoError(t, err)
	ab, err := identity.LoadAddressBook(dir, src)
	require.NoError(t, err)
	for i := 0; i+1 < len(contacts); i += 2 {
		require.NoError(t, ab.Add(contacts[i], contacts[i+1]))
	}
	relay, err := url.Parse(r.srv.URL)
	require.NoError(t, err)
	kd := newBareKD()
	kd.Identity = &identity.DeviceIdentity{Fingerprint: own}
	kd.AddressBook = ab
	kd.RelayEndoint = relay
	kd.relayClient = r.srv.Client()
	kd.session = &session.Session{OwnFingerprint: own}
	return kd
}

// inSessionWith marks kd as running a session with peer, its link up.
func inSessionWith(kd *KeibiDrop, peer string) {
	kd.session.SetExpectedPeerFingerprint(peer)
	kd.running.Store(true)
}

// holdConnect starts a connect to peer that waits like a rendezvous until a
// cancel ends it, and returns its join once it is in flight.
func holdConnect(t *testing.T, kd *KeibiDrop, peer string) func() error {
	t.Helper()
	kd.session.SetExpectedPeerFingerprint(peer)
	join := testkit.Go(func() error {
		return kd.runConnect(originUser, func() error {
			<-kd.connectAbortDone()
			return ErrConnectCancelled
		})
	})
	require.NoError(t, testkit.Poll(5*time.Second, time.Millisecond, func() bool {
		kd.mu.Lock()
		defer kd.mu.Unlock()
		return kd.inflight != nil
	}, "the connect in flight"))
	return join
}

func TestBusy_InviteAnswerDuringASessionHearsBusy(t *testing.T) {
	for _, tc := range []struct {
		name, trust string
		saved       bool
	}{
		{"a friend: nothing saved before the person accepts", identity.TrustFriend, false},
		{"a device of mine over a link: saved at once", identity.TrustMine, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newKnockRelay(t)
			alice := busyKD(t, r, codeAlice, "Carol", codeCarol)
			inSessionWith(alice, codeCarol)

			st := &inviteState{id: "invite-1", trust: tc.trust, form: InviteFormLink}
			ans, err := alice.answerArrived(st, inviteBlob{Fingerprint: codeBob, Name: "Bob's phone"})
			require.NoError(t, err)
			require.False(t, ans.Auto, "nothing connects by itself during a session")

			require.Equal(t, IntentBusy, r.knock(t, codeAlice, codeBob))
			reqs := alice.Requests()
			require.Len(t, reqs, 1, "the card stays")
			require.Equal(t, codeBob, reqs[0].Fingerprint)
			require.Equal(t, tc.saved, alice.AddressBook.Lookup(codeBob) != nil)
			require.True(t, alice.IsRunning())
		})
	}
}

func TestBusy_KnockDuringASessionOrAConnectHearsBusy(t *testing.T) {
	t.Run("a session with another device", func(t *testing.T) {
		r := newKnockRelay(t)
		alice := busyKD(t, r, codeAlice, "Bob", codeBob, "Carol", codeCarol)
		inSessionWith(alice, codeCarol)
		alice.handleKnock(codeBob, knockBlob{Intent: IntentConnect, Name: "Bob"})
		require.Equal(t, IntentBusy, r.knock(t, codeAlice, codeBob))
		require.Len(t, alice.Requests(), 1, "the card stays")
	})
	t.Run("a connect to another device in flight", func(t *testing.T) {
		r := newKnockRelay(t)
		alice := busyKD(t, r, codeAlice, "Bob", codeBob, "Dan", codeDan)
		join := holdConnect(t, alice, codeDan)
		alice.handleKnock(codeBob, knockBlob{Intent: IntentSend, Name: "Bob", Files: &KnockFiles{Count: 1}, SentAt: time.Now().Unix()})
		require.Equal(t, IntentBusy, r.knock(t, codeAlice, codeBob))
		alice.CancelPendingConnect()
		require.ErrorIs(t, join(), ErrConnectCancelled)
	})
}

// A knock from a contact blocked or removed a moment ago stays refused during
// a session: no card and no busy word, which would tell that device this one
// is here and busy.
func TestBusy_RefusedKnockDuringASessionStaysSilent(t *testing.T) {
	for _, tc := range []struct {
		name string
		drop func(kd *KeibiDrop) error
	}{
		{"blocked", func(kd *KeibiDrop) error { return kd.SetContactBlocked(codeBob, true) }},
		{"removed", func(kd *KeibiDrop) error { return kd.AddressBook.Remove(codeBob) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newKnockRelay(t)
			alice := busyKD(t, r, codeAlice, "Bob", codeBob, "Carol", codeCarol, "Dan", codeDan)
			inSessionWith(alice, codeCarol)
			require.NoError(t, tc.drop(alice))

			alice.handleKnock(codeBob, knockBlob{Intent: IntentConnect, Name: "Bob"})
			require.Empty(t, alice.Requests(), "a card for a refused knock")

			// A friend's knock in the same session hears busy; Bob heard nothing.
			alice.handleKnock(codeDan, knockBlob{Intent: IntentConnect, Name: "Dan"})
			require.Equal(t, IntentBusy, r.knock(t, codeAlice, codeDan))
			r.mu.Lock()
			_, told := r.knocks[knockToken(t, codeAlice, codeBob)]
			r.mu.Unlock()
			require.False(t, told, "a busy word to a refused device")
		})
	}
}

func TestBusy_WordEndsTheCallAtOnce(t *testing.T) {
	r := newKnockRelay(t)
	alice := busyKD(t, r, codeAlice)
	bob := busyKD(t, r, codeBob, "Alice", codeAlice)
	defer bob.beginCall(codeAlice)()
	held := holdConnect(t, bob, codeAlice)
	call := testkit.Go(func() error { return bob.connectToContactNoKnock(codeAlice) })

	require.NoError(t, alice.postKnock(codeBob, IntentBusy, nil))
	ok, got := bob.pollKnocks(t.Context())
	require.True(t, ok)
	require.Equal(t, 1, got)

	err := testkit.Within(5*time.Second, "the call after the busy word", func() error {
		err := call()
		require.ErrorIs(t, err, ErrFriendBusy)
		require.EqualError(t, err, "Alice is connected with someone else right now. Try again later.")
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, held(), ErrConnectCancelled)
	require.ErrorIs(t, bob.connectToContactNoKnock(codeAlice), ErrFriendBusy, "a connect after the word")
}

func TestBusy_WordFromADeviceNotCalledChangesNothing(t *testing.T) {
	r := newKnockRelay(t)
	alice := busyKD(t, r, codeAlice)
	bob := busyKD(t, r, codeBob, "Alice", codeAlice, "Dan", codeDan)
	defer bob.beginCall(codeDan)()
	held := holdConnect(t, bob, codeDan)

	require.NoError(t, alice.postKnock(codeBob, IntentBusy, nil))
	ok, got := bob.pollKnocks(t.Context())
	require.True(t, ok)
	require.Equal(t, 1, got)

	bob.mu.Lock()
	p := bob.inflight
	bob.mu.Unlock()
	require.NotNil(t, p, "the connect to Dan ended")
	require.NoError(t, p.abortCtx.Err(), "the connect to Dan was cancelled")
	require.NoError(t, bob.callBusy(codeDan))
	require.NoError(t, bob.callBusy(codeAlice))
	bob.CancelPendingConnect()
	require.ErrorIs(t, held(), ErrConnectCancelled)
}

// Calls to Alice and Dan wait and the connect in flight is Dan's. Alice's
// busy word marks the call to Alice only: the connect to Dan goes on.
func TestBusy_WordFromOneCalledDeviceLeavesTheConnectToAnother(t *testing.T) {
	r := newKnockRelay(t)
	alice := busyKD(t, r, codeAlice)
	bob := busyKD(t, r, codeBob, "Alice", codeAlice, "Dan", codeDan)
	defer bob.beginCall(codeAlice)()
	defer bob.beginCall(codeDan)()
	held := holdConnect(t, bob, codeDan)

	require.NoError(t, alice.postKnock(codeBob, IntentBusy, nil))
	ok, got := bob.pollKnocks(t.Context())
	require.True(t, ok)
	require.Equal(t, 1, got)

	require.ErrorIs(t, bob.callBusy(codeAlice), ErrFriendBusy)
	require.NoError(t, bob.callBusy(codeDan))
	bob.mu.Lock()
	p := bob.inflight
	bob.mu.Unlock()
	require.NotNil(t, p, "the connect to Dan ended")
	require.NoError(t, p.abortCtx.Err(), "the connect to Dan was cancelled")
	bob.CancelPendingConnect()
	require.ErrorIs(t, held(), ErrConnectCancelled)
}

// The busy word can land after connectToContactNoKnock's first check and
// before the connect takes its slot. beginConnect then returns the busy error
// and starts nothing, so the call does not wait for the connect's timeout.
func TestBusy_WordBeforeTheSlotStartsNoConnect(t *testing.T) {
	r := newKnockRelay(t)
	alice := busyKD(t, r, codeAlice)
	bob := busyKD(t, r, codeBob, "Alice", codeAlice)
	defer bob.beginCall(codeAlice)()
	bob.session.SetExpectedPeerFingerprint(codeAlice)

	require.NoError(t, alice.postKnock(codeBob, IntentBusy, nil))
	ok, got := bob.pollKnocks(t.Context())
	require.True(t, ok)
	require.Equal(t, 1, got)

	p, joined, err := bob.beginConnect(originUser)
	if p != nil {
		bob.endConnect(p, nil)
	}
	require.ErrorIs(t, err, ErrFriendBusy)
	require.False(t, joined)
	require.Nil(t, p, "a connect started after the busy word")
}

// A person can cancel before the connect has started, while the answer or the
// knock is still on its way. The connect started anyway: it only looked at a
// cancel that came after its own start.
func TestCancel_BeforeTheConnectStartsNoConnect(t *testing.T) {
	bob := busyKD(t, newKnockRelay(t), codeBob, "Alice", codeAlice)
	end := bob.beginCall(codeAlice)
	bob.session.SetExpectedPeerFingerprint(codeAlice)
	bob.NotifyDisconnect()

	require.ErrorIs(t, bob.connectToContactNoKnock(codeAlice), ErrConnectCancelled)
	p, _, err := bob.beginConnect(originUser)
	if p != nil {
		bob.endConnect(p, nil)
	}
	require.ErrorIs(t, err, ErrConnectCancelled)

	end()
	defer bob.beginCall(codeAlice)()
	require.NoError(t, bob.callBusy(codeAlice), "the next call starts clean")
}

// The side that joins looked for the friend for one minute, the side that creates
// waits ten. A friend who accepts after two minutes must find both.
func TestWaitForFriend_TheSideThatJoinsWaitsToo(t *testing.T) {
	testkit.Swap(t, relayFastRetryDelay, time.Millisecond)
	testkit.Swap(t, relayRetryDelay, time.Millisecond)
	testkit.Swap(t, relaySlowRetryDelay, time.Millisecond)
	for name, call := range map[string]func(bob *KeibiDrop) error{
		"a contact": func(bob *KeibiDrop) error { return bob.ConnectToContact(codeAlice) },
		"an invite": func(bob *KeibiDrop) error {
			return bob.inviteAnswer(&inviteState{
				id: "invite-1", key: make([]byte, 32), form: InviteFormLink, trust: identity.TrustFriend,
				joined: true, peer: inviteBlob{Fingerprint: codeAlice, Name: "Alice"},
			})
		},
		"a long code": func(bob *KeibiDrop) error {
			bob.session.SetExpectedPeerFingerprint(codeAlice)
			return bob.ConnectAndWait()
		},
	} {
		t.Run(name, func(t *testing.T) {
			var looks atomic.Int32
			var ended atomic.Bool
			bob := busyKD(t, newKnockRelay(t), codeBob, "Alice", codeAlice) // the larger code joins
			keys, _ := rendezvousPair(t)
			bob.ctx, bob.session.OwnKeys = t.Context(), keys.OwnKeys
			relayedBy(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/fetch" {
					looks.Add(1)
					http.NotFound(w, r)
				}
			})(bob)
			done := testkit.Go(func() error { defer ended.Store(true); return call(bob) })
			testkit.Eventually(t, 10*time.Second, time.Millisecond, func() bool { return looks.Load() > 90 || ended.Load() },
				"looks for the friend in a third minute")
			if ended.Load() {
				t.Fatalf("the call gave up after %d looks: %v", looks.Load(), done())
			}
			bob.NotifyDisconnect()
			require.ErrorIs(t, testkit.Within(5*time.Second, "the cancelled call", done), ErrConnectCancelled)
		})
	}
}

// The relay keeps a friend's room for ten minutes. The next connect in that time
// found the room and nobody in it, and that ended the wait after a minute too.
func TestWaitForFriend_TriesAgainOnlyWhileNobodyIsThere(t *testing.T) {
	_, joiner := rendezvousPair(t)
	leg, silent := net.Pipe() // a bridge leg nobody joins
	defer leg.Close()
	defer silent.Close()
	empty := session.PerformInboundHandshakeWait(joiner, leg, 20*time.Millisecond)
	require.Error(t, empty)

	answers := []error{
		fmt.Errorf("%w after 34 attempts", ErrPeerNotOnRelay),
		fmt.Errorf("bridge inbound handshake: %w", empty),
		nil,
	}
	tries := 0
	require.NoError(t, waitForFriend(func() error { tries++; return answers[tries-1] }))
	require.Equal(t, len(answers), tries)

	for _, final := range []error{ErrConnectCancelled, ErrFriendBusy, ErrFingerprintMismatch, ErrServerAtCapacity} {
		tries = 0
		require.ErrorIs(t, waitForFriend(func() error { tries++; return final }), final)
		require.Equal(t, 1, tries, "%v", final)
	}
}

// Both people pressed Connect on each other. Each device calls the other, so the
// connection comes up and there is nothing to ask.
func TestKnock_FromTheFriendThisDeviceCallsAsksNobody(t *testing.T) {
	bob := busyKD(t, newKnockRelay(t), codeBob, "Alice", codeAlice)
	end := bob.beginCall(codeAlice)
	knock := knockBlob{Intent: IntentConnect, SentAt: time.Now().Unix()}
	bob.handleKnock(codeAlice, knock)
	require.Empty(t, bob.Requests())
	end()
	bob.handleKnock(codeAlice, knock)
	require.Len(t, bob.Requests(), 1, "a friend this device does not call asks")
}

// A connect that is refused before it starts leaves no waiting words. The side
// that creates the room said them before it had the slot, nothing took them back,
// and the window went on waiting for the friend.
func TestCancel_ARefusedConnectLeavesNoWaitingWords(t *testing.T) {
	for _, pair := range [][2]string{{codeAlice, codeBob}, {codeBob, codeAlice}} { // one creates, one joins
		kd := busyKD(t, newKnockRelay(t), pair[0], "Friend", pair[1])
		defer kd.beginCall(pair[1])()
		kd.session.SetExpectedPeerFingerprint(pair[1])
		kd.cancelCalls()

		require.ErrorIs(t, kd.Connect(), ErrConnectCancelled)
		require.Equal(t, StateIdle, kd.SessionState().State)
	}
}

// A connect parked in Accept, which no cancel reaches, ends when the busy word
// comes, and the call returns the busy error well before its timeout. The
// deadline that ended the wait is gone before the next connect's Accept.
func TestBusy_WordEndsAConnectParkedInAccept(t *testing.T) {
	r := newKnockRelay(t)
	alice := busyKD(t, r, codeAlice)
	bob := busyKD(t, r, codeBob, "Alice", codeAlice)
	ln, addr := newTestInbound(t, sniffWait, maxParkAge)
	bob.listener = ln
	endCall := bob.beginCall(codeAlice)
	defer endCall()

	bob.session.SetExpectedPeerFingerprint(codeAlice)
	parked := make(chan struct{})
	held := testkit.Go(func() error {
		return bob.runConnect(originUser, func() error {
			close(parked)
			_, err := ln.Accept()
			return err
		})
	})
	require.NoError(t, testkit.Within(5*time.Second, "the connect in flight", func() error {
		<-parked
		return nil
	}))
	call := testkit.Go(func() error { return bob.connectToContactNoKnock(codeAlice) })

	require.NoError(t, alice.postKnock(codeBob, IntentBusy, nil))
	ok, got := bob.pollKnocks(t.Context())
	require.True(t, ok)
	require.Equal(t, 1, got)

	require.NoError(t, testkit.Within(5*time.Second, "the call after the busy word", func() error {
		if err := call(); !errors.Is(err, ErrFriendBusy) {
			return fmt.Errorf("the call returned %v, want the busy word", err)
		}
		return nil
	}))
	require.NoError(t, testkit.Within(5*time.Second, "the connect parked in Accept", func() error {
		if err := held(); !errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("the connect returned %v, want the listener's deadline", err)
		}
		return nil
	}))

	require.NoError(t, testkit.Poll(5*time.Second, time.Millisecond, func() bool {
		ln.mu.Lock()
		defer ln.mu.Unlock()
		return ln.deadline.IsZero()
	}, "the deadline cleared once the connect returned"))
	endCall()
	next := testkit.Go(func() error {
		return bob.runConnect(originUser, func() error {
			c, err := ln.Accept()
			if err == nil {
				_ = c.Close()
			}
			return err
		})
	})
	dialAndWrite(t, addr, handshakeHello)
	require.NoError(t, testkit.Within(5*time.Second, "the next connect's Accept", next))
}

// A cancel or a busy word can come in the moment between the dial and the wait for
// the friend's connection. The wait then set its own deadline over it and stayed.
// And a person who cancels during the wait does not hold the slot for its 15 s.
func TestBoundAccept_ACancelEndsIt(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("just before the accept: %v", before), func(t *testing.T) {
			ln, _ := newTestInbound(t, sniffWait, maxParkAge)
			kd := busyKD(t, newKnockRelay(t), codeBob, "Alice", codeAlice)
			dialed, goOn := make(chan struct{}), make(chan struct{})
			held := testkit.Go(func() error {
				return kd.runConnect(originUser, func() error {
					close(dialed)
					<-goOn
					release := kd.boundAccept(ln, time.Hour)
					defer release()
					_, err := ln.Accept()
					return err
				})
			})
			<-dialed
			if before {
				kd.NotifyDisconnect()
				close(goOn)
			} else {
				close(goOn)
				testkit.Eventually(t, 5*time.Second, time.Millisecond, func() bool {
					ln.mu.Lock()
					defer ln.mu.Unlock()
					return !ln.deadline.IsZero()
				}, "the accept")
				kd.NotifyDisconnect()
			}
			require.NoError(t, testkit.Within(5*time.Second, "the cancelled accept", func() error {
				require.ErrorIs(t, held(), os.ErrDeadlineExceeded)
				return nil
			}))
			ln.mu.Lock()
			defer ln.mu.Unlock()
			require.True(t, ln.deadline.IsZero(), "the listener is free for the next connect")
		})
	}
}

func TestBusy_WordDuringASessionChangesNothing(t *testing.T) {
	r := newKnockRelay(t)
	alice := busyKD(t, r, codeAlice)
	bob := busyKD(t, r, codeBob, "Alice", codeAlice, "Carol", codeCarol)
	for _, peer := range []string{codeCarol, codeAlice} {
		inSessionWith(bob, peer)
		end := bob.beginCall(codeAlice)
		require.NoError(t, alice.postKnock(codeBob, IntentBusy, nil))
		ok, got := bob.pollKnocks(t.Context())
		require.True(t, ok)
		require.Equal(t, 1, got)
		require.NoError(t, bob.callBusy(codeAlice), "session with %s", identity.ShortCode(peer))
		require.True(t, bob.IsRunning())
		require.Equal(t, peer, bob.connectedPeer())
		end()
	}
}

// The knock poll in flight did not carry a contact saved a moment ago, so a
// busy word from it waited for the next poll, up to a tick. The save now polls
// for that contact and leaves the poll in flight alone.
func TestBusy_KnockPollCarriesAContactSavedAMomentAgo(t *testing.T) {
	r := newKnockRelay(t)
	bob := busyKD(t, r, codeBob, "Carol", codeCarol)
	ctx, cancel := context.WithCancel(t.Context())
	bob.parentCtx = ctx
	bob.presenceArmed.Store(true) // the tick below is the heartbeat's
	done := testkit.Go(func() error { bob.pollKnocksTick(ctx); return nil })
	defer func() { cancel(); _ = done() }()

	first := r.nextPoll(t, "the first knock poll")
	require.Equal(t, []string{knockToken(t, codeCarol, codeBob)}, first)

	require.NoError(t, bob.saveContact(codeAlice, "", "Alice", "", identity.TrustFriend))
	second := r.nextPoll(t, "a knock poll after the save")
	require.Equal(t, []string{knockToken(t, codeAlice, codeBob)}, second)

	// Both polls hold: a knock from either contact arrives.
	carol := busyKD(t, r, codeCarol)
	require.NoError(t, carol.postKnock(codeBob, IntentConnect, nil))
	require.NoError(t, testkit.Poll(5*time.Second, time.Millisecond, func() bool {
		return len(bob.Requests()) == 1
	}, "Carol's knock through the first poll"))
}

// While a call waits, the poll goes again as soon as one ends.
func TestBusy_KnockPollGoesAgainWhileACallWaits(t *testing.T) {
	r := newKnockRelay(t)
	bob := busyKD(t, r, codeBob, "Alice", codeAlice)

	r.answerEmpty = 1
	require.NoError(t, testkit.Within(5*time.Second, "a tick with no call", func() error {
		bob.pollKnocksTick(t.Context())
		return nil
	}))
	r.nextPoll(t, "the poll of a tick with no call")
	require.Empty(t, r.polls, "a second poll with no call waiting")

	defer bob.beginCall(codeAlice)()
	r.mu.Lock()
	r.answerEmpty = 1
	r.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	done := testkit.Go(func() error { bob.pollKnocksTick(ctx); return nil })
	defer func() { cancel(); _ = done() }()
	r.nextPoll(t, "the first poll while a call waits")
	r.nextPoll(t, "the next poll while a call waits")
}
