//go:build bench

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package transport

import (
	"testing"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// The handshake checks the peer's keys against the code it expects. The local
// mode marker "TOFU" is not a code: a peer checked against it is refused.
func TestVerifyFP_RefusesTheTOFUMarker(t *testing.T) {
	id, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peer, err := kbc.ParsePeerKeys(map[string][]byte{
		"x25519": id.keys.X25519Public.Bytes(),
		"mlkem":  id.keys.MlKemPublic.Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyFP(peer, id.Fingerprint()); err != nil {
		t.Fatalf("the peer's own code refused: %v", err)
	}
	if err := verifyFP(peer, "TOFU"); err == nil {
		t.Fatal("a peer checked against the TOFU marker was accepted")
	}
}
