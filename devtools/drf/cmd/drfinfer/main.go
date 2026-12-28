// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// The drfinfer command writes the assumption files for the standard library,
// stdlib.txtar and stdlib_internal.txtar.
//
// Usage:
//
//	go run ./devtools/drf/cmd/drfinfer [-dir devtools/drf] [-why]
//
// The files have a part that people write and a part that drfinfer writes. In the first
// part, drfinfer keeps the comments, the assumptions, and the marks that aren't about
// locality. It works out the other marks for locality from the code, by looking at the
// whole standard library at once. It lists every function that has a mark, exported or not.
//
// The marks of an interface method come from the methods that implement it. If there are
// none in the standard library, drfinfer keeps the marks that people wrote and adds none.
//
// Run it again after a change to the first part or to the version of Go, and then run
// the checker on the standard library.
package main

import (
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing/fstest"

	"golang.org/x/pkgsite/devtools/drf/locality"
	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
	"golang.org/x/tools/txtar"
)

var (
	dir = flag.String("dir", "devtools/drf", "directory of the assumption files")
	why = flag.Bool("why", false, "print the reasons that parameters aren't local, instead of writing files")
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("drfinfer: ")
	flag.Parse()
	files, err := readHand()
	if err != nil {
		log.Fatal(err)
	}
	std, err := load(files)
	if err != nil {
		log.Fatal(err)
	}
	std.infer()
	std.reportLost()
	if *why {
		std.printWhy()
		return
	}
	for _, name := range []string{publicFile, internalFile} {
		if err := os.WriteFile(filepath.Join(*dir, name), std.format(name), 0o666); err != nil {
			log.Fatal(err)
		}
	}
	std.printTotals()
}

// readHand reads the assumption files without the parts that drfinfer writes.
func readHand() (*marks.Files, error) {
	names, err := filepath.Glob(filepath.Join(*dir, "*.txtar"))
	if err != nil {
		return nil, err
	}
	fsys := fstest.MapFS{}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		ar := txtar.Parse(data)
		for i, f := range ar.Files {
			hand, _, _ := bytes.Cut(f.Data, []byte(divider))
			ar.Files[i].Data = hand
		}
		fsys[filepath.Base(name)] = &fstest.MapFile{Data: txtar.Format(ar)}
	}
	return marks.ReadFiles(fsys)
}

// A library is the standard library and its marks.
type library struct {
	prog  *ssa.Program
	pkgs  []*packages.Package // sorted by path
	decls map[*types.Func]*ast.FuncDecl
	src   *fileSource
	inf   *locality.Inferred
	c     *locality.Checker
	fns   []*ssa.Function
	// impls holds the functions whose marks come from others: methods of interfaces, and
	// functions whose body is in another package.
	impls map[*types.Func][]*types.Func
	// bodyless holds the functions without a body.
	byPath   map[string]*types.Package
	bodyless map[*types.Func]bool
	// asserts holds the assumptions about type assertions, by function.
	asserts map[*types.Func][]string
}

func load(files *marks.Files) (*library, error) {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax}, "std")
	if err != nil {
		return nil, err
	}
	if packages.PrintErrors(pkgs) > 0 {
		return nil, fmt.Errorf("the standard library has errors")
	}
	l := &library{
		decls:    map[*types.Func]*ast.FuncDecl{},
		src:      newFileSource(files),
		impls:    map[*types.Func][]*types.Func{},
		bodyless: map[*types.Func]bool{},
		byPath:   map[string]*types.Package{},
	}
	l.prog, _ = ssautil.AllPackages(pkgs, 0)
	l.prog.Build()
	packages.Visit(pkgs, nil, func(p *packages.Package) { l.pkgs = append(l.pkgs, p) })
	slices.SortFunc(l.pkgs, func(a, b *packages.Package) int { return cmp.Compare(a.PkgPath, b.PkgPath) })
	l.src.names.Package = func(path string) *types.Package { return l.byPath[path] }
	for _, p := range l.pkgs {
		l.byPath[p.PkgPath] = p.Types
	}
	for _, p := range l.pkgs {
		for _, f := range p.Syntax {
			for _, d := range f.Decls {
				if d, ok := d.(*ast.FuncDecl); ok {
					fn := p.TypesInfo.Defs[d.Name].(*types.Func)
					l.decls[fn] = d
					if d.Body == nil {
						l.bodyless[fn] = true
					} else {
						l.fns = append(l.fns, l.prog.FuncValue(fn))
					}
				}
			}
		}
	}
	return l, nil
}

// infer works out the marks of every function and of the methods of every interface.
func (l *library) infer() {
	l.inf = locality.NewInferred(l.src)
	l.inf.Seed = l.seed
	l.c = locality.NewChecker(l.inf)
	l.c.TrustAsserts = true
	l.addBodyless()
	l.addInterfaces()
	l.addEvidence()
	l.dropUnbacked()
	implements := map[*types.Func]bool{}
	for _, fs := range l.impls {
		for _, f := range fs {
			implements[f] = true
		}
	}
	l.inf.Unconditional = func(f *types.Func) bool { return implements[f] }
	l.inf.Infer(l.c, l.fns, l.impls)
	l.findAsserts()
}

// seed returns the marks of f that the files keep.
func (l *library) seed(f *types.Func) *marks.Func {
	m := locality.SeedOf(f, l.src.file(f))
	if m == nil {
		return nil
	}
	// If the files assert that a result has the mode of a parameter, that's all that other
	// packages know, even if the code shows that the result is new.
	d, _ := l.src.names.Decl(marks.PkgPath(f), marks.FuncKey(f))
	asserts := slices.DeleteFunc(slices.Clone(d.Directives), func(d marks.Directive) bool {
		return !strings.HasPrefix(d.Text, "assert ")
	})
	if kept, _ := marks.ResolveFunc(f.Signature(), asserts); kept != nil {
		for j, r := range kept.Results {
			for _, i := range r.Old {
				m.AddFrom(j, i)
				m.AddOld(j, i)
			}
		}
	}
	return m
}

// findAsserts finds the type assertions that the checker trusts.
func (l *library) findAsserts() {
	l.asserts = map[*types.Func][]string{}
	exprs := map[token.Pos]*ast.TypeAssertExpr{}
	for _, p := range l.pkgs {
		maps.Copy(exprs, locality.AssertExprs(p.Syntax))
	}
	for _, f := range l.fns {
		fn := f.Object().(*types.Func)
		for _, ta := range l.c.Trusted(f) {
			e := exprs[ta.Pos()]
			text := locality.AssumeText(types.ExprString(e), l.c.Promise(ta, e, l.inf.Func, l.src.directives))
			if !slices.Contains(l.asserts[fn], text) {
				l.asserts[fn] = append(l.asserts[fn], text)
			}
		}
	}
}

// addBodyless finds the marks of the functions without a body, or where the body is.
func (l *library) addBodyless() {
	bodies := map[string]*types.Func{} // by the name for the linker
	for fn := range l.decls {
		if !l.bodyless[fn] && fn.Signature().Recv() == nil {
			bodies[fn.Pkg().Path()+"."+fn.Name()] = fn
		}
	}
	pull := map[*types.Func]string{}
	for _, p := range l.pkgs {
		for _, f := range p.Syntax {
			for _, g := range f.Comments {
				for _, c := range g.List {
					fs := strings.Fields(c.Text)
					if len(fs) != 3 || fs[0] != "//go:linkname" {
						continue
					}
					if fn, ok := p.Types.Scope().Lookup(fs[1]).(*types.Func); ok {
						if l.bodyless[fn] {
							pull[fn] = fs[2]
						} else {
							bodies[fs[2]] = fn
						}
					}
				}
			}
		}
	}
	for fn := range l.bodyless {
		if m := l.src.file(fn); m != nil && slices.ContainsFunc(m.Params, func(p marks.Param) bool { return p.Assumed }) {
			l.inf.Marks[fn] = m
			continue
		}
		if doc := l.decls[fn].Doc; doc != nil && slices.ContainsFunc(doc.List, func(c *ast.Comment) bool { return c.Text == "//go:noescape" }) {
			// The compiler assumes that no parameter escapes. A result could still refer
			// to a parameter.
			m := marks.NewFunc(fn.Signature())
			for i, v := range params(fn) {
				if !l.c.Refers(v.Type()) {
					continue
				}
				m.Params[i].Local, m.Params[i].Assumed = true, true
				for j := range m.Results {
					if l.c.Refers(fn.Signature().Results().At(j).Type()) {
						m.AddFrom(j, i)
					}
				}
			}
			l.inf.Marks[fn] = m
			continue
		}
		body := bodies[pull[fn]]
		if body == nil {
			body = bodies[fn.Pkg().Path()+"."+fn.Name()]
		}
		if body != nil {
			l.impls[fn] = []*types.Func{body}
		}
	}
}

// addInterfaces finds the types that implement each interface.
func (l *library) addInterfaces() {
	errType := types.Universe.Lookup("error").Type()
	ifaces := []types.Type{errType}
	l.impls[errType.Underlying().(*types.Interface).Method(0)] = nil
	for _, p := range l.pkgs {
		for _, name := range p.Types.Scope().Names() {
			if tn, ok := p.Types.Scope().Lookup(name).(*types.TypeName); ok && !tn.IsAlias() {
				if it, ok := tn.Type().Underlying().(*types.Interface); ok {
					for m := range it.ExplicitMethods() {
						l.impls[m] = nil
					}
					if it.NumMethods() > 0 && !generic(tn.Type()) {
						ifaces = append(ifaces, tn.Type())
					}
				}
			}
		}
	}
	locality.AddImpls(l.impls, l.fns)
	for _, p := range l.pkgs {
		if sp := l.prog.Package(p.Types); sp != nil {
			locality.AddImpls(l.impls, []*ssa.Function{sp.Func("init")})
		}
		// The checker looks at these too.
		locality.AddUnexportedImpls(l.impls, p.Types)
		if internal(p.PkgPath) {
			continue
		}
		// Code outside the standard library may convert any exported type.
		for _, name := range p.Types.Scope().Names() {
			tn, ok := p.Types.Scope().Lookup(name).(*types.TypeName)
			if !ok || tn.IsAlias() || !tn.Exported() || types.IsInterface(tn.Type()) || generic(tn.Type()) {
				continue
			}
			for _, t := range []types.Type{tn.Type(), types.NewPointer(tn.Type())} {
				for _, i := range ifaces {
					if types.Implements(t, i.Underlying().(*types.Interface)) {
						locality.AddImpl(l.impls, t, i)
					}
				}
			}
		}
	}
}

// addEvidence looks for implementations of the interface methods that have none so far.
// It considers every type, even one that no conversion in l.fns makes an implementation,
// because a type assertion can find it. But if the interface is
// exported, it skips a type unless one of their packages imports the other. Otherwise the
// names are likely the same by accident: http2.ClientConn has the method of driver.Pinger.
//
// Methods that already have an implementation don't need this. Many unexported types happen
// to have a Flush or a Close, and are never used as the interface.
func (l *library) addEvidence() {
	backed := l.backed()
	missing := map[*types.Func][]*types.Func{}
	for m, fs := range l.impls {
		if !backed[m] && !l.bodyless[m] {
			missing[m] = fs
		}
	}
	var ifaces []types.Type
	for _, p := range l.pkgs {
		for _, name := range p.Types.Scope().Names() {
			tn, ok := p.Types.Scope().Lookup(name).(*types.TypeName)
			if !ok || tn.IsAlias() {
				continue
			}
			if it, ok := tn.Type().Underlying().(*types.Interface); ok {
				if slices.ContainsFunc(slices.Collect(it.ExplicitMethods()), func(m *types.Func) bool { _, ok := missing[m]; return ok }) {
					ifaces = append(ifaces, tn.Type())
				}
			}
		}
	}
	imports := l.imports()
	for _, p := range l.pkgs {
		for _, name := range p.Types.Scope().Names() {
			tn, ok := p.Types.Scope().Lookup(name).(*types.TypeName)
			if !ok || tn.IsAlias() || types.IsInterface(tn.Type()) {
				continue
			}
			ptr := types.NewPointer(tn.Type())
			mset := types.NewMethodSet(ptr)
			if mset.Len() == 0 {
				continue
			}
			for _, iface := range ifaces {
				if obj := iface.(*types.Named).Obj(); obj.Exported() && !imports[p.Types][obj.Pkg()] && !imports[obj.Pkg()][p.Types] {
					continue
				}
				// Comparing a name first is much faster than Implements alone.
				if m := iface.Underlying().(*types.Interface).Method(0); mset.Lookup(m.Pkg(), m.Name()) == nil {
					continue
				}
				for _, t := range []types.Type{tn.Type(), ptr} {
					for _, i := range instances(iface, t) {
						if types.Implements(t, i.Underlying().(*types.Interface)) {
							locality.AddImpl(missing, t, i)
						}
					}
				}
			}
		}
	}
	for m, fs := range missing {
		l.impls[m] = fs
	}
}

// imports returns, for each package, the package itself and all that it imports, directly
// or not.
func (l *library) imports() map[*types.Package]map[*types.Package]bool {
	all := map[*types.Package]map[*types.Package]bool{}
	var visit func(p *types.Package) map[*types.Package]bool
	visit = func(p *types.Package) map[*types.Package]bool {
		if all[p] == nil {
			all[p] = map[*types.Package]bool{p: true}
			for _, i := range p.Imports() {
				maps.Copy(all[p], visit(i))
			}
		}
		return all[p]
	}
	for _, p := range l.pkgs {
		visit(p.Types)
	}
	return all
}

// instances returns the instances of the interface type i that t is likely to implement:
// those with the type parameters of t, or with t itself, as in P interface{ Add(P, P) P }.
// If i isn't generic, that is i.
func instances(i, t types.Type) []types.Type {
	if !generic(i) {
		return []types.Type{i}
	}
	n := i.(*types.Named).TypeParams().Len()
	var lists [][]types.Type
	if n == 1 {
		lists = append(lists, []types.Type{t})
	}
	elem := t
	if p, ok := t.(*types.Pointer); ok {
		elem = p.Elem()
	}
	if named, ok := elem.(*types.Named); ok && named.TypeParams().Len() == n {
		var params []types.Type
		for p := range named.TypeParams().TypeParams() {
			params = append(params, p)
		}
		lists = append(lists, params)
	}
	var insts []types.Type
	for _, args := range lists {
		if inst, err := types.Instantiate(nil, i, args, false); err == nil {
			insts = append(insts, inst)
		}
	}
	return insts
}

// backed returns the interface methods that have an implementation with a declaration that
// we can look at.
func (l *library) backed() map[*types.Func]bool {
	backed := map[*types.Func]bool{}
	for changed := true; changed; {
		changed = false
		for m, fs := range l.impls {
			if !backed[m] && slices.ContainsFunc(fs, func(f *types.Func) bool { return l.decls[f] != nil || backed[f] }) {
				backed[m], changed = true, true
			}
		}
	}
	return backed
}

// dropUnbacked takes the interface methods that nothing in the standard library implements
// out of l.impls. Nothing shows what such a method does with its parameters, so it has only
// the marks that people wrote. An unexported method is different, because no other package
// can implement it.
func (l *library) dropUnbacked() {
	backed := l.backed()
	for m := range l.impls {
		if backed[m] || l.bodyless[m] || !m.Exported() {
			continue
		}
		delete(l.impls, m)
		if s := l.seed(m); s != nil {
			l.inf.Marks[m] = s
		}
	}
}

func generic(t types.Type) bool {
	n, ok := t.(*types.Named)
	return ok && n.TypeParams().Len() > 0
}

// internal reports whether code outside the standard library can't import the package.
func internal(path string) bool {
	return strings.HasPrefix(path, "vendor/") || slices.Contains(strings.Split(path, "/"), "internal")
}

// params returns the receiver, if there is one, and the parameters of f.
func params(f *types.Func) []*types.Var {
	var vs []*types.Var
	if r := f.Signature().Recv(); r != nil {
		vs = append(vs, r)
	}
	for v := range f.Signature().Params().Variables() {
		vs = append(vs, v)
	}
	return vs
}

// A fileSource is a Source for the marks in the assumption files.
type fileSource struct {
	files  *marks.Files
	names  *marks.Resolver
	funcs  map[*types.Func]*marks.Func
	types  map[*types.TypeName]*marks.Type
	fields map[string]bool
}

func newFileSource(files *marks.Files) *fileSource {
	return &fileSource{files, &marks.Resolver{Files: files}, map[*types.Func]*marks.Func{}, map[*types.TypeName]*marks.Type{}, map[string]bool{}}
}

// Func implements [locality.Source]. It returns nil, because every mark for locality is
// worked out again.
func (s *fileSource) Func(f *types.Func) *marks.Func { return nil }

// Lookup implements [locality.Source].
func (s *fileSource) Lookup(pkg, key string, sig *types.Signature) *marks.Func { return nil }

// Conds implements [locality.Source].
func (s *fileSource) Conds(pkg, key string, param int) []marks.Cond { return nil }

// Shape implements [locality.Source].
func (s *fileSource) Shape(pkg, key string) (marks.Shape, bool) { return s.names.Shape(pkg, key) }

// file returns the marks that f has in the files.
func (s *fileSource) file(f *types.Func) *marks.Func {
	if m, ok := s.funcs[f]; ok {
		return m
	}
	m, errs := s.names.Func(marks.PkgPath(f), marks.FuncKey(f), f.Signature())
	for _, e := range errs {
		log.Printf("%s: %v", f.FullName(), e)
	}
	if m != nil {
		for i := range m.Params {
			m.Params[i].Trusted = nil // drfinfer finds out which it needs
		}
	}
	s.funcs[f] = m
	return m
}

// directives returns the directives that people wrote for f.
func (s *fileSource) directives(f *types.Func) []marks.Directive {
	if d, _ := s.names.Decl(marks.PkgPath(f), marks.FuncKey(f)); d != nil {
		return d.Directives
	}
	return nil
}

// Type implements [locality.Source].
func (s *fileSource) Type(t *types.TypeName) *marks.Type {
	if m, ok := s.types[t]; ok {
		return m
	}
	var m *marks.Type
	if p := s.files.Pkgs[marks.PkgPath(t)]; p != nil {
		if d := p.Types[t.Name()]; d != nil {
			var errs []error
			m, errs = marks.ResolveType(t.Type(), d.Directives)
			for _, e := range errs {
				log.Printf("%s: %v", t.Name(), e)
			}
		}
	}
	s.types[t] = m
	return m
}

// GlobalField implements [locality.Source].
func (s *fileSource) GlobalField(t *types.TypeName, field string) bool {
	if p := s.files.Pkgs[marks.PkgPath(t)]; p != nil {
		if d := p.Fields[t.Name()+"."+field]; d != nil {
			return marks.GlobalField(d.Directives)
		}
	}
	return false
}

func (l *library) position(w locality.Failure) string {
	p := l.prog.Fset.Position(w.Pos)
	return strings.TrimPrefix(p.String(), filepath.Join(runtime.GOROOT(), "src")+"/")
}

// reportLost logs the marks in the files that the code doesn't support.
func (l *library) reportLost() {
	var lines []string
	for f, m := range l.src.funcs {
		if m == nil || l.inf.Marks[f] == nil {
			continue
		}
		for i, p := range m.Params {
			if w, ok := l.inf.Why[f][i]; ok && p.Local && !p.Assumed {
				lines = append(lines, fmt.Sprintf("%s: %s isn't local: %s: %s", f.FullName(), params(f)[i].Name(), l.position(w), w.Msg))
			}
		}
	}
	slices.Sort(lines)
	for _, line := range lines {
		log.Print(line)
	}
}

// printWhy prints, for each parameter that isn't local, the reason, following calls to
// the function where the problem is.
func (l *library) printWhy() {
	var lines []string
	for f, m := range l.inf.Why {
		for i := range m {
			var b strings.Builder
			fmt.Fprintf(&b, "%s: %s:", f.FullName(), cmp.Or(params(f)[i].Name(), "_"))
			type param struct {
				f *types.Func
				i int
			}
			seen := map[param]bool{}
			for p := (param{f, i}); !seen[p]; {
				seen[p] = true
				w, ok := l.inf.Why[p.f][p.i]
				if !ok {
					break
				}
				fmt.Fprintf(&b, "\n\t%s: %s", l.position(w), w.Msg)
				if w.Callee == nil {
					break
				}
				p = param{w.Callee, w.Param}
			}
			lines = append(lines, b.String())
		}
	}
	slices.Sort(lines)
	for _, line := range lines {
		fmt.Println(line)
	}
}

// printTotals prints what the marks say about the parameters and receivers in the API.
func (l *library) printTotals() {
	var local, same, not int
	count := func(f *types.Func) {
		m := l.inf.Marks[f]
		if m == nil || f.Pkg() == nil || internal(f.Pkg().Path()) || !ast.IsExported(marks.FuncKey(f)) || !f.Exported() {
			return
		}
		for i, p := range m.Params {
			_, bad := l.inf.Why[f][i]
			switch {
			case bad:
				not++
			case p.Local && slices.ContainsFunc(m.Results, func(r marks.Result) bool { return slices.Contains(r.From, i) }):
				same++
			case p.Local:
				local++
			}
		}
	}
	for _, f := range l.fns {
		if fn, ok := f.Object().(*types.Func); ok {
			count(fn)
		}
	}
	for f := range l.impls {
		count(f)
	}
	fmt.Printf("parameters and receivers of exported functions that can refer to memory:\n%6d local\n%6d local if a result is\n%6d not local\n", local, same, not)
}
