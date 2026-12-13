// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/stretchr/testify/require"
)

// An invite record rebuilds the invite in both forms from its secret. A record
// that does not decode is refused; an unknown trust reads as a friend.
func TestInviteRecordRebuildsTheInvite(t *testing.T) {
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	linkSecret := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, inviteLinkSecretLen))

	st, err := inviteStateFrom(inviteRecord{Kind: PeerInputLink, Secret: linkSecret, Trust: identity.TrustMine, ExpiresAt: exp})
	require.NoError(t, err)
	inv := inviteFromState(st)
	require.Equal(t, InviteFormLink, inv.Form)
	require.Equal(t, identity.TrustMine, inv.Trust)
	require.Equal(t, linkSecret, inv.Secret)
	require.Equal(t, "https://keibidrop.com/join.html#i="+linkSecret, inv.Link)
	require.Equal(t, inv.Link, inv.QR)
	require.NotEmpty(t, inv.Web)
	require.NotEmpty(t, inv.App)
	require.Empty(t, inv.Code)
	id, key, err := InviteKeysFor(inv.Link)
	require.NoError(t, err)
	require.Equal(t, base64.RawURLEncoding.EncodeToString(id), inv.ID)
	require.Equal(t, key, st.key)
	require.Equal(t, exp, inv.ExpiresAt)

	st, err = inviteStateFrom(inviteRecord{Kind: PeerInputTyped, Secret: "RG173412", Trust: "nonsense", ExpiresAt: exp})
	require.NoError(t, err)
	inv = inviteFromState(st)
	require.Equal(t, InviteFormCode, inv.Form)
	require.Equal(t, identity.TrustFriend, inv.Trust, "an unknown trust reads as a friend")
	require.Equal(t, "RG17-3412", inv.Code)
	require.Equal(t, inv.Code, inv.Secret)
	require.Empty(t, inv.Link)
	id, key, err = InviteKeysFor("rg17-3412")
	require.NoError(t, err)
	require.Equal(t, base64.RawURLEncoding.EncodeToString(id), inv.ID)
	require.Equal(t, key, st.key)

	_, err = inviteStateFrom(inviteRecord{Kind: PeerInputTyped, Secret: "ZZ", ExpiresAt: exp})
	require.Error(t, err, "a short code does not decode")
	_, err = inviteStateFrom(inviteRecord{Kind: PeerInputLink, Secret: "not-base64!", ExpiresAt: exp})
	require.Error(t, err, "a bad link secret does not decode")
	_, err = inviteStateFrom(inviteRecord{Kind: PeerInputFullCode, Secret: linkSecret, ExpiresAt: exp})
	require.Error(t, err, "a full code is not an invite")
}

// The invites file: what one engine saves, another on the same folder loads,
// expired records are dropped and the file rewritten, and the file goes when
// the last invite does. No relay is involved: the states are built directly.
func TestInvitesFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	master, err := crypto.RandomBytes(32)
	require.NoError(t, err)
	src, err := identity.NewMasterKeySource(identity.KeySourceOpts{ExternalMaster: master})
	require.NoError(t, err)
	engine := func() *KeibiDrop {
		return newBareKD(func(kd *KeibiDrop) {
			kd.identityConfig = dir
			kd.identitySrc = src
		})
	}
	path := filepath.Join(dir, invitesFile)
	live := time.Now().Add(time.Hour)
	link, err := inviteStateFrom(inviteRecord{Kind: PeerInputLink, Secret: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, inviteLinkSecretLen)), Trust: identity.TrustFriend, ExpiresAt: live})
	require.NoError(t, err)
	code, err := inviteStateFrom(inviteRecord{Kind: PeerInputTyped, Secret: "K7F3Q9ZD", Trust: identity.TrustMine, ExpiresAt: live.Add(-50 * time.Minute)})
	require.NoError(t, err)
	gone, err := inviteStateFrom(inviteRecord{Kind: PeerInputTyped, Secret: "ABCD2345", Trust: identity.TrustMine, ExpiresAt: time.Now().Add(-time.Minute)})
	require.NoError(t, err)
	joined := &inviteState{id: "joined", joined: true, in: PeerInput{Kind: PeerInputLink, Value: "x"}, expiresAt: live}

	first := engine()
	first.invites = map[string]*inviteState{link.id: link, code.id: code, gone.id: gone, joined.id: joined}
	first.saveInvites()
	require.FileExists(t, path)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "K7F3Q9ZD", "the secrets are sealed, not on disk in the clear")
	require.True(t, identity.IsV1Envelope(raw))

	second := engine()
	second.loadInvites()
	open := second.OpenInviteList()
	require.Len(t, open, 2, "the expired invite and the joined one are not kept")
	require.Equal(t, code.id, open[0].ID, "the one that expires first comes first")
	require.Equal(t, "K7F3-Q9ZD", open[0].Code)
	require.Equal(t, identity.TrustMine, open[0].Trust)
	require.Equal(t, link.id, open[1].ID)
	require.Equal(t, inviteFromState(link).Link, open[1].Link)
	require.WithinDuration(t, live, open[1].ExpiresAt, time.Second)
	require.ElementsMatch(t, []string{code.id, link.id}, second.OpenInvites())

	// A record that expired on disk is dropped at load and the file rewritten
	// without it: a third engine reads two records, not three.
	first.invites = map[string]*inviteState{gone.id: gone, link.id: link}
	first.saveInvites()
	third := engine()
	third.loadInvites()
	require.Equal(t, []string{link.id}, third.OpenInvites())

	// Cancelling the last open invite removes the file.
	third.InviteCancel(link.id)
	require.Empty(t, third.OpenInviteList())
	require.NoFileExists(t, path)

	// Without an identity folder nothing is written and nothing read.
	bare := newBareKD()
	bare.invites = map[string]*inviteState{link.id: link}
	bare.saveInvites()
	bare.loadInvites()
	require.NoFileExists(t, path)
}
