// Copyright 2020 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// package trace provides a wrapper around third party tracing
// libraries.
package trace

import (
	"context"
	"sync/atomic"
)

// Span is an interface for a type that ends a span.
type Span interface {
	End()
}

// startSpan holds the function set by SetTraceFunction. It is atomic because
// StartSpan can be called while SetTraceFunction runs: a server may start
// goroutines before it sets up tracing. The functions stored in it are frozen.
var startSpan atomic.Pointer[func(context.Context, string) (context.Context, Span)]

// SetTraceFunction sets StartSpan to call the given function to start
// a trace span. It can be called at any time, but it doesn't affect spans that
// have already started.
//
//ox:frozen f
func SetTraceFunction(f func(context.Context, string) (context.Context, Span)) {
	startSpan.Store(&f)
}

// If SetTraceFunction has been called, StartSpan uses its given
// function to start a span. Otherwise it does nothing.
func StartSpan(ctx context.Context, name string) (context.Context, Span) {
	if f := startSpan.Load(); f != nil && *f != nil {
		return (*f)(ctx, name)
	}
	return ctx, trivialSpan{}
}

type trivialSpan struct{}

func (trivialSpan) End() {}
