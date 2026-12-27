// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package marks

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"golang.org/x/pkgsite/devtools/drf"
)

func TestParse(t *testing.T) {
	for _, test := range []struct {
		comment string
		bare    bool
		want    *Directive // nil if the comment isn't a directive
		err     string
	}{
		{"//drf:local p", false, &Directive{Modes: []string{"local"}, Names: []string{"p"}}, ""},
		{"//local p", false, nil, ""},
		{"//local p", true, &Directive{Modes: []string{"local"}, Names: []string{"p"}}, ""},
		{"// local p", true, nil, ""},
		{"//go:noescape", true, nil, ""},
		{"//local shared : p q", true, &Directive{Modes: []string{"local", "shared"}, Names: []string{"p", "q"}}, ""},
		{"//assume local p", true, &Directive{Assume: true, Modes: []string{"local"}, Names: []string{"p"}}, ""},
		{"//assume src.( WriterTo )", true, &Directive{Assume: true, Asserted: "src.(WriterTo)"}, ""},
		{"//assume x.(interface{ Is(error) bool }) // why", true, &Directive{Assume: true, Asserted: "x.(interface{Is(error) bool})"}, ""},
		{"//assume", true, &Directive{Assume: true}, ""},
		{"//default frozen", true, &Directive{Modes: []string{"frozen"}}, ""},
		{"//local @ret <-> p", true, &Directive{Equal: [2]string{"@ret", "p"}}, ""},
		{"//unique @ret <-> p", true, &Directive{}, ""},
		{"//readonly @ret <-> p", true, nil, "more than two modes"},
		{"//immutable p", true, &Directive{Modes: []string{"immutable"}, Names: []string{"p"}}, ""},
		{"//assert mode(p) == mode(@ret)", true, &Directive{Equal: [2]string{"p", "@ret"}}, ""},
		{"//assert contention(p) == contention(@ret)", true, &Directive{}, ""},
		{"//guard mu", true, &Directive{}, ""},
		{"//shared @ret <-> p", true, nil, "more than two modes"},
		{"//local global p", true, nil, "two modes for locality"},
		{"//locl p", true, nil, "unknown mode"},
	} {
		ds, errs := Parse(test.bare, &ast.CommentGroup{List: []*ast.Comment{{Text: test.comment}}})
		if test.err != "" {
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), test.err) {
				t.Errorf("%s: got errors %v, want %q", test.comment, errs, test.err)
			}
			continue
		}
		if len(errs) > 0 {
			t.Errorf("%s: %v", test.comment, errs)
			continue
		}
		if test.want == nil {
			if len(ds) != 0 {
				t.Errorf("%s: got %v, want no directives", test.comment, ds)
			}
			continue
		}
		if len(ds) != 1 {
			t.Errorf("%s: got %d directives, want 1", test.comment, len(ds))
			continue
		}
		d := ds[0]
		d.Text = ""
		if len(d.Modes) == 0 {
			d.Modes = nil
		}
		if !reflect.DeepEqual(d, *test.want) {
			t.Errorf("%s: got %+v, want %+v", test.comment, d, *test.want)
		}
	}
}

func TestResolveFunc(t *testing.T) {
	const src = `package p

//drf:local : t @arg1 f.x
//drf:global g
//drf:local @ret0 <-> b
//drf:unique @ret1
func (t *T) F(b []byte, _ *int, f func(x *int), g *int) ([]byte, *int) { return b, nil }

type T struct{}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{Importer: importer.Default()}).Check("p", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatal(err)
	}
	decls := Collect([]*ast.File{f}, false)
	fn := pkg.Scope().Lookup("T").Type().(*types.Named).Method(0)
	got, errs := ResolveFunc(fn.Signature(), decls.Funcs[FuncKey(fn)].Directives)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	want := &Func{
		Params: []Param{
			{Local: true, Explicit: true},
			{Local: true}, // because of <->
			{Local: true, Explicit: true},
			{Func: &Func{Params: []Param{{Local: true, Explicit: true}}, Results: []Result{}}},
			{Global: true},
		},
		Results: []Result{{From: []int{1}}, {Unique: true}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestReadFiles(t *testing.T) {
	if _, err := ReadFiles(drf.Files); err != nil {
		t.Errorf("the assumption files: %v", err)
	}
	_, err := ReadFiles(fstest.MapFS{
		"a.txtar": {Data: []byte("-- p --\npackage p\n\n//local x\nfunc F(x *int)\n")},
		"b.txtar": {Data: []byte("-- p --\npackage p\n\n//shared x\nfunc F(x *int)\n")},
	})
	if err == nil || !strings.Contains(err.Error(), "F is declared twice") {
		t.Errorf("got %v, want an error for F in two files", err)
	}
}
