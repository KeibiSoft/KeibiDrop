// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: WebRTC signaling through the relay's /rtc queues: the tokens and keys of a pair,
// ABOUTME: the sealed offer, answer and candidate messages, and the long-poll client both peers run.

// Package rtc gives a browser friend a direct lane: one WebRTC peer connection
// whose two ordered data channels carry the PQC handshake and SecureConn. This
// file is the half the desktop and the browser share: relay signaling.
package rtc

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/hkdf"

	kbc "github.com/KeibiSoft/KeibiDrop/pkg/crypto"
)

const (
	// TokenLabel and KeyLabel are the HKDF labels of the rtc family: a token
	// the relay indexes a queue by, a key that seals its blobs. Both derive
	// from the pair in order, sender first, so each direction has its own.
	TokenLabel = "keibidrop-rtc-token-v1" // #nosec G101 -- an HKDF label, not a credential
	KeyLabel   = "keibidrop-rtc-key-v1"

	// The three roles the relay accepts on POST /rtc.
	RoleOffer  = "offer"
	RoleAnswer = "answer"
	RoleICE    = "ice"

	// MaxBlob is the relay's cap on one message body.
	MaxBlob = 16 << 10

	// OfferMaxAge is how old an offer may be and still be answered. An offerer
	// gives up long before, so an older offer belongs to an attempt that took
	// another lane.
	OfferMaxAge = 20 * time.Second

	// PollTimeout bounds one GET /rtc on the client; the relay holds 25 s.
	PollTimeout = 40 * time.Second

	// DefaultSTUN is the bridge host's STUN responder, used by both peers so
	// they gather the same kind of server-reflexive candidates. No TURN.
	DefaultSTUN = "stun:stun.keibidrop.com:3478"

	keySize = 32
)

var (
	// ErrNoRoute is a relay without /rtc (0.5.x): the lane is off for this
	// session.
	ErrNoRoute = errors.New("the relay has no rtc route")
	// ErrQueueFull is the relay refusing a post because the queue holds 64.
	ErrQueueFull = errors.New("the relay's rtc queue is full")
	// ErrBlob is a message that does not open under the pair's key, or a
	// malformed one. Such a message is skipped, never fatal: a stranger who
	// guessed the token can post, but cannot make a peer act.
	ErrBlob = errors.New("rtc message does not open")
)

// derive is the HKDF-SHA512 of the relay-object family: no salt, the label as
// info, 32 bytes, over the SHA-512 of the pair in order. It lives here so the
// browser peer carries the same construction.
func derive(label, sender, receiver string) ([]byte, error) {
	if sender == "" || receiver == "" {
		return nil, errors.New("rtc: a fingerprint is empty")
	}
	ikm := sha512.Sum512([]byte(sender + ":" + receiver))
	out := make([]byte, keySize)
	if _, err := io.ReadFull(hkdf.New(sha512.New, ikm[:], nil, []byte(label)), out); err != nil {
		return nil, err
	}
	return out, nil
}

// DeriveToken is the relay token the sender posts under and the receiver reads
// under: HKDF(TokenLabel) over the pair, sender first.
func DeriveToken(sender, receiver string) ([]byte, error) {
	return derive(TokenLabel, sender, receiver)
}

// DeriveKey is the key the sender's messages are sealed with, over the same
// input as DeriveToken. A key per direction means a blob the relay copied into
// the other queue does not open.
func DeriveKey(sender, receiver string) ([]byte, error) {
	return derive(KeyLabel, sender, receiver)
}

// Candidate is one trickled ICE candidate, in the shape RTCIceCandidateInit has
// in the browser and ICECandidateInit has in pion.
type Candidate struct {
	Candidate        string  `json:"candidate"`
	SDPMid           *string `json:"sdpMid,omitempty"`
	SDPMLineIndex    *uint16 `json:"sdpMLineIndex,omitempty"`
	UsernameFragment *string `json:"usernameFragment,omitempty"`
}

// Signal is the plaintext of one message. The offerer draws ID for its attempt
// and every message of the attempt repeats it, so an answer or a candidate from
// an earlier attempt, still in the queue, is told apart and dropped.
type Signal struct {
	ID        string     `json:"id"`
	SDP       string     `json:"sdp,omitempty"`
	Candidate *Candidate `json:"candidate,omitempty"`
	// End says the sender has no more candidates (end of gathering).
	End    bool   `json:"end,omitempty"`
	SentAt int64  `json:"sent_at"`
	Nonce  string `json:"nonce"`
}

// Age is how long ago the sender says it sent the message.
func (s Signal) Age(now time.Time) time.Duration {
	return now.Sub(time.Unix(s.SentAt, 0))
}

// Message is one queue entry as read back: the relay's seq (the read cursor),
// the plaintext role, and the opened signal.
type Message struct {
	Seq    uint64
	Role   string
	Signal Signal
}

// NewID draws an attempt id: 8 random bytes as base64url.
func NewID() (string, error) {
	b, err := kbc.RandomBytes(8)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Seal encrypts one signal under key and returns the blob the relay stores.
func Seal(key []byte, s Signal) (string, error) {
	if s.Nonce == "" {
		n, err := kbc.RandomBytes(16)
		if err != nil {
			return "", err
		}
		s.Nonce = base64.RawURLEncoding.EncodeToString(n)
	}
	if s.SentAt == 0 {
		s.SentAt = time.Now().Unix()
	}
	plain, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	ct, err := kbc.Encrypt(key, plain)
	if err != nil {
		return "", err
	}
	blob := base64.RawURLEncoding.EncodeToString(ct)
	if len(blob) > MaxBlob {
		return "", fmt.Errorf("rtc: message of %d bytes is over the relay's cap", len(blob))
	}
	return blob, nil
}

// Open decrypts a blob under key. ErrBlob wraps every failure.
func Open(key []byte, blob string) (Signal, error) {
	var s Signal
	ct, err := base64.RawURLEncoding.DecodeString(blob)
	if err != nil {
		return s, fmt.Errorf("%w: %v", ErrBlob, err)
	}
	plain, err := kbc.Decrypt(key, ct)
	if err != nil {
		return s, fmt.Errorf("%w: %v", ErrBlob, err)
	}
	if err := json.Unmarshal(plain, &s); err != nil {
		return s, fmt.Errorf("%w: %v", ErrBlob, err)
	}
	if s.ID == "" {
		return s, fmt.Errorf("%w: no attempt id", ErrBlob)
	}
	return s, nil
}

// Signaler is one pair's view of the relay: it posts under the (own, peer)
// token and key, and reads under (peer, own).
type Signaler struct {
	client    *http.Client
	endpoint  string
	postToken string
	readToken string
	postKey   []byte
	readKey   []byte
}

// NewSignaler derives both directions for the pair. client is the HTTP client
// of the caller; it must allow PollTimeout on a request, or the long-poll ends
// early with a transport error and the caller polls again.
func NewSignaler(client *http.Client, relayBase, own, peer string) (*Signaler, error) {
	if client == nil {
		client = &http.Client{Timeout: PollTimeout}
	}
	pt, err := DeriveToken(own, peer)
	if err != nil {
		return nil, err
	}
	pk, err := DeriveKey(own, peer)
	if err != nil {
		return nil, err
	}
	rt, err := DeriveToken(peer, own)
	if err != nil {
		return nil, err
	}
	rk, err := DeriveKey(peer, own)
	if err != nil {
		return nil, err
	}
	return &Signaler{
		client:    client,
		endpoint:  strings.TrimRight(relayBase, "/") + "/rtc",
		postToken: base64.RawURLEncoding.EncodeToString(pt),
		readToken: base64.RawURLEncoding.EncodeToString(rt),
		postKey:   pk,
		readKey:   rk,
	}, nil
}

// Post seals s and posts it under role. It returns the relay's seq.
func (sg *Signaler) Post(ctx context.Context, role string, s Signal) (uint64, error) {
	blob, err := Seal(sg.postKey, s)
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(map[string]string{"role": role, "blob": blob})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sg.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+sg.postToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := sg.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("rtc post: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK:
	case http.StatusNotFound:
		return 0, ErrNoRoute
	case http.StatusTooManyRequests:
		return 0, ErrQueueFull
	default:
		return 0, fmt.Errorf("rtc post: relay answered %d", resp.StatusCode)
	}
	var out struct {
		Seq uint64 `json:"seq"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out); err != nil {
		return 0, fmt.Errorf("rtc post: %w", err)
	}
	return out.Seq, nil
}

// Poll reads the messages after seq, holding on the relay while there are none,
// and opens each. A blob that does not open is skipped but advances the cursor.
// ErrNoRoute on a relay without the route.
func (sg *Signaler) Poll(ctx context.Context, after uint64) ([]Message, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sg.endpoint+"?after="+strconv.FormatUint(after, 10), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+sg.readToken)
	resp, err := sg.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil
		}
		return nil, fmt.Errorf("rtc poll: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNoContent:
		return nil, nil
	case http.StatusNotFound:
		return nil, ErrNoRoute
	case http.StatusTooManyRequests:
		return nil, ErrQueueFull
	default:
		return nil, fmt.Errorf("rtc poll: relay answered %d", resp.StatusCode)
	}
	var raw struct {
		Messages []struct {
			Seq  uint64 `json:"seq"`
			Role string `json:"role"`
			Blob string `json:"blob"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("rtc poll: %w", err)
	}
	out := make([]Message, 0, len(raw.Messages))
	for _, m := range raw.Messages {
		s, err := Open(sg.readKey, m.Blob)
		if err != nil {
			continue
		}
		out = append(out, Message{Seq: m.Seq, Role: m.Role, Signal: s})
	}
	return out, nil
}

// Legs are the two one-way conns of one peer connection: In carries the peer's
// bytes to this side, Out this side's bytes to the peer. Close ends both and
// the peer connection under them.
type Legs struct {
	In  net.Conn
	Out net.Conn
	// Remote names the selected candidate pair's far address, for a log line.
	Remote string
	// LastSeq is the newest queue seq the attempt read. A caller that keeps a
	// cursor per peer continues from it, so no later attempt answers this
	// offer.
	LastSeq uint64
	closer  func() error
}

// Close ends the peer connection and both conns.
func (l *Legs) Close() error {
	if l == nil {
		return nil
	}
	if l.In != nil {
		_ = l.In.Close()
	}
	if l.Out != nil {
		_ = l.Out.Close()
	}
	if l.closer != nil {
		return l.closer()
	}
	return nil
}

// Config is what a Dial or an Accept needs beside the signaler.
type Config struct {
	// STUN lists the ICE servers as URLs ("stun:host:port"); none gathers host
	// candidates only, which connects on one LAN and not across NATs.
	STUN []string
	// Timeout bounds the whole attempt: signaling, ICE and the channels
	// opening.
	Timeout time.Duration
	// Loopback includes loopback candidates, so two peers on one host pair.
	Loopback bool
	// Interfaces limits gathering to these interface names; empty means all.
	Interfaces []string
	// NoInterfaces gathers on no interface at all: the lane is offered and
	// never connects, which is how a network that drops UDP looks to the far
	// side.
	NoInterfaces bool
}

// Addr is the address a data channel conn reports: the network name and the
// selected candidate pair's far side when known.
type Addr struct{ Remote string }

// Network names the transport.
func (Addr) Network() string { return "webrtc" }

// String is the far address, or the network name before one is known.
func (a Addr) String() string {
	if a.Remote == "" {
		return "webrtc"
	}
	return a.Remote
}

// AwaitOffer polls the peer's queue after cursor until a fresh offer arrives or
// ctx ends, and returns the cursor to continue from. An offer older than
// OfferMaxAge is skipped.
func AwaitOffer(ctx context.Context, sig *Signaler, cursor uint64) (*Message, uint64, error) {
	for {
		msgs, err := sig.Poll(ctx, cursor)
		if err != nil {
			return nil, cursor, err
		}
		for _, m := range msgs {
			cursor = m.Seq
			if m.Role != RoleOffer || m.Signal.SDP == "" {
				continue
			}
			if age := m.Signal.Age(time.Now()); age > OfferMaxAge || age < -OfferMaxAge {
				continue
			}
			return &m, cursor, nil
		}
		if ctx.Err() != nil {
			return nil, cursor, nil
		}
	}
}

// ChunkSize is the largest message a KeibiDrop peer writes on a data channel:
// safe for Chrome and pion, and small enough that reads do not wait long behind
// each other. A var so a measurement run can raise it.
var ChunkSize = 64 << 10
