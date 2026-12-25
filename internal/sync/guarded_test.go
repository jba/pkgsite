// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package sync

import (
	"sync"
	"testing"
)

func TestGuardedZeroValue(t *testing.T) {
	var g Guarded[int]
	g.With(func(p *int) {
		if *p != 0 {
			t.Errorf("got %d, want 0", *p)
		}
		*p = 7
	})
	g.With(func(p *int) {
		if *p != 7 {
			t.Errorf("got %d, want 7", *p)
		}
	})
}

func TestNewGuarded(t *testing.T) {
	g := NewGuarded(map[string]int{"k": 1})
	g.With(func(p *map[string]int) { (*p)["k"]++ })
	g.With(func(p *map[string]int) {
		if got := (*p)["k"]; got != 2 {
			t.Errorf("got %d, want 2", got)
		}
	})
}

// Run with -race to check that With synchronizes access to the value.
func TestGuardedConcurrent(t *testing.T) {
	const (
		goroutines = 10
		iters      = 100
	)
	var g Guarded[map[string]int]
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range iters {
				g.With(func(p *map[string]int) {
					if *p == nil {
						*p = map[string]int{}
					}
					(*p)["k"]++
				})
			}
		})
	}
	wg.Wait()
	g.With(func(p *map[string]int) {
		if got, want := (*p)["k"], goroutines*iters; got != want {
			t.Errorf("got %d, want %d", got, want)
		}
	})
}

func TestGuardedPanic(t *testing.T) {
	var g Guarded[int]
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Errorf("recovered %v, want boom", r)
			}
		}()
		g.With(func(*int) { panic("boom") })
	}()
	if !g.mu.TryLock() {
		t.Fatal("lock still held after f panicked")
	}
	g.mu.Unlock()
}
