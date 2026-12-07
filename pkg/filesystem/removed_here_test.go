// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// setFor gives a package variable a value for the length of the test.
func setFor[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// The list of removed names is bounded. A full list takes no new name until
// its old ones are past the window, and it does not look through itself on
// every remove while it waits for that.
func TestRemovedHere_TheListIsBounded(t *testing.T) {
	setFor(t, &removedHereCap, 3)
	setFor(t, &renamedAwayWindow, renamedAwayWindow)
	root := NewBareRoot(t.TempDir())
	v := [2]int64{7, 7}
	testkit.Run(t, func() error {
		for _, p := range []string{"/a", "/b", "/c"} {
			root.noteRemovedHere(p, v, 1)
		}
		root.noteRemovedHere("/d", v, 1) // the list is full and nothing in it is old
		_, _, a := root.RemovedHere("/a")
		_, _, d := root.RemovedHere("/d")
		fullUntil := root.removedFullUntil
		// A name that is in the list is written again, also when the list is full.
		root.noteRemovedHere("/a", [2]int64{9, 9}, 2)
		again, size, _ := root.RemovedHere("/a")
		// No stamp, nothing to know a late announce by: not kept.
		root.forgetRemovedHere("/b")
		root.noteRemovedHere("/b", [2]int64{}, 1)
		_, _, b := root.RemovedHere("/b")

		// Thirty seconds later every name is old: the next remove drops them and is kept.
		renamedAwayWindow = -time.Second
		root.removedFullUntil = time.Time{}
		root.noteRemovedHere("/c", v, 1) // fills the list again: /a, /c and this one would be three
		root.noteRemovedHere("/e", v, 1)
		root.noteRemovedHere("/f", v, 1)
		root.noteRemovedHere("/g", v, 1)
		kept := len(root.removedHere)
		renamedAwayWindow = 30 * time.Second
		_, _, g := root.RemovedHere("/g")
		_, _, old := root.RemovedHere("/a")
		return fp.All(
			fp.True("a name in a list with room is kept", a),
			fp.False("a name past the bound is not kept", d),
			fp.False("and the list says until when it is full", fullUntil.IsZero()),
			fp.Equal("a known name takes its new stamps", again, [2]int64{9, 9}),
			fp.Equal("and its new size", size, int64(2)),
			fp.False("a file with no stamp is not kept", b),
			fp.True("after the window a new name is kept", g),
			fp.False("and the old names are gone", old),
			fp.True("the list stays inside its bound", kept <= 3),
		)
	})
}
