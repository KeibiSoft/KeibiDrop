// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

//go:build !android

package filesystem

// recentNamesCap is how many names a recentNames list holds when its holder
// sets no limit.
const recentNamesCap = 8192

// recentNames remembers a bounded number of names, with a value each. A list
// that is full drops its oldest name for a new one. A note costs one map
// write and one place in a ring: nothing is looked through, so a burst of
// many thousand names costs the same per name as one. The zero value is an
// empty list. The holder locks.
type recentNames[V any] struct {
	limit  int // how many names it holds; 0 means recentNamesCap
	byName map[string]recentName[V]
	order  []string // a ring of the names, in the order they came
	start  int
	count  int
}

// recentName is the value of one name and where the name stands in the ring.
type recentName[V any] struct {
	v     V
	place int
}

// note remembers v for name. A name noted again takes the new value.
func (r *recentNames[V]) note(name string, v V) {
	if r.order == nil {
		if r.limit <= 0 {
			r.limit = recentNamesCap
		}
		r.order = make([]string, r.limit)
		r.byName = make(map[string]recentName[V])
	}
	if r.count == r.limit {
		// Full: the oldest place goes. Its name leaves the map only when
		// the map's entry stands at that place: a name noted again later
		// stands at a newer place, and that entry counts.
		oldest := r.start
		gone := r.order[oldest]
		r.start = (oldest + 1) % r.limit
		r.count--
		if cur, ok := r.byName[gone]; ok && cur.place == oldest {
			delete(r.byName, gone)
		}
	}
	place := (r.start + r.count) % r.limit
	r.order[place] = name
	r.count++
	r.byName[name] = recentName[V]{v: v, place: place}
}

// get returns the value noted for name.
func (r *recentNames[V]) get(name string) (v V, ok bool) {
	e, ok := r.byName[name]
	return e.v, ok
}

// forget drops name. Its place in the ring stays until it is the oldest.
func (r *recentNames[V]) forget(name string) {
	delete(r.byName, name)
}
