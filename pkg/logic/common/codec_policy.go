// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: The per-peer codec policy: derived from the caps the
// ABOUTME: handshake learned, handed to the handlers, reported by kd status.

package common

import (
	"github.com/KeibiSoft/KeibiDrop/pkg/codec"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// setCodecPolicy derives what this side may pack for the peer from the
// handshake's caps and kind and this side's switch. finishConnect calls it, and
// so does the reconnect, whose handshake refreshes the caps.
func (kd *KeibiDrop) setCodecPolicy() {
	kd.mu.Lock()
	s := kd.session
	kd.mu.Unlock()
	p := codec.Policy{}
	if s != nil {
		_, caps, _, kind := s.PeerInfo()
		p = codec.PolicyFor(caps, kind == session.KindPhone)
	}
	kd.codecPolicy.Store(&p)
}

// CodecPolicy is what the handlers pack for the connected peer: the zero
// policy, raw frames, before a connect and for a peer that decodes nothing.
func (kd *KeibiDrop) CodecPolicy() codec.Policy {
	if p := kd.codecPolicy.Load(); p != nil {
		return *p
	}
	return codec.Policy{}
}

// CompressionStatus is the compression line of kd status: the switch, what
// the peer decodes, and the governor's counters.
func (kd *KeibiDrop) CompressionStatus() map[string]any {
	p := kd.CodecPolicy()
	return map[string]any{
		"enabled":     codec.Enabled(),
		"peer_codecs": p.Peer.Names(),
		"peer_phone":  p.Phone,
		"stats":       codec.Default().Stats(),
	}
}
