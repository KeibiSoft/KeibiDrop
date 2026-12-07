// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The desktop half of the WebRTC lane on pion: one peer connection, two detached data
// ABOUTME: channels as net.Conns, the offerer (Dial) and the answerer (Accept) with trickle ICE.

//go:build !js && !android && !ios

package rtc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/pion/datachannel"
	"github.com/pion/webrtc/v4"
)

// Available says this build carries the WebRTC lane (pion is compiled in).
const Available = true

const (
	labelOut = "out" // the offerer writes, the answerer reads
	labelIn  = "in"  // the offerer reads, the answerer writes

	// readBufferSize holds the largest message a peer may send in one read.
	// Our peers write ChunkSize; a browser never sends more than 256 KiB.
	readBufferSize = 256 << 10

	defaultTimeout = 12 * time.Second

	iceDisconnectedTimeout = 5 * time.Second
	iceFailedTimeout       = 10 * time.Second
	iceKeepaliveInterval   = 2 * time.Second
	stunGatherTimeout      = 3 * time.Second
	// The UDP ports ICE may bind: KeibiDrop's documented range, open where a
	// desktop opens anything at all (newPeerConnection).
	icePortMin = 26000
	icePortMax = 27000
)

// ErrConnectionFailed is the peer connection reaching the failed or closed
// state.
var ErrConnectionFailed = errors.New("rtc: the peer connection failed")

// Conn is one data channel as a net.Conn: Read drains one message at a time,
// Write cuts bytes into ChunkSize messages. Writes block while the SCTP send
// buffer is full, which is the backpressure.
type Conn struct {
	dc   datachannel.ReadWriteCloserDeadliner
	addr Addr

	readMu  sync.Mutex
	rbuf    []byte
	rhead   int
	rtail   int
	writeMu sync.Mutex

	closeOnce sync.Once
	onClose   func()
}

func newConn(dc datachannel.ReadWriteCloserDeadliner, addr Addr, onClose func()) *Conn {
	return &Conn{dc: dc, addr: addr, rbuf: make([]byte, readBufferSize), onClose: onClose}
}

// Read copies the next bytes of the stream into p: the rest of the message
// being drained, or the next message.
func (c *Conn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for c.rhead == c.rtail {
		n, err := c.dc.Read(c.rbuf)
		if err != nil {
			return 0, mapStreamErr(err)
		}
		// An empty message carries nothing; read on.
		c.rhead, c.rtail = 0, n
	}
	n := copy(p, c.rbuf[c.rhead:c.rtail])
	c.rhead += n
	return n, nil
}

// Write sends p as messages of at most ChunkSize, in order.
func (c *Conn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	total := 0
	for len(p) > 0 {
		n := len(p)
		if n > ChunkSize {
			n = ChunkSize
		}
		if _, err := c.dc.Write(p[:n]); err != nil {
			return total, mapStreamErr(err)
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

// Close ends this channel. The peer connection ends with its last channel.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.dc.Close()
		if c.onClose != nil {
			c.onClose()
		}
	})
	return nil
}

// LocalAddr names the transport.
func (c *Conn) LocalAddr() net.Addr { return Addr{} }

// RemoteAddr is the selected candidate pair's far side, when known.
func (c *Conn) RemoteAddr() net.Addr { return c.addr }

// SetDeadline sets both deadlines.
func (c *Conn) SetDeadline(t time.Time) error {
	if err := c.dc.SetReadDeadline(t); err != nil {
		return err
	}
	return c.dc.SetWriteDeadline(t)
}

// SetReadDeadline bounds Read, as on a TCP conn.
func (c *Conn) SetReadDeadline(t time.Time) error { return c.dc.SetReadDeadline(t) }

// SetWriteDeadline bounds a blocked Write.
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.dc.SetWriteDeadline(t) }

// mapStreamErr turns pion's stream errors into the ones net.Conn readers test
// for: a deadline keeps os.ErrDeadlineExceeded in its chain already; a closed
// or reset stream reads as EOF.
func mapStreamErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, os.ErrDeadlineExceeded):
		return err
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe):
		return io.EOF
	}
	return err
}

var _ net.Conn = (*Conn)(nil)

// newPeerConnection builds the API every attempt uses: detached channels with
// blocking writes, UDP only, bounded ICE timers, STUN from the config.
func newPeerConnection(cfg Config) (*webrtc.PeerConnection, error) {
	se := webrtc.SettingEngine{}
	se.DetachDataChannels()
	se.EnableDataChannelBlockWrite(true)
	// Measurement knobs, unset in every shipped build: the SCTP receive window
	// (pion's default is 1 MiB) and the message size this side writes. A change
	// of a default is tested cross-continent first.
	if v := os.Getenv("KD_RTC_SCTP_RECV_BYTES"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 32); err == nil && n > 0 {
			se.SetSCTPMaxReceiveBufferSize(uint32(n))
		}
	}
	// SCTP zero checksum (RFC 9653): DTLS already authenticates every packet,
	// so the CRC32c is work for nothing. Used only when both sides offer it.
	if os.Getenv("KD_RTC_SCTP_ZERO_CHECKSUM") == "1" {
		se.EnableSCTPZeroChecksum(true)
	}
	se.SetICETimeouts(iceDisconnectedTimeout, iceFailedTimeout, iceKeepaliveInterval)
	se.SetSTUNGatherTimeout(stunGatherTimeout)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	// ICE binds its UDP sockets inside KeibiDrop's documented port range, which
	// a public host opens for the QUIC lane, so a browser's checks pass its
	// firewall. Behind a home NAT the range changes nothing.
	if err := se.SetEphemeralUDPPortRange(icePortMin, icePortMax); err != nil {
		return nil, err
	}
	switch {
	case cfg.NoInterfaces:
		se.SetInterfaceFilter(func(string) bool { return false })
	case len(cfg.Interfaces) > 0:
		allowed := map[string]bool{}
		for _, n := range cfg.Interfaces {
			allowed[n] = true
		}
		se.SetInterfaceFilter(func(name string) bool { return allowed[name] })
	}
	if cfg.Loopback && !cfg.NoInterfaces {
		se.SetIncludeLoopbackCandidate(true)
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))
	conf := webrtc.Configuration{}
	if len(cfg.STUN) > 0 {
		conf.ICEServers = []webrtc.ICEServer{{URLs: cfg.STUN}}
	}
	return api.NewPeerConnection(conf)
}

// attempt is the state one Dial or Accept shares between its callbacks.
type attempt struct {
	ctx    context.Context
	cancel context.CancelFunc
	pc     *webrtc.PeerConnection
	sig    *Signaler
	id     string

	opened chan openedChannel
	failed chan error

	posts chan Signal
	done  chan struct{}

	legMu   sync.Mutex
	legs    *Legs
	closed  int
	lastSeq uint64 // under legMu: the newest seq pollInto read
}

type openedChannel struct {
	label string
	dc    datachannel.ReadWriteCloserDeadliner
}

func newAttempt(parent context.Context, sig *Signaler, cfg Config, id string) (*attempt, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	pc, err := newPeerConnection(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, cfg.Timeout)
	a := &attempt{
		ctx: ctx, cancel: cancel, pc: pc, sig: sig, id: id,
		opened: make(chan openedChannel, 2),
		failed: make(chan error, 2),
		posts:  make(chan Signal, 64),
		done:   make(chan struct{}),
	}
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		switch s {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			select {
			case a.failed <- fmt.Errorf("%w: %s", ErrConnectionFailed, s):
			default:
			}
			a.legMu.Lock()
			l := a.legs
			a.legMu.Unlock()
			// A failure after the legs are up wakes their readers with EOF.
			if l != nil {
				_ = l.In.Close()
				_ = l.Out.Close()
			}
		default:
		}
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			a.post(Signal{ID: id, End: true})
			return
		}
		init := c.ToJSON()
		a.post(Signal{ID: id, Candidate: &Candidate{
			Candidate: init.Candidate, SDPMid: init.SDPMid, SDPMLineIndex: init.SDPMLineIndex, UsernameFragment: init.UsernameFragment,
		}})
	})
	go a.poster()
	return a, nil
}

// post queues a message for the poster goroutine, which keeps the relay's
// order the order of the calls: candidates follow the offer or answer that
// was posted before them.
func (a *attempt) post(s Signal) {
	select {
	case a.posts <- s:
	case <-a.done:
	}
}

func (a *attempt) poster() {
	for {
		select {
		case s := <-a.posts:
			// A full queue or a lost post costs one candidate; ICE still
			// connects on the ones that arrived, or the attempt times out.
			_, _ = a.sig.Post(a.ctx, RoleICE, s)
		case <-a.done:
			return
		}
	}
}

// watch detaches a channel once it opens and reports it.
func (a *attempt) watch(dc *webrtc.DataChannel) {
	dc.OnOpen(func() {
		rw, err := dc.DetachWithDeadline()
		if err != nil {
			select {
			case a.failed <- fmt.Errorf("rtc: detach %s: %w", dc.Label(), err):
			default:
			}
			return
		}
		a.opened <- openedChannel{label: dc.Label(), dc: rw}
	})
}

// finish ends the attempt's signaling. A successful attempt keeps the peer
// connection; a failed one closes it.
func (a *attempt) finish(ok bool) {
	close(a.done)
	a.cancel()
	if !ok {
		_ = a.pc.Close()
	}
}

// legClosed counts a conn's close; the second closes the peer connection.
func (a *attempt) legClosed() {
	a.legMu.Lock()
	a.closed++
	last := a.closed == 2
	a.legMu.Unlock()
	if last {
		_ = a.pc.Close()
	}
}

// await waits for both channels, maps them to In and Out by label for the
// role, and returns the legs.
func (a *attempt) await(offerer bool) (*Legs, error) {
	var in, out datachannel.ReadWriteCloserDeadliner
	for in == nil || out == nil {
		select {
		case ch := <-a.opened:
			// The offerer created "out" to write and "in" to read; the
			// answerer sees the same labels from the other end.
			switch {
			case ch.label == labelOut && offerer, ch.label == labelIn && !offerer:
				out = ch.dc
			case ch.label == labelIn && offerer, ch.label == labelOut && !offerer:
				in = ch.dc
			default:
				_ = ch.dc.Close()
			}
		case err := <-a.failed:
			return nil, err
		case <-a.ctx.Done():
			return nil, fmt.Errorf("rtc: no connection within the bound: %w", a.ctx.Err())
		}
	}
	addr := Addr{Remote: a.remote()}
	legs := &Legs{Remote: addr.Remote, closer: a.pc.Close}
	legs.In = newConn(in, addr, a.legClosed)
	legs.Out = newConn(out, addr, a.legClosed)
	a.legMu.Lock()
	legs.LastSeq = a.lastSeq
	a.legs = legs
	a.legMu.Unlock()
	return legs, nil
}

// remote names the selected candidate pair's far side, best effort.
func (a *attempt) remote() string {
	sctp := a.pc.SCTP()
	if sctp == nil || sctp.Transport() == nil || sctp.Transport().ICETransport() == nil {
		return ""
	}
	pair, err := sctp.Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Remote == nil {
		return ""
	}
	return net.JoinHostPort(pair.Remote.Address, fmt.Sprint(pair.Remote.Port))
}

// addCandidate feeds a trickled candidate to ICE.
func (a *attempt) addCandidate(c *Candidate) error {
	if c == nil {
		return nil
	}
	return a.pc.AddICECandidate(webrtc.ICECandidateInit{
		Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex, UsernameFragment: c.UsernameFragment,
	})
}

// pollInto reads the peer's queue after cursor into out until ctx ends.
func (a *attempt) pollInto(after uint64, out chan<- Message) {
	for {
		msgs, err := a.sig.Poll(a.ctx, after)
		if err != nil {
			select {
			case a.failed <- err:
			default:
			}
			return
		}
		for _, m := range msgs {
			after = m.Seq
			a.legMu.Lock()
			a.lastSeq = m.Seq
			a.legMu.Unlock()
			select {
			case out <- m:
			case <-a.ctx.Done():
				return
			}
		}
		if a.ctx.Err() != nil {
			return
		}
	}
}

// Dial is the offerer: it posts an offer for a fresh attempt id, trickles its
// candidates, applies the answer and the peer's candidates, and returns both
// legs once both channels open.
func Dial(ctx context.Context, sig *Signaler, cfg Config) (*Legs, error) {
	id, err := NewID()
	if err != nil {
		return nil, err
	}
	a, err := newAttempt(ctx, sig, cfg, id)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() { a.finish(ok) }()

	ordered := true
	out, err := a.pc.CreateDataChannel(labelOut, &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		return nil, err
	}
	in, err := a.pc.CreateDataChannel(labelIn, &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		return nil, err
	}
	a.watch(out)
	a.watch(in)

	offer, err := a.pc.CreateOffer(nil)
	if err != nil {
		return nil, err
	}
	// The offer goes out before gathering starts, so every candidate the
	// poster sends follows it in the queue.
	if _, err := sig.Post(a.ctx, RoleOffer, Signal{ID: id, SDP: offer.SDP}); err != nil {
		return nil, err
	}
	if err := a.pc.SetLocalDescription(offer); err != nil {
		return nil, err
	}

	msgs := make(chan Message, 16)
	go a.pollInto(0, msgs)

	answered := false
	var held []*Candidate
	for {
		select {
		case m := <-msgs:
			if m.Signal.ID != id {
				continue
			}
			switch m.Role {
			case RoleAnswer:
				if answered {
					continue
				}
				if err := a.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: m.Signal.SDP}); err != nil {
					return nil, fmt.Errorf("rtc: answer: %w", err)
				}
				answered = true
				for _, c := range held {
					_ = a.addCandidate(c)
				}
				held = nil
			case RoleICE:
				if m.Signal.Candidate == nil {
					continue
				}
				if !answered {
					held = append(held, m.Signal.Candidate)
					continue
				}
				_ = a.addCandidate(m.Signal.Candidate)
			}
		case ch := <-a.opened:
			// Put it back for await, which maps the labels.
			a.opened <- ch
			legs, err := a.await(true)
			if err != nil {
				return nil, err
			}
			ok = true
			return legs, nil
		case err := <-a.failed:
			return nil, err
		case <-a.ctx.Done():
			return nil, fmt.Errorf("rtc: no answer within the bound: %w", a.ctx.Err())
		}
	}
}

// Accept is the answerer: given the peer's offer as read from the queue, it
// answers, trickles its candidates, applies the peer's, and returns the legs
// once both channels are open.
func Accept(ctx context.Context, sig *Signaler, offer Message, cfg Config) (*Legs, error) {
	if offer.Role != RoleOffer || offer.Signal.SDP == "" {
		return nil, errors.New("rtc: not an offer")
	}
	a, err := newAttempt(ctx, sig, cfg, offer.Signal.ID)
	if err != nil {
		return nil, err
	}
	a.lastSeq = offer.Seq
	ok := false
	defer func() { a.finish(ok) }()

	a.pc.OnDataChannel(func(dc *webrtc.DataChannel) { a.watch(dc) })

	if err := a.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer.Signal.SDP}); err != nil {
		return nil, fmt.Errorf("rtc: offer: %w", err)
	}
	answer, err := a.pc.CreateAnswer(nil)
	if err != nil {
		return nil, err
	}
	if _, err := sig.Post(a.ctx, RoleAnswer, Signal{ID: offer.Signal.ID, SDP: answer.SDP}); err != nil {
		return nil, err
	}
	if err := a.pc.SetLocalDescription(answer); err != nil {
		return nil, err
	}

	msgs := make(chan Message, 16)
	go a.pollInto(offer.Seq, msgs)

	for {
		select {
		case m := <-msgs:
			if m.Signal.ID != offer.Signal.ID || m.Role != RoleICE || m.Signal.Candidate == nil {
				continue
			}
			_ = a.addCandidate(m.Signal.Candidate)
		case ch := <-a.opened:
			a.opened <- ch
			legs, err := a.await(false)
			if err != nil {
				return nil, err
			}
			ok = true
			return legs, nil
		case err := <-a.failed:
			return nil, err
		case <-a.ctx.Done():
			return nil, fmt.Errorf("rtc: no connection within the bound: %w", a.ctx.Err())
		}
	}
}

func init() {
	// KD_RTC_CHUNK_BYTES: the message size this side writes, for a measurement
	// run only. A browser takes at most 256 KiB per message.
	if v := os.Getenv("KD_RTC_CHUNK_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= readBufferSize {
			ChunkSize = n
		}
	}
}
