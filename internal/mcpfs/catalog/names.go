// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package catalog turns what a server lists (tools, resources, skills) into
// file names that are the same, and legal, on Linux, macOS and Windows.
package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Reserved names. A name from a server never starts with '~': Component
// writes that byte as %7E.
const (
	nameEmpty  = "~empty"  // an empty piece of an address
	nameOpaque = "~opaque" // an address with no // part, like mailto:
	nameSuffix = "~suffix" // before the query and fragment of an address
	nameValue  = "~value"  // the bytes of a resource that is also a folder
	nameScheme = "~scheme" // skills whose address is not skill://
)

// maxComponent is the longest file name Component returns. Windows, macOS and
// Linux all take 255; the rest is room for a suffix of ours (.json, .cmd).
const maxComponent = 180

const upperHex = "0123456789ABCDEF"

// keep reports whether c is written as it is. The set is small on purpose:
// every byte in it is legal in a file name on the three systems and needs no
// quoting in a shell.
func keep(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '-', '_', '.', '+', ',', '=', '@':
		return true
	}
	return false
}

// Component turns one piece of a name into a file name. Bytes outside the
// kept set become %XX in upper case, so two different pieces never give one
// name. It also writes away what Windows refuses: a name of only dots, a dot
// at the end, and the device names (CON, NUL, COM1 and the others).
func Component(s string) string {
	if s == "" {
		return nameEmpty
	}
	onlyDots := strings.Trim(s, ".") == ""
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		dotAtEnd := c == '.' && i == len(s)-1
		if keep(c) && !dotAtEnd && !onlyDots {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&15])
	}
	out := b.String()
	if deviceName(out) {
		// The first letter as %XX: no longer a device name, still one to one.
		c := out[0]
		out = "%" + string(upperHex[c>>4]) + string(upperHex[c&15]) + out[1:]
	}
	return shorten(out, s)
}

// deviceName reports whether Windows reads name as a device, with or without
// an extension: CON, PRN, AUX, NUL, COM0 to COM9, LPT0 to LPT9.
func deviceName(name string) bool {
	base, _, _ := strings.Cut(name, ".")
	base = strings.ToUpper(base)
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		return base[3] >= '0' && base[3] <= '9'
	}
	return false
}

// shorten cuts a name that is too long and ends it with a hash of the whole
// original, so two long names with one beginning stay apart.
func shorten(encoded, original string) string {
	if len(encoded) <= maxComponent {
		return encoded
	}
	cut := maxComponent - 1 - 16
	// Never cut inside a %XX.
	for i := cut - 2; i < cut; i++ {
		if i >= 0 && encoded[i] == '%' {
			cut = i
			break
		}
	}
	return encoded[:cut] + "~" + shortHash(original)
}

// shortHash is the first 16 hex digits of the SHA-256 of s.
func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// validScheme reports whether s is an address scheme: a letter, then letters,
// digits, '+', '-' or '.'.
func validScheme(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if letter || (i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.')) {
			continue
		}
		return false
	}
	return true
}

// AddressPath turns a resource address into the folders and the file that
// hold it: the scheme, the host part, then each piece of the path. It keeps
// the address as the server wrote it and decodes nothing, so two addresses
// give one path only when they are equal.
//
//	foo://a/b/c        foo, a, b, c
//	file:///etc/hosts  file, ~empty, etc, hosts
//	foo://a/b?x=1      foo, a, b~suffix%3Fx=1
//	mailto:me@host     mailto, ~opaque, me@host
func AddressPath(address string) []string {
	scheme, rest, found := strings.Cut(address, ":")
	if !found || !validScheme(scheme) {
		return []string{nameOpaque, Component(address)}
	}
	out := []string{Component(strings.ToLower(scheme))}

	// The query and the fragment stay on the last piece.
	suffix := ""
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest, suffix = rest[:i], rest[i:]
	}
	last := func(s string) string {
		if suffix == "" {
			return Component(s)
		}
		return shorten(Component(s)+nameSuffix+Component(suffix), address)
	}

	if !strings.HasPrefix(rest, "//") {
		if !strings.HasPrefix(rest, "/") {
			return append(out, nameOpaque, last(rest))
		}
		rest = "//" + rest // file:/x is file:///x
	}
	parts := strings.Split(rest[2:], "/")
	for i, p := range parts {
		if i == len(parts)-1 {
			out = append(out, last(p))
		} else {
			out = append(out, Component(p))
		}
	}
	return out
}

// SkillPath is the place of a skill file under skills/. A skill:// address
// keeps its own path; another scheme goes under ~scheme/<scheme>.
func SkillPath(address string) []string {
	p := AddressPath(address)
	if len(p) > 1 && p[0] == "skill" {
		return p[1:]
	}
	return append([]string{nameScheme}, p...)
}
