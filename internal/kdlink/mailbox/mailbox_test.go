// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package mailbox

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestValidName(t *testing.T) {
	for _, ok := range []string{"20261116T110627Z-MacBook-Pro-25146.md", "job-1.log", "a_b.c-d"} {
		if !ValidName(ok) {
			t.Errorf("ValidName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", ".hidden", "../x", "a/b", `a\b`, "a b", "x:y", strings.Repeat("a", 201)} {
		if ValidName(bad) {
			t.Errorf("ValidName(%q) = true", bad)
		}
	}
}

// A message is its header lines, a blank line, then the body.
func TestCompose_TheFormat(t *testing.T) {
	now := time.Date(2026, 11, 16, 11, 6, 27, 0, time.UTC)
	id := NewID(now, "MacBook-Pro")
	if !regexp.MustCompile(`^20261116T110627Z-MacBook-Pro-\d{5}$`).MatchString(id) {
		t.Fatalf("id %q", id)
	}
	text := Compose("MacBook-Pro", id, "a subject\nwith a newline", "the body\n", now)
	want := "From: MacBook-Pro\nDate: 2026-11-16T11:06:27Z\nId: " + id + "\nSubject: a subject with a newline\n\nthe body\n"
	if text != want {
		t.Fatalf("compose:\n%q\nwant\n%q", text, want)
	}
	h := ParseHeader(text)
	if h.From != "MacBook-Pro" || h.ID != id || h.Subject != "a subject with a newline" || h.Date != "2026-11-16T11:06:27Z" {
		t.Fatalf("parse %+v", h)
	}
}

func TestWriteAtomic_LeavesNoTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	p := dir + "/x.md"
	if err := WriteAtomic(p, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteAtomic(p, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("files left: %v", ents)
	}
	if b, _ := os.ReadFile(p); string(b) != "two" {
		t.Fatalf("content %q", b)
	}
}

func TestMessages_SkipsTemporariesAndBadNames(t *testing.T) {
	b := Box{Root: t.TempDir()}
	if err := b.SetupPeer(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"20261116T110000Z-a-00001.md", "20261116T100000Z-a-00002.md", ".x.md.123.tmp", "notes.txt"} {
		if err := os.WriteFile(b.Path(Inbox, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := b.Messages(Inbox)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "20261116T100000Z-a-00002.md,20261116T110000Z-a-00001.md" {
		t.Fatalf("messages %v", got)
	}
}
