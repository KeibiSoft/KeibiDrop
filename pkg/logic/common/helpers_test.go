// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.
// ABOUTME: Tests for local-mode helper functions — address discovery and parsing.
// ABOUTME: Covers GetLinkLocalAddress and ParsePeerDirectAddress for LAN connectivity.
package common

import (
	"bytes"
	"encoding/base64"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A host with no global IPv6 advertises none, and its peer goes to IPv4 or the
// bridge. It advertised ::1 on macOS and Linux and fe80:: on Windows (BUGS 35).
func TestGetGlobalIPv6_NeverLoopbackOrLinkLocal(t *testing.T) {
	ip, err := GetGlobalIPv6()
	require.NoError(t, err)
	if ip == "" {
		return // No global IPv6 on this host: the case of the fix.
	}
	parsed := net.ParseIP(ip)
	require.NotNil(t, parsed, "not an IP: %q", ip)
	require.False(t, parsed.IsLoopback() || parsed.IsLinkLocalUnicast(),
		"advertised %s, which no other host can dial", ip)
}

func TestGetLinkLocalAddress(t *testing.T) {
	addr, err := GetLinkLocalAddress(26431)
	require.NoError(t, err)

	// Result must contain a zone separator (%) and a port separator (:).
	require.True(t, strings.Contains(addr, ":"), "expected address to contain ':', got %q", addr)
}

func TestGetLinkLocalAddress_PortInResult(t *testing.T) {
	addr, err := GetLinkLocalAddress(26999)
	require.NoError(t, err)

	// The port must appear at the very end after the last colon.
	lastColon := strings.LastIndex(addr, ":")
	require.NotEqual(t, -1, lastColon, "no colon in address %q", addr)
	portStr := addr[lastColon+1:]
	require.Equal(t, "26999", portStr, "expected port 26999 at end of address (full: %q)", addr)
}

func TestParsePeerDirectAddress_Valid(t *testing.T) {
	ip, zone, port, err := ParsePeerDirectAddress("fe80::1%eth0:26431")
	require.NoError(t, err)
	require.Equal(t, "fe80::1", ip)
	require.Equal(t, "eth0", zone)
	require.Equal(t, 26431, port)
}

func TestParsePeerDirectAddress_ValidLongAddr(t *testing.T) {
	ip, zone, port, err := ParsePeerDirectAddress("fe80::abcd:ef01:2345:6789%wlan0:26500")
	require.NoError(t, err)
	require.Equal(t, "fe80::abcd:ef01:2345:6789", ip)
	require.Equal(t, "wlan0", zone)
	require.Equal(t, 26500, port)
}

func TestParsePeerDirectAddress_Loopback(t *testing.T) {
	ip, zone, port, err := ParsePeerDirectAddress("::1:26431")
	require.NoError(t, err)
	require.Equal(t, "::1", ip)
	require.Empty(t, zone)
	require.Equal(t, 26431, port)
}

func TestParsePeerDirectAddress_IPv4_PrivateAccepted(t *testing.T) {
	ip, zone, port, err := ParsePeerDirectAddress("192.168.1.1:26431")
	require.NoError(t, err, "unexpected error for private IPv4")
	require.Equal(t, "192.168.1.1", ip)
	require.Empty(t, zone)
	require.Equal(t, 26431, port)
}

func TestParsePeerDirectAddress_IPv4_PublicRejected(t *testing.T) {
	_, _, _, err := ParsePeerDirectAddress("8.8.8.8:26431")
	require.Error(t, err, "expected error for public IPv4 address")
}

func TestParsePeerDirectAddress_BadPort_TooHigh(t *testing.T) {
	_, _, _, err := ParsePeerDirectAddress("fe80::1%eth0:99999")
	require.Error(t, err, "expected error for port too high")
}

func TestParsePeerDirectAddress_BadPort_TooLow(t *testing.T) {
	_, _, _, err := ParsePeerDirectAddress("fe80::1%eth0:100")
	require.Error(t, err, "expected error for port too low")
}

func TestParsePeerDirectAddress_BadPort_NotNumber(t *testing.T) {
	_, _, _, err := ParsePeerDirectAddress("fe80::1%eth0:abc")
	require.Error(t, err, "expected error for non-numeric port")
}

func TestParsePeerDirectAddress_MissingZone_LinkLocal(t *testing.T) {
	// fe80::1:26431 is ambiguous, it looks like part of an IPv6 address.
	// Should return an error because link-local without zone is unusable.
	_, _, _, err := ParsePeerDirectAddress("fe80::1:26431")
	require.Error(t, err, "expected error for link-local without zone")
}

func TestParsePeerDirectAddress_EmptyString(t *testing.T) {
	_, _, _, err := ParsePeerDirectAddress("")
	require.Error(t, err, "expected error for empty string")
}

func TestParsePeerDirectAddress_JustPort(t *testing.T) {
	_, _, _, err := ParsePeerDirectAddress(":26431")
	require.Error(t, err, "expected error for just port")
}

func TestParsePeerDirectAddress_NoPort(t *testing.T) {
	// Port-less zoned form, exactly what SetPeerDirectAddress stores in PeerIPv6IP.
	ip, zone, port, err := ParsePeerDirectAddress("fe80::1%eth0")
	require.NoError(t, err)
	require.Equal(t, "fe80::1", ip)
	require.Equal(t, "eth0", zone)
	require.Zero(t, port)
}

// TestParsePeerDirectAddressForms covers every form the codebase produces:
// discovery ("ipv4:port"), GetLinkLocalAddress ("ip%zone:port", "::1:port"),
// the port-less forms stored in PeerIPv6IP, bracketed input, and garbage.
func TestParsePeerDirectAddressForms(t *testing.T) {
	cases := []struct {
		name    string
		addr    string
		ip      string
		zone    string
		port    int
		wantErr bool
	}{
		{"bare ipv4", "192.168.1.42", "192.168.1.42", "", 0, false},
		{"bare ipv4 ten-net", "10.0.0.5", "10.0.0.5", "", 0, false},
		{"ipv4 with port", "192.168.1.42:26431", "192.168.1.42", "", 26431, false},
		{"bare ipv6 loopback", "::1", "::1", "", 0, false},
		{"bare ipv6 ula", "fd00::5", "fd00::5", "", 0, false},
		{"ipv6 loopback with port", "::1:26431", "::1", "", 26431, false},
		{"zoned link-local", "fe80::1%eth0", "fe80::1", "eth0", 0, false},
		{"zoned link-local with port", "fe80::1%eth0:26431", "fe80::1", "eth0", 26431, false},
		{"bracketed ipv6 with port", "[fd00::5]:26431", "fd00::5", "", 26431, false},
		{"bracketed zoned with port", "[fe80::1%eth0]:26431", "fe80::1", "eth0", 26431, false},
		{"empty", "", "", "", 0, true},
		{"garbage", "not-an-address", "", "", 0, true},
		{"public ipv4", "203.0.113.9:26431", "", "", 0, true},
		{"public bare ipv6", "2001:db8::5", "", "", 0, true},
		{"zoneless link-local with port", "fe80::1:26431", "", "", 0, true},
		{"bare zoneless link-local", "fe80::1", "", "", 0, true},
		{"empty zone", "fe80::1%", "", "", 0, true},
		{"empty zone with port", "fe80::1%:26431", "", "", 0, true},
		{"port out of range", "192.168.1.42:80", "", "", 0, true},
		{"port not a number", "192.168.1.42:abc", "", "", 0, true},
		{"port zero", "192.168.1.42:0", "", "", 0, true},
		{"trailing colon", "192.168.1.42:", "", "", 0, true},
		{"just port", ":26431", "", "", 0, true},
		{"bracket without port", "[fd00::5]", "", "", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ip, zone, port, err := ParsePeerDirectAddress(c.addr)
			if c.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.ip, ip)
			require.Equal(t, c.zone, zone)
			require.Equal(t, c.port, port)
		})
	}
}

// A peer code is 64 bytes in base64 RawURL, so 86 characters.
func testPeerCode() string {
	raw := make([]byte, 64)
	for i := range raw {
		raw[i] = byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func TestNormalizePeerCode(t *testing.T) {
	code := testPeerCode()
	require.Len(t, code, 86)

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bare code", code, code},
		{"invite link", "https://keibidrop.com/join#" + code, code},
		{"invite link with page suffix", "https://keibidrop.com/join.html#" + code, code},
		{"web app link", "https://web.keibidrop.com/#" + code, code},
		{"app scheme", "kd://join/" + code, code},
		{"path form", "https://keibidrop.com/join/" + code, code},
		{"pasted with spaces", "  " + code + "  ", code},
		{"pasted from a chat, trailing newline", "https://keibidrop.com/join#" + code + "\n", code},
		{"link with spaces around it", "  https://keibidrop.com/join#" + code + " ", code},
		{"not a code, left for the validator", "hello", "hello"},
		{"empty", "   ", ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, NormalizePeerCode(c.in))
		})
	}
}

// The web peer's link tolerance, ported so a link that a chat app escaped opens
// on the desktop too. A string nothing recognizes comes back whole.
func TestNormalizePeerCode_TolerantOfPastedJunk(t *testing.T) {
	code := testPeerCode()
	// mixed carries both "-" and "_", so the percent-encoded row exercises %2D
	// and %5F.
	mixed := strings.Replace(code, "A", "_", 1)
	require.Contains(t, mixed, "_")
	require.Contains(t, mixed, "-")
	require.Len(t, mixed, 86)
	// A zero-width space is neither whitespace nor a code byte: the leading run
	// stops at 43 characters, short of a code, so the text comes back
	// unchanged.
	zwspSplit := code[:43] + string(rune(0x200B)) + code[43:]

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"http instead of https", "http://keibidrop.com/join.html#" + code, code},
		{"uppercase host", "https://KEIBIDROP.COM/join.html#" + code, code},
		{"query before the fragment", "https://keibidrop.com/join.html?utm_source=whatsapp#" + code, code},
		{"short query then hash", "?utm=wa#" + code, code},
		{"double hash", "#x#" + code, code},
		{"wrapped in angle brackets", "<https://keibidrop.com/join.html#" + code + ">", code},
		{"trailing dot from a sentence", "https://keibidrop.com/join.html#" + code + ".", code},
		{"trailing comma from a sentence", "https://keibidrop.com/join.html#" + code + ",", code},
		{"wrapped in parens", "(https://keibidrop.com/join.html#" + code + ")", code},
		{"chat text after the link", "hey check this out https://keibidrop.com/join.html#" + code + " see you", code},
		{"markdown link", "[join](https://keibidrop.com/join.html#" + code + ")", code},
		{"leading slash after the hash", "https://keibidrop.com/join.html#/" + code, code},
		{
			"percent-encoded fragment",
			"https://keibidrop.com/join.html#" + strings.NewReplacer("-", "%2D", "_", "%5F").Replace(mixed),
			mixed,
		},
		{"stray percent that is no escape", "100% sure: " + code, "100% sure: " + code},
		{"zero-width space split returns the text unchanged", zwspSplit, zwspSplit},
		{"free text with no code at all is returned unchanged", "not a code", "not a code"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, NormalizePeerCode(c.in))
		})
	}
}

// ParsePeerInput reads the same fragment: an invite link a chat app escaped
// or a fragment router prefixed is still the invite, and a full-code link
// with the same damage is still the code.
func TestParsePeerInput_ReadsAnEscapedLink(t *testing.T) {
	code := testPeerCode()
	// 16 bytes as base64url: a secret's shape, with both "-" and "_" in it.
	secret := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0xfb}, 16))
	require.Contains(t, secret, "-")
	require.Contains(t, secret, "_")
	for _, in := range []string{
		"https://keibidrop.com/join.html#i=" + secret,
		"https://keibidrop.com/join.html#i%3D" + strings.NewReplacer("-", "%2D", "_", "%5F").Replace(secret),
		"https://keibidrop.com/join.html#/i=" + secret,
	} {
		got := ParsePeerInput(in)
		require.Equal(t, PeerInputLink, got.Kind, in)
		require.Equal(t, secret, got.Value, in)
	}
	got := ParsePeerInput("https://keibidrop.com/join.html#/" + strings.NewReplacer("-", "%2D", "_", "%5F").Replace(code))
	require.Equal(t, PeerInputFullCode, got.Kind)
	require.Equal(t, code, got.Value)
}

// Every surface (app, kd, kdmcp, CLI, mobile) reaches the validator through
// AddPeerFingerprint, so the link form must validate exactly like the code.
func TestNormalizePeerCode_ValidatesLikeTheBareCode(t *testing.T) {
	code := testPeerCode()

	require.NoError(t, ValidateFingerprint(NormalizePeerCode("https://keibidrop.com/join#"+code)))
	require.NoError(t, ValidateFingerprint(NormalizePeerCode(code)))
	require.Error(t, ValidateFingerprint(NormalizePeerCode("https://keibidrop.com/join#not-a-code")))
}

// One place builds a link, one place reads it. A round trip catches a change to
// either one alone.
func TestInviteLink_RoundTrips(t *testing.T) {
	code := testPeerCode()

	bases := []struct {
		name string
		base string
	}{
		{"default", ""},
		{"web app", "https://web.keibidrop.com/#"},
		{"self hosted, page only", "https://files.example.org/join.html"},
		{"self hosted, trailing slash", "https://files.example.org/join/"},
		{"app scheme", InviteSchemeBase},
	}

	for _, b := range bases {
		t.Run(b.name, func(t *testing.T) {
			link := InviteLink(code, b.base)
			require.Contains(t, link, code)
			require.Equal(t, code, NormalizePeerCode(link))
			require.NoError(t, ValidateFingerprint(NormalizePeerCode(link)))
		})
	}
}

// keibidrop.com serves join.html and has no /join route, so a link to /join
// gives the invited person a 404.
func TestInviteLink_DefaultNamesTheDeployedPage(t *testing.T) {
	code := testPeerCode()

	require.Equal(t, "https://keibidrop.com/join.html#"+code, InviteLink(code, ""))
	require.Equal(t, InviteBase+code, InviteLink(code, ""))
}

// A link with no code is not an invite. Callers get an empty string to test.
func TestInviteLink_EmptyCodeGivesEmptyLink(t *testing.T) {
	require.Empty(t, InviteLink("", ""))
	require.Empty(t, InviteLink("   ", "https://web.keibidrop.com/#"))
}
