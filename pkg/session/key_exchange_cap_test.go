// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The Local mode key message is read before any authentication, so its
// ABOUTME: decoder stops at 64 KiB; real messages decode as before.

package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDecodeKeyExchange_RefusesAnOversizedMessage(t *testing.T) {
	huge := `{"public_keys":{"x25519":"` + strings.Repeat("A", MaxKeyExchangeBytes) + `"},"port":26431}`
	var msg keyExchangeMessage
	err := DecodeKeyExchange(strings.NewReader(huge), &msg)
	if !errors.Is(err, ErrKeyExchangeTooLarge) {
		t.Fatalf("a %d-byte key message: err = %v, want ErrKeyExchangeTooLarge", len(huge), err)
	}
}

func TestDecodeKeyExchange_ReadsRealAndNearLimitMessages(t *testing.T) {
	real := keyExchangeMessage{PublicKeys: map[string]string{"x25519": "eDI1NTE5", "mlkem": "bWxrZW0="}, Port: 26431}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(real); err != nil {
		t.Fatal(err)
	}
	var got keyExchangeMessage
	if err := DecodeKeyExchange(&buf, &got); err != nil || got.Port != 26431 || got.PublicKeys["mlkem"] != "bWxrZW0=" {
		t.Fatalf("real message: %+v, %v", got, err)
	}

	pad := MaxKeyExchangeBytes - 200
	near := `{"public_keys":{"x25519":"` + strings.Repeat("B", pad) + `"},"port":1}`
	var n keyExchangeMessage
	if err := DecodeKeyExchange(strings.NewReader(near), &n); err != nil || len(n.PublicKeys["x25519"]) != pad {
		t.Fatalf("a %d-byte message under the cap: %v", len(near), err)
	}
}
