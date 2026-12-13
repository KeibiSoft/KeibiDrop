// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package common

import (
	"context"
	"net"
	"net/netip"
	"os"
	"slices"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// The watcher reads this machine's addresses on a short tick. A change that
// holds refreshes the relay registration; a lost session address also moves the
// QUIC lane and starts the reconnect at once.
const (
	netWatchInterval = 2 * time.Second
	netWatchSettle   = time.Second
	netMigrateBound  = 5 * time.Second
)

// netWatcher makes the decisions. KeibiDrop supplies the actions; tests supply
// fakes, so every branch runs without a network and without timing.
type netWatcher struct {
	list      func() ([]netip.Addr, error) // this machine's addresses, sorted
	inUse     func() []netip.Addr          // local addresses of the live session's connections
	refresh   func()                       // refresh the relay registration
	migrate   func() error                 // move the QUIC lane and announce the new address
	reconnect func()                       // start the reconnect now
	event     func(string)
	logf      func(msg string, args ...any)
}

// observe is one tick. It returns the addresses to compare against on the
// next tick. A change is acted on only when a second read after wait() agrees
// with the first: DHCP and SLAAC add and drop addresses in bursts.
func (w *netWatcher) observe(prev []netip.Addr, wait func()) []netip.Addr {
	cur, err := w.list()
	if err != nil || slices.Equal(cur, prev) {
		return prev
	}
	wait()
	settled, err := w.list()
	if err != nil || !slices.Equal(settled, cur) {
		return prev // still moving: look again on the next tick
	}
	w.changed(prev, settled)
	return settled
}

// changed acts on a settled change of addresses from old to cur.
func (w *netWatcher) changed(old, cur []netip.Addr) {
	w.logf("Network addresses changed", "gone", len(missingAddrs(old, cur)), "new", len(missingAddrs(cur, old)))
	w.event("network_changed")
	w.refresh()
	lost := false
	for _, a := range w.inUse() {
		if a.IsLoopback() || !a.IsValid() {
			continue // a loopback session never moves
		}
		if !slices.Contains(cur, a) {
			lost = true
		}
	}
	if !lost {
		return
	}
	w.logf("The session's address is gone: moving the QUIC lane and reconnecting now")
	if err := w.migrate(); err != nil {
		w.logf("The QUIC lane did not move; the friend finds the loss through its heartbeat", "error", err)
	}
	w.reconnect()
}

func (w *netWatcher) run(ctx context.Context, interval, settle time.Duration) {
	prev, err := w.list()
	if err != nil {
		w.logf("Network watcher off: cannot read this machine's addresses", "error", err)
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	wait := func() {
		select {
		case <-ctx.Done():
		case <-time.After(settle):
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		prev = w.observe(prev, wait)
		if ctx.Err() != nil {
			return
		}
	}
}

// missingAddrs returns the addresses of a that b does not hold.
func missingAddrs(a, b []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// listLocalAddrs returns this machine's unicast addresses, sorted, without
// loopback and link-local ones. A package variable, so tests replace it.
var listLocalAddrs = func() ([]netip.Addr, error) {
	ifas, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range ifas {
		pfx, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue
		}
		ip := pfx.Addr().Unmap().WithZone("")
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
			continue
		}
		out = append(out, ip)
	}
	slices.SortFunc(out, func(x, y netip.Addr) int { return x.Compare(y) })
	return slices.Compact(out), nil
}

// sessionLocalAddrs returns the local addresses of the session's two TCP
// connections.
func (kd *KeibiDrop) sessionLocalAddrs() []netip.Addr {
	kd.mu.Lock()
	sess := kd.session
	kd.mu.Unlock()
	if sess == nil {
		return nil
	}
	var out []netip.Addr
	for _, c := range []*session.SecureConn{sess.OutboundConn(), sess.InboundConn()} {
		if c == nil {
			continue
		}
		la := c.LocalAddr()
		if la == nil {
			continue
		}
		if ap, err := netip.ParseAddrPort(la.String()); err == nil {
			out = append(out, ap.Addr().Unmap().WithZone(""))
		}
	}
	return out
}

// refreshAfterMove takes the new global IPv6 address and refreshes the relay
// registration, which reads the LAN addresses again. Local mode has no relay.
func (kd *KeibiDrop) refreshAfterMove() {
	if kd.IsLocalMode {
		return
	}
	if ip, err := GetGlobalIPv6(); err == nil && ip != "" && ip != kd.LocalIPv6IP {
		kd.LocalIPv6IP = ip
	}
	kd.mu.Lock()
	rk := kd.RelayKeepalive
	kd.mu.Unlock()
	if rk != nil {
		if err := rk.ForceRefresh(); err != nil {
			kd.logger.Warn("Relay refresh after a network move failed; the keepalive retries", "error", err)
		}
	}
}

// startNetWatch starts the network watcher for this session.
// KEIBIDROP_NO_NETWATCH=1 turns it off.
func (kd *KeibiDrop) startNetWatch() {
	if os.Getenv("KEIBIDROP_NO_NETWATCH") == "1" {
		return
	}
	kd.stopNetWatch()
	ctx, cancel := context.WithCancel(context.Background())
	w := &netWatcher{
		list:    listLocalAddrs,
		inUse:   kd.sessionLocalAddrs,
		refresh: kd.refreshAfterMove,
		migrate: func() error { return kd.migrateAfterMove(ctx) },
		reconnect: func() {
			if kd.reconnectable() {
				go kd.onNetworkLost("network_change")
			}
		},
		event: func(e string) {
			if kd.OnEvent != nil {
				kd.OnEvent(e)
			}
		},
		logf: func(msg string, args ...any) { kd.logger.Info(msg, args...) },
	}
	kd.mu.Lock()
	kd.netWatchCancel = cancel
	kd.mu.Unlock()
	go w.run(ctx, netWatchInterval, netWatchSettle)
}

// NetworkMoved tells the engine that the session's path is gone, as a phone's
// OS reports it: the relay learns the new address, the QUIC lane moves, and
// this side reconnects. It returns at once.
func (kd *KeibiDrop) NetworkMoved() {
	go func() {
		kd.refreshAfterMove()
		if err := kd.migrateAfterMove(context.Background()); err != nil {
			kd.logger.Info("The QUIC lane did not move; the friend finds the loss through its heartbeat", "error", err)
		}
		if kd.reconnectable() {
			kd.onNetworkLost("network_change")
		}
	}()
}

// migrateAfterMove moves the QUIC lane to a new socket and announces this
// side's new address, bounded so a dead path cannot hold the reconnect.
func (kd *KeibiDrop) migrateAfterMove(ctx context.Context) error {
	mctx, done := context.WithTimeout(ctx, netMigrateBound)
	defer done()
	return kd.MigrateQUICControl(mctx)
}

// reconnectable reports whether a session with a reconnect manager is live
// and not tearing down.
func (kd *KeibiDrop) reconnectable() bool {
	kd.mu.Lock()
	rm := kd.ReconnectManager
	kd.mu.Unlock()
	return rm != nil && !kd.tearingDown.Load()
}

// stopNetWatch stops the network watcher, if one runs.
func (kd *KeibiDrop) stopNetWatch() {
	kd.mu.Lock()
	cancel := kd.netWatchCancel
	kd.netWatchCancel = nil
	kd.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
