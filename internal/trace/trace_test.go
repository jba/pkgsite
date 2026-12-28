// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package trace

import (
	"context"
	"sync"
	"testing"
)

type testSpan struct{}

func (testSpan) End() {}

func TestSetTraceFunction(t *testing.T) {
	t.Cleanup(func() { SetTraceFunction(nil) })
	ctx := context.Background()

	if _, span := StartSpan(ctx, "a"); span != (trivialSpan{}) {
		t.Errorf("before SetTraceFunction: got span of type %T, want trivialSpan", span)
	}

	var got string
	SetTraceFunction(func(ctx context.Context, name string) (context.Context, Span) {
		got = name
		return ctx, testSpan{}
	})
	if _, span := StartSpan(ctx, "b"); span != (testSpan{}) {
		t.Errorf("after SetTraceFunction: got span of type %T, want testSpan", span)
	}
	if got != "b" {
		t.Errorf("got name %q, want %q", got, "b")
	}

	SetTraceFunction(nil)
	if _, span := StartSpan(ctx, "c"); span != (trivialSpan{}) {
		t.Errorf("after SetTraceFunction(nil): got span of type %T, want trivialSpan", span)
	}
}

// Run with -race to check that StartSpan can be called during SetTraceFunction.
// The frontend and worker commands do that when run with -queue=postgres.
func TestSetTraceFunctionConcurrent(t *testing.T) {
	t.Cleanup(func() { SetTraceFunction(nil) })

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, span := StartSpan(context.Background(), "name")
			span.End()
		})
	}
	SetTraceFunction(func(ctx context.Context, name string) (context.Context, Span) {
		return ctx, testSpan{}
	})
	wg.Wait()
}
