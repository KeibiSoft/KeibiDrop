//go:build cgo

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
)

// An answer names what it answers. With nothing of that name waiting, the
// answer does nothing and says so: it never falls through to another request
// or to the offer waiting now.
func TestAnswer_NothingOfThatNameWaits(t *testing.T) {
	k := &common.KeibiDrop{}
	for _, accept := range []bool{true, false} {
		if res, _ := answerOffer(k, "o1", accept); res != answerNotWaiting {
			t.Errorf("answerOffer(o1, %v) = %d, want %d", accept, res, answerNotWaiting)
		}
		if res, _ := answerOffer(k, "", accept); res != answerNotWaiting {
			t.Errorf("answerOffer(\"\", %v) = %d, want %d", accept, res, answerNotWaiting)
		}
		if res, _ := answerRequest(k, "friend-code", accept); res != answerNotWaiting {
			t.Errorf("answerRequest(friend-code, %v) = %d, want %d", accept, res, answerNotWaiting)
		}
		if res, _ := answerRequest(k, "", accept); res != answerNotWaiting {
			t.Errorf("answerRequest(\"\", %v) = %d, want %d", accept, res, answerNotWaiting)
		}
	}
}

// With one device's request waiting, an answer with no code or with another
// device's code does nothing and the request stays. The engine's answer for
// an empty code takes the oldest request, so this check is the bridge's.
func TestAnswer_OnlyTheNamedRequest(t *testing.T) {
	testkit.Run(t, func() error {
		k, friend, err := engineWithAKnock(t)
		if err != nil {
			return err
		}
		other := testCode(9)
		for _, accept := range []bool{false, true} {
			for _, fp := range []string{"", other} {
				if res, _ := answerRequest(k, fp, accept); res != answerNotWaiting {
					return fmt.Errorf("answerRequest(%q, %v) = %d, want %d", fp, accept, res, answerNotWaiting)
				}
				if reqs := k.Requests(); len(reqs) != 1 || reqs[0].Fingerprint != friend {
					return fmt.Errorf("after answerRequest(%q, %v) the requests are %v, want the friend's", fp, accept, reqs)
				}
			}
		}
		if res, err := answerRequest(k, friend, false); res != answerDone || err != nil {
			return fmt.Errorf("answerRequest(friend, false) = %d, %v, want %d", res, err, answerDone)
		}
		if reqs := k.Requests(); len(reqs) != 0 {
			return fmt.Errorf("the friend's request stays after its decline: %v", reqs)
		}
		return nil
	})
}

// testCode returns a peer code that differs per seed.
func testCode(seed byte) string {
	raw := make([]byte, 64)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// engineWithAKnock returns an engine with one request waiting: a saved
// friend's knock to connect, which a scripted relay hands to the knock poll
// the save starts. Call it inside a testkit.Run body.
func engineWithAKnock(t *testing.T) (*common.KeibiDrop, string, error) {
	own, friend := testCode(1), testCode(2)
	tok := testkit.Must(crypto.DeriveKnockToken(friend, own))
	key := testkit.Must(crypto.DeriveKnockKey(friend, own))
	plain := testkit.Must(json.Marshal(map[string]any{
		"intent": common.IntentConnect, "name": "Friend", "sent_at": time.Now().Unix(), "nonce": "n",
	}))
	token := base64.RawURLEncoding.EncodeToString(tok)
	blob := base64.RawURLEncoding.EncodeToString(testkit.Must(crypto.Encrypt(key, plain)))

	var once sync.Once
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/knock" || !strings.Contains(r.Header.Get("Authorization"), token) {
			w.WriteHeader(http.StatusOK)
			return
		}
		out := map[string]map[string]string{}
		once.Do(func() { out[token] = map[string]string{"blob": blob} })
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(relay.Close)

	k := testkit.Must(common.NewKeibiDropWithIP(t.Context(), testkit.DiscardLogger(), false,
		testkit.Must(url.Parse(relay.URL)), 0, 0, "", t.TempDir(), false, false, "::1"))
	dir := t.TempDir()
	src := testkit.Must(identity.NewMasterKeySource(identity.KeySourceOpts{
		ConfigDir: dir, ExternalMaster: testkit.Must(identity.GenerateMasterKey()),
	}))
	ab := testkit.Must(identity.LoadAddressBook(dir, src))
	if err := ab.Add("Friend", friend); err != nil {
		return nil, "", err
	}
	k.Identity = &identity.DeviceIdentity{Fingerprint: own}
	k.AddressBook = ab
	k.ContactAdded()
	err := testkit.Poll(5*time.Second, time.Millisecond, func() bool {
		return len(k.Requests()) == 1
	}, "the friend's knock as a request")
	return k, friend, err
}
