// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package sync provides synchronization types that supplement those in the
// standard library's sync package.
package sync

import "sync"

// A Guarded holds a value of type T that can be accessed only while holding
// a mutex. Unlike a [sync.Mutex] declared next to the data it protects, a
// Guarded makes the association between the two explicit, and there is no way
// to reach the value without locking.
//
// A Guarded is safe for concurrent use by multiple goroutines, provided that
// functions passed to [Guarded.With] follow the rules described there.
//
// The zero Guarded holds the zero value of T and is ready to use.
// Use [NewGuarded] to start with another value.
// A Guarded must not be copied after first use.
type Guarded[T any] struct {
	mu sync.Mutex
	v  T
}

// NewGuarded returns a new Guarded that holds x.
//
// The caller must hold the only reference to x and to any mutable memory
// reachable from it, and must not use either after the call. Otherwise that
// memory could be accessed without the lock. The compiler does not check this
// rule.
//
// The directive drf:unique x on this function records the rule.
//
//drf:unique x
func NewGuarded[T any](x T) *Guarded[T] {
	return &Guarded[T]{v: x}
}

// With calls f with a pointer to the guarded value while holding the lock.
// The lock is released when f returns, even if f panics.
//
// The pointer is valid only during the call. Neither it nor any mutable
// memory reachable from it, such as the contents of a map or slice, may be
// used after f returns or by another goroutine. In particular, f must not
// store it outside the guarded value, send it on a channel, or capture it in
// a goroutine. Likewise, f must not store into the guarded value a reference
// to mutable memory that is accessed without the lock. The compiler does not
// check these rules.
//
// The directive drf:local f.p on this method records the rule about the
// pointer: f's parameter p is local, meaning that no part of it may escape the
// call to f.
//
// The directive drf:local f is a promise by With: it does not store f, return
// it, or call it in another goroutine. So a function literal passed to With may
// use values that are themselves local, such as the pointer from an enclosing
// call to With on a different Guarded.
//
// The directives on g say that With can be called while other goroutines are
// using g (drf:contended g), and that With does not keep g (drf:local g). With
// may reach the value in a contended g only because it holds the lock.
//
// With calls f at most once (drf:once f). So f may give away a unique value that
// it captured, for example by storing a new map in the guarded value.
//
// The pointer is the only reference to the guarded value while f runs, and f must
// leave it that way (drf:unique f.p). So f may store only unique values through
// it: storing a map, slice or pointer that other code also has would let that
// code use the memory without the lock.
//
// The lock is not reentrant: f must not call With on the same Guarded.
//
//drf:local g
//drf:contended g
//drf:local f
//drf:once f
//drf:local f.p
//drf:unique f.p
func (g *Guarded[T]) With(f func(p *T)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(&g.v)
}
