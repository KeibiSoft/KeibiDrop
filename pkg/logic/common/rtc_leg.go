// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: The WebRTC leg of the connect flow, for a browser friend: the creator's
// ABOUTME: round answers an offer from the relay's rtc queue, the joiner offers; the bridge stays the fallback.

package common

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/KeibiSoft/KeibiDrop/pkg/transport/rtc"
)

func init() {
	// A cap is never a promise: only a build that carries pion offers the lane.
	if rtc.Available {
		session.AdvertiseCap(session.CapRTC)
	}
}

const (
	// rtcJoinTimeout bounds the joiner's whole attempt: offer, answer, ICE and
	// the channels opening. Past it the joiner takes the bridge, as the browser
	// does (rtc.OfferMaxAge is longer on purpose).
	rtcJoinTimeout = 12 * time.Second
	// rtcAcceptGrace is how long the creator's leg, once an offer arrived,
	// waits for the channels past the end of its round.
	rtcAcceptGrace = 8 * time.Second
)

// rtcInboundWait bounds the joiner's wait for the creator's flight on the new
// lane: the creator answers right after reading ours, with no dial. A variable
// because bridgeRoundWait is one (the round test shrinks it).
var rtcInboundWait = 2 * bridgeRoundWait.Load()

// rtcLegHolder is one create's WebRTC state across its rounds: the queue cursor
// (an offer read once is never read again), the legs of the offer being
// answered, and whether the round was won by another leg.
type rtcLegHolder struct {
	mu      sync.Mutex
	owner   *inflightConnect
	peer    string // whose queue the leg reads: the friend of this connect, also after a new one displaced it
	cursor  uint64
	legs    *rtc.Legs
	won     bool
	noRoute bool
	cancel  context.CancelFunc
	// lane says the session came up on the lane at least once, and offerer
	// which side offered then. A reconnect on the bridge reads both to offer
	// again in the same role.
	lane    bool
	offerer bool
	// swapping is set while the re-offer installs its legs through
	// onReconnected, which would otherwise read the bridge transport it finds
	// there and offer once more.
	swapping bool
}

// arm stores the cancel of the round's leg goroutine.
func (h *rtcLegHolder) arm(cancel context.CancelFunc) {
	h.mu.Lock()
	h.cancel = cancel
	h.mu.Unlock()
}

// set keeps the legs of the answered offer. False once the round is won.
func (h *rtcLegHolder) set(l *rtc.Legs) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.won {
		return false
	}
	h.legs = l
	return true
}

// take hands the held legs to the round that won on them.
func (h *rtcLegHolder) take() *rtc.Legs {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.legs
	h.legs = nil
	return l
}

// closeLegs drops the held legs after a failed handshake on them.
func (h *rtcLegHolder) closeLegs() {
	if l := h.take(); l != nil {
		_ = l.Close()
	}
}

// closeForWinner ends the leg's part in the round: the goroutine is cancelled,
// and the held legs are closed unless the winner reads on them.
func (h *rtcLegHolder) closeForWinner(winner net.Conn) {
	h.mu.Lock()
	h.won = true
	cancel := h.cancel
	h.cancel = nil
	l := h.legs
	if l != nil && winner != nil && l.In == winner {
		// The winner reads on these legs: they stay held for take().
		l = nil
	} else {
		h.legs = nil
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if l != nil {
		_ = l.Close()
	}
}

// off says the lane is over for this create: the relay has no rtc route.
func (h *rtcLegHolder) off() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.noRoute
}

// noteError records a round that ended without a lane. A timeout is the
// usual case (nobody offered); a relay without the route turns the leg off.
func (h *rtcLegHolder) noteError(logger *slog.Logger, err error) {
	if h == nil || err == nil {
		return
	}
	switch {
	case errors.Is(err, rtc.ErrNoRoute):
		h.mu.Lock()
		h.noRoute = true
		h.mu.Unlock()
	case isTimeout(err), errors.Is(err, context.Canceled), errors.Is(err, errRoundWon):
	default:
		logger.Info("WebRTC leg ended this round", "error", err)
	}
}

// reopen clears the won flag for the next round of the same create.
func (h *rtcLegHolder) reopen() {
	h.mu.Lock()
	h.won = false
	h.mu.Unlock()
}

// rtcEnabled says this build and this connect can use the lane: pion is in,
// the relay is there to signal through, and KD_RTC is not "0".
func (kd *KeibiDrop) rtcEnabled() bool {
	if !rtc.Available || kd.IsLocalMode || kd.RelayEndoint == nil || kd.session == nil {
		return false
	}
	// The config switch beside the variable: the daemon and the app set
	// kd.RTCOff from the `rtc` key.
	return !kd.RTCOff && os.Getenv("KD_RTC") != "0"
}

// rtcPeerIsBrowser says the peer told the relay, or the handshake, that it is a
// browser with the lane: the joiner knows this from the registration it
// fetched.
func (kd *KeibiDrop) rtcPeerIsBrowser() bool {
	s := kd.session
	if s == nil || !s.PeerHas(session.CapRTC) {
		return false
	}
	_, _, _, kind := s.PeerInfo()
	return kind == session.KindBrowser
}

// rtcPeerMayBeBrowser is the creator's weaker test, before any flight: a saved
// contact of another kind rules the lane out; an unknown peer may be a browser.
func (kd *KeibiDrop) rtcPeerMayBeBrowser() bool {
	if kd.rtcPeerIsBrowser() {
		return true
	}
	if kd.AddressBook != nil && kd.session != nil {
		if c := kd.AddressBook.Lookup(kd.session.PeerFingerprint()); c != nil && c.Kind != "" && c.Kind != session.KindBrowser {
			return false
		}
	}
	return true
}

// rtcSignaler is the view of the relay's rtc queues that this device and peer
// have, with a client that outlives the relay's 25 s hold (kd.relayClient gives
// up at 10 s).
func (kd *KeibiDrop) rtcSignaler(peer string) (*rtc.Signaler, error) {
	kd.mu.Lock()
	s := kd.session // the end of a session sets it to nil while a leg starts
	kd.mu.Unlock()
	if s == nil || kd.RelayEndoint == nil {
		return nil, ErrNilPointer
	}
	return rtc.NewSignaler(&http.Client{Timeout: rtc.PollTimeout}, kd.RelayEndoint.String(), s.OwnFingerprint, peer)
}

// rtcConfig is the ICE configuration. KD_STUN names the servers ("off" for
// none), else the bridge host's responder. KD_RTC_IFACES limits gathering, and
// "none" acts as a network that drops UDP.
func (kd *KeibiDrop) rtcConfig(timeout time.Duration) rtc.Config {
	cfg := rtc.Config{Timeout: timeout, Loopback: true, STUN: []string{rtc.DefaultSTUN}}
	// The variable wins, then the config's `stun` key, then the build's
	// default.
	stun := strings.TrimSpace(os.Getenv("KD_STUN"))
	if stun == "" {
		stun = strings.TrimSpace(kd.STUN)
	}
	switch v := stun; {
	case v == "off":
		cfg.STUN = nil
	case v != "":
		cfg.STUN = cfg.STUN[:0]
		for _, u := range strings.Split(v, ",") {
			if u = strings.TrimSpace(u); u != "" {
				cfg.STUN = append(cfg.STUN, u)
			}
		}
	}
	switch v := strings.TrimSpace(os.Getenv("KD_RTC_IFACES")); {
	case v == "none":
		cfg.NoInterfaces = true
	case v != "":
		for _, n := range strings.Split(v, ",") {
			if n = strings.TrimSpace(n); n != "" {
				cfg.Interfaces = append(cfg.Interfaces, n)
			}
		}
	}
	return cfg
}

// rtcHolder is the creator's leg state for the connect in flight, made fresh
// for each create, or nil when the lane is off for it.
func (kd *KeibiDrop) rtcHolder() *rtcLegHolder {
	kd.rtcLane.Store(false)
	if !kd.rtcEnabled() || !kd.rtcPeerMayBeBrowser() {
		return nil
	}
	kd.mu.Lock()
	owner := kd.inflight
	h := kd.rtcLeg
	if h == nil || h.owner != owner {
		// A new create continues from where the last one with this peer
		// left the queue: an offer read once is never answered twice.
		peer := kd.session.PeerFingerprint()
		h = &rtcLegHolder{owner: owner, peer: peer, cursor: kd.rtcCursors[peer]}
		kd.rtcLeg = h
	}
	kd.mu.Unlock()
	h.reopen()
	return h
}

// rtcRemember keeps the newest queue seq read for the peer, for the next
// create.
func (kd *KeibiDrop) rtcRemember(peer string, seq uint64) {
	if seq == 0 {
		return
	}
	kd.mu.Lock()
	if kd.rtcCursors == nil {
		kd.rtcCursors = make(map[string]uint64)
	}
	if seq > kd.rtcCursors[peer] {
		kd.rtcCursors[peer] = seq
	}
	kd.mu.Unlock()
}

// watchRTCLeg is the creator's leg for one round: it answers a browser's offer
// from the relay and hands the conn to the round once the channels open. It
// sends one arrival: the conn, or why there is none.
func (kd *KeibiDrop) watchRTCLeg(ctx context.Context, logger *slog.Logger, holder *rtcLegHolder, window time.Duration, arrivals chan<- roundArrival) {
	peer := holder.peer
	sig, err := kd.rtcSignaler(peer)
	if err != nil {
		arrivals <- roundArrival{via: viaRTC, err: err}
		return
	}
	holder.mu.Lock()
	cursor := holder.cursor
	holder.mu.Unlock()
	waitCtx, cancel := context.WithTimeout(ctx, window)
	offer, cursor, err := rtc.AwaitOffer(waitCtx, sig, cursor)
	cancel()
	holder.mu.Lock()
	holder.cursor = cursor
	holder.mu.Unlock()
	kd.rtcRemember(peer, cursor)
	switch {
	case err != nil:
		if errors.Is(err, rtc.ErrNoRoute) {
			logger.Info("The relay has no rtc route; the WebRTC lane is off for this session")
		}
		arrivals <- roundArrival{via: viaRTC, err: err}
		return
	case offer == nil:
		arrivals <- roundArrival{via: viaRTC, err: os.ErrDeadlineExceeded}
		return
	}
	logger.Info("A browser offered a WebRTC lane; answering", "attempt", offer.Signal.ID)
	acceptCtx, cancel := context.WithTimeout(ctx, window+rtcAcceptGrace)
	defer cancel()
	legs, err := rtc.Accept(acceptCtx, sig, *offer, kd.rtcConfig(window+rtcAcceptGrace))
	if err != nil {
		arrivals <- roundArrival{via: viaRTC, err: err}
		return
	}
	holder.mu.Lock()
	if legs.LastSeq > holder.cursor {
		holder.cursor = legs.LastSeq
	}
	holder.mu.Unlock()
	kd.rtcRemember(peer, legs.LastSeq)
	if !holder.set(legs) {
		_ = legs.Close()
		arrivals <- roundArrival{via: viaRTC, err: errRoundWon}
		return
	}
	arrivals <- roundArrival{conn: legs.In, via: viaRTC}
}

// finishRTCInbound completes a round whose joiner spoke on the WebRTC lane:
// the outbound flight goes on the lane's other channel. The session counts as
// direct: both legs reach the browser with nothing in between.
func (kd *KeibiDrop) finishRTCInbound(logger *slog.Logger, legs *rtc.Legs) (bool, error) {
	if legs == nil {
		return false, fmt.Errorf("webrtc: the round won on a leg nobody holds")
	}
	if err := session.PerformOutboundHandshakeOnConn(kd.session, legs.Out); err != nil {
		_ = legs.Close()
		return false, fmt.Errorf("webrtc outbound handshake: %w", err)
	}
	kd.rtcConnected(logger, legs, false)
	return true, nil
}

// tryRTCJoin is the joiner's attempt at the lane, before the direct dial and
// the bridge, bounded by rtcJoinTimeout. False with no error means another lane
// takes over, with the session's crypto reset.
func (kd *KeibiDrop) tryRTCJoin(logger *slog.Logger) (bool, error) {
	kd.rtcLane.Store(false)
	kd.rtcForgetLane()
	if !kd.rtcEnabled() || !kd.rtcPeerIsBrowser() {
		return false, nil
	}
	sig, err := kd.rtcSignaler(kd.session.PeerFingerprint())
	if err != nil {
		return false, nil
	}
	kd.mu.Lock()
	base := kd.ctx
	kd.mu.Unlock()
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, rtcJoinTimeout)
	defer cancel()
	go func() {
		select {
		case <-kd.connectAbortDone():
			cancel()
		case <-ctx.Done():
		}
	}()
	logger.Info("The creator is a browser with the WebRTC lane; offering before the bridge")
	legs, err := rtc.Dial(ctx, sig, kd.rtcConfig(rtcJoinTimeout))
	if err != nil {
		if kd.connectAbortRequested() {
			return false, ErrConnectCancelled
		}
		if errors.Is(err, rtc.ErrNoRoute) {
			logger.Info("The relay has no rtc route; taking the bridge")
		} else {
			logger.Info("No WebRTC lane within the bound; taking the bridge", "error", err)
		}
		return false, nil
	}
	if err := session.PerformOutboundHandshakeOnConn(kd.session, legs.Out); err != nil {
		_ = legs.Close()
		kd.session.ResetOutboundCrypto()
		logger.Warn("WebRTC outbound handshake failed; taking the bridge", "error", err)
		return false, nil
	}
	stop := kd.closeOnAbort(legs.In)
	err = session.PerformInboundHandshakeWait(kd.session, legs.In, rtcInboundWait)
	stop()
	if err != nil {
		_ = legs.Close()
		kd.dropOutboundConn()
		kd.session.ResetOutboundCrypto()
		kd.session.ResetInboundCrypto()
		if kd.connectAbortRequested() {
			return false, ErrConnectCancelled
		}
		if errors.Is(err, session.ErrPeerTooOld) {
			return false, err
		}
		logger.Warn("WebRTC inbound handshake failed; taking the bridge", "error", err)
		return false, nil
	}
	kd.rtcConnected(logger, legs, true)
	return true, nil
}

// rtcConnected records a session that came up on the lane, and which side
// offered, for the re-offer after a reconnect.
func (kd *KeibiDrop) rtcConnected(logger *slog.Logger, legs *rtc.Legs, offerer bool) {
	kd.rtcNoteLane(offerer)
	kd.rtcLane.Store(true)
	kd.ConnectionMode = ModeDirect
	logger.Info("WebRTC data channels up; the session is direct", "remote", legs.Remote)
	if kd.OnEvent != nil {
		kd.OnEvent(modeEvent(ModeDirect))
	}
}

// RTCLane reports whether the current session runs on the WebRTC lane.
func (kd *KeibiDrop) RTCLane() bool { return kd.rtcLane.Load() }

// ---- The re-offer after a reconnect ----
// A session on the lane reconnects over the bridge, then offers the lane again
// in its first role. On a failure it stays on the bridge until the next one.

const (
	// rtcReofferAnswerWait bounds the wait for the friend's second offer. The
	// friend starts within a round trip of us, so the offerer's bound plus the
	// accept grace covers it.
	rtcReofferAnswerWait = rtcJoinTimeout + rtcAcceptGrace
	// rtcReofferFlightWait bounds the wait for the friend's flight on the
	// re-offered lane. The friend answers at once, and a live bridge session
	// must not wait long on a dead lane.
	rtcReofferFlightWait = 8 * time.Second
)

// rtcReofferHook is the re-offer at the end of onReconnected; a test swaps it.
// init sets it: the re-offer leads back to onReconnected, an init cycle.
var rtcReofferHook = new(seam.Value[func(*KeibiDrop)])

func init() { rtcReofferHook.Store((*KeibiDrop).rtcAfterReconnect) }

// rtcSwapping reports a lane swap in flight: it closes the bridge legs it
// leaves and rebuilds the stack itself.
func (kd *KeibiDrop) rtcSwapping() bool {
	kd.mu.Lock()
	h := kd.rtcLeg
	kd.mu.Unlock()
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.swapping
}

// rtcNoteLane records, for the connect in flight, that its session came up on
// the lane and which side offered, so a reconnect that lands on the bridge
// knows to offer again and in which role.
func (kd *KeibiDrop) rtcNoteLane(offerer bool) {
	kd.mu.Lock()
	h := kd.rtcLeg
	if h == nil || (h.owner != kd.inflight && !h.lane) {
		h = &rtcLegHolder{owner: kd.inflight}
		kd.rtcLeg = h
	}
	kd.mu.Unlock()
	h.mu.Lock()
	h.lane, h.offerer = true, offerer
	h.mu.Unlock()
}

// rtcForgetLane clears the note at the start of a connect, so a session that
// comes up on the bridge is not read as one that had the lane.
func (kd *KeibiDrop) rtcForgetLane() {
	kd.mu.Lock()
	h := kd.rtcLeg
	kd.mu.Unlock()
	if h == nil {
		return
	}
	h.mu.Lock()
	h.lane = false
	h.mu.Unlock()
}

// rtcAfterReconnect offers the lane again, once per reconnect, to a session
// that paired on the lane and came back on the bridge. It runs at the end of
// onReconnected (resilience.go).
func (kd *KeibiDrop) rtcAfterReconnect() {
	kd.mu.Lock()
	h, rm := kd.rtcLeg, kd.ReconnectManager
	kd.mu.Unlock()
	if h == nil || rm == nil || kd.tearingDown.Load() {
		return
	}
	h.mu.Lock()
	lane, offerer, swapping := h.lane, h.offerer, h.swapping
	h.mu.Unlock()
	if !lane || swapping || kd.rtcLane.Load() || rm.LastTransport() != session.TransportBridge {
		return
	}
	if !kd.rtcEnabled() || !kd.rtcPeerIsBrowser() {
		return
	}
	go kd.rtcReoffer(h, offerer)
}

// rtcReoffer is one bounded attempt at the lane for a live bridge session: the
// side that offered the first time offers again, the other waits for the offer
// on the relay, each from where its own bridge pair came up.
func (kd *KeibiDrop) rtcReoffer(h *rtcLegHolder, offerer bool) {
	logger := kd.logger.With("method", "rtc-reoffer")
	kd.mu.Lock()
	sess, base := kd.session, kd.ctx
	kd.mu.Unlock()
	if sess == nil {
		return
	}
	if base == nil {
		base = context.Background()
	}
	peer := sess.PeerFingerprint()
	sig, err := kd.rtcSignaler(peer)
	if err != nil {
		return
	}
	var legs *rtc.Legs
	if offerer {
		logger.Info("Back on the bridge after a reconnect; offering the WebRTC lane again")
		ctx, cancel := context.WithTimeout(base, rtcJoinTimeout)
		legs, err = rtc.Dial(ctx, sig, kd.rtcConfig(rtcJoinTimeout))
		cancel()
	} else {
		logger.Info("Back on the bridge after a reconnect; waiting for the friend to offer the WebRTC lane again")
		ctx, cancel := context.WithTimeout(base, rtcReofferAnswerWait)
		kd.mu.Lock()
		cursor := kd.rtcCursors[peer]
		kd.mu.Unlock()
		var offer *rtc.Message
		offer, cursor, err = rtc.AwaitOffer(ctx, sig, cursor)
		kd.rtcRemember(peer, cursor)
		switch {
		case err != nil:
		case offer == nil:
			err = os.ErrDeadlineExceeded
		default:
			legs, err = rtc.Accept(ctx, sig, *offer, kd.rtcConfig(rtcReofferAnswerWait))
			if legs != nil {
				kd.rtcRemember(peer, legs.LastSeq)
			}
		}
		cancel()
	}
	if err != nil {
		logger.Info("No WebRTC lane after the reconnect; the session stays on the bridge", "error", err)
		return
	}
	if !kd.rtcSwapToLane(logger, h, sess, legs, offerer) {
		return
	}
	kd.rtcConnected(logger, legs, offerer)
}

// rtcSwapToLane moves a live bridge session onto the lane's legs as
// reconnectBridge does: a handshake per leg, then onReconnected rebuilds the
// gRPC stack. A failed half gets the bridge legs' conns and keys back.
func (kd *KeibiDrop) rtcSwapToLane(logger *slog.Logger, h *rtcLegHolder, sess *session.Session, legs *rtc.Legs, offerer bool) bool {
	h.mu.Lock()
	h.swapping = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.swapping = false
		h.mu.Unlock()
	}()
	oldIn, oldOut := sess.BothConns()
	sekIn, sekOut, quicIn, quicOut := sess.SEKInbound, sess.SEKOutbound, sess.SEKInboundQUIC, sess.SEKOutboundQUIC
	var err error
	if offerer {
		if err = session.PerformOutboundHandshakeOnConn(sess, legs.Out); err == nil {
			err = session.PerformInboundHandshakeWait(sess, legs.In, rtcReofferFlightWait)
		}
	} else {
		if err = session.PerformInboundHandshakeWait(sess, legs.In, rtcReofferFlightWait); err == nil {
			err = session.PerformOutboundHandshakeOnConn(sess, legs.Out)
		}
	}
	if err != nil {
		sess.SetInboundConn(oldIn)
		sess.SetOutboundConn(oldOut)
		sess.SEKInbound, sess.SEKOutbound, sess.SEKInboundQUIC, sess.SEKOutboundQUIC = sekIn, sekOut, quicIn, quicOut
		_ = legs.Close()
		logger.Warn("The WebRTC lane came up after the reconnect but its handshake did not; the session stays on the bridge", "error", err)
		return false
	}
	sess.ApplyKeyUpdateNegotiation()
	kd.onReconnected()
	// onReconnected's gRPC teardown ends the bridge legs it served on; this
	// covers a leg it did not hold.
	if oldIn != nil {
		_ = oldIn.Close()
	}
	if oldOut != nil {
		_ = oldOut.Close()
	}
	return true
}
