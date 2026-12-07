// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

import (
	"fmt"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

func has(r *recentNames[int], name string) bool {
	_, ok := r.get(name)
	return ok
}

// A full list drops its oldest name for a new one, so the newest names stay.
// A name noted twice stands at two places of the ring; only the place its
// entry names takes it out.
func TestRecentNames_AFullListDropsItsOldestName(t *testing.T) {
	testkit.Run(t, func() error {
		r := &recentNames[int]{limit: 3}
		r.note("/a", 1)
		r.note("/b", 2)
		r.note("/b", 3) // /b stands at two places now, and its value is the new one
		again, _ := r.get("/b")
		bothKept := has(r, "/a") && has(r, "/b")

		r.note("/c", 4) // full: /a is the oldest and goes
		aGone, cKept := !has(r, "/a"), has(r, "/c")
		r.note("/d", 5) // the old place of /b goes: its entry stands at the new place and stays
		bStays := has(r, "/b")
		r.note("/e", 6) // the new place of /b goes, and /b with it
		bGone := !has(r, "/b")
		held := len(r.byName)

		// A name that was forgotten keeps its place until that place is the
		// oldest. Then a burst far past the limit.
		r.forget("/e")
		eForgotten := !has(r, "/e")
		for i := 0; i < 100; i++ {
			r.note(fmt.Sprintf("/burst/%03d", i), i)
		}
		v99, _ := r.get("/burst/099")
		last := has(r, "/burst/099") && has(r, "/burst/098") && has(r, "/burst/097")
		return fp.All(
			fp.True("names in a list with room are kept", bothKept),
			fp.Equal("a name noted again takes its new value", again, 3),
			fp.True("the oldest name goes when the list is full", aGone),
			fp.True("and the new one is kept", cKept),
			fp.True("the old place of a name noted again does not take its entry away", bStays),
			fp.True("its new place does", bGone),
			fp.Equal("a full list holds as many names as its limit", held, 3),
			fp.True("a forgotten name is gone at once", eForgotten),
			fp.True("after a burst the newest names are kept", last),
			fp.Equal("with their values", v99, 99),
			fp.False("and the ones before them are gone", has(r, "/burst/096")),
			fp.Equal("the list holds no more than its limit after the burst", len(r.byName), 3),
		)
	})
}

// The zero value is an empty list with the default limit.
func TestRecentNames_TheZeroValueWorks(t *testing.T) {
	testkit.Run(t, func() error {
		var r recentNames[string]
		_, before := r.get("/x")
		r.forget("/x") // nothing to forget, and no fault
		r.note("/x", "v")
		v, after := r.get("/x")
		return fp.All(
			fp.False("an empty list knows no name", before),
			fp.True("a noted name is known", after),
			fp.Equal("with its value", v, "v"),
			fp.Equal("the default limit is in force", r.limit, recentNamesCap),
		)
	})
}
