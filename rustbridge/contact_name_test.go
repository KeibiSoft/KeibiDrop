//go:build cgo

// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"testing"

	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
)

// Every saved contact has a name to show, so the window's rows keep the
// engine's indexes. A friend paired by a typed address is saved with no name;
// the window skipped it, and Remove on the row below then removed it instead.
func TestContactName_NeverEmptyForASavedContact(t *testing.T) {
	const typed = "AAAAaaaaBBBBbbbbCCCCccccDDDDddddEEEEeeeeFFFFffff"
	contacts := []identity.Contact{
		{Fingerprint: typed},
		{Fingerprint: "GGGGggggHHHHhhhhIIIIiiiiJJJJjjjjKKKKkkkkLLLLllll", TheirName: "Laptop"},
		{Fingerprint: "MMMMmmmmNNNNnnnnOOOOooooPPPPppppQQQQqqqqRRRRrrrr", Name: "Alice", TheirName: "Workstation"},
	}
	for i, want := range []string{identity.ShortCode(typed), "Laptop", "Alice"} {
		if got := contactName(contacts, i); got != want {
			t.Errorf("contactName(%d) = %q, want %q", i, got, want)
		}
	}
	if contactName(contacts, len(contacts)) != "" || contactName(contacts, -1) != "" {
		t.Error("an index outside the list has no name")
	}
}
