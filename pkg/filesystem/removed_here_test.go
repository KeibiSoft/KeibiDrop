// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"testing"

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

func remembered(root *Dir, path string) bool {
	_, _, ok := root.RemovedHere(path)
	return ok
}

// What the list of removed names keeps, and what it does not: a file with no
// stamp, and a name taken back.
func TestRemovedHere_WhatIsKept(t *testing.T) {
	root := NewBareRoot(t.TempDir())
	testkit.Run(t, func() error {
		root.noteRemovedHere("/nostamp", [2]int64{}, 1, 0)
		root.noteRemovedHere("/failed", [2]int64{7, 7}, 1, 0)
		root.forgetRemovedHere("/failed")
		root.noteRemovedHere("/kept", [2]int64{7, 0}, 5, 0)
		v, size, ok := root.RemovedHere("kept") // a path with no leading slash is the same name
		return fp.All(
			fp.False("a file with no stamp is not kept", remembered(root, "/nostamp")),
			fp.False("a remove that was taken back is not kept", remembered(root, "/failed")),
			fp.True("a remove with a stamp is kept", ok),
			fp.Equal("with its stamps", v, [2]int64{7, 0}),
			fp.Equal("and its size", size, int64(5)),
		)
	})
}

// A rename here is remembered under the old name, and the new name is a live
// entry: a rename back to a name forgets what was remembered for it.
func TestRenamedAway_WhatIsKept(t *testing.T) {
	root := NewBareRoot(t.TempDir())
	testkit.Run(t, func() error {
		root.noteRenamedAway("/old", "/new", [2]int64{3, 4})
		to, v, ok := root.RenamedAway("old") // a path with no leading slash is the same name
		_, _, newKnown := root.RenamedAway("/new")
		root.noteRenamedAway("/new", "/old", [2]int64{5, 6}) // renamed back
		_, _, oldAfter := root.RenamedAway("/old")
		back, _, newAfter := root.RenamedAway("/new")
		return fp.All(
			fp.True("the old name is remembered", ok),
			fp.Equal("with where the file went", to, "/new"),
			fp.Equal("and its stamps", v, [2]int64{3, 4}),
			fp.False("the new name is a live entry", newKnown),
			fp.False("a rename back forgets the name the file returned to", oldAfter),
			fp.True("and remembers the name it left", newAfter),
			fp.Equal("with where it went", back, "/old"),
		)
	})
}

// Both lists give a name only inside the window: a record that is older says
// nothing about an announce that arrives now.
func TestRenamedAwayAndRemovedHere_OnlyInsideTheWindow(t *testing.T) {
	root := NewBareRoot(t.TempDir())
	root.noteRenamedAway("/old", "/new", [2]int64{3, 4})
	root.noteRemovedHere("/gone", [2]int64{7, 7}, 1, 0)
	testkit.Run(t, func() error {
		_, _, renamedInside := root.RenamedAway("/old")
		inside := remembered(root, "/gone")
		setFor(t, &renamedAwayWindow, -1) // every record is older than this
		_, _, renamedAfter := root.RenamedAway("/old")
		return fp.All(
			fp.True("a rename inside the window is given", renamedInside),
			fp.True("a remove inside the window is given", inside),
			fp.False("a rename older than the window is not", renamedAfter),
			fp.False("a remove older than the window is not", remembered(root, "/gone")),
		)
	})
}
