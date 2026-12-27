// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/txtar"
)

// A mark is a comment from an assumption file that is shown above a line.
type mark struct {
	line   int
	indent string
	text   []string
}

// A section is the part of an assumption file about one package.
type section struct {
	file string // base name of the assumption file
	text string
}

// addMarks reads assumption files, and adds the marks in them to the files of the default
// build. It returns warnings about directives with mistakes, and about declarations that
// aren't in the tree.
func (t *tree) addMarks(names []string) (warnings []string, err error) {
	// decls holds the declarations of each package, one element for each file.
	type fileDecls struct {
		file  *file
		decls *marks.Decls
	}
	decls := map[*pkg][]fileDecls{}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		for _, sec := range txtar.Parse(data).Files {
			p := t.byPath(sec.Name)
			if p == nil {
				if strings.HasPrefix(sec.Name+"/", t.opts.path+"/") || t.opts.path == "" {
					warnings = append(warnings, fmt.Sprintf("%s: package %s is not in the tree", name, sec.Name))
				}
				continue
			}
			p.sections = append(p.sections, section{filepath.Base(name), string(bytes.TrimSpace(sec.Data))})
			// Positions in the file set of the tree must not be mixed up with these.
			fset := token.NewFileSet()
			syntax, err := parser.ParseFile(fset, name+"/"+sec.Name, sec.Data, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			assumed := marks.Collect([]*ast.File{syntax}, true)
			for _, err := range assumed.Errors {
				if e, ok := err.(*marks.Error); ok {
					err = fmt.Errorf("%s: %s", fset.Position(e.Pos), e.Msg)
				}
				warnings = append(warnings, err.Error())
			}
			if decls[p] == nil {
				for _, f := range p.files {
					if f.build == "" && f.syntax != nil {
						decls[p] = append(decls[p], fileDecls{f, marks.Collect([]*ast.File{f.syntax}, false)})
					}
				}
			}
			for _, kind := range []func(*marks.Decls) map[string]*marks.Decl{
				func(d *marks.Decls) map[string]*marks.Decl { return d.Funcs },
				func(d *marks.Decls) map[string]*marks.Decl { return d.Types },
				func(d *marks.Decls) map[string]*marks.Decl { return d.Fields },
				func(d *marks.Decls) map[string]*marks.Decl { return d.Vars },
			} {
				m := kind(assumed)
				for _, key := range slices.Sorted(maps.Keys(m)) {
					text := markText(syntax, m[key], assumed.Errors)
					if len(text) == 0 {
						continue
					}
					found := false
					for _, fd := range decls[p] {
						d := kind(fd.decls)[key]
						if d == nil {
							continue
						}
						found = true
						if got, want := paramNames(m[key].Type), paramNames(d.Type); !slices.Equal(got, want) {
							warnings = append(warnings, fmt.Sprintf("%s: the parameters of %s are %v, but in the code they are %v",
								fset.Position(m[key].Pos), key, got, want))
						}
						line := t.line(d.Pos)
						fd.file.marks = append(fd.file.marks, mark{line, fd.file.indent(t, line), text})
					}
					// The cgo tool generates some declarations that drfinfer sees.
					if !found && !strings.HasPrefix(strings.ToLower(key), "_cgo") {
						warnings = append(warnings, fmt.Sprintf("%s: %s.%s is not in the tree", fset.Position(m[key].Pos), sec.Name, key))
					}
				}
			}
		}
	}
	for _, p := range t.pkgs {
		for _, f := range p.files {
			slices.SortStableFunc(f.marks, func(a, b mark) int { return a.line - b.line })
		}
	}
	return warnings, nil
}

// indent returns the white space at the start of a line.
func (f *file) indent(t *tree, line int) string {
	start := t.fset.File(f.syntax.FileStart).LineStart(line)
	s := f.src[t.offset(start):]
	return string(s[:len(s)-len(bytes.TrimLeft(s, " \t"))])
}

// markText returns the comments of d, a declaration in an assumption file, with
// directives as they are written in Go code. It returns nil if there are no directives.
func markText(syntax *ast.File, d *marks.Decl, errs []error) []string {
	directives := map[token.Pos]bool{}
	for _, dir := range d.Directives {
		directives[dir.Pos] = true
	}
	// A directive with a mistake is shown too, next to the good ones.
	for _, err := range errs {
		if e, ok := err.(*marks.Error); ok {
			directives[e.Pos] = true
		}
	}
	var text []string
	for _, g := range syntax.Comments {
		if !slices.ContainsFunc(g.List, func(c *ast.Comment) bool {
			return slices.ContainsFunc(d.Directives, func(dir marks.Directive) bool { return dir.Pos == c.Pos() })
		}) {
			continue
		}
		for _, c := range g.List {
			s := c.Text
			if directives[c.Pos()] && !strings.HasPrefix(s, "//drf:") {
				s = "//drf:" + strings.TrimPrefix(s, "//")
			}
			text = append(text, strings.Split(s, "\n")...)
		}
	}
	return text
}

// paramNames returns the names of the parameters and results of a function type. It returns
// nil for other types.
func paramNames(e ast.Expr) []string {
	ft, ok := e.(*ast.FuncType)
	if !ok {
		return nil
	}
	names := []string{}
	for _, fl := range []*ast.FieldList{ft.Params, ft.Results} {
		if fl == nil {
			continue
		}
		for _, f := range fl.List {
			if len(f.Names) == 0 {
				names = append(names, "_")
			}
			for _, n := range f.Names {
				names = append(names, n.Name)
			}
		}
	}
	return names
}
