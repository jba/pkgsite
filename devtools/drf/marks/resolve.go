// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package marks

import (
	"fmt"
	"go/ast"
	"go/types"
	"path"
	"slices"
	"strconv"
	"strings"
)

// A Resolver finds the declarations that directives refer to by name.
type Resolver struct {
	Files *Files
	// Own holds the declarations of the package with the path OwnPath, from its source.
	Own     *Decls
	OwnPath string
	// Syntax holds the files of that package.
	Syntax []*ast.File
	// Package returns the package with the given path, or nil if it isn't known.
	Package func(path string) *types.Package
}

// Decl returns the declaration of a function that has directives, or nil. Source says
// whether it is in the source of the package, and not in an assumption file.
func (r *Resolver) Decl(pkg, key string) (d *Decl, source bool) {
	if r.Own != nil && pkg == r.OwnPath {
		if d := r.Own.Funcs[key]; d != nil && len(d.Directives) > 0 {
			return d, true
		}
	}
	if p := r.Files.Pkgs[pkg]; p != nil {
		if d := p.Funcs[key]; d != nil && len(d.Directives) > 0 {
			return d, false
		}
	}
	return nil, false
}

// Func returns the marks from the directives of a function, or nil if there are none.
// The signature has the same parameters and results as the function, but the names can
// differ.
func (r *Resolver) Func(pkg, key string, sig *types.Signature) (*Func, []error) {
	d, source := r.Decl(pkg, key)
	if d == nil {
		return nil, nil
	}
	f, errs := ResolveFunc(sig, positional(d, key))
	conds, assumed, errs2 := ResolveConds(d, key, r.env(pkg, source))
	for i := range f.Params {
		f.Params[i].If = conds[i]
		f.Params[i].Trusted = slices.Concat(assumed[i], assumed[-1])
	}
	return f, append(errs, errs2...)
}

// Conds returns the conditions on the parameters of a function, from its directives.
func (r *Resolver) Conds(pkg, key string) map[int][]Cond {
	d, source := r.Decl(pkg, key)
	if d == nil {
		return nil
	}
	conds, _, _ := ResolveConds(d, key, r.env(pkg, source))
	return conds
}

// Assumed returns the conditions in the assume directives of d, which is a declaration in an
// assumption file.
func (r *Resolver) Assumed(pkg, key string, d *Decl) []Cond {
	_, assumed, _ := ResolveConds(d, key, r.env(pkg, false))
	var all []Cond
	for _, cs := range assumed {
		all = append(all, cs...)
	}
	return all
}

// positional returns the directives of d with the parameters named by position.
func positional(d *Decl, key string) []Directive {
	names := declParams(d, key)
	off := 1
	if strings.Contains(key, ".") {
		off = 2
	}
	rename := func(name string) string {
		stars := len(name) - len(strings.TrimLeft(name, "*"))
		first, rest, dotted := strings.Cut(name[stars:], ".")
		i := names[first]
		if i == 0 || strings.HasPrefix(first, "@") {
			return name
		}
		n := "@recv"
		if i >= off {
			n = fmt.Sprintf("@arg%d", i-off)
		}
		if dotted {
			n += "." + rest
		}
		return name[:stars] + n
	}
	ds := slices.Clone(d.Directives)
	for i := range ds {
		if ds[i].Asserted != "" {
			continue
		}
		ds[i].Names = slices.Clone(ds[i].Names)
		for j, n := range ds[i].Names {
			ds[i].Names[j] = rename(n)
		}
		for j, n := range ds[i].Equal {
			ds[i].Equal[j] = rename(n)
		}
	}
	return ds
}

// Shape returns the shape of a function.
func (r *Resolver) Shape(pkg, key string) (Shape, bool) {
	if r.Own != nil && pkg == r.OwnPath {
		if d := r.Own.Funcs[key]; d != nil {
			return d.ShapeOf(key)
		}
	}
	if p := r.Files.Pkgs[pkg]; p != nil {
		if d := p.Funcs[key]; d != nil {
			return d.ShapeOf(key)
		}
	}
	if f := FindFunc(r.scope(pkg), key); f != nil {
		return SigShape(f.Signature()), true
	}
	return Shape{}, false
}

func (r *Resolver) scope(pkg string) *types.Scope {
	if pkg == "builtin" {
		return types.Universe
	}
	if r.Package != nil {
		if p := r.Package(pkg); p != nil {
			return p.Scope()
		}
	}
	return nil
}

// FindFunc returns the function or method in scope with the given key, or nil.
func FindFunc(scope *types.Scope, key string) *types.Func {
	if scope == nil {
		return nil
	}
	typ, method, ok := strings.Cut(key, ".")
	obj := scope.Lookup(typ)
	if !ok {
		f, _ := obj.(*types.Func)
		return f
	}
	tn, _ := obj.(*types.TypeName)
	if tn == nil {
		return nil
	}
	named, _ := types.Unalias(tn.Type()).(*types.Named)
	if named == nil {
		return nil
	}
	for m := range named.Methods() {
		if m.Name() == method {
			return m
		}
	}
	if it, ok := named.Underlying().(*types.Interface); ok {
		for m := range it.Methods() {
			if m.Name() == method {
				return m
			}
		}
	}
	return nil
}

// Clear reports whether the section of an assumption file for the package pkg can use the
// name of the package with the path imp without an import.
func (r *Resolver) Clear(pkg, imp string) bool {
	p, err := r.env(pkg, false).Import(r.PackageName(imp))
	return err == nil && p == imp
}

func (r *Resolver) env(pkg string, source bool) *Env {
	return &Env{
		Pkg:     pkg,
		Shape:   r.Shape,
		Methods: r.methods,
		Import: func(name string) (string, error) {
			var files []*ast.File
			if source {
				files = r.Syntax
			} else {
				for _, m := range r.Files.Syntax {
					if f := m[pkg]; f != nil {
						files = append(files, f)
					}
				}
			}
			return r.importPath(name, files, source)
		},
	}
}

// importPath returns the path of the package that name stands for in the files.
func (r *Resolver) importPath(name string, files []*ast.File, source bool) (string, error) {
	var found []string
	add := func(p string) {
		if !slices.Contains(found, p) {
			found = append(found, p)
		}
	}
	for _, f := range files {
		for _, spec := range f.Imports {
			p, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			have := r.PackageName(p)
			if spec.Name != nil {
				have = spec.Name.Name
			}
			if have == name {
				add(p)
			}
		}
	}
	if len(found) == 0 && !source {
		// The sections of an assumption file don't need imports, if a name is clear.
		public := false
		for _, m := range r.Files.Syntax {
			for p, f := range m {
				if f.Name.Name != name {
					continue
				}
				if in := isInternal(p); !in && !public {
					found, public = nil, true
				} else if in && public {
					continue
				}
				add(p)
			}
		}
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("there is no import of a package %s", name)
	case 1:
		return found[0], nil
	}
	slices.Sort(found)
	return "", fmt.Errorf("%s could be %s; add an import", name, strings.Join(found, " or "))
}

func isInternal(p string) bool {
	return strings.HasPrefix(p, "vendor/") || slices.Contains(strings.Split(p, "/"), "internal")
}

// PackageName returns the name of the package with the given path.
func (r *Resolver) PackageName(p string) string {
	if r.Package != nil {
		if pkg := r.Package(p); pkg != nil {
			return pkg.Name()
		}
	}
	for _, m := range r.Files.Syntax {
		if f := m[p]; f != nil {
			return f.Name.Name
		}
	}
	return path.Base(p)
}

// methods returns the methods of an interface type.
func (r *Resolver) methods(pkg, name string) []string {
	var names []string
	if s := r.scope(pkg); s != nil {
		if tn, ok := s.Lookup(name).(*types.TypeName); ok {
			if it, ok := tn.Type().Underlying().(*types.Interface); ok {
				for m := range it.Methods() {
					names = append(names, m.Name())
				}
				return names
			}
		}
	}
	if p := r.Files.Pkgs[pkg]; p != nil {
		for key := range p.Funcs {
			if m, ok := strings.CutPrefix(key, name+"."); ok {
				names = append(names, m)
			}
		}
	}
	return names
}
