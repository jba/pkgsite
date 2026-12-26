// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package marks

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"path"
	"slices"

	"golang.org/x/tools/txtar"
)

// A Decls holds the declarations of one package that can have directives.
// The keys of Funcs are "F" for a function and "T.M" for a method, including the methods
// of interfaces. The keys of Fields are "T.f".
type Decls struct {
	Funcs  map[string]*Decl
	Types  map[string]*Decl
	Fields map[string]*Decl
	Vars   map[string]*Decl
	Errors []error
}

// A Decl is a declaration and its directives.
type Decl struct {
	Pos        token.Pos
	Directives []Directive
	// Type is the type of a function, the type in a type declaration or the type of a
	// field.
	Type ast.Expr
	Func *ast.FuncDecl // for a function or method that isn't part of an interface
}

// Collect returns the declarations in files.
// If bare is true, directives may leave out the drf: prefix.
func Collect(files []*ast.File, bare bool) *Decls {
	c := &Decls{
		Funcs:  map[string]*Decl{},
		Types:  map[string]*Decl{},
		Fields: map[string]*Decl{},
		Vars:   map[string]*Decl{},
	}
	add := func(m map[string]*Decl, key string, d *Decl, docs ...*ast.CommentGroup) {
		var errs []error
		d.Directives, errs = Parse(bare, docs...)
		c.Errors = append(c.Errors, errs...)
		if m[key] != nil && key != "init" && key != "_" && bare {
			c.Errors = append(c.Errors, &Error{d.Pos, fmt.Sprintf("%s is declared twice", key)})
		}
		m[key] = d
	}
	for _, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				key := d.Name.Name
				if d.Recv != nil && len(d.Recv.List) > 0 {
					key = recvName(d.Recv.List[0].Type) + "." + key
				}
				add(c.Funcs, key, &Decl{Pos: d.Pos(), Type: d.Type, Func: d}, d.Doc)
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.ValueSpec:
						for _, n := range s.Names {
							add(c.Vars, n.Name, &Decl{Pos: n.Pos(), Type: s.Type}, d.Doc, s.Doc)
						}
					case *ast.TypeSpec:
						docs := []*ast.CommentGroup{s.Doc}
						if !d.Lparen.IsValid() {
							docs = append(docs, d.Doc)
						}
						add(c.Types, s.Name.Name, &Decl{Pos: s.Pos(), Type: s.Type}, docs...)
						switch t := s.Type.(type) {
						case *ast.InterfaceType:
							for _, m := range t.Methods.List {
								if ft, ok := m.Type.(*ast.FuncType); ok {
									add(c.Funcs, s.Name.Name+"."+m.Names[0].Name, &Decl{Pos: m.Pos(), Type: ft}, m.Doc)
								}
							}
						case *ast.StructType:
							for _, f := range t.Fields.List {
								for _, n := range f.Names {
									add(c.Fields, s.Name.Name+"."+n.Name, &Decl{Pos: n.Pos(), Type: f.Type}, f.Doc)
								}
								if len(f.Names) == 0 {
									add(c.Fields, s.Name.Name+"."+recvName(f.Type), &Decl{Pos: f.Pos(), Type: f.Type}, f.Doc)
								}
							}
						}
					}
				}
			}
		}
	}
	return c
}

// recvName returns the name of the type in a receiver or an embedded field.
func recvName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.SelectorExpr:
			return x.Sel.Name
		case *ast.Ident:
			return x.Name
		default:
			return "?"
		}
	}
}

// Files holds the contents of assumption files.
type Files struct {
	Fset *token.FileSet
	Pkgs map[string]*Decls // by import path. The path for predeclared types is "builtin".
	// Archives and Syntax hold the parsed files, by file name.
	Archives map[string]*txtar.Archive
	Syntax   map[string]map[string]*ast.File // file name, then import path
}

// ReadFiles reads every file in fsys whose name ends in .txtar.
// A package can be split between files, but a declaration can't be in two of them.
func ReadFiles(fsys fs.FS) (*Files, error) {
	names, err := fs.Glob(fsys, "*.txtar")
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	fs1 := &Files{
		Fset:     fset,
		Pkgs:     map[string]*Decls{},
		Archives: map[string]*txtar.Archive{},
		Syntax:   map[string]map[string]*ast.File{},
	}
	bypkg := map[string][]*ast.File{}
	for _, name := range names {
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		ar := txtar.Parse(data)
		fs1.Archives[name] = ar
		fs1.Syntax[name] = map[string]*ast.File{}
		for _, sec := range ar.Files {
			if fs1.Syntax[name][sec.Name] != nil {
				return nil, fmt.Errorf("%s: two sections for %s", name, sec.Name)
			}
			f, err := parser.ParseFile(fset, path.Join(name, sec.Name), sec.Data, parser.ParseComments)
			if err != nil {
				return nil, err
			}
			fs1.Syntax[name][sec.Name] = f
			bypkg[sec.Name] = append(bypkg[sec.Name], f)
		}
	}
	for _, p := range slices.Sorted(maps.Keys(bypkg)) {
		c := Collect(bypkg[p], true)
		fs1.Pkgs[p] = c
		for _, err := range c.Errors {
			if e, ok := err.(*Error); ok {
				return nil, fmt.Errorf("%s: %s", fset.Position(e.Pos), e.Msg)
			}
			return nil, err
		}
	}
	return fs1, nil
}

// FuncKey returns the key of fn in [Decls.Funcs], or "" if it can't have directives,
// because it is a method of an unnamed interface.
func FuncKey(fn *types.Func) string {
	recv := fn.Signature().Recv()
	if recv == nil {
		return fn.Name()
	}
	t := types.Unalias(recv.Type())
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	if !ok {
		return ""
	}
	return n.Obj().Name() + "." + fn.Name()
}

// PkgPath returns the path of the package that obj belongs to, as in an assumption file.
func PkgPath(obj types.Object) string {
	if obj.Pkg() == nil {
		return "builtin"
	}
	return obj.Pkg().Path()
}
