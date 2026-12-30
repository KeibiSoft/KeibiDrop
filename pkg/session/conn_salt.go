// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Per-connection salts, the handshake replay guard and the salt pins. A side that
// ABOUTME: writes with a key another connection can hold mixes its own fresh salt into it.

package session

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

// The rule: every writer seals with a key that its own fresh randomness went into. The
// dialer of a handshaken conn already does (its seeds are new each time). Two writers did
// not: the acceptor, whose key comes only from the dialer's seeds, so a replayed handshake
// brought the same key back; and each side of a QUIC lane conn, where every conn of the lane
// starts from one lane key. Their nonce counters start at 1 on every new conn, so a key
// that came back meant (key, nonce) pairs used twice. Both now salt their key.

// Salt headers. A writer that salts its key sends one, in clear, ahead of its first frame:
// four magic bytes, then its salt. Read as a frame length, either magic is far above
// MaxSecureMessageSize, so a frame is never taken for a header or a header for a frame.
var (
	acceptorSaltMagic = [lengthHeaderSize]byte{'K', 'D', 'A', '1'}
	laneSaltMagic     = [lengthHeaderSize]byte{'K', 'D', 'Q', '1'}
)

// saltMode says what a reader expects ahead of the friend's first frame.
type saltMode uint8

const (
	saltNone     saltMode = iota // nothing: the key is used as it is
	saltOptional                 // a salt header, or the first frame of an older friend
	saltRequired                 // a salt header (every QUIC lane conn)
)

// Errors of the salt layer.
var (
	ErrHandshakeReplay = errors.New("handshake refused: its key was already used, so it is a replay")
	ErrSaltDowngrade   = errors.New("handshake refused: this friend salts its connections and this handshake does not")
	ErrSaltReplay      = errors.New("connection refused: its salt was already used, so it is a replay")
	ErrNoSaltHeader    = errors.New("connection refused: no salt header ahead of the first frame")
)

// ErrWriteKeyReused is what a writer returns, on every Write, when another writer of this
// process already started from its key in its direction. Two such writers would seal under
// the same (key, nonce) pairs, since every writer's counter starts at 1.
var ErrWriteKeyReused = errors.New("secure conn refused to write: another writer of this process already started from this key in this direction, so nonces would repeat")

// Bounds of the replay memories. Each keeps the newest entries and drops the oldest. All
// are process-wide, so a restart clears them; the salts keep a replay that gets past them
// from reusing a key.
const (
	handshakeReplayMemory = 1 << 15
	laneSaltMemory        = 1 << 14
	writeKeyMemory        = 1 << 16
)

type digest = [sha256.Size]byte

// seenSet remembers digests in arrival order and drops the oldest once full.
type seenSet struct {
	mu    sync.Mutex
	max   int
	seen  map[digest]struct{}
	order []digest // ring of size max, allocated on first use
	next  int
	count int
}

func newSeenSet(max int) *seenSet {
	return &seenSet{max: max, seen: make(map[digest]struct{})}
}

// admit records d and reports whether it was new.
func (s *seenSet) admit(d digest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seen[d]; ok {
		return false
	}
	if s.order == nil {
		s.order = make([]digest, s.max)
	}
	if s.count == s.max {
		delete(s.seen, s.order[s.next])
	} else {
		s.count++
	}
	s.order[s.next] = d
	s.next = (s.next + 1) % s.max
	s.seen[d] = struct{}{}
	return true
}

// reset forgets everything, as a restart does.
func (s *seenSet) reset() {
	s.mu.Lock()
	s.seen = make(map[digest]struct{})
	s.order = nil
	s.next, s.count = 0, 0
	s.mu.Unlock()
}

var (
	handshakeReplays = newSeenSet(handshakeReplayMemory)
	laneSalts        = newSeenSet(laneSaltMemory)
	// writeKeys holds every (key, direction) a writer of this process started from. Every
	// sealed byte goes through a SecureWriter, so this is the one place a reused key is
	// caught, whichever caller made it.
	writeKeys = newSeenSet(writeKeyMemory)
)

// admitWriteKey reports whether no writer of this process started from (key, prefix) yet.
func admitWriteKey(key []byte, prefix uint32) bool {
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], prefix)
	return writeKeys.admit(taggedDigest("keibidrop-write-key-v1", key, p[:]))
}

// resetReplayMemoriesForTest stands in for a restart.
func resetReplayMemoriesForTest() {
	handshakeReplays.reset()
	laneSalts.reset()
	writeKeys.reset()
	saltPins.mu.Lock()
	saltPins.fps = map[string]struct{}{}
	saltPins.mu.Unlock()
}

func taggedDigest(tag string, parts ...[]byte) digest {
	h := sha256.New()
	h.Write([]byte(tag))
	for _, p := range parts {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(p))) //nolint:gosec // G115: keys and salts are small
		h.Write(n[:])
		h.Write(p)
	}
	var d digest
	h.Sum(d[:0])
	return d
}

// admitInboundKey refuses a key an earlier inbound handshake of this process already
// produced. A real dialer draws new seeds every time, so the same key twice is a replay.
func admitInboundKey(inboundKey []byte) error {
	if !handshakeReplays.admit(taggedDigest("keibidrop-handshake-replay-v1", inboundKey)) {
		return ErrHandshakeReplay
	}
	return nil
}

// saltPins holds the fingerprints of friends that proved they salt: a handshake of theirs
// advertised CapSalt1 and its first frame opened. A later handshake from such a friend
// without the cap is a stripped cap, so it is refused. Pinned only after a frame opens, so
// a stranger who sends the friend's public keys with a made-up cap cannot pin anyone.
var saltPins = struct {
	mu  sync.Mutex
	fps map[string]struct{}
}{fps: map[string]struct{}{}}

func pinSalted(fp string) {
	saltPins.mu.Lock()
	saltPins.fps[fp] = struct{}{}
	saltPins.mu.Unlock()
}

func saltPinned(fp string) bool {
	saltPins.mu.Lock()
	defer saltPins.mu.Unlock()
	_, ok := saltPins.fps[fp]
	return ok
}

// newSaltedWriter returns a writer that seals with DeriveConnKey(base, a fresh salt) and
// sends magic and the salt ahead of its first frame.
func newSaltedWriter(w io.Writer, base []byte, suite kbc.CipherSuite, prefix uint32, label string, magic [lengthHeaderSize]byte) (*SecureWriter, error) {
	salt, err := kbc.RandomBytes(kbc.ConnSaltSize)
	if err != nil {
		return nil, err
	}
	key, err := kbc.DeriveConnKey(base, salt, label, prefix)
	if err != nil {
		return nil, err
	}
	sw := NewSecureWriterWithPrefix(w, key, suite, prefix) // copies key into its chain
	zeroize(key)
	sw.header = make([]byte, 0, len(magic)+len(salt))
	sw.header = append(append(sw.header, magic[:]...), salt...)
	return sw, nil
}

// newAcceptorSaltedConn wraps the accepting side of a handshaken conn for a dialer that
// advertised CapSalt1. It writes with DeriveConnKey(kek, its own fresh salt) and reads with
// kek, which the dialer's fresh seeds made. onAuth runs once, when the dialer's first frame
// opens.
func newAcceptorSaltedConn(conn net.Conn, kek []byte, suite kbc.CipherSuite, onAuth func()) (*SecureConn, error) {
	w, err := newSaltedWriter(conn, kek, suite, NoncePrefixInbound, kbc.LabelAcceptorWrite, acceptorSaltMagic)
	if err != nil {
		return nil, err
	}
	r := NewSecureReader(conn, kek, suite, NoncePrefixOutbound)
	r.onAuth = onAuth
	return newSecureConnParts(conn, suite, NoncePrefixInbound, r, w), nil
}

// newDialerConn wraps the dialing side of a handshaken conn. It writes with kek and reads
// what the acceptor writes: behind a salt header from a build that salts, as it is from an
// older build.
func newDialerConn(conn net.Conn, kek []byte, suite kbc.CipherSuite) *SecureConn {
	return newDialerConnFlight(conn, kek, suite, nil)
}

// newDialerConnFlight is newDialerConn whose first frame carries flight in front of it,
// in the same write: the version-2 handshake leaves with its key confirmation. The
// header is set before the conn exists, so no other goroutine can see it change.
func newDialerConnFlight(conn net.Conn, kek []byte, suite kbc.CipherSuite, flight []byte) *SecureConn {
	r := NewSecureReader(conn, kek, suite, NoncePrefixInbound)
	r.expectSalt(saltOptional, kek, kbc.LabelAcceptorWrite, acceptorSaltMagic, nil)
	w := NewSecureWriterWithPrefix(conn, kek, suite, NoncePrefixOutbound)
	w.header = flight
	return newSecureConnParts(conn, suite, NoncePrefixOutbound, r, w)
}

// NewLaneConn wraps one QUIC lane conn. Every conn of a lane starts from the same lane key,
// so each side writes with DeriveConnKey(laneKey, its own fresh salt) and reads only behind
// the friend's salt header. A salt this process already read under the same lane key is
// refused, so a recorded conn cannot be played again while the lane key lives.
func NewLaneConn(conn net.Conn, laneKey []byte, suite kbc.CipherSuite, writerPrefix uint32) (*SecureConn, error) {
	readerPrefix := oppositePrefix(writerPrefix)
	w, err := newSaltedWriter(conn, laneKey, suite, writerPrefix, kbc.LabelLaneConn, laneSaltMagic)
	if err != nil {
		return nil, err
	}
	r := NewSecureReader(conn, laneKey, suite, readerPrefix)
	keyCopy := append([]byte(nil), laneKey...)
	r.expectSalt(saltRequired, laneKey, kbc.LabelLaneConn, laneSaltMagic, func(salt []byte) error {
		var p [4]byte
		binary.BigEndian.PutUint32(p[:], readerPrefix)
		if !laneSalts.admit(taggedDigest("keibidrop-lane-salt-v1", keyCopy, p[:], salt)) {
			return ErrSaltReplay
		}
		return nil
	})
	return newSecureConnParts(conn, suite, writerPrefix, r, w), nil
}
