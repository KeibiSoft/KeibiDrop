// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

// ABOUTME: MigratableConn is a QUIC net.Conn that migrates to a fresh local UDP
// ABOUTME: socket (Wi-Fi to LTE) while the stream and layers above it keep working.

package transport

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/transport/nwquic"
	"github.com/quic-go/quic-go"
)

// MigratableConn is a QUIC-backed net.Conn dialed on an explicit quic.Transport, so the
// connection can migrate to a fresh local UDP socket (Wi-Fi -> LTE) while the stream and
// everything layered on it (SecureConn, gRPC) survive untouched. The plain
// Transport.Dial uses quic.DialAddr, whose connection cannot AddPath.
type MigratableConn struct {
	net.Conn // the one-stream adapter (quicConn, or Network.framework's stream)

	qconn      *quic.Conn // nil on Network.framework
	serverAddr *net.UDPAddr
	nwRTT      time.Duration // Network.framework: the handshake's round trip (or the dial time)

	mu         sync.Mutex
	transports []*quic.Transport // kept alive: quic-go ties the conn's lifetime to them
}

// DialQUICMigratable dials addr over QUIC as a migratable net.Conn: through
// Network.framework on a Mac, else quic-go. When Network.framework does not
// connect, quic-go dials in the same call.
func DialQUICMigratable(ctx context.Context, addr string) (*MigratableConn, error) {
	if useNW() {
		if mc, err := dialNW(ctx, addr); err == nil {
			return mc, nil
		}
	}
	return dialQUICGo(ctx, addr)
}

// dialNW dials through Network.framework within nwDialBudget.
func dialNW(ctx context.Context, addr string) (*MigratableConn, error) {
	nctx, cancel := context.WithTimeout(ctx, nwDialBudget)
	defer cancel()
	start := time.Now()
	c, err := nwquic.Dial(nctx, addr, alpnGRPCQUIC)
	if err != nil {
		return nil, err
	}
	// The handshake's own round trip, from quic-go right after its dial. The
	// dial time is only a fallback: it runs long in a daemon that is starting
	// up.
	rtt := time.Since(start)
	if hr, ok := c.(interface{ HandshakeRTT() (time.Duration, bool) }); ok {
		if d, ok := hr.HandshakeRTT(); ok {
			rtt = d
		}
	}
	return &MigratableConn{Conn: c, nwRTT: rtt}, nil
}

// dialQUICGo dials with quic-go on an explicit transport, which migration
// needs.
func dialQUICGo(ctx context.Context, addr string) (*MigratableConn, error) {
	serverAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", addr, err)
	}
	tr, err := newUDPTransport(serverAddr)
	if err != nil {
		return nil, fmt.Errorf("control socket: %w", err)
	}
	qc, err := tr.Dial(ctx, serverAddr, clientTLSConfig(), quicConfig())
	if err != nil {
		_ = tr.Close()
		return nil, err
	}
	st, err := qc.OpenStreamSync(ctx)
	if err != nil {
		_ = qc.CloseWithError(0, "")
		_ = tr.Close()
		return nil, err
	}
	return &MigratableConn{
		Conn:       newQUICConn(qc, st),
		qconn:      qc,
		serverAddr: serverAddr,
		transports: []*quic.Transport{tr},
	}, nil
}

// Engine names the QUIC engine of this conn, for logs.
func (m *MigratableConn) Engine() string { return EngineOf(m.Conn) }

// SmoothedRTT is the connection's round-trip estimate (RFC 9002). The handshake
// gives the first sample, so it is known as soon as the dial returns. Zero for
// a nil handle.
func (m *MigratableConn) SmoothedRTT() time.Duration {
	if m == nil {
		return 0
	}
	if m.qconn == nil {
		return m.nwRTT
	}
	return rttOf(m.qconn.ConnectionStats())
}

// belowClockRTT stands for a round trip the clock cannot see: quic-go drops a
// sample of 0 or less, and Go's clock on Windows steps 0.3 to 10 ms. After a
// handshake, no sample means a link nearer than one step.
const belowClockRTT = time.Millisecond

// rttOf reads quic-go's estimate. Until a sample lands, quic-go reports its 100
// ms starting value in all three fields. That is not a measurement: reading it
// as one sent the first misses of about 1 in 3 Windows LAN sessions to QUIC.
func rttOf(st quic.ConnectionStats) time.Duration {
	const initial = 100 * time.Millisecond // quic-go's DefaultInitialRTT
	if st.MinRTT == initial && st.LatestRTT == initial && st.SmoothedRTT == initial {
		return belowClockRTT
	}
	return st.SmoothedRTT
}

// Migrate moves the connection to a fresh local UDP socket and returns the old and new
// local addresses. The caller must send traffic right after (e.g. a ping) so the peer
// migrates its send path too.
func (m *MigratableConn) Migrate(ctx context.Context) (oldAddr, newAddr net.Addr, err error) {
	if m.qconn == nil {
		// Network.framework follows a path change by itself. The caller's ping
		// right after proves the stream still works, or demotes the lane.
		a := m.LocalAddr()
		return a, a, nil
	}
	oldAddr = m.qconn.LocalAddr()
	tr, err := migratePath(ctx, m.qconn, m.serverAddr)
	if err != nil {
		return oldAddr, nil, err
	}
	m.mu.Lock()
	m.transports = append(m.transports, tr)
	m.mu.Unlock()
	// Report the new socket's own address: qconn.LocalAddr() reflects the new path
	// only after traffic flows on it.
	return oldAddr, tr.Conn.LocalAddr(), nil
}

// Close tears down the stream, the connection, and every transport it ever used.
func (m *MigratableConn) Close() error {
	err := m.Conn.Close()
	m.mu.Lock()
	trs := m.transports
	m.transports = nil
	m.mu.Unlock()
	for _, tr := range trs {
		_ = tr.Close()
	}
	return err
}

// migratePath is the one migration mechanism (shared by Manager.Migrate and
// MigratableConn.Migrate): bind a fresh local socket toward serverAddr, AddPath,
// Probe, let the PATH_CHALLENGE/RESPONSE ACKs settle, Switch. Returns the new
// transport, which the caller must keep alive for the connection's lifetime.
func migratePath(ctx context.Context, qconn *quic.Conn, serverAddr *net.UDPAddr) (*quic.Transport, error) {
	newTr, err := newUDPTransport(serverAddr)
	if err != nil {
		return nil, fmt.Errorf("migration socket: %w", err)
	}
	path, err := qconn.AddPath(newTr)
	if err != nil {
		_ = newTr.Close()
		return nil, fmt.Errorf("AddPath: %w", err)
	}
	if err := path.Probe(ctx); err != nil {
		_ = newTr.Close()
		return nil, fmt.Errorf("probe: %w", err)
	}
	time.Sleep(30 * time.Millisecond) // let PATH_CHALLENGE/RESPONSE ACKs settle
	if err := path.Switch(); err != nil {
		_ = newTr.Close()
		return nil, fmt.Errorf("switch: %w", err)
	}
	return newTr, nil
}
