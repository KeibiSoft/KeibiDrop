// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package session

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"io"
	"log/slog"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/KeibiSoft/KeibiDrop/pkg/config"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// Protocol versions, sent as "version" in the handshake and the registration. A
// peer that names a cipher but no version is 1 (0.5.x); 2 adds name, kind and
// caps. Versions are additive: a higher one is read, never refused.
const (
	ProtocolVersion1 = 1
	ProtocolVersion2 = 2
	// ProtocolVersion is what this build sends.
	ProtocolVersion = ProtocolVersion2
)

// Capability strings, sent in "caps", read with Session.PeerHas. A version-1
// handshake binds none of them into the key derivation, so a stripped cap costs
// only its feature; a version-2 handshake (CapHS2) binds the whole message, caps
// included. A cap that changes the keys or the ratchet must be bound.
const (
	CapNames   = "names"   // name and kind are sent and read
	CapInvite1 = "invite1" // one-sided invites on the relay
	CapKnock1  = "knock1"  // knock and trusted-device auto-accept
	CapSend1   = "send1"   // transfer offers, the send flow
	CapRTC     = "rtc"     // WebRTC leg for a browser peer
	// CapSalt1: the acceptor of a handshaken conn and both sides of a QUIC lane conn salt
	// the key they write with (conn_salt.go). It changes a key, yet it is not bound: a
	// binding needs both ends to know it, and an older acceptor does not. A friend that once
	// proved it salts is pinned, and a later handshake of theirs without the cap is refused.
	CapSalt1 = "salt1"
	// CapLaneShare1: this side's QUIC listener takes every stream of a connection as a
	// lane of its own, so the friend can open its next lane on a connection that is
	// already warm (transport.MigratableConn.OpenLane). It changes no key.
	CapLaneShare1 = "laneshare1"
	// CapHS2: this side takes the version-2 handshake (handshake_v2.go): a one-time X25519
	// key per seed wrap, and the dialer's whole message bound into the keys. A dialer
	// sends it only to a friend known to take it, from its registration or an earlier
	// handshake; every other friend gets version 1.
	// The string is "hs2c": version 2 with the key confirmation. The "hs2" of 24a24e0 sent no
	// confirmation and never shipped; a build that still says "hs2" gets version 1 from this one.
	CapHS2 = "hs2c"
)

// Device kinds carried in "kind". Anything else decodes as unknown (empty).
const (
	KindDesktop  = "desktop"
	KindPhone    = "phone"
	KindNAS      = "nas"
	KindBrowser  = "browser"
	KindHeadless = "headless"
)

// Bounds applied to the peer's self-description on receipt. The handshake is
// capped at 64 KiB, so without these a stranger could hand the UI a screenful.
const (
	MaxPeerNameLen = 64 // runes
	maxPeerCaps    = 32
	maxCapLen      = 32
)

// ownCaps is what this build advertises. A feature adds its cap with
// AdvertiseCap once it is wired, so a cap is never a promise. A capability
// belongs to the binary, not to a session.
var (
	capsMu  sync.Mutex
	ownCaps = map[string]struct{}{CapNames: {}, CapSalt1: {}, CapHS2: {}}
)

// AdvertiseCap adds a capability to every handshake and registration sent from
// now on. Idempotent. Called once by the package that implements the feature.
func AdvertiseCap(c string) {
	c = strings.TrimSpace(c)
	if c == "" {
		return
	}
	capsMu.Lock()
	ownCaps[c] = struct{}{}
	capsMu.Unlock()
}

// WithdrawCap removes a capability from every handshake and registration sent
// from now on. A feature that is switched off calls it, so that a friend does
// not send what this side no longer asks for.
func WithdrawCap(c string) {
	capsMu.Lock()
	delete(ownCaps, strings.TrimSpace(c))
	capsMu.Unlock()
}

// OwnCaps returns the capabilities this build advertises, sorted so the wire
// form is stable.
func OwnCaps() []string {
	capsMu.Lock()
	out := make([]string, 0, len(ownCaps))
	for c := range ownCaps {
		out = append(out, c)
	}
	capsMu.Unlock()
	sort.Strings(out)
	return out
}

// ErrPeerTooOld is returned when the peer's flight carries no committed cipher,
// as from every build before 0.5.0. The text is a sentence the UI shows.
//
//nolint:staticcheck // ST1005: user-facing sentence, shown as is.
var ErrPeerTooOld = errors.New("Your friend's KeibiDrop is older than 0.5.0; ask them to update.")

// ErrUnknownCipher is returned when the peer committed a suite this build
// cannot run. No key derived here would read its flight, so fail at the
// handshake, not at the first encrypted byte.
var ErrUnknownCipher = errors.New("peer committed a cipher suite this build does not support")

// Inbound handshake bounds. Two phases, because a silent peer and a slow peer deserve
// different budgets: a connect-and-hold never speaks, so rejecting it fast keeps an accept
// window usable for real peers, while a peer that is already talking gets room to finish.
// Vars, not consts, so tests can shrink them.
var (
	firstByteTimeout        = seam.New(3 * time.Second)
	inboundHandshakeTimeout = seam.New(30 * time.Second)
)

// DirectDialTimeout bounds a direct dial to the peer's listener. A joiner whose
// inbound is blocked cannot tell the creator so from inside a direct handshake, so
// the creator pays this in full before it takes the bridge. The joiner's bridge
// window is sized from it; see joinBridgeWait in pkg/logic/common.
const DirectDialTimeout = 15 * time.Second

// mixedLegAck is the one byte each side writes on a direct leg whose joiner said
// MixedLegs, before either upgrades to the encrypted transport: the creator after it
// read the handshake, the joiner after it read the creator's byte. The handshake
// itself is one message with nothing coming back, so a joiner cannot tell a leg the
// creator took from a TCP connect that landed in an idle listen backlog (a creator
// inside its reconnect loop accepts nothing), and a creator cannot tell a live
// joiner from a dial that sat in that backlog for minutes and was closed long ago.
// Either kept as the only leg hangs the session. Gated on the flag on both sides,
// so an older peer never sees or waits for a byte.
const mixedLegAck = 0x4B

// mixedAckTimeout bounds each side's wait for the other's byte. A live peer answers
// within a round trip; silence is treated as a failed dial or a failed accept.
var mixedAckTimeout = seam.New(5 * time.Second)

// ReverseLegHello opens a local-mode joiner's second dial when the creator
// cannot dial back; the creator runs its outbound handshake on it. The sniff
// tells its five bytes from a handshake (zero length byte) and a key exchange.
var ReverseLegHello = [5]byte{'K', 'D', 'R', 'L', '1'}

// RoleSwapHello opens a local-mode creator's dial to a joiner that cannot reach
// it: the key exchange runs on it and the sides swap roles. Sniffed like
// ReverseLegHello.
var RoleSwapHello = [5]byte{'K', 'D', 'S', 'W', '1'}

// PerformOutboundHandshakeWithin is PerformOutboundHandshake with its own dial
// bound: a creator on the LAN gives up on a dial back in seconds, where an
// internet dial waits DirectDialTimeout.
func PerformOutboundHandshakeWithin(session *Session, remoteAddr string, timeout time.Duration) error {
	logger := session.logger.With("phase", "outbound-handshake")
	conn, err := DialWithStableAddr("tcp", remoteAddr, timeout, logger)
	if err != nil {
		logger.Error("Failed to dial", "addr", remoteAddr, "error", err)
		return fmt.Errorf("failed to connect to %s: %w", remoteAddr, err)
	}
	return performOutboundHandshake(session, conn, true)
}

// ErrNoMixedAck says the other side never took the direct leg. The joiner falls
// back to the bridge for both legs as after a failed dial; the creator's accept loop
// closes the leg and accepts again.
var ErrNoMixedAck = errors.New("peer did not take the direct leg")

// PeerHandshakeMessage defines the JSON payload sent during handshake.
type PeerHandshakeMessage struct {
	Fingerprint      string            `json:"fingerprint"`
	PublicKeys       map[string]string `json:"public_keys"` // base64 encoded
	EncSeeds         map[string]string `json:"enc_seeds"`   // optional for key encapsulation
	OutboundPort     int               `json:"port"`
	SupportedCiphers []string          `json:"supported_ciphers"` // cipher negotiation
	Cipher           string            `json:"cipher,omitempty"`  // the single suite this flight committed; the receiver adopts it (empty for legacy peers)
	Persistent       bool              `json:"persistent,omitempty"`
	KeyUpdate        bool              `json:"key_update,omitempty"` // in-band ratchet capability
	// InboundBlocked says the sender's own listener is unreachable, so the receiver
	// skips the return dial that would only time out. MixedLegs says the sender keeps
	// THIS leg when the return dial fails and takes its inbound from the bridge
	// (pair2), so the receiver keeps the leg too and dials only pair2 for its
	// outbound. Both are advisory and plaintext, like Persistent and the port: a
	// flipped bit costs a slower connect or one relayed leg, which an on-path
	// attacker can force anyway by dropping packets, and the relay sees nothing
	// new. Neither is bound into the key, so a mismatch can never kill a session.
	// Older peers omit them, which decodes as false and keeps the old behaviour.
	InboundBlocked bool `json:"inbound_blocked,omitempty"`
	MixedLegs      bool `json:"mixed_legs,omitempty"`
	// ReverseLeg says the sender dials again when the receiver's dial back
	// fails (local mode, no bridge). Advisory and plaintext; an older peer
	// omits it.
	ReverseLeg bool `json:"reverse_leg,omitempty"`
	// Version, Caps, Name and Kind are advisory, plaintext and not bound into
	// the key: a flipped name changes only the UI, a stripped cap only its
	// feature. 0.5.x peers omit them; Version 0 reads as version 1.
	Version int      `json:"version,omitempty"`
	Caps    []string `json:"caps,omitempty"`
	Name    string   `json:"name,omitempty"`
	Kind    string   `json:"kind,omitempty"`
	// Boot is the sender's per-start id: a new one on a reconnect means it
	// restarted, so the receiver resends. Not bound into the key: a flipped
	// value costs one re-send or a missed one.
	Boot string `json:"boot,omitempty"`
	// HS is the handshake version: HandshakeV2, or 0 for version 1. Version 2
	// binds the whole message into the keys, so in it no field above is advisory
	// to an attacker: a changed one fails the session closed.
	HS int `json:"hs,omitempty"`
	// Ctr is the dialer's handshake counter for a friend saved as a contact,
	// version 2 only and bound by the transcript: the acceptor takes only a value
	// above the last one it confirmed, so a recording replays never, also after a
	// restart. 0 for a friend that is not saved.
	Ctr uint64 `json:"ctr,omitempty"`
}

// MaxPeerBootLen is the length of a per-start id: 16 random bytes in hex.
const MaxPeerBootLen = 32

// NewBootID returns a fresh per-start id (Session.OwnBoot).
func NewBootID() string {
	var b [MaxPeerBootLen / 2]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// CleanPeerBoot returns boot when it is 1 to MaxPeerBootLen lower-case hex
// digits, else "": the id is only compared, never shown, so anything else is
// read as no id.
func CleanPeerBoot(boot string) string {
	if boot == "" || len(boot) > MaxPeerBootLen {
		return ""
	}
	for i := 0; i < len(boot); i++ {
		if c := boot[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return boot
}

// CleanPeerName makes name printable and short: control characters dropped,
// white space folded, trimmed, cut at MaxPeerNameLen runes. A name is the
// peer's own claim and never feeds a decision.
func CleanPeerName(name string) string {
	var b strings.Builder
	space := false
	n := 0
	for _, r := range name {
		switch {
		case unicode.IsSpace(r): // before IsControl: a tab or a newline is both
			space = b.Len() > 0
			continue
		case unicode.IsControl(r):
			continue
		}
		if n >= MaxPeerNameLen {
			break
		}
		if space {
			if n+1 >= MaxPeerNameLen {
				break
			}
			b.WriteByte(' ')
			n++
			space = false
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// CleanPeerKind returns kind lower-cased when it is one this build knows, else
// the empty string, so a consumer never switches on an arbitrary word.
func CleanPeerKind(kind string) string {
	switch k := strings.ToLower(strings.TrimSpace(kind)); k {
	case KindDesktop, KindPhone, KindNAS, KindBrowser, KindHeadless:
		return k
	}
	return ""
}

// cleanPeerCaps bounds the caps list on receipt: at most maxPeerCaps entries of
// at most maxCapLen bytes, trimmed, empties and duplicates dropped, sorted.
// Unknown caps are kept: a newer peer may name one this build does not know.
func cleanPeerCaps(caps []string) []string {
	if len(caps) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(caps))
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		c = strings.TrimSpace(c)
		if c == "" || len(c) > maxCapLen {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
		if len(out) == maxPeerCaps {
			break
		}
	}
	sort.Strings(out)
	return out
}

// keyUpdateBinding returns a fixed, domain-separated tag for the sender's advertised in-band
// key-update capability, mixed into the SEK derivation as a channel binding: the key_update
// field is plaintext and not covered by the fingerprint check, so binding it makes a flipped
// bit derive a different key on the two ends (a dead conn, fail-closed) instead of a silent
// ratchet/fold downgrade. Each direction binds the SENDER's value. Both tags are >=32 bytes,
// DeriveKey's per-input minimum.
func keyUpdateBinding(on bool) []byte {
	if on {
		return []byte("KeibiDrop-key-update-capability-binding:enabled-")
	}
	return []byte("KeibiDrop-key-update-capability-binding:disabled")
}

// PerformInboundHandshake handles the first plaintext connection from Bob to Alice.
// The peer dialed us, so its first byte is due within a round trip: accept sites
// get the short default budget.
func PerformInboundHandshake(session *Session, conn net.Conn) error {
	return PerformInboundHandshakeWait(session, conn, firstByteTimeout.Load())
}

// PerformInboundHandshakeWait is the wait-for-peer variant for the bridge legs, where
// the peer can legitimately arrive well after our dial: the caller owns the first-byte
// budget. The full-handshake bound still applies once the peer speaks.
func PerformInboundHandshakeWait(session *Session, conn net.Conn, firstByte time.Duration) error {
	if session == nil || conn == nil {
		return fmt.Errorf("nil pointer deference")
	}

	logger := session.logger.With("phase", "inbound-handshake")

	// Bound the wait for the first byte: a peer that connects and holds without
	// speaking is cheap to reject, so an accept loop keeps its window for real peers.
	_ = conn.SetReadDeadline(time.Now().Add(firstByte))

	// Read handshake: 4-byte big-endian length prefix, then JSON payload. Must NOT use
	// json.Decoder: it buffers ahead and would consume bytes meant for the SecureConn that
	// wraps this connection later.
	var lenBuf [4]byte
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		logger.Error("Failed to read handshake length", "error", err)
		return fmt.Errorf("read handshake length: %w", err)
	}
	// The peer is talking, so give the rest of the exchange room to finish. Cleared
	// on success below, because the conn then becomes the long-lived transport.
	_ = conn.SetDeadline(time.Now().Add(inboundHandshakeTimeout.Load()))

	msgLen := binary.BigEndian.Uint32(lenBuf[:])
	if msgLen > 64*1024 { // sanity limit: 64 KiB
		return fmt.Errorf("handshake message too large: %d bytes", msgLen)
	}
	msgBuf := make([]byte, msgLen)
	if _, err := io.ReadFull(conn, msgBuf); err != nil {
		logger.Error("Failed to read handshake payload", "error", err)
		return fmt.Errorf("read handshake payload: %w", err)
	}
	var msg PeerHandshakeMessage
	if err := json.Unmarshal(msgBuf, &msg); err != nil {
		logger.Error("Failed to decode handshake", "error", err)
		return fmt.Errorf("invalid handshake format: %w", err)
	}

	pubKeys := make(map[string][]byte, 2)
	for k, v := range msg.PublicKeys {
		decoded, err := decodeBase64(v)
		if err != nil {
			logger.Error("Failed to base64 decode public key", "error", err)
			return fmt.Errorf("invalid base64 key for %s: %w", k, err)
		}
		pubKeys[k] = decoded
	}

	peerKeys, err := kbc.ParsePeerKeys(pubKeys)
	if err != nil {
		logger.Error("Failed to parse peer keys", "error", err)
		return err
	}

	computed, err := peerKeys.Fingerprint()
	if err != nil {
		logger.Error("Failed to compute fingerprint", "error", err)
		return fmt.Errorf("fingerprint computation failed: %w", err)
	}

	if session.ExpectedPeerFingerprint == "TOFU" {
		// Local mode pins the code at the gated key exchange, before this
		// handshake. A marker still here means no gate ran: refuse.
		logger.Error("Fingerprint mismatch: no code pinned before the handshake")
		return fmt.Errorf("fingerprint mismatch: got %s, no code pinned before the handshake", computed)
	}
	if subtle.ConstantTimeCompare([]byte(computed), []byte(session.ExpectedPeerFingerprint)) != 1 {
		logger.Error("Fingerprint mismatch")
		return fmt.Errorf("fingerprint mismatch: got %s, expected %s", computed, session.ExpectedPeerFingerprint)
	}

	// OutboundPort carries the sender's listen port (see DefaultInboundPort where
	// the message is built), so the fallback is the default listen port.
	if !config.ValidPeerPort(int(msg.OutboundPort)) {
		logger.Warn("Peer listen port is out of range, using the default", "provided-port", msg.OutboundPort, "default-to", config.InboundPort)
		msg.OutboundPort = config.InboundPort
	}

	// From here to the replay check the handshake only reads and derives: one refused on the
	// way (a replay, a stripped cap, a cipher too old or unknown) leaves the session as it was.
	if msg.HS != 0 && msg.HS != HandshakeV2 {
		logger.Warn("Unknown handshake version", "hs", msg.HS)
		return fmt.Errorf("%w: %d", ErrUnknownHandshake, msg.HS)
	}
	v2 := msg.HS == HandshakeV2
	unwrap := kbc.X25519Decapsulate
	if v2 {
		unwrap = kbc.UnwrapSeedX25519
	}
	seed1tr, ok := msg.EncSeeds["x25519"]
	if !ok {
		logger.Warn("Missing x25519 seed")
		return fmt.Errorf("invalid payload")
	}
	seed2Str, ok := msg.EncSeeds["mlkem"]
	if !ok {
		logger.Warn("Missing mlkem seed")
		return fmt.Errorf("invalid payload")
	}

	seed1Bytes, err := decodeBase64(seed1tr)
	if err != nil {
		logger.Error("Failed to base64 decode seed1", "error", err)
		return err
	}
	seed2Bytes, err := decodeBase64(seed2Str)
	if err != nil {
		logger.Error("Faield to base64 decode seed2", "error", err)
		return err
	}

	seed1, err := unwrap(seed1Bytes, session.OwnKeys.X25519Private, peerKeys.X25519Public)
	if err != nil {
		logger.Error("Failed to decapsulate x2551 seed1", "error", err)
		return err
	}

	seed2, err := session.OwnKeys.MlKemPrivate.Decapsulate(seed2Bytes)
	if err != nil {
		logger.Error("Failed to decapsulate mlkem seed2", "error", err)
		return err
	}

	// This inbound carries the peer's outbound in the suite it named: adopt it,
	// even one our list lacks. No cipher means a build before 0.5.0, refused
	// after the fingerprint check (ErrPeerTooOld), as is an unknown suite.
	declared := kbc.CipherSuite(msg.Cipher)
	switch {
	case msg.Cipher == "":
		logger.Warn("Peer declared no cipher: a build older than 0.5.0", "peer-offered", msg.SupportedCiphers)
		return ErrPeerTooOld
	case !kbc.IsKnownCipher(declared):
		logger.Warn("Peer committed an unsupported cipher", "peer-declared", msg.Cipher)
		return fmt.Errorf("%w: %q", ErrUnknownCipher, msg.Cipher)
	}
	suite := declared

	// What the peer says about itself. A 0.5.0 or 0.5.1 peer sends no version
	// field; its declared cipher is what makes it version 1.
	version := msg.Version
	if version == 0 {
		version = ProtocolVersion1
	}

	// Bind the peer's advertised key-update capability into the key so a relay that strips the
	// plaintext handshake bit derives a different key here (fail-closed). Version 2 also
	// binds the bytes as received: a field changed on the way changes the keys.
	bound := handshakeBinding(v2, msgBuf)
	inboundKey, err := kbc.DeriveKey(suite, append([][]byte{seed1, seed2, keyUpdateBinding(msg.KeyUpdate)}, bound...)...)
	if err != nil {
		logger.Error("Failed to derive inbound key", "error", err)
		return err
	}

	// QUIC control-channel key from the extra seeds in the same payload.
	// Optional: a browser peer sends none (OwnNoQUIC), and we simply do not
	// bring up the QUIC channel.
	quicInboundKey, err := deriveQUICInboundKey(session.OwnKeys, peerKeys, msg.EncSeeds, suite, unwrap, bound)
	if err != nil {
		logger.Error("Failed to derive quic inbound key", "error", err)
		return err
	}

	// A friend that proved it salts always sends the cap: a handshake of theirs without it
	// had the cap stripped on the way.
	salted := slices.Contains(cleanPeerCaps(msg.Caps), CapSalt1)
	if !salted && saltPinned(computed) {
		logger.Warn("Refused a handshake without the salt cap from a friend that salts")
		return ErrSaltDowngrade
	}
	// A friend saved as a contact counts its handshakes: a value not above the last one
	// confirmed is a recording, also after this process restarted and forgot the keys it
	// saw. Version 1 carries none, so a friend that counts cannot be talked down to it.
	ctr := uint64(0)
	if v2 {
		ctr = msg.Ctr
	}
	if session.HSCounterIn != nil {
		if err := session.HSCounterIn(ctr, false); err != nil {
			logger.Warn("Refused a handshake with a stale counter", "ctr", ctr, "v2", v2)
			return fmt.Errorf("%w: %v", ErrHandshakeReplay, err)
		}
	}
	// A real dialer draws new seeds every time, so a key seen before is a replay.
	if err := admitInboundKey(inboundKey); err != nil {
		logger.Warn("Refused a replayed handshake")
		return err
	}

	// What the handshake tells this session. Version 2 holds all of it until the
	// dialer's first frame proves it holds the key (the key confirmation below):
	// a stranger who sends a friend's public keys with seeds of its own then
	// changes nothing here. Version 1 applies it at once, as 0.5.x expects.
	apply := func() {
		session.PeerPubKeys = peerKeys
		session.PeerPort = msg.OutboundPort
		session.PeerIsPersistent = msg.Persistent
		session.PeerSupportsKeyUpdate = msg.KeyUpdate
		session.PeerInboundBlocked = msg.InboundBlocked
		session.PeerMixedLegs = msg.MixedLegs
		session.PeerReverseLeg = msg.ReverseLeg
		session.CipherMu.Lock()
		session.CipherSuite = suite
		session.CipherMu.Unlock()
		session.SetPeerInfo(version, msg.Caps, msg.Name, msg.Kind)
		session.SetPeerBoot(msg.Boot)
		logger.Info("Cipher adopted", "suite", suite, "peer-version", version, "peer-caps", msg.Caps, "peer-kind", CleanPeerKind(msg.Kind), "hardware-aes", kbc.HasHardwareAES())
		session.SEKInbound = inboundKey
		session.SEKInboundQUIC = quicInboundKey
		// No user confirmation step here yet: the registered fingerprint is the
		// trust.
		logger.Info("Peer fingerprint verified", "peer-port", session.PeerPort)
	}
	if !v2 {
		apply()
	}

	// A joiner that keeps this leg needs to know we took it, and we need to know it
	// is still there before we keep it (see mixedLegAck).
	if msg.MixedLegs {
		if _, err := conn.Write([]byte{mixedLegAck}); err != nil {
			logger.Error("Failed to acknowledge the direct leg", "error", err)
			return fmt.Errorf("write leg ack: %w", err)
		}
		ackWait := mixedAckTimeout.Load()
		_ = conn.SetReadDeadline(time.Now().Add(ackWait))
		var back [1]byte
		if _, err := io.ReadFull(conn, back[:]); err != nil || back[0] != mixedLegAck {
			logger.Info("Joiner is not there for the direct leg", "error", err)
			return fmt.Errorf("%w within %s: %v", ErrNoMixedAck, ackWait, err)
		}
	}

	// TODO: Uncomment this and get permission from User.
	/*
		// In real UI, this would be blocking for user approval
		if err := session.Transition(SessionStateVerified); err != nil {
			logger.Error("Failed to transition session state", "error", err)
			return err
		}
	*/

	// Upgrade to SecureConn. Acceptor role -> inbound nonce prefix, so this end and the
	// dialer never share nonce space. A dialer that salts gets replies under a key salted by
	// this side, so even a replay that got past admitInboundKey (a restart clears it) never
	// makes this side write under a key it wrote under before.
	var secure *SecureConn
	if salted {
		secure, err = newAcceptorSaltedConn(conn, inboundKey, suite, func() { pinSalted(computed) })
		if err != nil {
			logger.Error("Failed to salt the inbound conn", "error", err)
			return err
		}
	} else {
		secure = NewSecureConn(conn, inboundKey, suite, NoncePrefixInbound)
	}
	if v2 {
		if err := secure.readKeyConfirmation(); err != nil {
			logger.Warn("The dialer's first frame did not open; its handshake changes nothing", "error", err)
			return fmt.Errorf("%w: %v", ErrKeyNotConfirmed, err)
		}
		// Only a confirmed handshake raises the counter mark: a forged one never can.
		if session.HSCounterIn != nil && ctr > 0 {
			if err := session.HSCounterIn(ctr, true); err != nil {
				return fmt.Errorf("%w: %v", ErrHandshakeReplay, err)
			}
		}
		apply()
	}
	if session.Session == nil {
		session.Session = &SessionSockets{}
	}
	session.installInbound(secure)

	// The handshake is done and this conn is now the session transport, so it must not
	// inherit the bound: leaving it armed would kill every long-lived connection.
	_ = conn.SetDeadline(time.Time{})

	return nil
}

// keyExchangeMessage is the plaintext message used for local-mode key pre-exchange.
// MaxKeyExchangeBytes bounds Local mode's plaintext key message, read before
// any authentication. The real message is about 2 KB; the PQC handshake caps
// its own at the same 64 KiB.
const MaxKeyExchangeBytes = 64 << 10

// ErrKeyExchangeTooLarge refuses a key message past MaxKeyExchangeBytes.
var ErrKeyExchangeTooLarge = errors.New("key exchange message is larger than 64 KiB")

// DecodeKeyExchange decodes one key message from r and reads at most
// MaxKeyExchangeBytes of it.
func DecodeKeyExchange(r io.Reader, v any) error {
	lr := &io.LimitedReader{R: r, N: MaxKeyExchangeBytes + 1}
	if err := json.NewDecoder(lr).Decode(v); err != nil {
		if lr.N <= 0 {
			return ErrKeyExchangeTooLarge
		}
		return err
	}
	return nil
}

type keyExchangeMessage struct {
	PublicKeys map[string]string `json:"public_keys"`
	Port       int               `json:"port"`
	// Confirm: this side sends its decision after the keys (LocalKeyStream), so
	// both people decide at once, each with the other's safety words on screen.
	// Older builds leave it out and ignore it.
	Confirm bool `json:"confirm,omitempty"`
	// Busy: the creator is pairing with another device and nothing follows. A
	// current joiner stops with ErrPeerBusy; an older one fails on the missing
	// keys.
	Busy bool `json:"busy,omitempty"`
	// Version and Caps let the first handshake of a LAN pairing be version 2
	// (CapHS2). Plaintext and unauthenticated: a stripped cap only means version
	// 1, which an attacker on the LAN can force anyway; the handshake binds its
	// own caps. Older builds leave them out.
	Version int      `json:"version,omitempty"`
	Caps    []string `json:"caps,omitempty"`
}

// keyDecision follows the keys when both key messages carry Confirm: whether
// this side's person (or its trust policy) accepted the other device.
type keyDecision struct {
	Decision string `json:"decision"`
}

// The two decisions of a local pairing.
const (
	decisionAccept  = "accept"
	decisionDecline = "decline"
	// decisionBusy: this side picked another device. An older peer reads it as
	// an unknown decision, ErrPeerEndedPairing.
	decisionBusy = "busy"
)

// ErrPeerDeclined ends a local pairing that the other device declined.
//
//nolint:staticcheck // ST1005: user-facing sentence, shown as is.
var ErrPeerDeclined = errors.New("The other device declined the pairing.")

// ErrPeerEndedPairing ends a local pairing whose other side closed the
// connection before it sent its decision.
//
//nolint:staticcheck // ST1005: user-facing sentence, shown as is.
var ErrPeerEndedPairing = errors.New("The other device ended the pairing.")

// ErrPeerBusy ends a pairing whose other device picked another device to
// connect with.
//
//nolint:staticcheck // ST1005: user-facing sentence, shown as is.
var ErrPeerBusy = errors.New("The other device is connecting with someone else. Try again in a moment.")

// LocalKeyStream is a local key exchange on one connection, past the keys. One
// decoder reads every message of it: a decision sent right after the keys
// would otherwise be lost to a fresh decoder's read-ahead.
type LocalKeyStream struct {
	conn net.Conn
	dec  *json.Decoder
	// Confirm: both key messages asked for the decisions that follow the keys.
	Confirm bool
	// peer is the other side's key message, kept for StorePeerKeys when the
	// exchange was held (ExchangeKeysLocalHeld).
	peer keyExchangeMessage
}

// ExchangeKeysLocal exchanges public keys as ExchangePublicKeysLocal does and
// offers the decisions that follow. The creator offers them only to a joiner
// that asked, so an older joiner reads nothing unexpected.
func ExchangeKeysLocal(session *Session, conn net.Conn, isInitiator bool) (*LocalKeyStream, error) {
	return exchangeKeysLocal(session, conn, isInitiator, true)
}

// ExchangeKeysLocalHeld is the creator's ExchangeKeysLocal while the person
// chooses between devices: our keys go out, but the other device's keys stay
// out of the session until StorePeerKeys.
func ExchangeKeysLocalHeld(session *Session, conn net.Conn) (*LocalKeyStream, error) {
	return exchangeKeysLocal(session, conn, false, false)
}

// StorePeerKeys stores the keys a held exchange read, once its device is the
// one the person picked.
func (ks *LocalKeyStream) StorePeerKeys(session *Session) error {
	if session == nil {
		return fmt.Errorf("nil session")
	}
	return storePeerKeysFromExchange(session, session.logger.With("phase", "local-key-exchange"), ks.peer)
}

func exchangeKeysLocal(session *Session, conn net.Conn, isInitiator, store bool) (*LocalKeyStream, error) {
	if session == nil || session.OwnKeys == nil {
		return nil, fmt.Errorf("nil session or keys")
	}
	logger := session.logger.With("phase", "local-key-exchange")
	own := keyExchangeMessage{
		PublicKeys: map[string]string{
			"x25519": encodeBase64(session.OwnKeys.X25519Public.Bytes()),
			"mlkem":  encodeBase64(session.OwnKeys.MlKemPublic.Bytes()),
		},
		Port:    session.DefaultInboundPort,
		Confirm: true,
		Version: ProtocolVersion,
		Caps:    OwnCaps(),
	}
	lr := &io.LimitedReader{R: conn, N: MaxKeyExchangeBytes + 1}
	ks := &LocalKeyStream{conn: conn, dec: json.NewDecoder(lr)}
	readPeer := func() (keyExchangeMessage, error) {
		var m keyExchangeMessage
		if err := ks.dec.Decode(&m); err != nil {
			if lr.N <= 0 {
				return m, ErrKeyExchangeTooLarge
			}
			return m, fmt.Errorf("failed to read peer key exchange: %w", err)
		}
		return m, nil
	}
	if isInitiator {
		if err := json.NewEncoder(conn).Encode(own); err != nil {
			return nil, fmt.Errorf("failed to send key exchange: %w", err)
		}
		peer, err := readPeer()
		if err != nil {
			return nil, err
		}
		if peer.Busy {
			return nil, ErrPeerBusy
		}
		if err := storePeerKeysFromExchange(session, logger, peer); err != nil {
			return nil, err
		}
		ks.Confirm = peer.Confirm
		return ks, nil
	}
	peer, err := readPeer()
	if err != nil {
		return nil, err
	}
	if store {
		if err := storePeerKeysFromExchange(session, logger, peer); err != nil {
			return nil, err
		}
	}
	ks.peer = peer
	own.Confirm = peer.Confirm
	if err := json.NewEncoder(conn).Encode(own); err != nil {
		return nil, fmt.Errorf("failed to send key exchange: %w", err)
	}
	ks.Confirm = peer.Confirm
	return ks, nil
}

// SendDecision writes this side's decision.
func (ks *LocalKeyStream) SendDecision(accept bool) error {
	d := keyDecision{Decision: decisionDecline}
	if accept {
		d.Decision = decisionAccept
	}
	return json.NewEncoder(ks.conn).Encode(d)
}

// SendBusy tells the other device that this side picked another one.
func (ks *LocalKeyStream) SendBusy() error {
	return json.NewEncoder(ks.conn).Encode(keyDecision{Decision: decisionBusy})
}

// SendLocalBusy answers a joiner whose keys were read but not answered: the
// creator is pairing with another device.
func SendLocalBusy(conn net.Conn) error {
	return json.NewEncoder(conn).Encode(keyExchangeMessage{Busy: true})
}

// ReadDecision reads the other side's decision: nil for an accept,
// ErrPeerDeclined for a decline, ErrPeerEndedPairing when the connection ends
// first. No deadline: the caller closes the connection to end the wait.
func (ks *LocalKeyStream) ReadDecision() error {
	var d keyDecision
	if err := ks.dec.Decode(&d); err != nil {
		return fmt.Errorf("%w (%v)", ErrPeerEndedPairing, err)
	}
	switch d.Decision {
	case decisionAccept:
		return nil
	case decisionDecline:
		return ErrPeerDeclined
	case decisionBusy:
		return ErrPeerBusy
	}
	return fmt.Errorf("%w (unknown decision %q)", ErrPeerEndedPairing, d.Decision)
}

// ExchangePublicKeysLocal performs a plaintext exchange of public keys over conn.
// In local mode, the relay is skipped, so both peers need each other's keys before
// the PQC handshake can run. The initiator (joiner) sends first, responder second.
func ExchangePublicKeysLocal(session *Session, conn net.Conn, isInitiator bool) error {
	if session == nil || session.OwnKeys == nil {
		return fmt.Errorf("nil session or keys")
	}
	logger := session.logger.With("phase", "local-key-exchange")

	ownMsg := keyExchangeMessage{
		PublicKeys: map[string]string{
			"x25519": encodeBase64(session.OwnKeys.X25519Public.Bytes()),
			"mlkem":  encodeBase64(session.OwnKeys.MlKemPublic.Bytes()),
		},
		Port: session.DefaultInboundPort,
	}

	if isInitiator {
		// Send our keys first, then read peer's
		if err := json.NewEncoder(conn).Encode(ownMsg); err != nil {
			return fmt.Errorf("failed to send key exchange: %w", err)
		}
		var peerMsg keyExchangeMessage
		if err := DecodeKeyExchange(conn, &peerMsg); err != nil {
			return fmt.Errorf("failed to read peer key exchange: %w", err)
		}
		return storePeerKeysFromExchange(session, logger, peerMsg)
	}

	// Responder: read peer's keys first, then send ours
	var peerMsg keyExchangeMessage
	if err := DecodeKeyExchange(conn, &peerMsg); err != nil {
		return fmt.Errorf("failed to read peer key exchange: %w", err)
	}
	if err := storePeerKeysFromExchange(session, logger, peerMsg); err != nil {
		return err
	}
	if err := json.NewEncoder(conn).Encode(ownMsg); err != nil {
		return fmt.Errorf("failed to send key exchange: %w", err)
	}
	return nil
}

func storePeerKeysFromExchange(session *Session, logger *slog.Logger, msg keyExchangeMessage) error {
	pubKeys := make(map[string][]byte, 2)
	for k, v := range msg.PublicKeys {
		decoded, err := decodeBase64(v)
		if err != nil {
			return fmt.Errorf("invalid base64 key for %s: %w", k, err)
		}
		pubKeys[k] = decoded
	}
	peerKeys, err := kbc.ParsePeerKeys(pubKeys)
	if err != nil {
		return fmt.Errorf("failed to parse peer keys: %w", err)
	}
	session.PeerPubKeys = peerKeys
	session.PeerPort = msg.Port
	if msg.Version > 0 {
		session.SetPeerCaps(msg.Version, msg.Caps) // what the first handshake may use
	}
	// Pin the peer's fingerprint here, not at the PQC handshake. The bridge room
	// token hashes ExpectedPeerFingerprint, and while it still read "TOFU" each
	// side hashed its own fingerprint with that word: two rooms, never paired
	// (2026-09-15, all three logged tokens reproduce from that input).
	if session.ExpectedPeerFingerprint == "TOFU" {
		fp, err := peerKeys.Fingerprint()
		if err != nil {
			return fmt.Errorf("fingerprint computation failed: %w", err)
		}
		session.SetExpectedPeerFingerprint(fp)
	}
	logger.Info("Local key exchange complete", "peer-port", msg.Port)
	return nil
}

// PerformOutboundHandshake dials remoteAddr and sends the PQC handshake. This is the
// direct leg: the one a joiner may keep while its inbound rides the bridge, so the
// MixedLegs intent and the leg acknowledgement travel here and nowhere else.
func PerformOutboundHandshake(session *Session, remoteAddr string) error {
	return PerformOutboundHandshakeWithin(session, remoteAddr, DirectDialTimeout)
}

// PerformOutboundHandshakeOnConn sends the PQC handshake on an existing connection.
// Used by bridge mode where the connection is pre-established (with room token already
// sent). A bridge leg never carries the MixedLegs intent or waits for the leg
// acknowledgement: the bridge holds the message until the creator dials the room,
// which can take longer than the acknowledgement budget, and the leg is never kept
// as the direct one anyway.
func PerformOutboundHandshakeOnConn(session *Session, conn net.Conn) error {
	return performOutboundHandshake(session, conn, false)
}

func performOutboundHandshake(session *Session, conn net.Conn, directLeg bool) error {
	if session == nil || session.OwnKeys == nil || session.PeerPubKeys == nil {
		return fmt.Errorf("nil pointer dereference")
	}

	logger := session.logger.With("phase", "outbound-handshake")

	// Version 2 to a friend known to take it (its registration or an earlier handshake
	// said so): every X25519 seed gets a one-time key, and the message is bound into the
	// keys. Any other friend gets version 1.
	v2 := session.PeerHas(CapHS2)
	wrap := kbc.X25519Encapsulate
	if v2 {
		wrap = kbc.WrapSeedX25519
	}

	seed1 := kbc.GenerateSeed()
	encSeed1X25519, err := wrap(seed1, session.OwnKeys.X25519Private, session.PeerPubKeys.X25519Public)
	if err != nil {
		logger.Error("Failed to encapsulate x25519 seed", "error", err)
		return err
	}

	seed2, encSeed2MLKEM := session.PeerPubKeys.MlKemPublic.Encapsulate()

	session.CipherMu.Lock()
	suite := session.CipherSuite
	if suite == "" {
		suite = kbc.SupportedCiphers()[0]
		session.CipherSuite = suite
	}
	session.CipherMu.Unlock()

	// Bind our own advertised key-update capability into the key; the peer's inbound side
	// binds what it received, so a tampered bit yields a key mismatch (fail-closed). Snapshot
	// once so the bound value and the advertised field below cannot diverge under the off-switch.
	own := ownSupportsKeyUpdate()

	// Additional seed for the QUIC control channel, encapsulated to the SAME already-validated
	// peer keys and carried in this SAME payload so the handshake gains no round trip. Derives
	// an independent key, so the QUIC channel never shares key + nonce space with TCP.
	// A peer that cannot hold up the QUIC end (a browser: no raw UDP, so no relayed UDP room)
	// sends none, and the far side stays TCP-only instead of re-registering UDP
	// rooms for nobody. Desktop builds from 0.5.0 on send them, so no seeds
	// means a browser.
	var quicSeed1, quicSeed2, encQuicSeed1X25519, encQuicSeed2MLKEM []byte
	if !session.OwnNoQUIC {
		quicSeed1 = kbc.GenerateSeed()
		encQuicSeed1X25519, err = wrap(quicSeed1, session.OwnKeys.X25519Private, session.PeerPubKeys.X25519Public)
		if err != nil {
			logger.Error("Failed to encapsulate x25519 quic seed", "error", err)
			return err
		}
		quicSeed2, encQuicSeed2MLKEM = session.PeerPubKeys.MlKemPublic.Encapsulate()
	}

	pubKeys := map[string]string{
		"x25519": encodeBase64(session.OwnKeys.X25519Public.Bytes()),
		"mlkem":  encodeBase64(session.OwnKeys.MlKemPublic.Bytes()),
	}

	encSeeds := map[string]string{
		"mlkem":  encodeBase64(encSeed2MLKEM),
		"x25519": encodeBase64(encSeed1X25519),
	}
	if !session.OwnNoQUIC {
		encSeeds["mlkem_quic"] = encodeBase64(encQuicSeed2MLKEM)
		encSeeds["x25519_quic"] = encodeBase64(encQuicSeed1X25519)
	}

	// Advertise our supported ciphers to the peer.
	supported := kbc.SupportedCiphers()
	supportedStr := make([]string, len(supported))
	for i, c := range supported {
		supportedStr[i] = string(c)
	}

	msg := PeerHandshakeMessage{
		Fingerprint:      session.ExpectedPeerFingerprint,
		PublicKeys:       pubKeys,
		EncSeeds:         encSeeds,
		OutboundPort:     session.DefaultInboundPort,
		SupportedCiphers: supportedStr,
		Cipher:           string(suite), // the suite we committed for this outbound; the receiver adopts it
		Persistent:       session.OwnIsPersistent,
		KeyUpdate:        own,
		InboundBlocked:   session.OwnInboundBlocked,
		MixedLegs:        session.OwnMixedLegs && directLeg,
		ReverseLeg:       session.OwnReverseLeg,
		Version:          ProtocolVersion,
		Caps:             OwnCaps(),
		Name:             CleanPeerName(session.OwnName),
		Kind:             CleanPeerKind(session.OwnKind),
		Boot:             CleanPeerBoot(session.OwnBoot),
	}
	if v2 {
		msg.HS = HandshakeV2
		if session.HSCounterOut != nil {
			ctr, err := session.HSCounterOut() // on disk before the message leaves
			if err != nil {
				_ = conn.Close()
				return fmt.Errorf("handshake counter: %w", err)
			}
			msg.Ctr = ctr
		}
	}

	// Write handshake: 4-byte big-endian length prefix, then JSON payload.
	// Must match PerformInboundHandshake's length-prefixed read.
	msgBytes, err := json.Marshal(msg)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("marshal handshake: %w", err)
	}

	// The keys come after the message: version 2 binds its exact bytes in.
	bound := handshakeBinding(v2, msgBytes)
	outboundKey, err := kbc.DeriveKey(suite, append([][]byte{seed1, seed2, keyUpdateBinding(own)}, bound...)...)
	if err != nil {
		_ = conn.Close()
		logger.Error("Failed to derive outbound key", "error", err)
		return err
	}
	session.SEKOutbound = outboundKey
	if quicSeed1 != nil {
		quicOutboundKey, kerr := kbc.DeriveKey(suite, append([][]byte{quicSeed1, quicSeed2}, bound...)...)
		if kerr != nil {
			_ = conn.Close()
			logger.Error("Failed to derive quic outbound key", "error", kerr)
			return kerr
		}
		session.SEKOutboundQUIC = quicOutboundKey
	}
	// The length prefix and the message go out as one buffer. In version 2 without the
	// mixed-leg ack they ride with the key confirmation instead: the whole flight is one
	// write, one syscall, one segment when it fits.
	flight := make([]byte, 4, 4+len(msgBytes))
	binary.BigEndian.PutUint32(flight, uint32(len(msgBytes))) //nolint:gosec // G115: safe, msg is small
	flight = append(flight, msgBytes...)
	withConfirmation := v2 && !msg.MixedLegs
	if !withConfirmation {
		if _, err := conn.Write(flight); err != nil {
			_ = conn.Close()
			logger.Error("Failed to send handshake", "error", err)
			return fmt.Errorf("failed to send handshake: %w", err)
		}
	}

	// The handshake is one message: nothing comes back, so a successful write only
	// says the bytes left. A joiner about to keep this leg as its only outbound
	// needs more than that, and reads the creator's one-byte acknowledgement.
	if msg.MixedLegs {
		ackWait := mixedAckTimeout.Load()
		_ = conn.SetReadDeadline(time.Now().Add(ackWait))
		var ack [1]byte
		if _, err := io.ReadFull(conn, ack[:]); err != nil || ack[0] != mixedLegAck {
			_ = conn.Close()
			logger.Info("Creator did not take the direct leg", "error", err)
			return fmt.Errorf("%w within %s: %v", ErrNoMixedAck, ackWait, err)
		}
		_ = conn.SetReadDeadline(time.Time{})
		if _, err := conn.Write([]byte{mixedLegAck}); err != nil {
			_ = conn.Close()
			return fmt.Errorf("write leg ack: %w", err)
		}
		logger.Info("Creator took the direct leg, upgrading to encrypted connection")
	} else {
		logger.Info("Handshake sent, upgrading to encrypted connection")
	}

	// Upgrade to SecureConn. Dialer role -> outbound nonce prefix. It writes with the key its
	// fresh seeds made, and reads the acceptor behind a salt header if the acceptor salts.
	var first []byte // The handshake still to send, in front of the confirmation.
	if withConfirmation {
		first = flight
	}
	secure := newDialerConnFlight(conn, session.SEKOutbound, suite, first)
	if v2 {
		// The key confirmation: one empty frame, the first of this conn, in the same
		// flight as the handshake. The acceptor applies nothing of the handshake
		// until it opens, and it costs no round trip.
		if _, err := secure.Write(nil); err != nil {
			_ = conn.Close()
			return fmt.Errorf("write key confirmation: %w", err)
		}
	}
	if session.Session == nil {
		session.Session = &SessionSockets{}
	}
	session.installOutbound(secure)

	return nil
}

// deriveQUICInboundKey derives the QUIC control-channel inbound key from the extra "*_quic"
// seeds an outbound handshake carries in its payload. Reuses the EXACT decapsulation the
// primary inbound path uses; only the seed fields differ. Returns (nil, nil) when the peer sent
// no QUIC seeds (a browser, which has no UDP), so the caller degrades to a
// TCP-only session.
func deriveQUICInboundKey(own *kbc.OwnKeys, peer *kbc.PeerKeys, encSeeds map[string]string, suite kbc.CipherSuite,
	unwrap seedUnwrap, bound [][]byte,
) ([]byte, error) {
	x25519b64, ok1 := encSeeds["x25519_quic"]
	mlkemb64, ok2 := encSeeds["mlkem_quic"]
	if !ok1 || !ok2 {
		return nil, nil // a peer with no QUIC end: no QUIC control channel
	}
	encX, err := decodeBase64(x25519b64)
	if err != nil {
		return nil, fmt.Errorf("decode quic x25519 seed: %w", err)
	}
	encK, err := decodeBase64(mlkemb64)
	if err != nil {
		return nil, fmt.Errorf("decode quic mlkem seed: %w", err)
	}
	seed1, err := unwrap(encX, own.X25519Private, peer.X25519Public)
	if err != nil {
		return nil, fmt.Errorf("decapsulate quic x25519 seed: %w", err)
	}
	seed2, err := own.MlKemPrivate.Decapsulate(encK)
	if err != nil {
		return nil, fmt.Errorf("decapsulate quic mlkem seed: %w", err)
	}
	return kbc.DeriveKey(suite, append([][]byte{seed1, seed2}, bound...)...)
}

// FinalizeInboundSession completes the inbound session setup after peer is verified.
// It decapsulates seeds, derives the SEKInbound, wraps the net.Conn in SecureConn, and finalizes state.
func FinalizeInboundSession(session *Session, conn net.Conn, encSeeds map[string]string) error {
	if session == nil || conn == nil {
		return fmt.Errorf("nil pointer deference")
	}
	logger := session.logger.With("phase", "inbound-finalize")

	// === Pre-check: make sure peer is verified ===
	if err := session.ValidatePeer(); err != nil {
		logger.Error("Failed to validate peer", "error", err)
		return fmt.Errorf("cannot finalize session: peer not verified: %w", err)
	}

	// === Step 1: Decode base64-encoded ciphertexts ===
	ctKEM_b64, ok1 := encSeeds["mlkem"]
	ctXDH_b64, ok2 := encSeeds["x25519"]
	if !ok1 || !ok2 {
		logger.Error("Missing ecnapsulated seeds", "mlkem-present", ok1, "x25519-present", ok2)
		return fmt.Errorf("missing encapsulated seeds (mlkem or x25519)")
	}

	ctKEM, err := decodeBase64(ctKEM_b64)
	if err != nil {
		logger.Error("Failed to decode mlkem seed", "error", err)
		return fmt.Errorf("failed to decode mlkem ciphertext: %w", err)
	}

	ctXDH, err := decodeBase64(ctXDH_b64)
	if err != nil {
		logger.Error("Failed to decode x25519 seed", "error", err)
		return fmt.Errorf("failed to decode x25519 ciphertext: %w", err)
	}

	// === Step 2: Decapsulate both secrets ===
	sharedKEM, err := session.OwnKeys.MlKemPrivate.Decapsulate(ctKEM)
	if err != nil {
		logger.Error("Failed to decapsulate mlkem seed", "error", err)
		return fmt.Errorf("mlkem decapsulation failed: %w", err)
	}

	seed1, err := kbc.X25519Decapsulate(ctXDH, session.OwnKeys.X25519Private, session.PeerPubKeys.X25519Public)
	if err != nil {
		logger.Error("Failed to decapsulate x25519 seed", "error", err)
		return fmt.Errorf("x25519 decapsulation failed: %w", err)
	}

	// === Step 3: Derive KEK ===
	// The inbound handshake that ran before this adopted the peer's declared
	// suite; a guess here would be the pre-0.5.0 negotiation in another coat.
	suite := session.CipherSuite
	if suite == "" {
		return fmt.Errorf("no cipher suite adopted before finalize: %w", ErrPeerTooOld)
	}
	// Bind the peer's advertised key-update capability (learned by the preceding inbound
	// handshake) into the key; must match the dialer's outbound binding.
	sek, err := kbc.DeriveKey(suite, seed1, sharedKEM, keyUpdateBinding(session.PeerSupportsKeyUpdate))
	if err != nil {
		logger.Error("Failed to derive SEK", "error", err)
		return fmt.Errorf("SEK derivation failed: %w", err)
	}
	session.SEKInbound = sek

	// QUIC control-channel key from the extra seeds in the same payload (optional).
	// Version 1 only: this path reads the seeds, not the message bytes version 2 binds.
	quicInboundKey, err := deriveQUICInboundKey(session.OwnKeys, session.PeerPubKeys, encSeeds, suite, kbc.X25519Decapsulate, nil)
	if err != nil {
		logger.Error("Failed to derive quic inbound key", "error", err)
		return err
	}
	session.SEKInboundQUIC = quicInboundKey

	// === Step 4: Upgrade connection to SecureConn (acceptor role -> inbound prefix) ===
	secure := NewSecureConn(conn, sek, suite, NoncePrefixInbound)
	if session.Session == nil {
		session.Session = &SessionSockets{}
	}
	session.installInbound(secure)

	// TODO: Uncomment this and do the transition.
	/*
		// === Step 5: Transition to connected state ===
		if err := session.Transition(SessionStateConnected); err != nil {
			return fmt.Errorf("failed to transition to connected state: %w", err)
		}
	*/
	logger.Info("Inbound session finalized and secured")

	return nil
}

// dialWithStableAddr dials a remote address using a net.Dialer that binds to the machine's
// stable (non-temporary) IPv6 address, so connections survive macOS/Linux deprecating temporary
// privacy addresses (RFC 4941).
func DialWithStableAddr(network, addr string, timeout time.Duration, logger *slog.Logger) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: timeout}

	// Only bind to stable IPv6 when dialing an IPv6 destination.
	// IPv4 destinations (e.g., bridge relay) can't use an IPv6 local address.
	host, _, _ := net.SplitHostPort(addr)
	destIP := net.ParseIP(host)
	isIPv6Dest := destIP != nil && destIP.To4() == nil

	if isIPv6Dest && !destIP.IsLoopback() {
		localIP := findStableIPv6()
		if localIP != "" {
			dialer.LocalAddr = &net.TCPAddr{IP: net.ParseIP(localIP)}
			logger.Info("Binding outbound to stable IPv6", "addr", localIP)
		}
	}

	return dialer.Dial(network, addr)
}

// findStableIPv6 returns the first non-temporary, non-deprecated global IPv6 address. On macOS
// the stable address is marked "autoconf secured" (vs "autoconf temporary"). Picks the first
// global unicast address on preferred interfaces; the OS lists the stable address first.
func findStableIPv6() string {
	preferred := []string{"en0", "eth0", "wlan0", "en1", "wlp", "enp", "ens"}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}

	// First pass: preferred interfaces.
	for _, pref := range preferred {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			if len(pref) <= len(iface.Name) && iface.Name[:len(pref)] != pref {
				continue
			}
			if ip := firstGlobalIPv6(&iface); ip != "" {
				return ip
			}
		}
	}

	// Second pass: any non-virtual interface.
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		name := iface.Name
		if len(name) >= 4 && (name[:4] == "utun" || name[:4] == "awdl" || name[:4] == "dock" || name[:4] == "veth") {
			continue
		}
		if len(name) >= 3 && (name[:3] == "llw" || name[:3] == "br-") {
			continue
		}
		if ip := firstGlobalIPv6(&iface); ip != "" {
			return ip
		}
	}

	return ""
}

// firstGlobalIPv6 returns the first global unicast IPv6 on the interface. The OS lists the
// stable address before temporary ones, so the first hit is the one we want.
func firstGlobalIPv6(iface *net.Interface) string {
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err != nil {
			continue
		}
		if ip.To16() != nil && ip.To4() == nil && ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast() {
			return ip.String()
		}
	}
	return ""
}
