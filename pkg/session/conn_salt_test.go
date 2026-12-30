// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: Tests the per-connection salts, the writer key guard, the handshake replay guard and
// ABOUTME: the salt pins: no (key, nonce) pair is ever sealed twice, whichever path builds the conn.

package session

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"flag"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/stretchr/testify/require"
)

const saltHeaderLen = lengthHeaderSize + kbc.ConnSaltSize

// sealedFrame is one frame as it crossed the wire.
type sealedFrame struct {
	nonce []byte
	ct    []byte // ciphertext body, then the tag
}

// parseStream splits a writer's captured output into its salt header (nil when there is none)
// and its frames.
func parseStream(t *testing.T, b []byte, magic [lengthHeaderSize]byte) (salt []byte, frames []sealedFrame) {
	t.Helper()
	if len(b) >= saltHeaderLen && bytes.Equal(b[:lengthHeaderSize], magic[:]) {
		salt = append([]byte(nil), b[lengthHeaderSize:saltHeaderLen]...)
		b = b[saltHeaderLen:]
	}
	for len(b) > 0 {
		require.GreaterOrEqual(t, len(b), lengthHeaderSize)
		n := int(binary.BigEndian.Uint32(b[:lengthHeaderSize]))
		b = b[lengthHeaderSize:]
		require.GreaterOrEqual(t, len(b), n)
		frames = append(frames, sealedFrame{
			nonce: append([]byte(nil), b[:kbc.NonceSize]...),
			ct:    append([]byte(nil), b[kbc.NonceSize:n]...),
		})
		b = b[n:]
	}
	return salt, frames
}

// minCompare is the fewest bytes keystreamReused decides on: by chance, n bytes match with
// odds 2^-8n, so 1 byte matches one pair in 256 and 16 bytes one in 2^128.
const minCompare = 16

// keystreamReused reports whether two frames were sealed under one (key, nonce): then the
// XOR of their ciphertexts equals the XOR of their plaintexts. Frames shorter than
// minCompare are not decided on, so chance cannot pass for reuse.
func keystreamReused(ptA, ptB, ctA, ctB []byte) bool {
	n := min(len(ptA), len(ptB))
	if n < minCompare {
		return false
	}
	for i := range n {
		if ctA[i]^ctB[i] != ptA[i]^ptB[i] {
			return false
		}
	}
	return true
}

// replayConn is a net.Conn that reads captured wire bytes and drops what is written to it.
type replayConn struct {
	writeSink
	r *bytes.Reader
}

func newReplayConn(wire []byte) *replayConn { return &replayConn{r: bytes.NewReader(wire)} }

func (c *replayConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// exchange sends n random messages from one end and checks the other end reads them as sent.
func exchange(t *testing.T, from, to *SecureConn, n int, rng *rand.Rand) {
	t.Helper()
	msgs := make([][]byte, n)
	for i := range msgs {
		msgs[i] = randBytes(rng, 1+rng.IntN(500))
	}
	join := testkit.Go(func() error {
		for _, m := range msgs {
			if _, err := from.Write(m); err != nil {
				return err
			}
		}
		return nil
	})
	for i, m := range msgs {
		got := make([]byte, len(m))
		_, err := io.ReadFull(to, got)
		require.NoErrorf(t, err, "message %d", i)
		require.Equalf(t, m, got, "message %d", i)
	}
	require.NoError(t, join())
}

func randBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

func newRNG(t *testing.T) *rand.Rand {
	seed := uint64(time.Now().UnixNano())
	t.Logf("rng seed %d", seed)
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

// Every redial of a lane starts from the same lane key with its counter at 1, so its conns
// share every nonce. Their salts must give each a key of its own.
func TestLaneConnsNeverShareAKeystream(t *testing.T) {
	for _, suite := range cipherSuites {
		for _, prefix := range []uint32{NoncePrefixOutbound, NoncePrefixInbound} {
			t.Run(string(suite)+"/"+string(prefixBytes(prefix)), func(t *testing.T) {
				laneKey := testkit.RandBytes(t, 32)
				const conns = 4
				salts, firsts, pts := make([][]byte, conns), make([]sealedFrame, conns), make([][]byte, conns)
				for i := range conns {
					sink := &writeSink{}
					sc, err := NewLaneConn(sink, laneKey, suite, prefix)
					require.NoError(t, err)
					pts[i] = testkit.RandBytes(t, 64)
					require.NoError(t, sc.WriteMessage(pts[i]))
					salt, frames := parseStream(t, sink.buf.Bytes(), laneSaltMagic)
					require.Len(t, salt, kbc.ConnSaltSize, "a lane conn leads with its salt header")
					require.Len(t, frames, 1)
					salts[i], firsts[i] = salt, frames[0]
				}
				for i := range conns {
					for j := i + 1; j < conns; j++ {
						require.Equal(t, firsts[i].nonce, firsts[j].nonce, "every conn starts at counter 1")
						require.NotEqual(t, salts[i], salts[j])
						require.Falsef(t, keystreamReused(pts[i], pts[j], firsts[i].ct, firsts[j].ct),
							"lane conns %d and %d share a keystream", i, j)
					}
				}
			})
		}
	}
}

// The accepting side's key comes from the dialer's seeds, which a replay brings back. Its
// salt must give each accepted conn a key of its own all the same.
func TestAcceptorSaltedConnsNeverShareAKeystream(t *testing.T) {
	for _, suite := range cipherSuites {
		t.Run(string(suite), func(t *testing.T) {
			kek := testkit.RandBytes(t, 32)
			const conns = 3
			salts, firsts, pts := make([][]byte, conns), make([]sealedFrame, conns), make([][]byte, conns)
			for i := range conns {
				sink := &writeSink{}
				sc, err := newAcceptorSaltedConn(sink, kek, suite, nil)
				require.NoError(t, err)
				pts[i] = testkit.RandBytes(t, 64)
				require.NoError(t, sc.WriteMessage(pts[i]))
				salt, frames := parseStream(t, sink.buf.Bytes(), acceptorSaltMagic)
				require.Len(t, salt, kbc.ConnSaltSize)
				require.Len(t, frames, 1)
				salts[i], firsts[i] = salt, frames[0]
			}
			for i := range conns {
				for j := i + 1; j < conns; j++ {
					require.NotEqual(t, salts[i], salts[j])
					require.False(t, keystreamReused(pts[i], pts[j], firsts[i].ct, firsts[j].ct))
				}
			}
		})
	}
}

// The salt only changes where each direction's chain starts: the in-stream ratchet and the
// fold run on it as before, in both directions, with no extra round trip.
func TestLaneConnRatchetsAndFoldsLikeBefore(t *testing.T) {
	testkit.Swap(t, RekeyMsgsThreshold, 4) // a writer ratchets every 4 messages
	rng := newRNG(t)
	for _, suite := range cipherSuites {
		t.Run(string(suite), func(t *testing.T) {
			laneKey := testkit.RandBytes(t, 32)
			c1, c2 := net.Pipe()
			t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
			dialer, err := NewLaneConn(c1, laneKey, suite, NoncePrefixOutbound)
			require.NoError(t, err)
			acceptor, err := NewLaneConn(c2, laneKey, suite, NoncePrefixInbound)
			require.NoError(t, err)
			dialer.SetKeyUpdate(true)
			acceptor.SetKeyUpdate(true)

			exchange(t, dialer, acceptor, 10, rng)
			exchange(t, acceptor, dialer, 10, rng)
			secret := testkit.RandBytes(t, 32)
			acceptor.StageEntropyFold(secret, false)
			dialer.StageEntropyFold(secret, true)
			exchange(t, dialer, acceptor, 10, rng)
			exchange(t, acceptor, dialer, 10, rng)

			require.Greater(t, dialer.WriterEpoch(), uint16(3), "the dialer ratcheted")
			require.Greater(t, acceptor.WriterEpoch(), uint16(3), "the acceptor ratcheted")
		})
	}
}

// A dialer reads a salted acceptor and an older, unsalted one alike, with the ratchet on.
func TestDialerReadsSaltedAndOlderAcceptors(t *testing.T) {
	testkit.Swap(t, RekeyMsgsThreshold, 3)
	rng := newRNG(t)
	for _, suite := range cipherSuites {
		for _, older := range []bool{false, true} {
			name := string(suite) + "/salted"
			if older {
				name = string(suite) + "/older"
			}
			t.Run(name, func(t *testing.T) {
				kek := testkit.RandBytes(t, 32)
				c1, c2 := net.Pipe()
				t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
				dialer := newDialerConn(c1, kek, suite)
				var acceptor *SecureConn
				if older {
					acceptor = NewSecureConn(c2, kek, suite, NoncePrefixInbound)
				} else {
					var err error
					acceptor, err = newAcceptorSaltedConn(c2, kek, suite, nil)
					require.NoError(t, err)
				}
				dialer.SetKeyUpdate(true)
				acceptor.SetKeyUpdate(true)
				exchange(t, acceptor, dialer, 8, rng)
				exchange(t, dialer, acceptor, 8, rng)
				exchange(t, acceptor, dialer, 8, rng)
			})
		}
	}
}

// A lane conn takes nothing but a salted stream: no header, no read.
func TestLaneConnRequiresTheSaltHeader(t *testing.T) {
	laneKey := testkit.RandBytes(t, 32)
	sink := &writeSink{}
	plain := NewSecureConn(sink, laneKey, kbc.CipherChaCha20, NoncePrefixOutbound) // a writer that does not salt
	require.NoError(t, plain.WriteMessage([]byte("no header")))
	lane, err := NewLaneConn(newReplayConn(sink.buf.Bytes()), laneKey, kbc.CipherChaCha20, NoncePrefixInbound)
	require.NoError(t, err)
	_, err = lane.Read(make([]byte, 16))
	require.ErrorIs(t, err, ErrNoSaltHeader)
}

// Taking the header off a salted stream does not turn it into a readable unsalted one.
func TestLaneConnWithItsHeaderStrippedFailsClosed(t *testing.T) {
	laneKey := testkit.RandBytes(t, 32)
	sink := &writeSink{}
	w, err := NewLaneConn(sink, laneKey, kbc.CipherChaCha20, NoncePrefixOutbound)
	require.NoError(t, err)
	require.NoError(t, w.WriteMessage([]byte("salted")))
	stripped := sink.buf.Bytes()[saltHeaderLen:]
	r, err := NewLaneConn(newReplayConn(stripped), laneKey, kbc.CipherChaCha20, NoncePrefixInbound)
	require.NoError(t, err)
	_, err = r.Read(make([]byte, 16))
	require.ErrorIs(t, err, ErrNoSaltHeader)
}

// A recorded lane conn played again is refused: its salt was already read under this lane key.
func TestLaneConnRefusesAReplayedSalt(t *testing.T) {
	for _, suite := range cipherSuites {
		t.Run(string(suite), func(t *testing.T) {
			laneKey := testkit.RandBytes(t, 32)
			sink := &writeSink{}
			w, err := NewLaneConn(sink, laneKey, suite, NoncePrefixOutbound)
			require.NoError(t, err)
			msg := testkit.RandBytes(t, 40)
			require.NoError(t, w.WriteMessage(msg))
			wire := sink.buf.Bytes()

			first, err := NewLaneConn(newReplayConn(wire), laneKey, suite, NoncePrefixInbound)
			require.NoError(t, err)
			got := make([]byte, len(msg))
			_, err = io.ReadFull(first, got)
			require.NoError(t, err)
			require.Equal(t, msg, got)

			again, err := NewLaneConn(newReplayConn(wire), laneKey, suite, NoncePrefixInbound)
			require.NoError(t, err)
			_, err = again.Read(make([]byte, len(msg)))
			require.ErrorIs(t, err, ErrSaltReplay)
		})
	}
}

// The passage point: a second writer from the same key in the same direction refuses to seal,
// whatever built it, and sends nothing.
func TestWriterRefusesAReusedKey(t *testing.T) {
	key := testkit.RandBytes(t, 32)
	first := NewSecureConn(&writeSink{}, key, kbc.CipherChaCha20, NoncePrefixOutbound)
	require.NoError(t, first.WriteMessage([]byte("first")))

	for _, suite := range cipherSuites {
		sink := &writeSink{}
		second := NewSecureConn(sink, key, suite, NoncePrefixOutbound)
		_, err := second.Write([]byte("second"))
		require.ErrorIs(t, err, ErrWriteKeyReused, "suite %s", suite)
		require.Zero(t, sink.buf.Len(), "a refused writer sends nothing")
	}

	other := NewSecureConn(&writeSink{}, key, kbc.CipherChaCha20, NoncePrefixInbound)
	require.NoError(t, other.WriteMessage([]byte("the other direction is its own")), "the other direction is fine")
	require.NoError(t, first.WriteMessage([]byte("the first writer goes on")))

	// The legacy full swap goes through the same point.
	swapped := NewSecureConn(&writeSink{}, testkit.RandBytes(t, 32), kbc.CipherChaCha20, NoncePrefixOutbound)
	swapped.UpdateKey(key)
	_, err := swapped.Write([]byte("swapped onto a used key"))
	require.ErrorIs(t, err, ErrWriteKeyReused)
}

// kdSeed replays a property run: go test -run Property -args -kd.seed=N.
var kdSeed = flag.Uint64("kd.seed", 0, "seed for the salt property test (0 draws one)")

// A property over random schedules: many conns per key, of every kind, random sizes, random
// ratchet cadences and folds. No two frames from different conns may share a keystream, and
// every stream must read back as written.
func TestNoKeystreamEverRepeatsProperty(t *testing.T) {
	seed := *kdSeed
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	t.Logf("seed %d (replay: -args -kd.seed=%d)", seed, seed)
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	type sent struct {
		conn  int
		nonce []byte
		pt    []byte
		ct    []byte
	}
	byNonce := map[string][]sent{}
	conn := 0

	for round := range 30 {
		suite := cipherSuites[rng.IntN(len(cipherSuites))]
		testkit.Swap(t, RekeyMsgsThreshold, uint64(2+rng.IntN(5)))
		laneKey := randBytes(rng, 32)
		kek := randBytes(rng, 32)
		for range 2 + rng.IntN(5) {
			conn++
			kind := rng.IntN(4)
			sink := &writeSink{}
			var w *SecureConn
			var magic [lengthHeaderSize]byte
			var err error
			switch kind {
			case 0, 1: // a lane conn, either side
				prefix := []uint32{NoncePrefixOutbound, NoncePrefixInbound}[kind]
				w, err = NewLaneConn(sink, laneKey, suite, prefix)
				magic = laneSaltMagic
			case 2: // an accepting side, many on one dialer key (a replayed handshake)
				w, err = newAcceptorSaltedConn(sink, kek, suite, nil)
				magic = acceptorSaltMagic
			case 3: // a dialing side: fresh seeds, so a fresh key each time
				w = newDialerConn(sink, randBytes(rng, 32), suite)
			}
			require.NoError(t, err)
			w.SetKeyUpdate(true)

			var fold []byte
			foldAt := -1
			n := 1 + rng.IntN(12)
			if rng.IntN(2) == 0 {
				fold, foldAt = randBytes(rng, 32), rng.IntN(n)
			}
			pts := make([][]byte, n)
			for i := range n {
				if i == foldAt {
					w.StageEntropyFold(fold, true)
				}
				pts[i] = randBytes(rng, minCompare+rng.IntN(400))
				_, err := w.Write(pts[i])
				require.NoErrorf(t, err, "round %d conn %d message %d", round, conn, i)
			}

			wire := sink.buf.Bytes()
			_, frames := parseStream(t, wire, magic)
			require.Len(t, frames, n)
			for i, f := range frames {
				byNonce[string(f.nonce)] = append(byNonce[string(f.nonce)], sent{conn, f.nonce, pts[i], f.ct})
			}

			// The stream reads back as written.
			var r *SecureConn
			switch kind {
			case 0, 1:
				r, err = NewLaneConn(newReplayConn(wire), laneKey, suite, oppositePrefix([]uint32{NoncePrefixOutbound, NoncePrefixInbound}[kind]))
				require.NoError(t, err)
			case 2:
				r = newDialerConn(newReplayConn(wire), kek, suite)
			case 3:
				continue // its key is not kept; the dialer read path is covered by kind 2
			}
			r.SetKeyUpdate(true)
			if fold != nil {
				r.StageEntropyFold(fold, false)
			}
			for i, pt := range pts {
				got := make([]byte, len(pt))
				_, err := io.ReadFull(r, got)
				require.NoErrorf(t, err, "round %d conn %d read %d", round, conn, i)
				require.Equalf(t, pt, got, "round %d conn %d read %d", round, conn, i)
			}
		}
	}

	pairs := 0
	for _, group := range byNonce {
		for i := range group {
			for j := i + 1; j < len(group); j++ {
				if group[i].conn == group[j].conn {
					continue
				}
				pairs++
				require.Falsef(t, keystreamReused(group[i].pt, group[j].pt, group[i].ct, group[j].ct),
					"conns %d and %d sealed under one (key, nonce) %x, compared over %d bytes",
					group[i].conn, group[j].conn, group[i].nonce, min(len(group[i].pt), len(group[j].pt)))
			}
		}
	}
	require.Positive(t, pairs, "the schedule must put many conns on shared nonces")
	t.Logf("%d frame pairs on a shared nonce, none on a shared keystream", pairs)
}

// ---- The handshake: replays, the acceptor salt, the pins ----

// recordHandshake runs dialer's outbound handshake into a sink and returns the bytes it sent.
func recordHandshake(t *testing.T, dialer *Session) []byte {
	t.Helper()
	sink := &writeSink{}
	require.NoError(t, PerformOutboundHandshakeOnConn(dialer, sink))
	return append([]byte(nil), sink.buf.Bytes()...)
}

// editHandshake changes a recorded handshake's fields and keeps its seeds.
func editHandshake(t *testing.T, wire []byte, edit func(*PeerHandshakeMessage)) []byte {
	t.Helper()
	n := binary.BigEndian.Uint32(wire[:lengthHeaderSize])
	var msg PeerHandshakeMessage
	require.NoError(t, json.Unmarshal(wire[lengthHeaderSize:lengthHeaderSize+n], &msg))
	edit(&msg)
	body, err := json.Marshal(msg)
	require.NoError(t, err)
	out := make([]byte, lengthHeaderSize, lengthHeaderSize+len(body))
	binary.BigEndian.PutUint32(out, uint32(len(body))) //nolint:gosec // G115: small test payload
	out = append(out, body...)
	// What followed the message stays: a version-2 dialer's key confirmation.
	return append(out, wire[lengthHeaderSize+n:]...)
}

// deliverHandshake sends wire to acceptor's inbound handshake. It returns acceptor's inbound
// conn and the far end, which reads what acceptor writes.
func deliverHandshake(t *testing.T, acceptor *Session, wire []byte) (*SecureConn, net.Conn, error) {
	t.Helper()
	near, far := net.Pipe()
	t.Cleanup(func() { _ = near.Close(); _ = far.Close() })
	sent := testkit.Go(func() error { _, err := far.Write(wire); return err })
	err := PerformInboundHandshake(acceptor, near)
	if err != nil {
		_ = near.Close()
		_ = sent()
		return nil, far, err
	}
	require.NoError(t, sent())
	return acceptor.InboundConn(), far, nil
}

// acceptorFirstWrite has the acceptor write msg and returns its salt header (nil for none)
// and the frame, as they crossed the wire.
func acceptorFirstWrite(t *testing.T, in *SecureConn, far net.Conn, msg []byte) ([]byte, sealedFrame) {
	t.Helper()
	join := testkit.Go(func() error { _, err := in.Write(msg); return err })
	head := make([]byte, lengthHeaderSize)
	_, err := io.ReadFull(far, head)
	require.NoError(t, err)
	var salt []byte
	if bytes.Equal(head, acceptorSaltMagic[:]) {
		salt = make([]byte, kbc.ConnSaltSize)
		_, err = io.ReadFull(far, salt)
		require.NoError(t, err)
		_, err = io.ReadFull(far, head)
		require.NoError(t, err)
	}
	body := make([]byte, binary.BigEndian.Uint32(head))
	_, err = io.ReadFull(far, body)
	require.NoError(t, err)
	require.NoError(t, join())
	return salt, sealedFrame{nonce: body[:kbc.NonceSize], ct: body[kbc.NonceSize:]}
}

func withoutCap(caps []string, c string) []string {
	return slices.DeleteFunc(slices.Clone(caps), func(x string) bool { return x == c })
}

// A replayed handshake is refused, and refused before it can touch the session: a replay
// whose plain fields were changed on the way changes nothing.
func TestInboundHandshakeRefusesAReplayAndChangesNothing(t *testing.T) {
	alice, bob := legTestPair(t)
	wire := recordHandshake(t, bob)
	in1, _, err := deliverHandshake(t, alice, wire)
	require.NoError(t, err)
	port, sek := alice.PeerPort, slices.Clone(alice.SEKInbound)

	forged := editHandshake(t, wire, func(m *PeerHandshakeMessage) { m.OutboundPort = 26999; m.Name = "not bob" })
	_, _, err = deliverHandshake(t, alice, forged)
	require.ErrorIs(t, err, ErrHandshakeReplay)
	require.Same(t, in1, alice.InboundConn(), "the replay installed no conn")
	require.Equal(t, port, alice.PeerPort, "the replay changed no field")
	require.Equal(t, sek, alice.SEKInbound)
	_, _, name, _ := alice.PeerInfo()
	require.NotEqual(t, "not bob", name)
}

// After a restart the replay guard is empty and a replay gets in. The acceptor salt still
// keeps it from writing under a key it wrote under before.
func TestReplayAfterARestartStillGetsAFreshAcceptorKey(t *testing.T) {
	alice, bob := legTestPair(t)
	wire := recordHandshake(t, bob)
	in1, far1, err := deliverHandshake(t, alice, wire)
	require.NoError(t, err)
	msgA, msgB := testkit.RandBytes(t, 64), testkit.RandBytes(t, 64)
	salt1, f1 := acceptorFirstWrite(t, in1, far1, msgA)
	require.Len(t, salt1, kbc.ConnSaltSize, "bob advertises the cap, so alice salts")

	resetReplayMemoriesForTest() // the restart: no replay guard, no writer keys
	in2, far2, err := deliverHandshake(t, alice, wire)
	require.NoError(t, err, "with the guard gone the replay is taken")
	salt2, f2 := acceptorFirstWrite(t, in2, far2, msgB)

	require.NotEqual(t, salt1, salt2)
	require.Equal(t, f1.nonce, f2.nonce, "both conns start at counter 1")
	require.False(t, keystreamReused(msgA, msgB, f1.ct, f2.ct), "the replay brought a keystream back")
}

// A friend whose frame opened under a salted handshake is pinned: a later handshake from
// them with the cap stripped is refused.
func TestAStrippedSaltCapIsRefusedForAPinnedFriend(t *testing.T) {
	alice, bob := legTestPair(t)
	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
	join := testkit.Go(func() error { return PerformOutboundHandshakeOnConn(bob, c1) })
	require.NoError(t, PerformInboundHandshake(alice, c2))
	require.NoError(t, join())
	_, bobOut := bob.BothConns()
	exchange(t, bobOut, alice.InboundConn(), 1, newRNG(t))
	require.True(t, saltPinned(bob.OwnFingerprint), "an opened frame pins bob")

	stripped := editHandshake(t, recordHandshake(t, bob), func(m *PeerHandshakeMessage) {
		m.Caps = withoutCap(m.Caps, CapSalt1)
	})
	_, _, err := deliverHandshake(t, alice, stripped)
	require.ErrorIs(t, err, ErrSaltDowngrade)
}

// A stranger who sends bob's public keys and the cap, with seeds of its own, opens nothing,
// so it pins nobody: bob on an older build is still welcome after it.
func TestOnlyAnOpenedFramePins(t *testing.T) {
	alice, bob := legTestPair(t)
	junk := editHandshake(t, recordHandshake(t, bob), func(m *PeerHandshakeMessage) {
		m.EncSeeds["x25519"] = encodeBase64(testkit.RandBytes(t, 32))
	})
	in, far, err := deliverHandshake(t, alice, junk)
	require.NoError(t, err, "nothing tells the acceptor before a frame comes")

	frame := make([]byte, lengthHeaderSize+kbc.NonceSize+32)
	binary.BigEndian.PutUint32(frame, uint32(kbc.NonceSize+32))
	binary.BigEndian.PutUint32(frame[lengthHeaderSize:], NoncePrefixOutbound)
	copy(frame[lengthHeaderSize+kbc.NonceSize:], testkit.RandBytes(t, 32))
	sent := testkit.Go(func() error { _, err := far.Write(frame); return err })
	_, err = in.Read(make([]byte, 16))
	require.Error(t, err, "the stranger's frame does not open")
	_ = sent()
	require.False(t, saltPinned(bob.OwnFingerprint))

	older := editHandshake(t, recordHandshake(t, bob), func(m *PeerHandshakeMessage) {
		m.Caps = withoutCap(m.Caps, CapSalt1)
	})
	_, _, err = deliverHandshake(t, alice, older)
	require.NoError(t, err, "bob on an older build is welcome")
}

// A dialer on an older build gets the unsalted replies it can read.
func TestAnOlderDialerGetsAnUnsaltedAcceptor(t *testing.T) {
	alice, bob := legTestPair(t)
	older := editHandshake(t, recordHandshake(t, bob), func(m *PeerHandshakeMessage) {
		m.Caps = withoutCap(m.Caps, CapSalt1)
	})
	in, far, err := deliverHandshake(t, alice, older)
	require.NoError(t, err)
	msg := testkit.RandBytes(t, 50)
	salt, f := acceptorFirstWrite(t, in, far, msg)
	require.Nil(t, salt, "no header for a dialer that did not ask")

	wire := make([]byte, lengthHeaderSize, lengthHeaderSize+len(f.nonce)+len(f.ct))
	binary.BigEndian.PutUint32(wire, uint32(len(f.nonce)+len(f.ct))) //nolint:gosec // G115: small
	wire = append(append(wire, f.nonce...), f.ct...)
	r := NewSecureConn(newReplayConn(wire), bob.SEKOutbound, alice.NegotiatedSuite(), NoncePrefixOutbound)
	got := make([]byte, len(msg))
	_, err = io.ReadFull(r, got)
	require.NoError(t, err)
	require.Equal(t, msg, got)
}
