// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: One-sided pairing: one person makes an invite,
// ABOUTME: the other opens it, nobody pastes a second code; the relay sees blobs.

package tests

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/stretchr/testify/require"
)

// pairingPeer is one persistent device in a pairing test: its engine, the
// events it raised, and its Run goroutine.
type pairingPeer struct {
	kd     *common.KeibiDrop
	name   string
	events chan string
}

// pairingWorld is a relay and the devices on it.
type pairingWorld struct {
	t      *testing.T
	ctx    context.Context
	cancel context.CancelFunc
	relay  *MockRelay
	peers  []*pairingPeer
	runs   []func() error // joins of the peers' Run goroutines
	ports  int
}

func newPairingWorld(t *testing.T, timeout time.Duration) *pairingWorld {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	relay := NewMockRelay()
	relay.Hold = 3 * time.Second
	w := &pairingWorld{t: t, ctx: ctx, cancel: cancel, relay: relay}
	t.Cleanup(func() {
		cancel()
		for _, p := range w.peers {
			p.kd.StopConnectionResilience()
			p.kd.Shutdown()
		}
		_ = testkit.Within(10*time.Second, "peer Run goroutines", func() error {
			for _, run := range w.runs {
				_ = run()
			}
			return nil
		})
		relay.Close()
	})
	return w
}

// device adds a persistent device with a display name. Nothing is exchanged.
func (w *pairingWorld) device(name string) *pairingPeer {
	return w.deviceWith(name, false)
}

// deviceWith is device with a Teleport mount (a FUSE driver must be present;
// one mounted device per test process, as the harness notes).
func (w *pairingWorld) deviceWith(name string, fuse bool) *pairingPeer {
	w.t.Helper()
	return w.newDevice(name, fuse, w.t.TempDir())
}

// deviceIn is device with its identity in configDir, so a second call with
// the same folder is the same device after a restart.
func (w *pairingWorld) deviceIn(name, configDir string) *pairingPeer {
	w.t.Helper()
	return w.newDevice(name, false, configDir)
}

func (w *pairingWorld) newDevice(name string, fuse bool, configDir string) *pairingPeer {
	w.t.Helper()
	require := require.New(w.t)
	relayURL, err := url.Parse(w.relay.URL())
	require.NoError(err)
	logger := testkit.StdoutLogger(slog.LevelWarn)
	// Each device takes a slice of the peer port range of its own.
	base := 26100 + w.ports*150
	w.ports++
	inPort := getFreePortInRange(w.t, base, base+69)
	outPort := getFreePortInRange(w.t, base+70, base+139)
	mount := w.t.TempDir()
	if fuse && runtime.GOOS == "windows" {
		mount = `L:\`
	}
	kd, err := common.NewKeibiDropWithIP(w.ctx, logger.With("peer", name),
		fuse, relayURL, inPort, outPort, mount, w.t.TempDir(), false, true, "::1")
	require.NoError(err)
	if fuse {
		w.t.Cleanup(func() {
			if kd.FS != nil {
				kd.FS.Unmount()
			}
			forceUnmount(mount)
			waitForUnmount(mount, 5*time.Second)
		})
	}
	require.NoError(kd.EnablePersistentIdentity(configDir, common.EnableOpts{}))
	require.NoError(kd.SetName(name))
	p := &pairingPeer{kd: kd, name: name, events: make(chan string, 64)}
	kd.OnEvent = func(e string) {
		select {
		case p.events <- e:
		default:
		}
	}
	w.runs = append(w.runs, testkit.Go(func() error { kd.Run(); return nil }))
	w.peers = append(w.peers, p)
	return p
}

func (p *pairingPeer) fp() string {
	fp, _ := p.kd.ExportFingerprint()
	return fp
}

// waitEvent returns the first event with the prefix, within the timeout.
func (p *pairingPeer) waitEvent(t *testing.T, prefix string, timeout time.Duration) string {
	t.Helper()
	var got string
	if err := testkit.Within(timeout, fmt.Sprintf("%s: a %q event", p.name, prefix), func() error {
		for got == "" {
			if e := <-p.events; strings.HasPrefix(e, prefix) {
				got = e
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

func waitRunning(t *testing.T, timeout time.Duration, peers ...*pairingPeer) {
	t.Helper()
	WaitForCondition(t, timeout, 100*time.Millisecond, func() bool {
		for _, p := range peers {
			if !p.kd.IsRunning() {
				return false
			}
		}
		return true
	}, "waiting for the pair to be running")
}

// TestInvite_OneSidedPairing: Alice makes a link, Bob opens it. Only Bob ever
// types (pastes) anything; Alice sees "Bob's phone wants to connect", accepts,
// and both are connected and saved as each other's contact.
func TestInvite_OneSidedPairing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	t.Run("a friend over a link prompts the inviter", func(t *testing.T) {
		w := newPairingWorld(t, 120*time.Second)
		alice := w.device("Alice's laptop")
		bob := w.device("Bob's phone")

		inv, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(inv.Link, "https://keibidrop.com/join.html#i="), inv.Link)
		require.Equal(t, inv.Link, inv.QR)
		require.Len(t, alice.kd.OpenInvites(), 1)

		// Bob opens the link. The card names Alice with her safety words.
		offer, err := bob.kd.InviteJoin(inv.Link)
		require.NoError(t, err)
		require.Equal(t, alice.fp(), offer.Fingerprint)
		require.Equal(t, "Alice's laptop", offer.Name)
		require.Equal(t, common.SafetyWordsString(alice.fp()), offer.SafetyWords)
		require.Equal(t, identity.TrustFriend, offer.Trust)
		require.False(t, offer.FullCode)
		require.Contains(t, offer.Caps, "invite1")

		// Alice waits for the answer; Bob presses Connect.
		var ans *common.InviteAnswer
		await := testkit.Go(func() (err error) { ans, err = alice.kd.InviteAwait(w.ctx); return err })
		bobDone := testkit.Go(func() error { return bob.kd.AcceptRequest(offer.Fingerprint) })

		require.NoError(t, await())
		require.Equal(t, bob.fp(), ans.Fingerprint)
		require.Equal(t, "Bob's phone", ans.Name)
		require.False(t, ans.Auto, "a friend prompts")
		e := alice.waitEvent(t, "connect_request:", 10*time.Second)
		require.Equal(t, "connect_request:"+bob.fp()+":Bob's phone", e)
		require.Empty(t, alice.kd.OpenInvites(), "an answered invite is closed")

		require.NoError(t, alice.kd.AcceptRequest(bob.fp()))
		waitRunning(t, 60*time.Second, alice, bob)
		require.NoError(t, bobDone())

		// Both saved each other: the label is the name they sent, the trust the
		// invite's.
		ca := alice.kd.AddressBook.Lookup(bob.fp())
		require.NotNil(t, ca)
		require.Equal(t, "Bob's phone", ca.TheirName)
		require.Equal(t, "Bob's phone", ca.Label())
		require.Equal(t, identity.TrustFriend, ca.Trust)
		cb := bob.kd.AddressBook.Lookup(alice.fp())
		require.NotNil(t, cb)
		require.Equal(t, "Alice's laptop", cb.TheirName)
		require.Equal(t, identity.TrustFriend, cb.Trust)

		// The handshake carried the names too.
		_, _, peerName, _ := alice.kd.PeerProtocol()
		require.Equal(t, "Bob's phone", peerName)
		require.EqualValues(t, 1, w.relay.InviteAnswers())
	})

	t.Run("a device of mine over a link connects by itself", func(t *testing.T) {
		w := newPairingWorld(t, 120*time.Second)
		laptop := w.device("Laptop")
		desk := w.device("Desk")

		inv, err := laptop.kd.InviteCreate("qr", identity.TrustMine)
		require.NoError(t, err)
		require.Equal(t, common.InviteFormLink, inv.Form, "the QR is the link")

		answerCh := make(chan *common.InviteAnswer, 1)
		go func() {
			ans, _ := laptop.kd.InviteAwait(w.ctx)
			answerCh <- ans
		}()
		offer, err := desk.kd.InviteJoin(inv.QR)
		require.NoError(t, err)
		require.Equal(t, identity.TrustMine, offer.Trust, "the card shows what the invite asks for")
		// The person on the desk says the laptop is their own device.
		go func() { _ = desk.kd.AcceptInvite(offer.Fingerprint, true) }()

		ans := <-answerCh
		require.NotNil(t, ans)
		require.True(t, ans.Auto, "a device of mine over a link needs no prompt")
		waitRunning(t, 60*time.Second, laptop, desk)
		require.Equal(t, identity.TrustMine, laptop.kd.AddressBook.Lookup(desk.fp()).Trust)
		require.Equal(t, identity.TrustMine, desk.kd.AddressBook.Lookup(laptop.fp()).Trust)
		select {
		case e := <-laptop.events:
			require.False(t, strings.HasPrefix(e, "connect_request:"), "no prompt for a device of mine, got %q", e)
		default:
		}
	})

	t.Run("an invite that asks for mine leaves the inviter a friend unless the person says so", func(t *testing.T) {
		w := newPairingWorld(t, 120*time.Second)
		laptop := w.device("Laptop")
		stranger := w.device("Stranger")

		inv, err := laptop.kd.InviteCreate(common.InviteFormLink, identity.TrustMine)
		require.NoError(t, err)
		go func() { _, _ = laptop.kd.InviteAwait(w.ctx) }()
		offer, err := stranger.kd.InviteJoin(inv.Link)
		require.NoError(t, err)
		require.Equal(t, identity.TrustMine, offer.Trust, "the card shows what the invite asks for")
		go func() { _ = stranger.kd.AcceptRequest(offer.Fingerprint) }()

		waitRunning(t, 60*time.Second, laptop, stranger)
		c := stranger.kd.AddressBook.Lookup(laptop.fp())
		require.NotNil(t, c)
		require.Equal(t, identity.TrustFriend, c.Trust, "an invite alone never makes the inviter one of my own devices")
	})

	t.Run("a typed code always prompts, even for a device of mine", func(t *testing.T) {
		w := newPairingWorld(t, 120*time.Second)
		laptop := w.device("Laptop")
		phone := w.device("Phone")

		inv, err := laptop.kd.InviteCreate(common.InviteFormCode, identity.TrustMine)
		require.NoError(t, err)
		require.Regexp(t, `^[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}$`, inv.Code, "Crockford base32, two groups of four")
		require.Equal(t, "", inv.Link, "a typed code has no link")

		answerCh := make(chan *common.InviteAnswer, 1)
		go func() {
			ans, _ := laptop.kd.InviteAwait(w.ctx)
			answerCh <- ans
		}()
		// Typed as a person types it: lower case, no dash.
		typed := strings.ToLower(strings.ReplaceAll(inv.Code, "-", ""))
		offer, err := phone.kd.InviteJoin(typed)
		require.NoError(t, err)
		require.Equal(t, laptop.fp(), offer.Fingerprint)
		go func() { _ = phone.kd.AcceptRequest(offer.Fingerprint) }()

		ans := <-answerCh
		require.NotNil(t, ans)
		require.False(t, ans.Auto, "a typed code prompts")
		require.Equal(t, common.InviteFormCode, ans.Form)
		laptop.waitEvent(t, "connect_request:", 10*time.Second)
		require.NoError(t, laptop.kd.AcceptRequest(phone.fp()))
		waitRunning(t, 60*time.Second, laptop, phone)
	})
}

// TestInvite_SurvivesRestart: the open invites are kept in the identity folder
// and restored at the next start, and the answer to a link made before the
// restart still arrives. An answered invite leaves nothing on disk.
func TestInvite_SurvivesRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 120*time.Second)
	home := t.TempDir()
	alice := w.deviceIn("Alice's laptop", home)
	bob := w.device("Bob's phone")

	link, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)
	code, err := alice.kd.InviteCreate(common.InviteFormCode, identity.TrustMine)
	require.NoError(t, err)
	require.Len(t, alice.kd.OpenInvites(), 2)
	require.FileExists(t, filepath.Join(home, "invites.enc"), "the open invites are on disk")

	// The app restarts: a new engine on the same folder.
	aliceFP := alice.fp()
	alice.kd.Shutdown()
	again := w.deviceIn("Alice's laptop", home)
	require.Equal(t, aliceFP, again.fp(), "the same identity")
	open := again.kd.OpenInviteList()
	require.Len(t, open, 2, "both invites came back")
	// The typed code expires first (ten minutes), the link after seven days.
	require.Equal(t, code.ID, open[0].ID)
	require.Equal(t, code.Code, open[0].Code)
	require.Equal(t, common.InviteFormCode, open[0].Form)
	require.Equal(t, identity.TrustMine, open[0].Trust)
	require.Equal(t, link.ID, open[1].ID)
	require.Equal(t, link.Link, open[1].Link)
	require.Equal(t, link.QR, open[1].QR)
	require.Equal(t, link.Web, open[1].Web)
	require.Equal(t, identity.TrustFriend, open[1].Trust)
	require.WithinDuration(t, link.ExpiresAt, open[1].ExpiresAt, time.Second)

	// Bob opens the link made before the restart; the new engine takes the
	// answer.
	var ans *common.InviteAnswer
	await := testkit.Go(func() (err error) { ans, err = again.kd.InviteAwait(w.ctx); return err })
	offer, err := bob.kd.InviteJoin(link.Link)
	require.NoError(t, err)
	require.Equal(t, aliceFP, offer.Fingerprint)
	bobDone := testkit.Go(func() error { return bob.kd.AcceptRequest(offer.Fingerprint) })

	require.NoError(t, await())
	require.Equal(t, bob.fp(), ans.Fingerprint)
	again.waitEvent(t, "connect_request:", 10*time.Second)
	require.NoError(t, again.kd.AcceptRequest(bob.fp()))
	waitRunning(t, 60*time.Second, again, bob)
	require.NoError(t, bobDone())

	// The answer closed its own invite only: the code still waits, on disk too.
	require.Equal(t, []string{code.ID}, again.kd.OpenInvites())
	require.FileExists(t, filepath.Join(home, "invites.enc"), "the code still waits")
}

// TestInvite_SecondAnswerRefused: an invite is single use. Once Bob answered,
// Carol's open of the same link is refused, and so is a second answer.
func TestInvite_SecondAnswerRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 90*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")
	carol := w.device("Carol")

	inv, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
	require.NoError(t, err)

	offer, err := bob.kd.InviteJoin(inv.Link)
	require.NoError(t, err)
	// Bob answers (and starts a connect that waits for Alice; she never accepts
	// here).
	go func() { _ = bob.kd.AcceptRequest(offer.Fingerprint) }()
	WaitForCondition(t, 10*time.Second, 50*time.Millisecond, func() bool { return w.relay.InviteAnswers() == 1 },
		"waiting for Bob's answer on the relay")

	_, err = carol.kd.InviteJoin(inv.Link)
	require.ErrorIs(t, err, common.ErrInviteUsed, "the relay answers 409 once an invite is answered")

	// A second answer posted by hand is refused the same way.
	id, key, err := common.InviteKeysFor(inv.Link)
	require.NoError(t, err)
	ct, err := kbc.Encrypt(key, []byte(`{"fingerprint":"x"}`))
	require.NoError(t, err)
	body, _ := json.Marshal(map[string]string{"blob": base64.RawURLEncoding.EncodeToString(ct)})
	req, _ := http.NewRequest(http.MethodPost, w.relay.URL()+"/invite/answer", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString(id))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusConflict, resp.StatusCode)

	// The inviter reads Bob's answer, not Carol's attempt.
	ctx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
	defer cancel()
	ans, err := alice.kd.InviteAwait(ctx)
	require.NoError(t, err)
	require.Equal(t, bob.fp(), ans.Fingerprint)
	// And the answer is gone from the relay: a second read is 410, so a
	// second InviteAwait on a fresh invite id would start clean.
	require.Empty(t, alice.kd.OpenInvites())
}

// TestInvite_FingerprintMismatchRefused: a blob whose keys do not hash to its
// code is refused on both sides, and nothing is saved or dialed.
func TestInvite_FingerprintMismatchRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 60*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")

	ownKeysOf := func(p *pairingPeer) map[string]string {
		pk, err := p.kd.Identity.Keys.ExportPubKeysAsMap()
		require.NoError(t, err)
		return pk
	}
	post := func(path, bearer string, blob []byte, ttl int) int {
		payload := map[string]any{"blob": base64.RawURLEncoding.EncodeToString(blob)}
		if ttl > 0 {
			payload["ttl_s"] = ttl
		}
		body, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, w.relay.URL()+path, strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}

	t.Run("the inviter refuses a forged answer", func(t *testing.T) {
		inv, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustMine)
		require.NoError(t, err)
		id, key, err := common.InviteKeysFor(inv.Secret)
		require.NoError(t, err)
		// Bob's keys under a code that is not theirs.
		forged, _ := json.Marshal(map[string]any{
			"fingerprint": alice.fp(), "public_keys": ownKeysOf(bob), "name": "Mallory", "version": 2, "nonce": "x",
		})
		ct, err := kbc.Encrypt(key, forged)
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, post("/invite/answer", base64.RawURLEncoding.EncodeToString(id), ct, 0))

		ctx, cancel := context.WithTimeout(w.ctx, 20*time.Second)
		defer cancel()
		_, err = alice.kd.InviteAwait(ctx)
		require.ErrorIs(t, err, common.ErrFingerprintMismatch)
		require.Nil(t, alice.kd.AddressBook.Lookup(bob.fp()), "nothing saved")
		require.Empty(t, alice.kd.Requests(), "nothing to accept")
		require.False(t, alice.kd.IsRunning())
	})

	t.Run("the joiner refuses a forged invite", func(t *testing.T) {
		secret := make([]byte, 16)
		for i := range secret {
			secret[i] = byte(i + 1)
		}
		link := common.InviteLinkFor(base64.RawURLEncoding.EncodeToString(secret)).Page
		id, key, err := common.InviteKeysFor(link)
		require.NoError(t, err)
		forged, _ := json.Marshal(map[string]any{
			"fingerprint": bob.fp(), "public_keys": ownKeysOf(alice), "name": "Mallory", "version": 2, "nonce": "x",
		})
		ct, err := kbc.Encrypt(key, forged)
		require.NoError(t, err)
		require.Equal(t, http.StatusCreated, post("/invite", base64.RawURLEncoding.EncodeToString(id), ct, 600))

		_, err = bob.kd.InviteJoin(link)
		require.ErrorIs(t, err, common.ErrFingerprintMismatch)
		require.Empty(t, bob.kd.Requests())
		pfp, _ := bob.kd.GetPeerFingerprint()
		require.Equal(t, "", pfp, "nothing registered to dial")
	})

	t.Run("your own invite is not a friend", func(t *testing.T) {
		inv, err := alice.kd.InviteCreate(common.InviteFormLink, identity.TrustFriend)
		require.NoError(t, err)
		_, err = alice.kd.InviteJoin(inv.Link)
		require.ErrorIs(t, err, common.ErrOwnCode)
		_, err = alice.kd.InviteJoin("https://keibidrop.com/join.html#" + alice.fp())
		require.ErrorIs(t, err, common.ErrOwnCode)
	})

	t.Run("what is not an invite says so", func(t *testing.T) {
		_, err := bob.kd.InviteJoin("hello")
		require.ErrorIs(t, err, common.ErrNotAnInvite)
		_, err = bob.kd.InviteJoin("https://keibidrop.com/join.html#i=" + strings.Repeat("A", 22))
		require.ErrorIs(t, err, common.ErrInviteExpired, "a well-formed secret nobody posted")
	})
}

// TestInvite_FullCodeLinkStillWorks: the two-sided flow of 0.5.x is untouched.
// A full-code link opens as before, and both sides still register each other.
func TestInvite_FullCodeLinkStillWorks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping in short mode")
	}
	w := newPairingWorld(t, 90*time.Second)
	alice := w.device("Alice")
	bob := w.device("Bob")

	for _, in := range []string{
		"https://keibidrop.com/join.html#" + alice.fp(),
		"https://web.keibidrop.com/#" + alice.fp(),
		"kd://join/" + alice.fp(),
		"  " + alice.fp() + "\n",
	} {
		got := common.ParsePeerInput(in)
		require.Equal(t, common.PeerInputFullCode, got.Kind, in)
		require.Equal(t, alice.fp(), got.Value)
	}
	require.Equal(t, common.PeerInputLink, common.ParsePeerInput("https://keibidrop.com/join.html#i="+strings.Repeat("A", 22)).Kind)
	require.Equal(t, common.PeerInputTyped, common.ParsePeerInput("k7f3-q9zd").Kind)
	require.Equal(t, "K7F3Q9ZD", common.ParsePeerInput("k7f3-q9zd").Value)
	require.Equal(t, common.PeerInputUnknown, common.ParsePeerInput("not a code").Kind)

	offer, err := bob.kd.InviteJoin("https://keibidrop.com/join.html#" + alice.fp())
	require.NoError(t, err)
	require.True(t, offer.FullCode, "a full code: the old two-sided flow")
	require.Equal(t, common.SafetyWordsString(alice.fp()), offer.SafetyWords)
	pfp, _ := bob.kd.GetPeerFingerprint()
	require.Equal(t, alice.fp(), pfp, "registered, as AddPeerFingerprint did")

	// The other side still has to add Bob's code, as in 0.5.x.
	require.NoError(t, alice.kd.AddPeerFingerprint(bob.fp()))
	aliceDone := testkit.Go(alice.kd.Connect)
	bobDone := testkit.Go(bob.kd.Connect)
	waitRunning(t, 60*time.Second, alice, bob)
	require.NoError(t, aliceDone())
	require.NoError(t, bobDone())
	require.Zero(t, w.relay.InviteAnswers(), "no invite object was needed")
}
