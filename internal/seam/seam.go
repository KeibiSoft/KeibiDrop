// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package seam holds the values a test swaps while engine goroutines read
// them: a delay it shrinks, a function it replaces. Load and Store are
// atomic, so a swap is not a data race.
package seam

import "sync/atomic"

// Value holds one swappable value. A zero Value loads the zero T.
type Value[T any] struct{ p atomic.Pointer[T] }

// New returns a Value that holds v.
func New[T any](v T) *Value[T] {
	s := new(Value[T])
	s.Store(v)
	return s
}

// Load returns the value held.
func (s *Value[T]) Load() T {
	if p := s.p.Load(); p != nil {
		return *p
	}
	var zero T
	return zero
}

// Store replaces the value held.
func (s *Value[T]) Store(v T) { s.p.Store(&v) }
