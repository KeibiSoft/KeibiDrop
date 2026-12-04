// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package crypto

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// DeriveConnKey gives the same key for the same inputs and a different key when any input
// changes: the salt, the label, the direction or the session key.
func TestDeriveConnKeySeparatesEveryInput(t *testing.T) {
	sk := bytes.Repeat([]byte{1}, KeySize)
	salt := bytes.Repeat([]byte{2}, ConnSaltSize)

	base, err := DeriveConnKey(sk, salt, LabelLaneConn, 0x4F555442)
	require.NoError(t, err)
	require.Len(t, base, KeySize)
	again, err := DeriveConnKey(sk, salt, LabelLaneConn, 0x4F555442)
	require.NoError(t, err)
	require.Equal(t, base, again, "deterministic, so both ends derive the same key")
	require.NotEqual(t, sk, base, "never the session key itself")

	salt2 := bytes.Repeat([]byte{3}, ConnSaltSize)
	sk2 := bytes.Repeat([]byte{4}, KeySize)
	for name, other := range map[string]func() ([]byte, error){
		"salt":        func() ([]byte, error) { return DeriveConnKey(sk, salt2, LabelLaneConn, 0x4F555442) },
		"label":       func() ([]byte, error) { return DeriveConnKey(sk, salt, LabelAcceptorWrite, 0x4F555442) },
		"direction":   func() ([]byte, error) { return DeriveConnKey(sk, salt, LabelLaneConn, 0x494E4244) },
		"session key": func() ([]byte, error) { return DeriveConnKey(sk2, salt, LabelLaneConn, 0x4F555442) },
	} {
		k, err := other()
		require.NoError(t, err, name)
		require.NotEqual(t, base, k, "a different %s must give a different key", name)
	}
}

func TestDeriveConnKeyRefusesBadInput(t *testing.T) {
	sk := bytes.Repeat([]byte{1}, KeySize)
	salt := bytes.Repeat([]byte{2}, ConnSaltSize)
	_, err := DeriveConnKey(sk[:16], salt, LabelLaneConn, 1)
	require.Error(t, err, "short session key")
	_, err = DeriveConnKey(sk, salt[:16], LabelLaneConn, 1)
	require.Error(t, err, "short salt")
	_, err = DeriveConnKey(sk, nil, LabelLaneConn, 1)
	require.Error(t, err, "no salt")
	_, err = DeriveConnKey(sk, salt, "", 1)
	require.Error(t, err, "no label")
}
