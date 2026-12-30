// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package session

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	bindings "github.com/KeibiSoft/KeibiDrop/grpc_bindings"
	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"github.com/KeibiSoft/KeibiDrop/internal/wallclock"
)

// ConnectionHealth represents the health state of the P2P connection.
type ConnectionHealth int32

const (
	HealthUnknown      ConnectionHealth = iota
	HealthHealthy                       // All heartbeats succeeding
	HealthDegraded                      // High latency or some failures
	HealthDisconnected                  // Connection lost, needs reconnection
)

// HealthMonitor monitors the health of a P2P connection via periodic heartbeats.
// When enough consecutive heartbeats fail, it triggers the OnDisconnect callback.
type HealthMonitor struct {
	session    *Session
	grpcClient bindings.KeibiServiceClient
	// inbound/outbound are captured at creation and immutable for this monitor's lifetime (a
	// fresh monitor is built after a reconnect swaps the sockets), so reading their byte stats
	// needs no lock even while a reconnect rewrites session.Session.
	inbound  *SecureConn
	outbound *SecureConn
	logger   *slog.Logger

	// State
	health           atomic.Int32 // ConnectionHealth
	lastRTT          atomic.Int64 // nanoseconds
	avgRTT           atomic.Int64 // exponential moving average
	consecutiveFails atomic.Int32
	seq              atomic.Uint64
	activeTransfers  atomic.Int32
	rekeyBytesMark   uint64 // session byte total at the previous tick; detects serving activity for the rekey idle gate

	// clockWin holds the last clockWindow answered heartbeats as clock
	// samples. Only the monitor goroutine writes it. The estimate (this clock
	// minus the peer's) can be read from any goroutine.
	clockWin   [clockWindow]clockSample
	clockN     int
	clockSkew  atomic.Int64 // nanoseconds
	clockKnown atomic.Bool

	// Configuration
	Interval    time.Duration // heartbeat interval (default 3s)
	Timeout     time.Duration // per-heartbeat timeout (default 5s)
	DegradedRTT time.Duration // RTT above this = degraded (default 500ms)
	MaxFailures int           // failures before disconnect (default 4)

	// Callbacks
	OnHealthChange func(old, new ConnectionHealth)
	OnDisconnect   func()
	// OnClockSkew receives the clock estimate (this clock minus the peer's)
	// after each answered heartbeat, from the third one on. It runs on the
	// monitor goroutine.
	OnClockSkew func(skew time.Duration)
	// OnRekeyNeeded fires on an idle heartbeat tick when the session has passed its rekey
	// threshold, so the resilience layer can rotate keys via a re-handshake. Returns true only
	// when it actually initiated a rotation; on false the tick falls through to a normal
	// heartbeat, so liveness detection is never starved. Fires only when RekeyEnabled is set,
	// which the resilience layer ties to the absence of the in-band ratchet.
	OnRekeyNeeded func() bool
	RekeyEnabled  bool
	// ExtraEpoch, when set, reports the highest writer epoch of ratcheting conns OUTSIDE the
	// captured TCP pair (the QUIC control lane). One re-handshake re-derives ALL keys (TCP and
	// QUIC SEKs) and resets every epoch to 0, so a single rescue covers all lanes, but only if
	// the trigger observes them. Without this a hot QUIC lane would hold at the wrap guard with
	// no rescue. Called only on the monitor goroutine.
	ExtraEpoch func() uint16
	// OnInboundGone fires once when the friend closed or reset the inbound
	// leg, with that leg. Heartbeats ride the outbound leg and can still pass,
	// so without it a session whose inbound leg died alone stays up and deaf.
	OnInboundGone func(leg *SecureConn)
	inboundGone   atomic.Bool
	// OtherLaneAlive reports that another lane to the friend (the QUIC lane)
	// answered a question asked after since; with no such answer yet, it asks
	// that lane once and waits while ctx lasts. Then a heartbeat that failed
	// while its TCP leg received nothing is a dead path, not a busy one:
	// OnTCPSilent.
	OtherLaneAlive func(ctx context.Context, since time.Time) bool
	OnTCPSilent    func()
	tcpSilent      atomic.Bool
	// OnSilentLost runs in place of OnDisconnect when the count is reached
	// and the outbound leg received nothing at all since the failures began:
	// a friend that froze, or lost its network, with every socket still open.
	// No transfer rides a leg that carries nothing, so nothing defers this
	// verdict, and the calls waiting on the leg can end.
	OnSilentLost func()
	failRecv     atomic.Uint64 // what the outbound leg had received when the failures began
	// pullRecv is what the outbound leg had received at the last tick of a
	// pull, and pullWatched that such a tick has run for this pull. Both
	// belong to the monitor goroutine.
	pullRecv    uint64
	pullWatched bool

	// Control
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// NewHealthMonitor creates a new health monitor with default settings.
func NewHealthMonitor(session *Session, client bindings.KeibiServiceClient, logger *slog.Logger) *HealthMonitor {
	m := &HealthMonitor{
		session:    session,
		grpcClient: client,
		logger:     logger.With("component", "health-monitor"),
		// Four misses three seconds apart: a hard drop is declared in about 12 s
		// (five misses five seconds apart took 25 s, BUGS 9). A heartbeat that
		// times out instead of failing fast costs Timeout each, so that case is
		// about 20 s. A block fetch in flight defers the verdict: see
		// KeibiDrop.noteFetch.
		Interval:    3 * time.Second,
		Timeout:     5 * time.Second,
		DegradedRTT: 500 * time.Millisecond,
		MaxFailures: 4,
		// The monitor may always propose a rotation; onRekeyNeeded decides whether to act.
		// Defaulting on here (not at each call site) keeps the monitor onReconnected rebuilds
		// from silently disabling the near-wrap re-handshake for a key-update pair.
		RekeyEnabled: true,
	}
	if session != nil {
		m.inbound, m.outbound = session.BothConns()
	}
	return m
}

// Start begins the heartbeat monitoring loop in a goroutine.
func (m *HealthMonitor) Start() {
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.done = make(chan struct{})
	m.health.Store(int32(HealthHealthy))
	if m.inbound != nil && m.OnInboundGone != nil {
		// The verdict at the friend's close, not at the next tick (up to
		// Interval later). The tick check stays as the fallback.
		ctx := m.ctx
		m.inbound.SetOnPeerGone(func() {
			if ctx.Err() == nil {
				m.inboundLost()
			}
		})
	}
	go m.runLoop()
	m.logger.Info("Health monitor started", "interval", m.Interval)
}

// Stop halts the health monitoring loop and waits for it to exit.
func (m *HealthMonitor) Stop() {
	if m.cancel != nil {
		m.cancel()
	}
	if m.done != nil {
		select {
		case <-m.done:
		case <-time.After(3 * time.Second):
			m.logger.Warn("Health monitor stop timed out")
		}
	}
	m.logger.Debug("Health monitor stopped")
}

func (m *HealthMonitor) TransferStarted() { m.activeTransfers.Add(1) }
func (m *HealthMonitor) TransferEnded() {
	if m.activeTransfers.Add(-1) < 0 {
		m.activeTransfers.Store(0)
	}
}

// Health returns the current connection health state.
func (m *HealthMonitor) Health() ConnectionHealth {
	return ConnectionHealth(m.health.Load())
}

// LastRTT returns the most recent round-trip time in nanoseconds.
func (m *HealthMonitor) LastRTT() time.Duration {
	return time.Duration(m.lastRTT.Load())
}

// AvgRTT returns the exponential moving average of RTT.
func (m *HealthMonitor) AvgRTT() time.Duration {
	return time.Duration(m.avgRTT.Load())
}

// clockWindow is how many answered heartbeats the clock estimate uses. The
// sample with the lowest RTT wins, because its error is at most RTT/2.
const clockWindow = 3

// clockSample is one answered heartbeat: this clock minus the peer's, and the
// RTT that limits its error.
type clockSample struct {
	skew time.Duration
	rtt  time.Duration
}

// ClockSkew returns this clock minus the peer's: the sample with the lowest
// RTT among the last clockWindow answered heartbeats. It returns false until
// clockWindow heartbeats have answered.
func (m *HealthMonitor) ClockSkew() (time.Duration, bool) {
	return time.Duration(m.clockSkew.Load()), m.clockKnown.Load()
}

// noteClockSample records one answered heartbeat: sent and recv bracket the
// call on this clock, peerNs is the peer's clock at the answer. The skew is the
// midpoint minus peerNs, within RTT/2.
func (m *HealthMonitor) noteClockSample(sent, recv time.Time, peerNs int64, rtt time.Duration) {
	mid := sent.UnixNano() + (recv.UnixNano()-sent.UnixNano())/2
	m.clockWin[m.clockN%clockWindow] = clockSample{skew: time.Duration(mid - peerNs), rtt: rtt}
	m.clockN++
	if m.clockN < clockWindow {
		return
	}
	best := m.clockWin[0]
	for _, s := range m.clockWin[1:] {
		if s.rtt < best.rtt {
			best = s
		}
	}
	m.clockSkew.Store(int64(best.skew))
	m.clockKnown.Store(true)
	if m.OnClockSkew != nil {
		m.OnClockSkew(best.skew)
	}
}

// MaxWriterEpoch returns the higher key epoch across both captured conns, or 0 if none. It
// advances when the in-band ratchet rotates either send direction, so a caller can confirm a
// rotation without a reconnect. The captured conns are immutable for this monitor's lifetime.
func (m *HealthMonitor) MaxWriterEpoch() uint16 {
	var e uint16
	if m.inbound != nil {
		e = m.inbound.WriterEpoch()
	}
	if m.outbound != nil {
		if oe := m.outbound.WriterEpoch(); oe > e {
			e = oe
		}
	}
	return e
}

func (m *HealthMonitor) runLoop() {
	defer close(m.done)
	ticker := time.NewTicker(m.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.tick()
		}
	}
}

// rekeyIdleByteDelta is the most a truly-idle session's byte counters may grow between two
// ticks (heartbeat and keepalive scale). More than this means a transfer is in flight in EITHER
// direction (including the serving side, which activeTransfers does not track), so a rekey must
// not drop the connection.
const rekeyIdleByteDelta = 32 * 1024

// sessionBytes sums the bytes moved across both of the session's sockets. It is the idle
// signal for the proactive rekey: an in-progress serving transfer grows these counters
// even though activeTransfers (pull-side only) stays zero.
func (m *HealthMonitor) sessionBytes() uint64 {
	var total uint64
	if m.inbound != nil {
		bs, br, _, _ := m.inbound.GetStats()
		total += bs + br
	}
	if m.outbound != nil {
		bs, br, _, _ := m.outbound.GetStats()
		total += bs + br
	}
	return total
}

// shouldRekey reports whether either captured socket has passed the rekey threshold. It
// reads the captured pointers, not session.Session, so it does not race a reconnect.
func (m *HealthMonitor) shouldRekey() bool {
	return (m.inbound != nil && m.inbound.ShouldRekey()) ||
		(m.outbound != nil && m.outbound.ShouldRekey())
}

// maybeRekey advances the idle byte mark and, when the session is genuinely idle (no
// serving traffic since the last tick) and past the rekey threshold, asks the resilience
// layer to rotate keys. It returns true only when a rotation was actually initiated.
func (m *HealthMonitor) maybeRekey() bool {
	cur := m.sessionBytes()
	idle := cur >= m.rekeyBytesMark && cur-m.rekeyBytesMark <= rekeyIdleByteDelta
	m.rekeyBytesMark = cur
	// Near-wrap uses the captured conns' epoch (MaxWriterEpoch), race-free on the monitor
	// goroutine: only a key-update conn ratchets past epoch 0, so a high epoch already implies
	// the ratchet is on. Reading the live m.session here would race a reconnect socket swap.
	// ExtraEpoch folds in the QUIC lane, which ratchets independently of the captured pair.
	maxEpoch := m.MaxWriterEpoch()
	if m.ExtraEpoch != nil {
		if q := m.ExtraEpoch(); q > maxEpoch {
			maxEpoch = q
		}
	}
	// The volume trigger belongs to the legacy (no-ratchet) path only. On a key-update session
	// the byte counters are cumulative, so ShouldRekey latches true after one threshold;
	// rotation is already handled in band by the ratchet, and firing OnRekeyNeeded here would
	// drop the sockets of a healthy session. The near-wrap disjunct stays unconditional: the
	// deliberate ratchet-era rescue that resets the epoch space via an idle re-handshake.
	ratchetOn := (m.inbound != nil && m.inbound.UsesKeyUpdate()) ||
		(m.outbound != nil && m.outbound.UsesKeyUpdate())
	volumeDue := m.shouldRekey() && !ratchetOn
	if idle && m.OnRekeyNeeded != nil && (volumeDue || maxEpoch >= epochRehandshakeThreshold) {
		return m.OnRekeyNeeded()
	}
	return false
}

// tick runs one monitor cycle. A pull that received bytes since the last tick
// skips it. With no pull, a session that is genuinely idle and past the rekey
// threshold triggers a proactive rekey instead of a heartbeat this tick.
// Otherwise it sends a heartbeat, also under a pull that received nothing.
func (m *HealthMonitor) tick() {
	if m.inboundLost() {
		return
	}
	if m.activeTransfers.Load() > 0 {
		// No rotation while a pull is active: it would drop the sockets under it.
		if m.RekeyEnabled {
			m.rekeyBytesMark = m.sessionBytes()
		}
		// A pull that moves stands in for the heartbeat: its bytes show the
		// friend is there, and a heartbeat behind bulk data would time out.
		// A pull that received nothing since the last tick shows nothing, so
		// the heartbeat goes out, and its verdict can end a pull that waits
		// on a friend that froze.
		if m.pullMoved() {
			m.consecutiveFails.Store(0)
			return
		}
	} else {
		m.pullWatched = false
		// A rotation skips the heartbeat this tick; anything else (disabled, not the initiator, on
		// cooldown, already reconnecting, or not yet idle) falls through so liveness detection is
		// never starved. Byte-work runs only when enabled, so a default peer never touches
		// session.Session on the tick path.
		if m.RekeyEnabled && m.maybeRekey() {
			return
		}
	}
	// The bytes the leg received by the last part of the heartbeat: a timer
	// samples them there, and a heartbeat that answers stops it. begun is
	// when the heartbeat went out: only a question asked on the other lane
	// after it, and answered before it, shows that this leg is the slow one.
	begun := time.Now()
	// The early verdict may ask the other lane while the heartbeat waits. The
	// question ends with the heartbeat, so the monitor never waits on it, and
	// after that only an answer that came counts.
	asking, stopAsking := context.WithCancel(context.Background())
	defer stopAsking()
	start := m.outboundRecv()
	var late atomic.Uint64
	late.Store(start)
	sample := time.AfterFunc(m.Timeout-min(tcpQuietWindow, m.Timeout/2), func() { late.Store(m.outboundRecv()) })
	// A heartbeat that heard nothing at all by the early mark is a silent leg
	// now, not at its timeout.
	var early *time.Timer
	if wait := max(tcpEarlyQuiet.Load(), 4*m.AvgRTT()); wait < m.Timeout {
		early = time.AfterFunc(wait, func() {
			if m.outboundRecv() == start {
				m.tcpSilentLost(asking, begun, start)
			}
		})
	}
	err := m.sendHeartbeat()
	stopAsking()
	sample.Stop()
	if early != nil {
		early.Stop()
	}
	if err == nil {
		return
	}
	// Nothing arrived on the leg in that last part, not even bulk bytes.
	if m.outboundRecv() == late.Load() && m.tcpSilentLost(asking, begun, late.Load()) {
		return
	}
	m.handleFailure(err)
}

// pullMoved reports that the outbound leg received bytes since the last tick
// of this pull. Its first tick counts as moving: there is nothing to compare
// with yet. So does a monitor with no leg to read, as before.
func (m *HealthMonitor) pullMoved() bool {
	if m.outbound == nil {
		return true
	}
	recv := m.outboundRecv()
	moved := !m.pullWatched || recv != m.pullRecv
	m.pullWatched, m.pullRecv = true, recv
	return moved
}

// tcpQuietWindow is the last part of a failed heartbeat in which its TCP leg
// must receive nothing to count as silent. A heartbeat in flight at the loss
// saw the last bytes before it in its first part.
const tcpQuietWindow = 2 * time.Second

// tcpEarlyQuiet is how long a heartbeat may hear nothing at all before its leg
// counts as silent, at least four round trips: a live leg answers in one.
var tcpEarlyQuiet = seam.New(1500 * time.Millisecond)

// outboundRecv is the bytes that arrived on the outbound leg: replies to this
// side's calls, heartbeats included, and a frame that is still coming in.
func (m *HealthMonitor) outboundRecv() uint64 {
	if m.outbound == nil {
		return 0
	}
	return m.outbound.Heard()
}

// tcpSilentLost gives, once, a certain verdict for a TCP leg that received
// nothing while its heartbeat failed and another lane to the friend answered
// what it was asked after the heartbeat went out (since), or answers when asked
// while ctx lasts: the friend is there and the TCP path is not. An earlier
// question proves nothing (quicLaneAnsweredSince), and neither does an answer
// when the leg received more than heard while it was asked.
// No transfer defers the verdict.
func (m *HealthMonitor) tcpSilentLost(ctx context.Context, since time.Time, heard uint64) bool {
	if m.OnTCPSilent == nil || m.OtherLaneAlive == nil || m.outbound == nil || !m.OtherLaneAlive(ctx, since) ||
		m.outboundRecv() != heard {
		return false
	}
	if m.session != nil && m.session.OutboundConn() != m.outbound {
		return false // A reconnect replaced the leg.
	}
	if !m.tcpSilent.CompareAndSwap(false, true) {
		return false // Given once; the failure count goes on, so it refires.
	}
	old := ConnectionHealth(m.health.Swap(int32(HealthDisconnected)))
	m.logger.Warn("The TCP leg went silent while the other lane answers")
	if old != HealthDisconnected && m.OnHealthChange != nil {
		m.OnHealthChange(old, HealthDisconnected)
	}
	m.OnTCPSilent()
	return true
}

// inboundLost reports a dead inbound leg and, the first time, marks the link
// down and fires OnInboundGone. The loss is certain, so no transfer defers it.
func (m *HealthMonitor) inboundLost() bool {
	if m.OnInboundGone == nil || m.inbound == nil || !m.inbound.PeerGone() {
		return false
	}
	if m.session != nil && m.session.InboundConn() != m.inbound {
		return false // A reconnect replaced this leg: the friend closing it is no loss.
	}
	if m.inboundGone.CompareAndSwap(false, true) {
		old := ConnectionHealth(m.health.Swap(int32(HealthDisconnected)))
		m.logger.Warn("Friend closed the inbound leg")
		if old != HealthDisconnected && m.OnHealthChange != nil {
			m.OnHealthChange(old, HealthDisconnected)
		}
		m.OnInboundGone(m.inbound)
	}
	return true
}

func (m *HealthMonitor) sendHeartbeat() error {
	ctx, cancel := context.WithTimeout(m.ctx, m.Timeout)
	defer cancel()

	seqNum := m.seq.Add(1)
	start := time.Now()
	// The stamps are wall clock (a debug build can run it ahead); the RTT
	// uses the system clock.
	off := wallclock.Offset()

	req := &bindings.HeartbeatRequest{
		Timestamp: uint64(start.Add(off).UnixNano()), //nolint:gosec // G115: UnixNano is positive after 1970
		Seq:       seqNum,
	}

	resp, err := m.grpcClient.Heartbeat(ctx, req)
	if err != nil {
		return err
	}

	recv := time.Now()
	rtt := recv.Sub(start)
	m.lastRTT.Store(int64(rtt))
	m.updateAvgRTT(rtt)
	m.consecutiveFails.Store(0)

	// Validate response sequence
	if resp.Seq != seqNum {
		m.logger.Warn("Heartbeat sequence mismatch", "expected", seqNum, "got", resp.Seq)
	}

	// Update health based on RTT
	oldHealth := ConnectionHealth(m.health.Load())
	var newHealth ConnectionHealth
	if rtt > m.DegradedRTT {
		newHealth = HealthDegraded
	} else {
		newHealth = HealthHealthy
	}

	if oldHealth != newHealth {
		m.health.Store(int32(newHealth))
		if m.OnHealthChange != nil {
			m.OnHealthChange(oldHealth, newHealth)
		}
		m.logger.Debug("Health changed", "from", oldHealth, "to", newHealth, "rtt", rtt)
	}

	// The answer carries the peer's clock: one clock sample. The owner
	// reports the estimate and logs when it moves, not on every heartbeat.
	if resp.Timestamp > 0 {
		m.noteClockSample(start.Add(off), recv.Add(off), int64(resp.Timestamp), rtt) //nolint:gosec // G115: timestamp fits int64 until year 2262
	}

	return nil
}

func (m *HealthMonitor) handleFailure(err error) {
	fails := m.consecutiveFails.Add(1)
	if fails == 1 {
		m.failRecv.Store(m.outboundRecv())
	}
	m.logger.Warn("Heartbeat failed", "consecutive", fails, "max", m.MaxFailures, "error", err)

	if int(fails) >= m.MaxFailures {
		oldHealth := ConnectionHealth(m.health.Load())
		m.health.Store(int32(HealthDisconnected))

		transition := oldHealth != HealthDisconnected
		// OnDisconnect may defer its verdict behind a transfer in flight, and a
		// transfer stuck on a dead link never ends on its own. Re-fire every
		// MaxFailures misses while still down, so the deferral cap is reached;
		// the callback ignores the call once a reconnect owns the session.
		refire := !transition && int(fails)%m.MaxFailures == 0
		if transition {
			m.logger.Error("Connection lost", "failures", fails)
			if m.OnHealthChange != nil {
				m.OnHealthChange(oldHealth, HealthDisconnected)
			}
		}
		if transition || refire {
			switch {
			case m.silentThroughTheCount():
				m.logger.Warn("The friend answered nothing and its leg received nothing since the failures began")
				m.OnSilentLost()
			case m.OnDisconnect != nil:
				m.OnDisconnect()
			}
		}
	} else {
		// Mark as degraded after first failure
		oldHealth := ConnectionHealth(m.health.Load())
		if oldHealth == HealthHealthy {
			m.health.Store(int32(HealthDegraded))
			if m.OnHealthChange != nil {
				m.OnHealthChange(oldHealth, HealthDegraded)
			}
		}
	}
}

// Unanswered reports that the friend left the last heartbeat unanswered and
// its leg received nothing since the failures began: it stopped answering. A
// busy leg, where bulk data starves the heartbeats, receives all the time and
// is not reported. The status line names the friend from the first such
// heartbeat, not only at the verdict about 20 s later.
func (m *HealthMonitor) Unanswered() bool {
	if m.consecutiveFails.Load() == 0 || m.outbound == nil {
		return false
	}
	return m.outboundRecv() == m.failRecv.Load()
}

// silentThroughTheCount reports that the outbound leg received nothing since
// the failures began. A busy leg, where bulk data starves the heartbeats,
// receives all the time, and keeps the verdict that waits on its transfers.
func (m *HealthMonitor) silentThroughTheCount() bool {
	if m.OnSilentLost == nil || m.outbound == nil {
		return false
	}
	if m.session != nil && m.session.OutboundConn() != m.outbound {
		return false // A reconnect replaced the leg.
	}
	return m.outboundRecv() == m.failRecv.Load()
}

func (m *HealthMonitor) updateAvgRTT(rtt time.Duration) {
	const alpha = 0.2 // smoothing factor
	oldAvg := m.avgRTT.Load()
	if oldAvg == 0 {
		m.avgRTT.Store(int64(rtt))
	} else {
		newAvg := int64(alpha*float64(rtt) + (1-alpha)*float64(oldAvg))
		m.avgRTT.Store(newAvg)
	}
}

// String returns a human-readable representation of the health state.
func (h ConnectionHealth) String() string {
	switch h {
	case HealthHealthy:
		return "healthy"
	case HealthDegraded:
		return "degraded"
	case HealthDisconnected:
		return "disconnected"
	default:
		return "unknown"
	}
}
