// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/txtar"
)

const testTree = `
-- a/a.go --
package a

import (
	"fmt"

	"dep.example/v"
	"example.com/m/b"
)

// F has a doc comment.
func F(p *b.T) string {
	x := p.Field.Name("é😀") + v.V
	return fmt.Sprint(x, plat)
}

func (*S) H(
	a, b *int, f func(int, *S), _ ...any,
) (*S, error) {
	return nil, nil
}

var V1, V2 int

type I interface {
	M(p []int)
}

type S struct {
	x, y int
	next *S
}
-- a/plat_GOOS.go --
package a

const plat = 1
-- a/plat_plan9.go --
package a

const plat = 2

func G() int { return plat }
-- a/gen.go --
//go:build ignore

package main

import "example.com/m/b"

func main() { println(b.T{}) }
-- b/b.go --
package b

type T struct {
	Field U
}

type U int

func (U) Name(string) string { return "" }
-- vendor/dep.example/v/v.go --
package v

var V string
-- testdata/x.go --
package x
-- marks.txtar --
%% example.com/m/a %%
package a

// This is why.
//
//assume local p
//local p <==> @ret
func F(p *b.T) string

type I interface {
	//local : @recv p
	M(p []int)
}

type S struct {
	//frozen
	next *S
}

//local : @recv b
//readonly b
//contended : f.@arg1 @arg3 *a
//local a if fmt.Print(a)
//unique @ret0
//local f // for a reason
func (*S) H(a, b *int, f func(int, *S), _ ...any) (*S, error)

//immutable
var V2 int

//local q
func G() int

func Missing()

//local x
func Gone(x *int)

%% other.example/p %%
package p

//local x
func F(x *int)
`

func loadTest(t *testing.T) (*tree, []string) {
	t.Helper()
	dir := t.TempDir()
	for _, f := range txtar.Parse([]byte(testTree)).Files {
		name := filepath.Join(dir, strings.ReplaceAll(f.Name, "GOOS", build.Default.GOOS))
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		data := string(f.Data)
		if f.Name == "marks.txtar" {
			data = strings.NewReplacer("%% ", "-- ", " %%", " --").Replace(data)
		}
		if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tr, err := load(dir, options{path: "example.com/m"})
	if err != nil {
		t.Fatal(err)
	}
	warnings, err := tr.addMarks([]string{filepath.Join(dir, "marks.txtar")})
	if err != nil {
		t.Fatal(err)
	}
	return tr, warnings
}

func findFile(t *testing.T, tr *tree, pkg, name string) *file {
	t.Helper()
	if p := tr.byPath("example.com/m/" + pkg); p != nil {
		for _, f := range p.files {
			if f.name == name {
				return f
			}
		}
	}
	t.Fatalf("no file %s/%s", pkg, name)
	return nil
}

// word returns the text at the start of a link.
func word(f *file, l link) string {
	s := string(f.src[l.offset:])
	if s[0] == '"' {
		return s[:strings.Index(s[1:], `"`)+2]
	}
	return s[:strings.IndexFunc(s, func(r rune) bool { return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z') })]
}

func TestLinks(t *testing.T) {
	tr, _ := loadTest(t)
	plat := "a/plat_" + build.Default.GOOS + ".go:3"
	for _, test := range []struct {
		pkg, file, build string
		want             []string
	}{
		{"a", "a.go", "", []string{
			`"dep.example/v" vendor/dep.example/v`, `"example.com/m/b" b`,
			"b b", "T b/b.go:3",
			"p a/a.go:11", "Field b/b.go:4", "Name b/b.go:9",
			"v vendor/dep.example/v", "V vendor/dep.example/v/v.go:3",
			"x a/a.go:12", "plat " + plat,
			"S a/a.go:28", "S a/a.go:28", "S a/a.go:28", "S a/a.go:28",
		}},
		{"a", "plat_plan9.go", "plan9/amd64", []string{"plat a/plat_plan9.go:3"}},
		{"a", "gen.go", "ignore", []string{`"example.com/m/b" b`, "b b", "T b/b.go:3"}},
	} {
		f := findFile(t, tr, test.pkg, test.file)
		if f.build != test.build {
			t.Errorf("%s: got build %q, want %q", test.file, f.build, test.build)
		}
		var got []string
		for _, l := range f.links {
			to := ""
			if l.pkg != nil {
				to = l.pkg.rel
			} else {
				to = fmt.Sprintf("%s/%s:%d", l.file.pkg.rel, l.file.name, l.line)
			}
			got = append(got, word(f, l)+" "+to)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s:\ngot  %q\nwant %q", test.file, got, test.want)
		}
	}
	if tr.dirs["testdata"] != nil {
		t.Error("testdata is in the tree")
	}
}

func TestMarks(t *testing.T) {
	tr, warnings := loadTest(t)
	f := findFile(t, tr, "a", "a.go")
	var got []string
	for _, m := range f.marks {
		for _, s := range m.text {
			got = append(got, fmt.Sprintf("%d:%s%s", m.line, m.indent, s))
		}
		for _, in := range m.inline {
			rest, _, _ := strings.Cut(string(f.src[in.offset:]), "\n")
			got = append(got, in.text+" "+rest)
		}
	}
	want := []string{
		"11:// This is why.", "11://", "11://drf:assume local p", "11://drf:local p <==> @ret",
		"16://drf:contended *a", "16://drf:local a if fmt.Print(a)", "16://drf:local f // for a reason",
		"@local *S) H(", "@local @readonly b *int, f func(int, *S), _ ...any,", "@contended *S), _ ...any,",
		"@contended _ ...any,", "@unique *S, error) {",
		"@immutable V2 int",
		"25:\t//drf:local @recv", "@local p []int)",
		"@frozen next *S",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	// Plan 9 isn't the default build.
	if ms := findFile(t, tr, "a", "plat_plan9.go").marks; len(ms) > 0 {
		t.Errorf("plat_plan9.go has marks %v", ms)
	}
	if len(warnings) != 2 || !strings.Contains(warnings[0], "a.G is not in the tree") || !strings.Contains(warnings[1], "a.Gone is not in the tree") {
		t.Errorf("got warnings %q, want ones about G and Gone", warnings)
	}
}

func TestRender(t *testing.T) {
	tr, _ := loadTest(t)
	f := findFile(t, tr, "a", "a.go")
	src := f.render()
	// The string has a two-byte letter, and an emoji that takes two UTF-16 units.
	i := slices.IndexFunc(f.links, func(l link) bool { return word(f, l) == "V" })
	if got, want := utf16Len(f.src[:f.links[i].offset]), f.links[i].offset-3; got != want {
		t.Errorf("got UTF-16 offset %d, want %d", got, want)
	}
	if len(src.Marks) != 5 || src.Marks[3][1] != "\t//drf:local @recv" {
		t.Errorf("got marks %v", src.Marks)
	}
	// The offsets of inline marks are in UTF-16 units too.
	if n := len(src.Inline); n != 8 {
		t.Errorf("got %d inline marks, want 8: %v", n, src.Inline)
	} else if got, want := src.Inline[n-1], (any)("@frozen"); got[1] != want || got[0] != strings.Index(src.Text, "next *S")-3 {
		t.Errorf("got last inline mark %v, want @frozen before next", got)
	}

	for _, test := range []struct {
		n    int
		want string
	}{{0, "A"}, {31, "f"}, {32, "gB"}, {1000, "of"}} {
		if got := string(vlq(nil, test.n)); got != test.want {
			t.Errorf("vlq(%d) = %q, want %q", test.n, got, test.want)
		}
	}

	s, err := tr.render("<Title>")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := s.write(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"index.html", "index.js", "view.js", "style.css", "packs/0.js"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Error(err)
		}
	}
}

func TestNeeds(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"go.mod": "module example.com/n\n\ngo 1.26\n",
		"n.go": `package n

type W interface{ Write(p []byte) }

type R struct{ b []byte }

func (r *R) WriteTo(w W) { w.Write(r.b) }

func (r *R) Len() int { return len(r.b) }
`,
		"marks.txtar": `-- example.com/n --
package n

type W interface {
	//local : @recv p
	Write(p []byte)
}

// Why.
//
//local : r w
func (r *R) WriteTo(w W)

//local r
func (r *R) Len() int
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tr, err := load(dir, options{path: "example.com/n"})
	if err != nil {
		t.Fatal(err)
	}
	names := []string{filepath.Join(dir, "marks.txtar")}
	if _, err := tr.addMarks(names); err != nil {
		t.Fatal(err)
	}
	if err := tr.addNeeds(dir, names); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range tr.pkgs[0].files[0].marks {
		for _, s := range m.text {
			got = append(got, fmt.Sprintf("%d:%s", m.line, s))
		}
	}
	want := []string{"3://drf:local @recv", "7:// Why.", "7://", "7://drf:assume (@local w).Write(@local)"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}
