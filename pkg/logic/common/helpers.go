// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package common

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/KeibiSoft/KeibiDrop/pkg/config"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
)

// preferredLANIfaces lists interface-name prefixes for LAN address choice, physical
// Wi-Fi/Ethernet first. GetLinkLocalAddress, GetGlobalIPv6, and GetDiscoveryLANAddress
// must share this order. "Ethernet", "Wi-Fi" and "WLAN" are the names Windows
// gives its physical adapters ("Ethernet 2" for a second one; "WLAN" in some
// languages).
var preferredLANIfaces = []string{"en0", "eth0", "wlan0", "en1", "wlp", "enp", "Ethernet", "Wi-Fi", "WLAN"}

// chooseLANIface returns the index of the LAN interface in names: the first
// with a preferredLANIfaces prefix, else the first non-virtual one, else the
// first. It returns -1 for no names.
func chooseLANIface(names []string) int {
	for _, pref := range preferredLANIfaces {
		for i, n := range names {
			if strings.HasPrefix(n, pref) {
				return i
			}
		}
	}
	for i, n := range names {
		if !isVirtualIface(n) {
			return i
		}
	}
	if len(names) > 0 {
		return 0
	}
	return -1
}

// ShareableLANAddress returns the address a friend dials for a direct LAN
// connect: the private IPv4 with port, else the link-local address.
func ShareableLANAddress(port int) (string, error) {
	return shareableLANAddress(GetDiscoveryLANAddress(), port, GetLinkLocalAddress)
}

func shareableLANAddress(ipv4 string, port int, linkLocal func(int) (string, error)) (string, error) {
	if ipv4 != "" {
		return net.JoinHostPort(ipv4, strconv.Itoa(port)), nil
	}
	return linkLocal(port)
}

// GetLinkLocalAddress returns a link-local IPv6 address as "ip%zone:port" for direct
// LAN peer connections. It falls back to loopback when no link-local interface exists.
func GetLinkLocalAddress(port int) (string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}

	// Collect all link-local candidates from non-loopback, up interfaces.
	type candidate struct {
		ip    net.IP
		iface string
	}
	var candidates []candidate
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err != nil {
				continue
			}
			if ip.To16() != nil && ip.To4() == nil && ip.IsLinkLocalUnicast() {
				candidates = append(candidates, candidate{ip: ip, iface: iface.Name})
			}
		}
	}

	if len(candidates) > 0 {
		// Prefer common LAN interfaces (en0, eth0, Windows' Ethernet and
		// Wi-Fi); avoid virtual ones (VPN, AirDrop, containers, Hyper-V
		// switches).
		names := make([]string, len(candidates))
		for i, c := range candidates {
			names[i] = c.iface
		}
		c := candidates[chooseLANIface(names)]
		return fmt.Sprintf("%s%%%s:%d", c.ip.String(), c.iface, port), nil
	}

	// Fall back to loopback for local testing.
	for _, iface := range ifaces {
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err != nil {
				continue
			}
			if ip.To16() != nil && ip.To4() == nil && ip.IsLoopback() {
				return fmt.Sprintf("%s:%d", ip.String(), port), nil
			}
		}
	}

	return "", fmt.Errorf("no link-local or loopback IPv6 address found")
}

// virtualIfacePrefixes lists interface kinds whose addresses LAN peers never see.
// The discovery scan and the link-local choice skip them. br0 is no prefix: on
// a NAS it is the LAN bridge. vEthernet is a Hyper-V switch on a private 172.x.
var virtualIfacePrefixes = []string{"docker", "veth", "br-", "tun", "tap", "utun", "virbr", "wg", "awdl", "llw",
	"vEthernet", "VirtualBox", "VMware", "Bluetooth"}

func isVirtualIface(name string) bool {
	for _, p := range virtualIfacePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// GetDiscoveryLANAddress returns this machine's private IPv4 in the form peers see
// via discovery. The local-connect tiebreak needs the same form on both sides.
// It returns "" when no private IPv4 exists.
func GetDiscoveryLANAddress() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	pick := func(prefix string) string {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
				continue
			}
			if isVirtualIface(iface.Name) {
				continue
			}
			if prefix != "" && !strings.HasPrefix(iface.Name, prefix) {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, addr := range addrs {
				ip, _, err := net.ParseCIDR(addr.String())
				if err != nil {
					continue
				}
				if v4 := ip.To4(); v4 != nil && ip.IsPrivate() {
					return v4.String()
				}
			}
		}
		return ""
	}
	for _, pref := range preferredLANIfaces {
		if ip := pick(pref); ip != "" {
			return ip
		}
	}
	return pick("")
}

// ParsePeerDirectAddress parses a direct LAN peer address in any stored form: "ip",
// "ip:port", "ip%zone", "ip%zone:port", "[ip]:port", or "[ip%zone]:port".
// It returns the bare IP, the zone ("" when absent), and the port (0 when absent).
// The IP must be link-local, loopback, or private. IPv6 link-local requires a zone.
func ParsePeerDirectAddress(addr string) (ip string, zone string, port int, err error) {
	if addr == "" {
		return "", "", 0, fmt.Errorf("empty address")
	}

	host := addr
	portStr := ""
	pct := strings.Index(addr, "%")
	colon := strings.LastIndex(addr, ":")
	switch {
	case strings.HasPrefix(addr, "["):
		// Bracketed "[ip]:port" or "[ip%zone]:port".
		host, portStr, err = net.SplitHostPort(addr)
		if err != nil {
			return "", "", 0, fmt.Errorf("invalid address %q: %w", addr, err)
		}
	case net.ParseIP(addr) != nil:
		// Bare IP, no zone, no port.
	case colon > pct:
		// "ipv4:port", "ip%zone:port", or unbracketed "ipv6:port" such as "::1:26431".
		// Zones hold no colons, so the last colon splits the port.
		if colon == 0 {
			return "", "", 0, fmt.Errorf("invalid address format %q", addr)
		}
		host, portStr = addr[:colon], addr[colon+1:]
		if portStr == "" {
			return "", "", 0, fmt.Errorf("missing port in address %q", addr)
		}
	case pct != -1:
		// "ip%zone" without port, as stored by SetPeerDirectAddress.
	default:
		return "", "", 0, fmt.Errorf("invalid address format %q", addr)
	}

	var zoned bool
	ip, zone, zoned = strings.Cut(host, "%")
	if zoned && zone == "" {
		return "", "", 0, fmt.Errorf("empty zone in address %q", addr)
	}

	parsedIP := net.ParseIP(ip)
	if parsedIP == nil {
		return "", "", 0, fmt.Errorf("invalid IP %q", ip)
	}
	// An IPv4 zone has no meaning. Accept it for consistency.
	if !parsedIP.IsLinkLocalUnicast() && !parsedIP.IsLoopback() && !parsedIP.IsPrivate() {
		return "", "", 0, fmt.Errorf("address must be link-local, loopback, or private: %q", ip)
	}
	// A zoneless IPv6 link-local is ambiguous and undialable.
	if parsedIP.To4() == nil && parsedIP.IsLinkLocalUnicast() && zone == "" {
		return "", "", 0, fmt.Errorf("link-local address requires zone ID (%%iface): %q", addr)
	}

	if portStr != "" {
		port, err = strconv.Atoi(portStr)
		if err != nil {
			return "", "", 0, fmt.Errorf("invalid port %q: %w", portStr, err)
		}
		if !config.ValidPeerPort(port) {
			return "", "", 0, fmt.Errorf("port %d out of range %d-%d", port, config.MinPeerPort, config.MaxPeerPort)
		}
	}

	return ip, zone, port, nil
}

// GetGlobalIPv6 returns a stable, non-temporary global IPv6 address, or "" when
// the host has none. RFC 4941 privacy extensions rotate temporary addresses.
// Connections bound to a temporary address break when the OS deprecates it.
func GetGlobalIPv6() (string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}

	preferred := preferredLANIfaces

	type candidate struct {
		ip    string
		iface string
	}
	var candidates []candidate

	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		// Skip virtual/VPN interfaces.
		if strings.HasPrefix(iface.Name, "utun") ||
			strings.HasPrefix(iface.Name, "awdl") ||
			strings.HasPrefix(iface.Name, "llw") ||
			strings.HasPrefix(iface.Name, "docker") ||
			strings.HasPrefix(iface.Name, "br-") ||
			strings.HasPrefix(iface.Name, "veth") {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err != nil {
				continue
			}
			if ip.To16() != nil && ip.To4() == nil && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
				candidates = append(candidates, candidate{ip: ip.String(), iface: iface.Name})
			}
		}
	}

	// No global address: advertise none. The fallback here was the first IPv6
	// of any kind, ::1 on macOS and Linux and fe80:: on Windows, and the peer
	// dialed it before its IPv4 dial or the bridge (BUGS 35). With none, the
	// joiner skips the IPv6 dial, and the creator takes the bridge unless the
	// relay saw a public IPv4. Tests pass their address to NewKeibiDropWithIP.
	if len(candidates) == 0 {
		return "", nil
	}

	// The first address on a preferred interface is usually the stable one.
	// The OS appends temporary addresses after it.
	for _, pref := range preferred {
		for _, c := range candidates {
			if strings.HasPrefix(c.iface, pref) {
				return c.ip, nil
			}
		}
	}

	return candidates[0].ip, nil
}

// GetLocalAddrs returns all private and link-local IP addresses for LAN discovery.
// The relay registration includes them, so same-network peers can connect directly.
func GetLocalAddrs() []string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var addrs []string
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		// Skip virtual, Docker, and VPN interfaces.
		name := iface.Name
		if strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "veth") ||
			strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "utun") {
			continue
		}

		ifAddrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range ifAddrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP
			// Private IPv4 (192.168.x.x, 10.x.x.x, 172.16-31.x.x)
			if ip.To4() != nil && ip.IsPrivate() {
				addrs = append(addrs, ip.String())
			}
			// Link-local IPv6 (fe80::)
			if ip.IsLinkLocalUnicast() && ip.To4() == nil {
				addrs = append(addrs, ip.String()+"%"+iface.Name)
			}
		}
	}
	return addrs
}

// invitePathMarker is the path form of the invite link, for the case where a
// chat app strips the fragment.
const invitePathMarker = "join/"

// InviteBase is the page an invite link points at. The code goes in the
// fragment, so it never reaches the web server's log. The page is join.html;
// /join is not a route.
const InviteBase = "https://keibidrop.com/join.html#"

// InviteWebBase is the browser peer. It reads the same fragment.
const InviteWebBase = "https://web.keibidrop.com/#"

// InviteSchemeBase opens an installed app instead of the page. No release
// registers the scheme with the OS yet.
const InviteSchemeBase = "kd://join/"

// InviteLinks is one peer code as the addresses that carry it. Every surface
// answers with these field names.
type InviteLinks struct {
	Code string `json:"code"`
	// Page is the one to send a person. It carries the download too.
	Page string `json:"invite_link"`
	Web  string `json:"web_link"`
	App  string `json:"app_link"`
}

// InviteLinksFor builds every form of one code.
func InviteLinksFor(code string) InviteLinks {
	return InviteLinks{
		Code: strings.TrimSpace(code),
		Page: InviteLink(code, ""),
		Web:  InviteLink(code, InviteWebBase),
		App:  InviteLink(code, InviteSchemeBase),
	}
}

// InviteLink wraps a peer code in a page address. base is empty for InviteBase,
// or an origin of your own. This is the only place a link is built and
// NormalizePeerCode is the inverse.
func InviteLink(code, base string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	base = strings.TrimSpace(base)
	if base == "" {
		base = InviteBase
	}
	// A base given by hand usually stops at the page.
	if !strings.HasSuffix(base, "#") && !strings.HasSuffix(base, "/") {
		base += "#"
	}
	return base + code
}

// peerCodeLen is a peer code's length: 64 bytes as base64 RawURL, 86
// characters.
var peerCodeLen = base64.RawURLEncoding.EncodedLen(64)

// isPeerCodeByte reports whether b belongs to the base64 RawURL alphabet a
// peer code is written in. It has no "#" and no "/", so a code never contains
// the delimiters the link forms use.
func isPeerCodeByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

// inviteFragment returns what a link or pasted line carries after its
// delimiter, as the web peer reads it: trimmed, percent-decoded, after the last
// "#" or "join/", without a leading "/". NormalizePeerCode starts here.
func inviteFragment(s string) string {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "%") {
		if decoded, err := url.PathUnescape(s); err == nil {
			s = decoded
		}
	}
	if i := strings.LastIndex(s, "#"); i >= 0 {
		s = s[i+1:]
	} else if i := strings.Index(s, invitePathMarker); i >= 0 {
		s = s[i+len(invitePathMarker):]
	}
	s = strings.TrimPrefix(s, "/")
	return strings.TrimSpace(s)
}

// NormalizePeerCode takes a peer code as it arrives from a chat: the bare code
// or an invite link that carries it, with what apps add on the way. Anything
// else comes back whole, so ValidateFingerprint reports the real error.
func NormalizePeerCode(s string) string {
	s = inviteFragment(s)
	n := 0
	for n < len(s) && isPeerCodeByte(s[n]) {
		n++
	}
	if n == peerCodeLen {
		return s[:n]
	}
	return s
}

// ValidateFingerprint checks a peer code as identity.ValidateCode does and
// answers with sentences that every surface shows as they are. An empty code
// keeps ErrEmptyFingerprint.
func ValidateFingerprint(fp string) error {
	if strings.TrimSpace(fp) == "" {
		return ErrEmptyFingerprint
	}
	return identity.ValidateCode(fp)
}

func PostJSONWithURL(client *http.Client, endpoint *url.URL, headers map[string]string, payload interface{}, mapError ErrorMapperFunc) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, mapError(0, fmt.Errorf("failed to marshal JSON: %w", err))
	}

	req, err := http.NewRequest("POST", endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, mapError(0, fmt.Errorf("failed to create POST request: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	for h, b := range headers {
		req.Header.Set(h, b)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, mapError(0, err)
	}

	if resp.StatusCode >= 400 {
		return resp, mapError(resp.StatusCode, nil)
	}

	return resp, nil
}

func GetJSONWithURL(client *http.Client, endpoint *url.URL, headers map[string]string, mapError ErrorMapperFunc) (*http.Response, error) {
	req, err := http.NewRequest("GET", endpoint.String(), nil)
	if err != nil {
		return nil, mapError(0, fmt.Errorf("failed to create GET request: %w", err))
	}

	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, mapError(0, err)
	}

	if resp.StatusCode >= 400 {
		return resp, mapError(resp.StatusCode, nil)
	}

	return resp, nil
}
