// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package marks

import (
	"go/token"
	"go/types"
	"testing"
)

func TestResultName(t *testing.T) {
	for _, test := range []struct {
		expr string
		want []string
	}{
		{"func() error", []string{"@ret"}},
		{"func() (int, error)", []string{"@ret0", "@ret1"}},
		{"func() (err error)", []string{"err"}},
		{"func() (_ int, err error)", []string{"@ret0", "err"}},
	} {
		tv, err := types.Eval(token.NewFileSet(), nil, token.NoPos, test.expr)
		if err != nil {
			t.Fatal(err)
		}
		sig := tv.Type.(*types.Signature)
		for i, want := range test.want {
			if got := ResultName(sig, i); got != want {
				t.Errorf("%s, result %d: got %s, want %s", test.expr, i, got, want)
			}
			if r, _, err := find1(sig, NewFunc(sig), want); err != nil || r.result == nil || r.index != i {
				t.Errorf("%s: %s doesn't name result %d", test.expr, want, i)
			}
		}
	}
}
