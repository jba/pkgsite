// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"log"
	"maps"
	"slices"
	"strings"

	"golang.org/x/pkgsite/devtools/drf/locality"
	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/txtar"
)

const (
	publicFile   = "stdlib.txtar"
	internalFile = "stdlib_internal.txtar"

	// divider separates what people write from what drfinfer writes.
	divider = "// Written by drfinfer from the code."
)

// format returns the new contents of the file with the given name.
func (l *library) format(name string) []byte {
	old := l.src.files.Archives[name]
	if old == nil {
		old = &txtar.Archive{}
	}
	sections := map[string]string{}
	for _, f := range old.Files {
		sections[f.Name] = string(f.Data)
	}
	ar := &txtar.Archive{Comment: old.Comment}
	add := func(path, pkgName string, p *packages.Package) {
		s := &section{l: l, pkg: p, path: path, listed: map[string]bool{}, imports: map[string]bool{}}
		s.hand(sections[path])
		delete(sections, path)
		s.generate()
		var imports string
		for _, p := range slices.Sorted(maps.Keys(s.imports)) {
			imports += fmt.Sprintf("import %q\n\n", p)
		}
		text := "package " + pkgName + "\n\n" + imports + strings.Join(s.blocks, "\n\n") + "\n"
		// We can't format this, because gofmt would put a space before directives that
		// don't have a colon.
		if _, err := parser.ParseFile(token.NewFileSet(), path, text, 0); err != nil {
			log.Fatalf("%v\n%s", err, text)
		}
		ar.Files = append(ar.Files, txtar.File{Name: path, Data: []byte(strings.TrimSpace(text) + "\n\n")})
	}
	if name == publicFile {
		add("builtin", "builtin", nil)
	}
	for _, p := range l.pkgs {
		if internal(p.PkgPath) == (name == internalFile) && p.PkgPath != "unsafe" {
			add(p.PkgPath, p.Name, p)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(sections)) {
		log.Printf("%s: dropped the section for %s, which isn't in the standard library", name, path)
	}
	return txtar.Format(ar)
}

// A section makes the text for one package.
type section struct {
	l      *library
	pkg    *packages.Package // nil for builtin
	path   string
	blocks []string
	listed map[string]bool // the keys of the functions in blocks
	// imports holds the packages whose names could stand for others.
	imports map[string]bool
}

// hand adds the part that people write, with the marks for locality worked out again.
func (s *section) hand(text string) {
	fset := token.NewFileSet()
	if strings.TrimSpace(text) == "" {
		return
	}
	f, err := parser.ParseFile(fset, s.path, text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		log.Fatal(err)
	}
	offset := func(p token.Pos) int { return fset.Position(p).Offset }
	docs := map[*ast.CommentGroup]bool{}
	type block struct {
		start int
		text  string
	}
	var blocks []block
	for _, d := range f.Decls {
		var doc *ast.CommentGroup
		var body string
		drop := false
		switch d := d.(type) {
		case *ast.FuncDecl:
			doc = d.Doc
			key := d.Name.Name
			if d.Recv != nil {
				key = recvName(d.Recv) + "." + key
			}
			body = text[offset(d.Type.Func):offset(d.End())]
			var fn *types.Func
			if fn = s.lookup(key); fn == nil {
				log.Printf("%s: no function %s", s.path, key)
				break
			}
			var head string
			head, drop = s.doc(doc, fn, "")
			if !drop {
				s.listed[key] = true
			}
			body = head + body
		case *ast.GenDecl:
			doc = d.Doc
			start := d.Pos()
			if doc != nil {
				start = doc.Pos()
			}
			body = text[offset(start):offset(d.End())]
			if t, ok := d.Specs[0].(*ast.TypeSpec); ok {
				if it, ok := t.Type.(*ast.InterfaceType); ok {
					body = s.handInterface(text, offset, start, t.Name.Name, it)
				}
			}
		}
		docs[doc] = true
		if !drop {
			start := d.Pos()
			if doc != nil {
				start = doc.Pos()
			}
			blocks = append(blocks, block{offset(start), body})
		}
	}
	for _, g := range f.Comments {
		top := !docs[g]
		for _, d := range f.Decls {
			top = top && !(d.Pos() <= g.Pos() && g.Pos() < d.End())
		}
		if top {
			blocks = append(blocks, block{offset(g.Pos()), text[offset(g.Pos()):offset(g.End())]})
		}
	}
	slices.SortStableFunc(blocks, func(a, b block) int { return cmp.Compare(a.start, b.start) })
	for _, b := range blocks {
		s.blocks = append(s.blocks, b.text)
	}
}

// handInterface returns the text of an interface declaration, with the marks that
// the methods get from their implementations.
func (s *section) handInterface(text string, offset func(token.Pos) int, start token.Pos, name string, it *ast.InterfaceType) string {
	var b strings.Builder
	at := offset(start)
	for _, m := range it.Methods.List {
		if len(m.Names) == 0 {
			continue
		}
		key := name + "." + m.Names[0].Name
		s.listed[key] = true
		fn := s.lookup(key)
		if fn == nil {
			log.Printf("%s: no method %s", s.path, key)
			continue
		}
		pos := m.Pos()
		if m.Doc != nil {
			pos = m.Doc.Pos()
		}
		b.WriteString(text[at:offset(pos)])
		head, _ := s.doc(m.Doc, fn, "\t")
		if head != "" {
			b.WriteString(strings.TrimPrefix(head, "\t") + "\t")
		}
		at = offset(m.Names[0].Pos())
	}
	var more string
	if tn, ok := s.scope().Lookup(name).(*types.TypeName); ok {
		more = s.methods(tn)
	}
	end := offset(it.Methods.Closing)
	if more == "" {
		b.WriteString(text[at : end+1])
	} else {
		b.WriteString(strings.TrimRight(text[at:end], " \t\n") + "\n" + more + "}")
	}
	return b.String()
}

func (s *section) scope() *types.Scope {
	if s.pkg == nil {
		return types.Universe
	}
	return s.pkg.Types.Scope()
}

// lookup finds a function by its key, as in [marks.FuncKey].
func (s *section) lookup(key string) *types.Func {
	typ, method, ok := strings.Cut(key, ".")
	obj := s.scope().Lookup(typ)
	if !ok {
		f, _ := obj.(*types.Func)
		return f
	}
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return nil
	}
	named, ok := types.Unalias(tn.Type()).(*types.Named)
	if !ok {
		return nil
	}
	for m := range named.Methods() {
		if m.Name() == method {
			return m
		}
	}
	if it, ok := named.Underlying().(*types.Interface); ok {
		for m := range it.ExplicitMethods() {
			if m.Name() == method {
				return m
			}
		}
	}
	return nil
}

// doc returns a new comment for fn, whose old comment is g. It keeps the text and the
// directives, except for those that say only that something is local. The rest of the
// comment comes from what we worked out. Redundant means that nothing was kept.
func (s *section) doc(g *ast.CommentGroup, fn *types.Func, indent string) (text string, redundant bool) {
	var prose, kept []string
	if g != nil {
		for _, c := range g.List {
			ds, errs := marks.Parse(true, &ast.CommentGroup{List: []*ast.Comment{c}})
			switch {
			case len(errs) > 0:
				log.Fatalf("%s: %s: %v", s.path, fn.Name(), errs[0])
			case len(ds) == 0:
				prose = append(prose, c.Text)
			default:
				if line := s.keep(ds[0], fn); line != "" {
					kept = append(kept, line)
				}
			}
		}
	}
	for len(prose) > 0 && prose[len(prose)-1] == "//" {
		prose = prose[:len(prose)-1]
	}
	have := marks.NewFunc(fn.Signature())
	if len(kept) > 0 {
		var g ast.CommentGroup
		for _, k := range kept {
			g.List = append(g.List, &ast.Comment{Text: k})
		}
		ds, _ := marks.Parse(true, &g)
		if m, _ := marks.ResolveFunc(fn.Signature(), ds); m != nil {
			have = m
		}
		if file := s.l.src.file(fn); file != nil {
			for i := range have.Params {
				have.Params[i].If = file.Params[i].If // keep keeps every condition
			}
		}
	}
	lines := prose
	dirs := append(s.directives(fn, have), kept...)
	if len(prose) > 0 && len(dirs) > 0 {
		lines = append(lines, "//")
	}
	lines = append(lines, dirs...)
	return joinLines(lines, indent), len(prose)+len(kept) == 0
}

func joinLines(lines []string, indent string) string {
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(indent + line + "\n")
	}
	return b.String()
}

// keep returns the part of a directive that drfinfer doesn't work out.
func (s *section) keep(d marks.Directive, fn *types.Func) string {
	plain := func(name string) bool { return !strings.ContainsAny(name, ".*") }
	if d.Asserted != "" || d.Assume && len(d.Conds) > 0 {
		return ""
	}
	if len(d.Conds) > 0 {
		return "//" + d.Text
	}
	if d.Assume {
		return "//" + d.Text
	}
	file := s.l.src.file(fn)
	recv := fn.Signature().Recv()
	if recv != nil && types.IsInterface(recv.Type()) && file != nil {
		return "//" + d.Text // a promise, which each implementation is checked against
	}
	if d.Equal[0] != "" && strings.HasPrefix(d.Text, "local ") && plain(d.Equal[0]) && plain(d.Equal[1]) {
		// Keep it if we don't look at the parameter.
		m, _ := marks.ResolveFunc(fn.Signature(), []marks.Directive{d})
		for i, p := range file.Params {
			if p.Assumed && slices.ContainsFunc(m.Results, func(r marks.Result) bool { return slices.Contains(r.From, i) }) {
				return "//" + d.Text
			}
		}
		return ""
	}
	if len(d.Modes) != 1 || d.Modes[0] != "local" {
		return "//" + d.Text
	}
	var names []string
	for _, name := range d.Names {
		one := d
		one.Names = []string{name}
		m, _ := marks.ResolveFunc(fn.Signature(), []marks.Directive{one})
		i := slices.IndexFunc(m.Params, func(p marks.Param) bool { return p.Local })
		// Infer looks at a uintptr only if the file asks for it.
		if !plain(name) || i < 0 || !s.l.c.Refers(params(fn)[i].Type()) {
			names = append(names, name)
		}
	}
	return list("local", names)
}

// list returns a directive that gives the mode to the names.
func list(mode string, names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return "//" + mode + " " + names[0]
	}
	return "//" + mode + " : " + strings.Join(names, " ")
}

// directives returns the directives for the marks of fn that aren't in have.
func (s *section) directives(fn *types.Func, have *marks.Func) []string {
	m := cmp.Or(s.l.inf.Marks[fn], new(marks.Func))
	names := paramNames(fn)
	var local, assume, from, cond []string
	vars := params(fn)
	for i, p := range m.Params {
		if !p.Local || !s.l.c.Refers(vars[i].Type()) && !p.Assumed {
			continue
		}
		said := have.Params[i].Local
		for j, r := range m.Results {
			if slices.Contains(r.From, i) && !slices.Contains(have.Results[j].From, i) && !have.Results[j].Local {
				ret := "@ret"
				if len(m.Results) > 1 {
					ret = fmt.Sprintf("@ret%d", j)
				}
				arrow := "==>"
				if slices.Contains(r.Old, i) {
					arrow = "<==>"
				}
				from = append(from, fmt.Sprintf("//local %s %s %s", names[i], arrow, ret))
				// That also says that the argument can be local.
				said = said || !s.l.bodyless[fn]
			}
		}
		switch {
		case said || len(p.If) > 0:
		case s.l.bodyless[fn]:
			assume = append(assume, names[i])
		default:
			local = append(local, names[i])
		}
	}
	for i, p := range m.Params {
		missing := slices.DeleteFunc(slices.Clone(p.If), func(c marks.Cond) bool {
			return slices.ContainsFunc(have.Params[i].If, func(h marks.Cond) bool { return h.ID() == c.ID() })
		})
		if p.Local && len(missing) > 0 {
			mode := "local"
			if locality.SaysReadOnly(m, i) {
				mode = "local readonly"
			}
			cond = append(cond, "//"+mode+" "+names[i]+" if "+s.format(missing, names[i]))
		}
	}
	var lines []string
	if len(assume) > 0 {
		lines = append(lines, list("assume local", assume))
	}
	if len(local) > 0 {
		lines = append(lines, list("local", local))
	}
	lines = append(lines, cond...)
	lines = append(lines, from...)
	seen := map[string]bool{}
	needs := s.l.inf.NeedsAssume(fn)
	for _, i := range slices.Sorted(maps.Keys(needs)) {
		for _, c := range needs[i] {
			if line := "//assume " + s.format([]marks.Cond{c}, names[i]); !seen[line] {
				seen[line] = true
				lines = append(lines, line)
			}
		}
	}
	for _, text := range s.l.asserts[fn] {
		lines = append(lines, "//assume "+text)
	}
	return lines
}

// format returns the text of conditions on a parameter.
func (s *section) format(cs []marks.Cond, param string) string {
	imp := func(path string) string {
		if !s.l.src.names.Clear(s.path, path) {
			s.imports[path] = true
		}
		return s.l.byPath[path].Name()
	}
	return marks.FormatConds(cs, param, s.path, imp, s.l.src.Shape)
}

// paramNames returns names for the receiver and parameters in directives.
func paramNames(fn *types.Func) []string {
	var names []string
	named := func(v *types.Var) bool { return v.Name() != "" && v.Name() != "_" }
	if r := fn.Signature().Recv(); r != nil {
		if named(r) && !types.IsInterface(r.Type()) {
			names = append(names, r.Name())
		} else {
			names = append(names, "@recv")
		}
	}
	ps := fn.Signature().Params()
	for i := range ps.Len() {
		switch {
		case named(ps.At(i)):
			names = append(names, ps.At(i).Name())
		case ps.Len() == 1:
			names = append(names, "@arg")
		default:
			names = append(names, fmt.Sprintf("@arg%d", i))
		}
	}
	return names
}

// generate adds the declarations that aren't in the part that people write.
func (s *section) generate() {
	if s.pkg == nil {
		return
	}
	var blocks []string
	fns := map[string]*types.Func{} // by key
	for fn := range s.l.decls {
		if fn.Pkg() == s.pkg.Types && s.wanted(fn) {
			fns[marks.FuncKey(fn)] = fn
		}
	}
	byType := map[string][]string{} // functions are under ""
	for _, key := range slices.Sorted(maps.Keys(fns)) {
		if s.listed[key] {
			continue
		}
		dirs := s.directives(fns[key], marks.NewFunc(fns[key].Signature()))
		if len(dirs) == 0 {
			continue
		}
		typ, _, ok := strings.Cut(key, ".")
		if !ok {
			typ = ""
		}
		byType[typ] = append(byType[typ], joinLines(dirs, "")+s.signature(s.l.decls[fns[key]]))
	}
	for _, name := range s.scope().Names() {
		tn, ok := s.scope().Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() || s.src().Types[name] != nil && s.isHand(name) {
			continue
		}
		if text := s.methods(tn); text != "" {
			byType[name] = append([]string{"type " + name + s.typeParams(name) + " interface {\n" + text + "}"}, byType[name]...)
		}
	}
	for _, typ := range slices.Sorted(maps.Keys(byType)) {
		blocks = append(blocks, byType[typ]...)
	}
	if len(blocks) > 0 {
		s.blocks = append(append(s.blocks, divider), blocks...)
	}
}

func (s *section) src() *marks.Decls {
	if d := s.l.src.files.Pkgs[s.path]; d != nil {
		return d
	}
	return &marks.Decls{}
}

// isHand reports whether a type is declared in the part that people write.
func (s *section) isHand(name string) bool {
	return slices.ContainsFunc(s.blocks, func(b string) bool {
		return strings.HasPrefix(b, "type "+name+" ") || strings.HasPrefix(b, "type "+name+"[") ||
			strings.Contains(b, "\ntype "+name+" ") || strings.Contains(b, "\ntype "+name+"[")
	})
}

// wanted reports whether the files should list fn. They list every function that code in
// other packages can call, except those in internal packages. The checker works out the
// marks of the rest when it checks the package. But it can't do that without a body, and
// it needs the assumptions about type assertions.
func (s *section) wanted(fn *types.Func) bool {
	if s.l.bodyless[fn] || len(s.l.asserts[fn]) > 0 || len(s.l.inf.NeedsAssume(fn)) > 0 {
		return true
	}
	// Other marks can name a function that has conditions.
	if m := s.l.inf.Marks[fn]; m != nil && slices.ContainsFunc(m.Params, func(p marks.Param) bool { return p.Local && len(p.If) > 0 }) {
		return true
	}
	if internal(s.path) || !fn.Exported() {
		return false
	}
	recv := fn.Signature().Recv()
	if recv == nil || ast.IsExported(marks.FuncKey(fn)) {
		return true
	}
	// A type can embed an unexported type.
	for _, name := range s.scope().Names() {
		tn, ok := s.scope().Lookup(name).(*types.TypeName)
		if !ok || !tn.Exported() || types.IsInterface(tn.Type()) {
			continue
		}
		if sel := types.NewMethodSet(types.NewPointer(tn.Type())).Lookup(fn.Pkg(), fn.Name()); sel != nil && sel.Obj() == fn {
			return true
		}
	}
	return false
}

// methods returns the text of the methods of an interface that have marks, except those
// that are listed already.
func (s *section) methods(tn *types.TypeName) string {
	it, ok := tn.Type().Underlying().(*types.Interface)
	if !ok || s.pkg == nil {
		return ""
	}
	decl, _ := s.typeSpec(tn.Name()).Type.(*ast.InterfaceType)
	if decl == nil {
		return "" // defined as another interface type
	}
	var b strings.Builder
	for _, f := range decl.Methods.List {
		if len(f.Names) == 0 || s.listed[tn.Name()+"."+f.Names[0].Name] || !f.Names[0].IsExported() {
			continue
		}
		for m := range it.ExplicitMethods() {
			if m.Name() != f.Names[0].Name {
				continue
			}
			if dirs := s.directives(m, marks.NewFunc(m.Signature())); len(dirs) > 0 {
				b.WriteString(joinLines(dirs, "\t"))
				b.WriteString("\t" + m.Name() + strings.TrimPrefix(s.print(f.Type), "func") + "\n")
			}
		}
	}
	return b.String()
}

func (s *section) typeSpec(name string) *ast.TypeSpec {
	for _, f := range s.pkg.Syntax {
		for _, d := range f.Decls {
			if d, ok := d.(*ast.GenDecl); ok {
				for _, spec := range d.Specs {
					if t, ok := spec.(*ast.TypeSpec); ok && t.Name.Name == name {
						return t
					}
				}
			}
		}
	}
	return &ast.TypeSpec{}
}

func (s *section) typeParams(name string) string {
	ps := s.typeSpec(name).TypeParams
	if ps == nil {
		return ""
	}
	var fields []string
	for _, f := range ps.List {
		var names []string
		for _, n := range f.Names {
			names = append(names, n.Name)
		}
		fields = append(fields, strings.Join(names, ", ")+" "+s.print(f.Type))
	}
	return "[" + strings.Join(fields, ", ") + "]"
}

func (s *section) signature(d *ast.FuncDecl) string {
	return s.print(&ast.FuncDecl{Recv: d.Recv, Name: d.Name, Type: d.Type})
}

func (s *section) print(n ast.Node) string {
	var b strings.Builder
	cfg := printer.Config{Mode: printer.TabIndent | printer.UseSpaces, Tabwidth: 8}
	if err := cfg.Fprint(&b, s.l.prog.Fset, n); err != nil {
		log.Fatal(err)
	}
	return b.String()
}

func recvName(r *ast.FieldList) string {
	t := r.List[0].Type
	for {
		switch x := t.(type) {
		case *ast.StarExpr:
			t = x.X
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		case *ast.Ident:
			return x.Name
		default:
			return "?"
		}
	}
}
