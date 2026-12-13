// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Pins the rtc family's derivation (separation, direction), the sealed message shape
// ABOUTME: and the signaling client against the relay stub, including the relay without the route.

package rtc

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"golang.org/x/crypto/hkdf"
)

const (
	fpA = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	fpB = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
)

func TestDeriveSeparationAndDirection(t *testing.T) {
	tokAB, err := DeriveToken(fpA, fpB)
	if err != nil {
		t.Fatal(err)
	}
	keyAB, _ := DeriveKey(fpA, fpB)
	tokBA, _ := DeriveToken(fpB, fpA)
	keyBA, _ := DeriveKey(fpB, fpA)
	if len(tokAB) != 32 || len(keyAB) != 32 {
		t.Fatalf("32 bytes expected, got %d and %d", len(tokAB), len(keyAB))
	}
	if string(tokAB) == string(keyAB) {
		t.Fatal("the token and the key must differ (two labels over one secret)")
	}
	if string(tokAB) == string(tokBA) || string(keyAB) == string(keyBA) {
		t.Fatal("a direction must have its own token and key")
	}
	// The construction is crypto.deriveKeyInternal's: HKDF-SHA512, no salt,
	// the label as info, over SHA-512(sender ":" receiver).
	ikm := sha512.Sum512([]byte(fpA + ":" + fpB))
	want := make([]byte, 32)
	_, _ = io.ReadFull(hkdf.New(sha512.New, ikm[:], nil, []byte(TokenLabel)), want)
	if hex.EncodeToString(want) != hex.EncodeToString(tokAB) {
		t.Fatal("the token is not the relay-object family's derivation")
	}
	if _, err := DeriveToken("", fpB); err == nil {
		t.Fatal("an empty fingerprint must refuse")
	}
	// The bearer the relay sees is 43 characters: base64url of 32 bytes.
	if n := len(base64.RawURLEncoding.EncodeToString(tokAB)); n != 43 {
		t.Fatalf("bearer length %d, want 43", n)
	}
}

func TestSealOpen(t *testing.T) {
	key, _ := DeriveKey(fpA, fpB)
	other, _ := DeriveKey(fpB, fpA)
	mid := "0"
	blob, err := Seal(key, Signal{ID: "att1", SDP: "v=0", Candidate: &Candidate{Candidate: "candidate:1 1 udp 1 127.0.0.1 5000 typ host", SDPMid: &mid}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(key, blob)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "att1" || got.SDP != "v=0" || got.Candidate == nil || *got.Candidate.SDPMid != "0" || got.Nonce == "" || got.SentAt == 0 {
		t.Fatalf("round trip lost a field: %+v", got)
	}
	if _, err := Open(other, blob); !errors.Is(err, ErrBlob) {
		t.Fatalf("the other direction's key must not open the blob, got %v", err)
	}
	if _, err := Open(key, "not-base64!"); !errors.Is(err, ErrBlob) {
		t.Fatalf("a malformed blob must be ErrBlob, got %v", err)
	}
	// Two seals of one signal differ: a fresh nonce each time.
	blob2, _ := Seal(key, Signal{ID: "att1", SDP: "v=0"})
	if blob2 == blob {
		t.Fatal("two seals must not be byte-identical")
	}
}

func TestSignalerAgainstTheRelayShape(t *testing.T) {
	relay := newRelayStub(300 * time.Millisecond)
	defer relay.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	a, err := NewSignaler(client, relay.URL()+"/", fpA, fpB)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewSignaler(client, relay.URL(), fpB, fpA)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Empty queue: a 204 after the hold, no error, no messages.
	start := time.Now()
	msgs, err := b.Poll(ctx, 0)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("empty poll: %v %d", err, len(msgs))
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatal("the poll did not hold")
	}

	seq1, err := a.Post(ctx, RoleOffer, Signal{ID: "x", SDP: "offer"})
	if err != nil {
		t.Fatal(err)
	}
	seq2, err := a.Post(ctx, RoleICE, Signal{ID: "x", Candidate: &Candidate{Candidate: "c"}})
	if err != nil {
		t.Fatal(err)
	}
	if seq2 <= seq1 {
		t.Fatalf("seqs must rise: %d then %d", seq1, seq2)
	}
	// B reads A's queue, in order, and opens both.
	msgs, err = b.Poll(ctx, 0)
	if err != nil || len(msgs) != 2 || msgs[0].Role != RoleOffer || msgs[1].Role != RoleICE || msgs[0].Signal.SDP != "offer" {
		t.Fatalf("poll: %v %+v", err, msgs)
	}
	// A cursor past the offer returns the candidate only.
	msgs, err = b.Poll(ctx, seq1)
	if err != nil || len(msgs) != 1 || msgs[0].Seq != seq2 {
		t.Fatalf("cursor poll: %v %+v", err, msgs)
	}
	// A reads nothing of its own queue: the directions are separate tokens.
	msgs, err = a.Poll(ctx, 0)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("own queue: %v %d", err, len(msgs))
	}
	// A blob under the wrong key (posted by hand under A's token) is skipped,
	// not fatal.
	wrong, _ := Seal([]byte("0123456789abcdef0123456789abcdef"), Signal{ID: "y", SDP: "junk"})
	req, _ := http.NewRequest(http.MethodPost, relay.URL()+"/rtc", stringsReader(`{"role":"offer","blob":"`+wrong+`"}`))
	req.Header.Set("Authorization", "Bearer "+a.postToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("hand post: %v %v", err, resp)
	}
	resp.Body.Close()
	msgs, err = b.Poll(ctx, seq2)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("a blob that does not open must be skipped: %v %+v", err, msgs)
	}

	// A relay without the route.
	relay.Route = false
	if _, err := a.Post(ctx, RoleOffer, Signal{ID: "x", SDP: "offer"}); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("404 must be ErrNoRoute, got %v", err)
	}
	if _, err := b.Poll(ctx, 0); !errors.Is(err, ErrNoRoute) {
		t.Fatalf("404 must be ErrNoRoute, got %v", err)
	}
}

func TestAwaitOfferSkipsStaleAndKeepsTheCursor(t *testing.T) {
	relay := newRelayStub(200 * time.Millisecond)
	defer relay.Close()
	a, _ := NewSignaler(nil, relay.URL(), fpA, fpB)
	b, _ := NewSignaler(nil, relay.URL(), fpB, fpA)
	ctx := context.Background()
	// A stale offer (from an attempt that gave up) and a candidate before the
	// live one.
	_, _ = a.Post(ctx, RoleOffer, Signal{ID: "old", SDP: "v=0", SentAt: time.Now().Add(-OfferMaxAge - time.Minute).Unix()})
	_, _ = a.Post(ctx, RoleICE, Signal{ID: "old", Candidate: &Candidate{Candidate: "c"}})
	live, _ := a.Post(ctx, RoleOffer, Signal{ID: "new", SDP: "v=1"})
	got, cursor, err := AwaitOffer(ctx, b, 0)
	if err != nil || got == nil || got.Signal.ID != "new" || cursor != live {
		t.Fatalf("await: %v %+v cursor=%d live=%d", err, got, cursor, live)
	}
	// Nothing new: a bounded wait returns no offer and the same cursor.
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	got, cursor2, err := AwaitOffer(short, b, cursor)
	if err != nil || got != nil || cursor2 != cursor {
		t.Fatalf("bounded await: %v %+v %d", err, got, cursor2)
	}
}
