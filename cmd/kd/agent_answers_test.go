// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: What kd answers an agent: masked token codes, and a clear code
// ABOUTME: with a hint for kd add of a folder.

package main

import (
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/logic/common"
	"github.com/KeibiSoft/KeibiDrop/pkg/tokens"
	"github.com/stretchr/testify/require"
)

// kd tokens list and balance go into agent transcripts and logs: they show
// each code masked. Only kd tokens codes prints the full code.
func TestTokens_ListAndBalanceMaskTheCode(t *testing.T) {
	kd := newTestKD(t)
	var seed [32]byte
	_, err := rand.Read(seed[:])
	require.NoError(t, err)
	code := tokens.EncodeCode(seed, 100)
	_, err = kd.Wallet().Add(code)
	require.NoError(t, err)

	out := func(args ...string) string {
		resp := dispatchTest(kd, "tokens", args...)
		require.True(t, resp.OK, "tokens %v: %s", args, resp.Error)
		b, err := json.Marshal(resp)
		require.NoError(t, err)
		return string(b)
	}
	for _, sub := range []string{"list", "balance"} {
		got := out(sub)
		require.NotContains(t, got, code[5:], "tokens %s printed the spendable code", sub)
		require.Contains(t, got, common.MaskTokenCode(code), "tokens %s lost the masked code", sub)
	}
	got := out("codes")
	require.Contains(t, got, code)
	require.True(t, strings.Contains(got, "like cash"), "tokens codes must carry the warning")
}

// kd add of a folder answered "is a directory" with code internal.
func TestAdd_FolderIsAnInvalidArgumentWithAHint(t *testing.T) {
	kd := newTestKD(t)
	resp := dispatchTest(kd, "add", t.TempDir())
	require.False(t, resp.OK)
	require.Equal(t, codeInvalidArgument, resp.Code)
	require.Contains(t, resp.Error, "Teleport")
}
