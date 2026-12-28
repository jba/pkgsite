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
		{"//assume src.(WriterTo) ==>  (@local src).WriteTo(@local) // why", true, &Directive{Assume: true, Asserted: "src.(WriterTo)", Promise: "(@local src).WriteTo(@local)"}, ""},
		{"//assume src.(WriterTo) ==>", true, nil, "no marks after ==>"},
		{"//assume x.(interface{ Is(error) bool }) // why", true, &Directive{Assume: true, Asserted: "x.(interface{Is(error) bool})"}, ""},
		{"//assume", true, &Directive{Assume: true}, ""},
		{"//default frozen", true, &Directive{Modes: []string{"frozen"}}, ""},
		{"//local p <==> @ret", true, &Directive{Equal: [2]string{"p", "@ret"}, Arrow: "<==>"}, ""},
		{"//local p ==> @ret", true, &Directive{Equal: [2]string{"p", "@ret"}, Arrow: "==>"}, ""},
		{"//local p <== q", true, &Directive{Equal: [2]string{"p", "q"}, Arrow: "<=="}, ""},
		{"//local @ret <-> p", true, nil, "write <==> or ==>"},
		{"//unique p <==> @ret", true, nil, "only for locality"},
		{"//local p q ==> @ret", true, nil, "one mode and two names"},
		{"//local p ==> @ret if f(p)", true, nil, "can't have a condition"},
		{"//immutable p", true, &Directive{Modes: []string{"immutable"}, Names: []string{"p"}}, ""},
		{"//assert mode(p) == mode(@ret)", true, &Directive{Equal: [2]string{"p", "@ret"}}, ""},
		{"//assert contention(p) == contention(@ret)", true, &Directive{}, ""},
		{"//guard mu", true, &Directive{}, ""},
		{"//shared p ==> @ret", true, nil, "only for locality"},
		{"//local global p", true, nil, "two modes for locality"},
		{"//locl p", true, nil, "unknown mode"},
		{"//local x if", true, nil, "no condition after if"},
		{"//local x if y", true, nil, "must be a call or a type assertion"},
		{"//local @ret if fmt.Println(x)", true, nil, "can't have a condition"},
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
//drf:local b <==> @ret0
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
			{Local: true}, // because of <==>
			{Local: true, Explicit: true},
			{Func: &Func{Params: []Param{{Local: true, Explicit: true}}, Results: []Result{}}},
			{Global: true},
		},
		Results: []Result{{From: []int{1}, Old: []int{1}}, {Unique: true}},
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

// TestConds checks that conditions are resolved, and written as they were read.
func TestConds(t *testing.T) {
	const src = `
-- fmt --
package fmt

type Stringer interface {
	//local @recv
	String() string
}
-- q --
package q

import "fmt"

type S struct{ f []any; m map[string]any; p *any }

type T struct{}

func Print(a ...any)
func Printf(format string, a ...any)
func (t *T) M(x, y any)
func (t T) V(x any)
`
	for _, test := range []struct {
		cond string
		want string // "" means the same as cond
		err  string
	}{
		{"Print(x)", "", ""},
		{"Print(a...)", "", ""},
		{"Print(a.@elem)", "", ""},
		{"Printf(_, x), Print(a.@elem)", "", ""},
		{"Printf(x, _)", "", ""},
		{"Print(1, x)", "", "1"},
		{"(*T).M(_, _, x)", "", ""},
		{"(*T).M(_, x, _)", "", ""},
		{"T.V(_, x)", "", ""},
		{"T.V(x, _)", "", ""},
		{"t.V(x)", "T.V(_, x)", ""},
		{"Print(s.f.@elem)", "", ""},
		{"Print(s.m.@value, s.m.@key)", "Print(s.m.@value), Print(s.m.@key)", ""},
		{"Print(*s.p)", "", ""},
		{"x.(fmt.Stringer)", "", ""},
		{"x.(error)", "", ""},
		{"Print(x.(error))", "", ""},
		{"(*T).M(_, x)", "", "has 3 parameters, but the condition has 2"},
		{"Printf(_, _)", "", "isn't about a parameter"},
		{"Nope(x)", "", "no function Nope"},
		{"Print(z)", "", "no parameter named z"},
	} {
		data := src + "\n//local : x a s t if " + test.cond + "\nfunc F(x any, a []any, s *S, t T)\n"
		files, err := ReadFiles(fstest.MapFS{"a.txtar": {Data: []byte(data)}})
		if err != nil {
			t.Fatalf("%s: %v", test.cond, err)
		}
		r := &Resolver{Files: files}
		d, _ := r.Decl("q", "F")
		byParam, _, errs := ResolveConds(d, "F", r.env("q", false))
		var errText string
		for _, err := range errs {
			errText += err.Error() + "\n"
		}
		if test.err != "" {
			if !strings.Contains(errText, test.err) {
				t.Errorf("%s: got errors %q, want %q", test.cond, errText, test.err)
			}
			continue
		}
		// The directive is about parameters that aren't in the condition, too.
		var got []string
		for i, name := range []string{"x", "a", "s", "t"} {
			if len(byParam[i]) > 0 {
				got = append(got, FormatConds(byParam[i], name, "q", r.PackageName, r.Shape))
			}
		}
		want := test.want
		if want == "" {
			want = test.cond
		}
		if g := strings.Join(got, ", "); g != want {
			t.Errorf("%s: got %s, want %s; errors %q", test.cond, g, want, errText)
		}
	}
}
