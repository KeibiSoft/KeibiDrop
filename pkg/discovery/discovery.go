// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
// Package discovery implements LAN peer discovery over UDP multicast, stdlib only.
// Beacons carry a random per-session two-word name and the listen port; no fingerprints, no identity data.
package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"
)

const (
	multicastAddr  = "224.0.0.167:26999" // KeibiDrop discovery group
	beaconInterval = 3 * time.Second
	peerTimeout    = 10 * time.Second
	maxBeaconSize  = 512
)

// Beacon is the UDP payload broadcast by each peer.
type Beacon struct {
	Name string `json:"n"`           // random two-word name (e.g., "Cosmic Waffle")
	Port int    `json:"p"`           // TCP listening port for KeibiDrop
	Ver  int    `json:"v,omitempty"` // protocol version (1)
	ID   string `json:"i,omitempty"` // random per-session id; self-filter uses this, not Name
	// DisplayName and Kind (0.6.0) are what the device calls itself and what it
	// is (desktop, phone, nas, headless), so a nearby device shows by its name.
	// Older peers omit them. No fingerprint rides a beacon.
	DisplayName string `json:"dn,omitempty"`
	Kind        string `json:"k,omitempty"`
}

// Peer represents a discovered peer on the LAN.
type Peer struct {
	Name     string
	Addr     string // "192.168.1.42:26431"
	LastSeen time.Time
	// DisplayName and Kind are what the peer said about itself (0.6.0), empty
	// for an older peer. Label returns the name to show.
	DisplayName string
	Kind        string
	// BeaconAt is when a live beacon last named this address. A cached mDNS
	// record cannot rename the address within peerTimeout of it: the name
	// decides who listens on a local connect.
	BeaconAt time.Time
}

// Label is the name a surface shows for the peer: its display name, else the
// random two-word name every beacon carries.
func (p Peer) Label() string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	return p.Name
}

// Service handles both advertising and browsing for KeibiDrop peers.
type Service struct {
	name       string
	instanceID string
	port       int
	logger     *slog.Logger

	mu      sync.RWMutex
	peers   map[string]*Peer // keyed by addr
	cancel  context.CancelFunc
	running bool
	// displayName and kind ride the beacon and the mDNS TXT record (0.6.0).
	displayName string
	kind        string
}

// SetIdentity sets the display name and the kind this device advertises
// (0.6.0). Either may be empty. The next beacon and the next mDNS answer
// carry them; a service that is not running carries them from Start.
func (s *Service) SetIdentity(displayName, kind string) {
	s.mu.Lock()
	s.displayName = cleanTXTValue(displayName)
	s.kind = cleanTXTValue(kind)
	s.mu.Unlock()
}

// Identity returns what SetIdentity set.
func (s *Service) Identity() (displayName, kind string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.displayName, s.kind
}

// New creates a discovery service with a random two-word name.
func New(port int, logger *slog.Logger) *Service {
	return &Service{
		name:       generateName(),
		instanceID: generateInstanceID(),
		port:       port,
		logger:     logger.With("component", "discovery"),
		peers:      make(map[string]*Peer),
	}
}

// Start begins advertising this peer and listening for others.
func (s *Service) Start() error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.running = true
	s.mu.Unlock()

	go s.advertise(ctx)
	go s.listen(ctx)
	go s.cleanup(ctx)
	go s.mdnsRun(ctx)

	s.logger.Info("Discovery started", "name", s.name, "port", s.port)
	return nil
}

// Stop stops advertising and listening.
func (s *Service) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return
	}
	s.cancel()
	s.running = false
	s.peers = make(map[string]*Peer)
	s.logger.Info("Discovery stopped")
}

// ClearPeers removes all discovered peers without stopping the service.
func (s *Service) ClearPeers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peers = make(map[string]*Peer)
}

// upsertPeer inserts or updates a peer, removing any stale entry with the
// same name at a different address. Caller must hold s.mu.
func (s *Service) upsertPeer(name, addr string) {
	s.upsertPeerInfo(name, addr, "", "")
}

// upsertPeerInfo is upsertPeer with what the peer said about itself, from an
// mDNS answer. Empty values keep what an earlier beacon or answer said. Caller
// must hold s.mu.
func (s *Service) upsertPeerInfo(name, addr, displayName, kind string) {
	s.upsertLocked(name, addr, displayName, kind, false)
}

// upsertBeacon records a live beacon: it names its address at once, even
// when the friend restarted under a new name. Caller must hold s.mu.
func (s *Service) upsertBeacon(name, addr, displayName, kind string) {
	s.upsertLocked(name, addr, displayName, kind, true)
}

func (s *Service) upsertLocked(name, addr, displayName, kind string, live bool) {
	if p := s.peers[addr]; p != nil && !live && p.Name != name && time.Since(p.BeaconAt) < peerTimeout {
		p.LastSeen = time.Now() // the address is live; its beacon's name stands
		return
	}
	for a, p := range s.peers {
		if p.Name == name && a != addr {
			delete(s.peers, a)
			break
		}
	}
	p := s.peers[addr]
	if p == nil {
		p = &Peer{Name: name, Addr: addr}
		s.peers[addr] = p
	}
	p.Name = name
	p.LastSeen = time.Now()
	if live {
		p.BeaconAt = p.LastSeen
	}
	if displayName != "" {
		p.DisplayName = displayName
	}
	if kind != "" {
		p.Kind = kind
	}
}

// Name returns this peer's random display name.
func (s *Service) Name() string {
	return s.name
}

// Peers returns a snapshot of currently discovered peers.
func (s *Service) Peers() []Peer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Peer, 0, len(s.peers))
	for _, p := range s.peers {
		result = append(result, *p)
	}
	return result
}

// beacon returns the advertisement this service broadcasts on the LAN.
func (s *Service) beacon() Beacon {
	dn, kind := s.Identity()
	return Beacon{Name: s.name, Port: s.port, Ver: 1, ID: s.instanceID, DisplayName: dn, Kind: kind}
}

func (s *Service) advertise(ctx context.Context) {
	addr, err := net.ResolveUDPAddr("udp4", multicastAddr)
	if err != nil {
		s.logger.Error("Failed to resolve multicast addr", "error", err)
		return
	}

	conn, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		s.logger.Error("Failed to dial multicast", "error", err)
		return
	}
	defer conn.Close()

	ticker := time.NewTicker(beaconInterval)
	defer ticker.Stop()

	// Send immediately, then on tick. Marshalled per send, so a name set
	// after Start rides the next beacon.
	send := func() {
		data, _ := json.Marshal(s.beacon())
		_, _ = conn.Write(data)
	}
	send()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			send()
		}
	}
}

// isSelfBeacon reports whether a received beacon came from this service. The ID is
// a random per-session value, so a same-named peer (different ID) is not self.
func isSelfBeacon(b Beacon, myID string) bool {
	return b.ID != "" && b.ID == myID
}

func (s *Service) listen(ctx context.Context) {
	addr, err := net.ResolveUDPAddr("udp4", multicastAddr)
	if err != nil {
		s.logger.Error("Failed to resolve multicast addr", "error", err)
		return
	}

	conn, err := net.ListenMulticastUDP("udp4", nil, addr)
	if err != nil {
		s.logger.Error("Failed to listen multicast", "error", err)
		return
	}
	defer conn.Close()

	_ = conn.SetReadBuffer(maxBeaconSize * 10)

	buf := make([]byte, maxBeaconSize)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			continue
		}

		var beacon Beacon
		if err := json.Unmarshal(buf[:n], &beacon); err != nil {
			continue
		}

		// Self-match uses the per-session id, not the name, so a same-named peer still appears.
		if isSelfBeacon(beacon, s.instanceID) {
			continue
		}

		peerAddr := fmt.Sprintf("%s:%d", src.IP.String(), beacon.Port)

		s.mu.Lock()
		s.upsertBeacon(beacon.Name, peerAddr, cleanTXTValue(beacon.DisplayName), cleanTXTValue(beacon.Kind))
		s.mu.Unlock()
	}
}

func (s *Service) cleanup(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			s.mu.Lock()
			for addr, p := range s.peers {
				if now.Sub(p.LastSeen) > peerTimeout {
					delete(s.peers, addr)
				}
			}
			s.mu.Unlock()
		}
	}
}

// isOwnAddr reports whether ip:port is this service: one of this machine's
// addresses with this service's port. mDNS answers from a cache can carry a
// stopped daemon's record for our own address under its old name.
func (s *Service) isOwnAddr(ip string, port int) bool {
	if port != s.port {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.String() == ip {
			return true
		}
	}
	return false
}
