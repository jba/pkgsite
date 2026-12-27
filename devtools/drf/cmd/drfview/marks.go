// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing/fstest"

	"golang.org/x/pkgsite/devtools/drf/locality"
	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/txtar"
)

// A mark holds the marks of one declaration.
type mark struct {
	line   int
	indent string
	text   []string // the lines to show above the declaration
	inline []inlineMark
}

// An inlineMark is a list of modes that is shown before a name or type, such as
// "@local @readonly".
type inlineMark struct {
	offset int // in bytes, from the start of the file
	text   string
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
					if len(m[key].Directives) == 0 {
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
						text, inline := t.markText(syntax, m[key], assumed.Errors, d)
						fd.file.marks = append(fd.file.marks, mark{line, fd.file.indent(t, line), text, inline})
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

// addNeeds shows above each function the marks of interface methods that its own marks rely
// on, such as //drf:assume w.Write(@local). It gets them from the checker for locality. The
// names are those of the assumption files.
func (t *tree) addNeeds(root string, names []string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	fsys := fstest.MapFS{}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		fsys[filepath.Base(name)] = &fstest.MapFile{Data: data}
	}
	files, err := marks.ReadFiles(fsys)
	if err != nil {
		return err
	}
	locality.UseFiles(files)
	if err := locality.Analyzer.Flags.Set("needs", "true"); err != nil {
		return err
	}

	// The checker needs only the packages with marks. It also looks at what they import.
	type place struct {
		file string
		line int
	}
	at := map[place]*mark{}
	var paths []string
	for _, p := range t.pkgs {
		marked := false
		for _, f := range p.files {
			name, err := filepath.Abs(f.filename())
			if err != nil {
				return err
			}
			for i := range f.marks {
				at[place{name, f.marks[i].line}] = &f.marks[i]
				marked = true
			}
		}
		if marked && p.path != "builtin" {
			paths = append(paths, p.path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax, Dir: root}, paths...)
	if err != nil {
		return err
	}
	if packages.PrintErrors(pkgs) > 0 {
		return errors.New("the packages have errors")
	}
	graph, err := checker.Analyze([]*analysis.Analyzer{locality.Analyzer}, pkgs, nil)
	if err != nil {
		return err
	}
	for _, act := range graph.Roots {
		if act.Err != nil {
			return act.Err
		}
		for _, d := range act.Diagnostics {
			if d.Category != locality.NeedsCategory {
				continue
			}
			pos := act.Package.Fset.Position(d.Pos)
			m := at[place{pos.Filename, pos.Line}]
			if m == nil {
				return fmt.Errorf("%s: no marks here, but the checker says %s", pos, d.Message)
			}
			if n := len(m.text); n > 0 && !strings.HasPrefix(m.text[n-1], "//drf:") {
				m.text = append(m.text, "//") // after an explanation
			}
			m.text = append(m.text, "//drf:"+d.Message)
		}
	}
	return nil
}

// indent returns the white space at the start of a line.
func (f *file) indent(t *tree, line int) string {
	start := t.fset.File(f.syntax.FileStart).LineStart(line)
	s := f.src[t.offset(start):]
	return string(s[:len(s)-len(bytes.TrimLeft(s, " \t"))])
}

// markText returns the marks of assumed, a declaration in an assumption file. The basic
// ones go inline in source, the same declaration in the tree. The text has the comments of
// assumed without those, and with directives as they are written in Go code.
func (t *tree) markText(syntax *ast.File, assumed *marks.Decl, errs []error, source *marks.Decl) (text []string, inline []inlineMark) {
	directives := map[token.Pos]marks.Directive{}
	for _, dir := range assumed.Directives {
		directives[dir.Pos] = dir
	}
	// A directive with a mistake is shown too, next to the good ones.
	for _, err := range errs {
		if e, ok := err.(*marks.Error); ok {
			directives[e.Pos] = marks.Directive{Pos: e.Pos}
		}
	}
	add := func(pos token.Pos, modes []string) {
		offset := t.offset(pos)
		s := "@" + strings.Join(modes, " @")
		for i := range inline {
			if inline[i].offset == offset {
				inline[i].text += " " + s
				return
			}
		}
		inline = append(inline, inlineMark{offset, s})
	}
	for _, g := range syntax.Comments {
		if !slices.ContainsFunc(g.List, func(c *ast.Comment) bool {
			return slices.ContainsFunc(assumed.Directives, func(dir marks.Directive) bool { return dir.Pos == c.Pos() })
		}) {
			continue
		}
		var lines []string
		for _, c := range g.List {
			s := c.Text
			dir, ok := directives[c.Pos()]
			if !ok {
				lines = append(lines, strings.Split(s, "\n")...)
				continue
			}
			s = strings.TrimPrefix(strings.TrimPrefix(s, "//"), "drf:")
			if isBasic(dir, s) {
				names := dir.Names
				if len(names) == 0 {
					add(source.Pos, dir.Modes)
					continue
				}
				names = slices.DeleteFunc(slices.Clone(names), func(name string) bool {
					pos := findName(source, name)
					if pos.IsValid() {
						add(pos, dir.Modes)
					}
					return pos.IsValid()
				})
				if len(names) == 0 {
					continue
				}
				colon := " "
				if len(names) > 1 {
					colon = " : "
				}
				s = strings.Join(dir.Modes, " ") + colon + strings.Join(names, " ")
			}
			lines = append(lines, "//drf:"+s)
		}
		// Drop the empty comments that were between the text and the directives.
		for len(lines) > 0 && lines[len(lines)-1] == "//" {
			lines = lines[:len(lines)-1]
		}
		text = append(text, lines...)
	}
	slices.SortFunc(inline, func(a, b inlineMark) int { return a.offset - b.offset })
	return text, inline
}

// isBasic reports whether dir, whose text is s, only gives modes to names or to the
// declaration that it is above. Other directives have more words, or have a comment at the
// end that would be lost.
func isBasic(dir marks.Directive, s string) bool {
	if len(dir.Modes) == 0 {
		return false
	}
	words := slices.DeleteFunc(strings.Fields(s), func(w string) bool { return w == ":" })
	return slices.Equal(words, slices.Concat(dir.Modes, dir.Names))
}

// findName returns the position of a parameter, a result or the receiver of a function.
// The name is as in a directive, so it can be @arg0 or f.p. FindName returns NoPos if
// there is no place in the declaration that stands for the name, as for the receiver of a
// method in an interface.
func findName(d *marks.Decl, name string) token.Pos {
	ft, ok := d.Type.(*ast.FuncType)
	if !ok {
		return token.NoPos
	}
	if d.Func != nil && d.Func.Recv != nil && len(d.Func.Recv.List) > 0 {
		recv := flatten(d.Func.Recv)[0]
		if name == "@recv" || name == recv.name {
			return recv.pos
		}
	}
	for {
		first, rest, dotted := strings.Cut(name, ".")
		v, ok := findParam(ft, first)
		if !ok {
			return token.NoPos
		}
		if !dotted {
			return v.pos
		}
		if ft, ok = ast.Unparen(v.typ).(*ast.FuncType); !ok {
			return token.NoPos
		}
		name = rest
	}
}

// A param is a parameter or a result.
type param struct {
	name string    // empty if it has none
	pos  token.Pos // of the name, or else of the type
	typ  ast.Expr
}

func flatten(fl *ast.FieldList) []param {
	var ps []param
	if fl == nil {
		return nil
	}
	for _, f := range fl.List {
		for _, n := range f.Names {
			ps = append(ps, param{n.Name, n.Pos(), f.Type})
		}
		if len(f.Names) == 0 {
			ps = append(ps, param{"", f.Type.Pos(), f.Type})
		}
	}
	return ps
}

func findParam(ft *ast.FuncType, name string) (param, bool) {
	params, results := flatten(ft.Params), flatten(ft.Results)
	for _, x := range []struct {
		prefix string
		ps     []param
	}{{"@arg", params}, {"@ret", results}} {
		if name == x.prefix && len(x.ps) == 1 {
			return x.ps[0], true
		}
		for i, p := range x.ps {
			if name == fmt.Sprint(x.prefix, i) {
				return p, true
			}
		}
	}
	for _, p := range slices.Concat(params, results) {
		if name == p.name && name != "" && name != "_" {
			return p, true
		}
	}
	return param{}, false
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
