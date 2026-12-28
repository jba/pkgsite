// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"cmp"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"sync"

	"golang.org/x/pkgsite/devtools/drf"
	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

// Analyzer checks the marks for locality in a package.
//
// If the package has directives, it checks the functions that have them. If the package
// is in an assumption file, it checks the marks in the file. The file may leave out
// functions, such as unexported ones, so the analyzer works out the marks of them all.
var Analyzer = &analysis.Analyzer{
	Name:      "locality",
	Doc:       "check that values marked local don't escape",
	URL:       "https://claude.ai/artifact/1634ALJ8ohZJ6A25ttr6wT",
	Run:       run,
	Requires:  []*analysis.Analyzer{buildssa.Analyzer},
	FactTypes: []analysis.Fact{new(pkgFact)},
}

var listAssumptions, listNeeds bool

func init() {
	Analyzer.Flags.BoolVar(&listAssumptions, "assumptions", false,
		"list the assumptions that the result depends on, instead of errors")
	Analyzer.Flags.BoolVar(&listNeeds, "needs", false,
		"list the marks of interface methods that each function with marks relies on, instead of errors")
}

// A pkgFact holds the marks of a package that aren't in an assumption file.
type pkgFact struct {
	Funcs  map[string]*marks.Func // by marks.FuncKey
	Types  map[string]*marks.Type
	Fields map[string]bool // global fields
}

// GobEncode uses JSON, because facts must always be encoded in the same way and gob
// doesn't sort maps.
func (f *pkgFact) GobEncode() ([]byte, error) {
	type plain pkgFact
	return json.Marshal((*plain)(f))
}

func (f *pkgFact) GobDecode(data []byte) error {
	type plain pkgFact
	return json.Unmarshal(data, (*plain)(f))
}

func (*pkgFact) AFact()           {}
func (f *pkgFact) String() string { return fmt.Sprintf("%d marks", len(f.Funcs)+len(f.Types)) }

var readFiles = sync.OnceValues(func() (*marks.Files, error) { return marks.ReadFiles(drf.Files) })

// UseFiles makes the analyzer use other assumption files than the ones in package drf. It
// must be called before the analyzer runs.
func UseFiles(files *marks.Files) {
	readFiles = func() (*marks.Files, error) { return files, nil }
}

// A passSource is the Source for one pass.
type passSource struct {
	pass  *analysis.Pass
	files *marks.Files
	own   *marks.Decls
	facts map[*types.Package]*pkgFact
	funcs map[*types.Func]*marks.Func
	types map[*types.TypeName]*marks.Type
	conds map[string]map[int][]marks.Cond // by the path of the package, a space and the key
	names *marks.Resolver
	deps  map[string]*types.Package
	errs  []error
	// covered reports whether the package is in an assumption file.
	covered bool
}

func (s *passSource) fact(p *types.Package) *pkgFact {
	f, ok := s.facts[p]
	if !ok {
		f = new(pkgFact)
		s.pass.ImportPackageFact(p, f)
		s.facts[p] = f
	}
	return f
}

// decl returns the declaration with the given key in the package's source or in an
// assumption file.
func (s *passSource) decl(obj types.Object, key string, table func(*marks.Decls) map[string]*marks.Decl) *marks.Decl {
	if obj.Pkg() == s.pass.Pkg {
		if d := table(s.own)[key]; d != nil && len(d.Directives) > 0 {
			return d
		}
	}
	if p := s.files.Pkgs[marks.PkgPath(obj)]; p != nil {
		if d := table(p)[key]; d != nil && len(d.Directives) > 0 {
			return d
		}
	}
	return nil
}

func (s *passSource) Func(f *types.Func) *marks.Func {
	if m, ok := s.funcs[f]; ok {
		return m
	}
	var m *marks.Func
	key := marks.FuncKey(f)
	if key == "" {
		return nil
	}
	if d, _ := s.names.Decl(marks.PkgPath(f), key); d != nil {
		var errs []error
		m, errs = s.names.Func(marks.PkgPath(f), key, f.Signature())
		s.errs = append(s.errs, errs...)
	} else if f.Pkg() != nil && f.Pkg() != s.pass.Pkg {
		m = s.fact(f.Pkg()).Funcs[key]
	}
	s.funcs[f] = m
	return m
}

// Lookup implements [Source].
func (s *passSource) Lookup(pkg, key string, sig *types.Signature) *marks.Func {
	if pkg == s.pass.Pkg.Path() {
		if f := marks.FindFunc(s.pass.Pkg.Scope(), key); f != nil {
			return s.Func(f)
		}
	}
	if d, _ := s.names.Decl(pkg, key); d != nil {
		if sig == nil {
			return nil
		}
		m, _ := s.names.Func(pkg, key, sig)
		return m
	}
	if p := s.imported()[pkg]; p != nil {
		return s.fact(p).Funcs[key]
	}
	return nil
}

// Conds implements [Source].
func (s *passSource) Conds(pkg, key string, param int) []marks.Cond {
	k := pkg + " " + key
	m, ok := s.conds[k]
	if !ok {
		if d, _ := s.names.Decl(pkg, key); d != nil {
			m = s.names.Conds(pkg, key)
		} else if p := s.imported()[pkg]; p != nil {
			if f := s.fact(p).Funcs[key]; f != nil {
				m = map[int][]marks.Cond{}
				for i, p := range f.Params {
					m[i] = p.If
				}
			}
		}
		s.conds[k] = m
	}
	return m[param]
}

// Shape implements [Source].
func (s *passSource) Shape(pkg, key string) (marks.Shape, bool) { return s.names.Shape(pkg, key) }

// imported returns the packages that this one depends on.
func (s *passSource) imported() map[string]*types.Package {
	if s.deps == nil {
		s.deps = map[string]*types.Package{}
		var visit func(p *types.Package)
		visit = func(p *types.Package) {
			for _, q := range p.Imports() {
				if s.deps[q.Path()] == nil {
					s.deps[q.Path()] = q
					visit(q)
				}
			}
		}
		visit(s.pass.Pkg)
	}
	return s.deps
}

func (s *passSource) Type(t *types.TypeName) *marks.Type {
	if m, ok := s.types[t]; ok {
		return m
	}
	var m *marks.Type
	if d := s.decl(t, t.Name(), func(d *marks.Decls) map[string]*marks.Decl { return d.Types }); d != nil {
		var errs []error
		m, errs = marks.ResolveType(t.Type(), d.Directives)
		s.errs = append(s.errs, errs...)
	} else if t.Pkg() != nil && t.Pkg() != s.pass.Pkg {
		m = s.fact(t.Pkg()).Types[t.Name()]
	}
	s.types[t] = m
	return m
}

func (s *passSource) GlobalField(owner *types.TypeName, field string) bool {
	key := owner.Name() + "." + field
	if d := s.decl(owner, key, func(d *marks.Decls) map[string]*marks.Decl { return d.Fields }); d != nil {
		return marks.GlobalField(d.Directives)
	}
	if owner.Pkg() != nil && owner.Pkg() != s.pass.Pkg {
		return s.fact(owner.Pkg()).Fields[key]
	}
	return false
}

func run(pass *analysis.Pass) (any, error) {
	files, err := readFiles()
	if err != nil {
		return nil, err
	}
	src := &passSource{
		pass:  pass,
		files: files,
		own:   marks.Collect(pass.Files, false),
		facts: map[*types.Package]*pkgFact{},
		funcs: map[*types.Func]*marks.Func{},
		types: map[*types.TypeName]*marks.Type{},
		conds: map[string]map[int][]marks.Cond{},
	}
	src.names = &marks.Resolver{Files: files, Own: src.own, OwnPath: pass.Pkg.Path(), Syntax: pass.Files, Package: func(path string) *types.Package {
		if path == pass.Pkg.Path() {
			return pass.Pkg
		}
		return src.imported()[path]
	}}
	src.errs = append(src.errs, src.own.Errors...)
	section := files.Pkgs[pass.Pkg.Path()]
	src.covered = section != nil

	inferred := NewInferred(src)
	c := NewChecker(inferred)
	assumed := map[token.Pos]string{}
	c.TrustAsserts = src.covered
	c.Assumed = func(pos token.Pos, msg string) { assumed[pos] = msg }
	assumes := findAssumes(pass)
	if src.covered {
		// In an assumption file, an assume without names covers the whole function.
		for key, d := range section.Funcs {
			own := src.own.Funcs[key]
			for _, dir := range d.Directives {
				if dir.Assume && len(dir.Names) == 0 && dir.Asserted == "" && own != nil && own.Func != nil {
					assumes = append(assumes, assume{dir, own.Func.Pos(), own.Func.End()})
				}
			}
		}
	}
	c.AssumeAt = assumes.at

	bs := pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA)
	var fns []*ssa.Function
	for _, f := range bs.SrcFuncs {
		if f.Parent() == nil {
			fns = append(fns, f)
		}
	}
	if src.covered {
		inferred.Seed = func(f *types.Func) *marks.Func { return SeedOf(f, src.Func(f)) }
		inferred.Infer(c, fns, unexportedImpls(c, pass.Pkg, fns))
	}
	trusted := map[string]bool{} // key of the function, a space, and the ID of the condition
	c.trustUsed = func(f *types.Func, cond marks.Cond) {
		if f != nil {
			trusted[marks.FuncKey(f)+" "+cond.ID()] = true
		}
	}

	var fails []Failure
	exprs := AssertExprs(pass.Files)
	for _, f := range fns {
		fn := c.declared(f)
		if fn == nil {
			continue
		}
		m := inferred.Func(fn)
		if m == nil && !src.covered {
			continue
		}
		if src.covered {
			fails = append(fails, inferred.checkClaims(c, f, fn, src.Func(fn))...)
		} else {
			fails = append(fails, c.checkPassedOn(f)...)
			c.checkPromises(f, exprs, src)
		}
		fails = append(fails, c.CheckFunc(f, m)...)
		for _, conv := range c.CheckConversions(f) {
			fails = append(fails, conversionFailure(conv))
		}
	}
	if src.covered || hasDirectives(src.own) {
		// The initializers of package variables are in the function init.
		for _, conv := range c.CheckConversions(bs.Pkg.Func("init")) {
			fails = append(fails, conversionFailure(conv))
		}
	}
	if src.covered {
		for f := range inferred.Assumes {
			for i, cs := range inferred.NeedsAssume(f) {
				fails = append(fails, Failure{Pos: f.Pos(), Full: true, Msg: fmt.Sprintf("the assumption file must have //assume %s above %s",
					marks.FormatConds(cs, paramName(f, i), pass.Pkg.Path(), src.names.PackageName, src.Shape), marks.FuncKey(f))})
			}
		}
		for _, f := range bs.Pkg.Func("init").AnonFuncs {
			fails = append(fails, c.CheckFunc(f, nil)...)
		}
		checkSection(pass, files, section, src)
		for key, d := range section.Funcs {
			for _, dir := range d.Directives {
				if !dir.Assume || len(dir.Conds) == 0 {
					continue
				}
				one := *d
				one.Directives = []marks.Directive{dir}
				if !slices.ContainsFunc(src.names.Assumed(pass.Pkg.Path(), key, &one), func(c marks.Cond) bool { return trusted[key+" "+c.ID()] }) {
					src.errs = append(src.errs, fmt.Errorf("%s: %s doesn't need the assumption %s", files.Fset.Position(dir.Pos), key, dir.Text))
				}
			}
		}
		fails = append(fails, checkAsserts(pass, c, fns, files, section, src)...)
	}

	if listNeeds {
		reportNeeds(pass, c, inferred, fns, src)
	} else if listAssumptions {
		for pos, msg := range assumed {
			pass.Reportf(pos, "assumption: %s", msg)
		}
		for _, f := range fns {
			fn := c.declared(f)
			if m := inferred.Func(fn); m != nil {
				for i, p := range m.Params {
					if p.Assumed {
						pass.Reportf(f.Pos(), "assumption: %s is local in %s", f.Params[i].Name(), fn.Name())
					}
				}
			}
		}
		for _, a := range assumes {
			pass.Reportf(a.pos, "assumption: %s", a.dir.Text)
		}
	} else {
		for _, e := range src.errs {
			pos := pass.Files[0].Package
			if e, ok := e.(*marks.Error); ok && within(pass, e.Pos) {
				pos = e.Pos
			}
			pass.Reportf(pos, "%s", e)
		}
		seen := map[string]bool{}
		slices.SortStableFunc(fails, func(a, b Failure) int { return cmp.Compare(a.Pos, b.Pos) })
		for _, f := range fails {
			if len(assumes.at(f.Pos)) > 0 {
				continue
			}
			if src.covered && strings.HasSuffix(pass.Fset.Position(f.Pos).Filename, "_test.go") {
				continue // tests aren't part of what the assumption files describe
			}
			msg := "local value is " + f.Msg
			if f.Full {
				msg = f.Msg
			}
			if k := fmt.Sprint(f.Pos, msg); !seen[k] {
				seen[k] = true
				pass.Reportf(f.Pos, "%s", msg)
			}
		}
	}

	exportFact(pass, src, inferred)
	return nil, nil
}

// checkClaims compares the marks that fn has in an assumption file with what the code
// supports.
func (n *Inferred) checkClaims(c *Checker, f *ssa.Function, fn *types.Func, claim *marks.Func) []Failure {
	have := n.Marks[fn]
	if claim == nil || have == nil {
		return nil
	}
	var fails []Failure
	for i, p := range claim.Params {
		if !p.Local || p.Assumed {
			continue
		}
		if !c.condsCover(p.If, have.Params[i].If) {
			fails = append(fails, Failure{Pos: f.Pos(), Full: true, Msg: fmt.Sprintf("the mark on %s in the assumption file needs \"if %s\"", f.Params[i].Name(), c.formatConds(have.Params[i].If, f.Params[i].Name(), f))})
		}
		if why, ok := n.Why[fn][i]; ok {
			fails = append(fails, Failure{Pos: why.Pos, Full: true, Msg: fmt.Sprintf("%s is marked local in the assumption file, but it is %s", f.Params[i].Name(), why.Msg)})
		}
		for j, r := range have.Results {
			if slices.Contains(r.From, i) && !claim.Results[j].Local && !slices.Contains(claim.Results[j].From, i) {
				fails = append(fails, Failure{Pos: f.Pos(), Full: true, Msg: fmt.Sprintf("result %d of %s can refer to %s, but the assumption file doesn't say so", j, fn.Name(), f.Params[i].Name())})
			}
			if c := claim.Results[j]; slices.Contains(r.Old, i) && slices.Contains(c.From, i) && !slices.Contains(c.Old, i) {
				fails = append(fails, arrowFailure(f, i, j, false))
			}
		}
	}
	return fails
}

// hasDirectives reports whether a function in p has a directive.
func hasDirectives(p *marks.Decls) bool {
	for _, d := range p.Funcs {
		if len(d.Directives) > 0 {
			return true
		}
	}
	return false
}

// paramName returns the name of a parameter of f, counting the receiver.
func paramName(f *types.Func, i int) string {
	if r := f.Signature().Recv(); r != nil {
		if i == 0 {
			return r.Name()
		}
		i--
	}
	return f.Signature().Params().At(i).Name()
}

func conversionFailure(c Conversion) Failure {
	return Failure{Pos: c.Pos, Full: true, Result: -1, Msg: fmt.Sprintf("%s doesn't keep the marks of %s: %s", c.Have.FullName(), c.Method.FullName(), c.Msg)}
}

func within(pass *analysis.Pass, pos token.Pos) bool {
	for _, f := range pass.Files {
		if f.FileStart <= pos && pos < f.FileEnd {
			return true
		}
	}
	return false
}

// unexportedImpls returns the methods of the package's interfaces that only the package
// can implement, which are the unexported ones, each with the methods that must keep its
// marks. The marks of the others are in the file, even if the interface is unexported,
// because a type assertion can find a type from another package.
func unexportedImpls(c *Checker, pkg *types.Package, fns []*ssa.Function) map[*types.Func][]*types.Func {
	impls := map[*types.Func][]*types.Func{}
	for _, name := range pkg.Scope().Names() {
		tn, ok := pkg.Scope().Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		if it, ok := tn.Type().Underlying().(*types.Interface); ok {
			for m := range it.ExplicitMethods() {
				if !m.Exported() {
					impls[m] = nil
				}
			}
		}
	}
	AddImpls(impls, fns)
	AddUnexportedImpls(impls, pkg)
	return impls
}

// AddUnexportedImpls adds to impls the methods of the types in pkg that implement an
// interface of pkg with an unexported method. Other packages can convert exported types to
// exported interfaces, and a type assertion can find any type.
func AddUnexportedImpls(impls map[*types.Func][]*types.Func, pkg *types.Package) {
	for _, i := range pkg.Scope().Names() {
		in, ok := pkg.Scope().Lookup(i).(*types.TypeName)
		if !ok || !types.IsInterface(in.Type()) || isGeneric(in.Type()) {
			continue
		}
		it := in.Type().Underlying().(*types.Interface)
		if !slices.ContainsFunc(slices.Collect(it.Methods()), func(m *types.Func) bool { return !m.Exported() }) {
			continue
		}
		for _, name := range pkg.Scope().Names() {
			tn, ok := pkg.Scope().Lookup(name).(*types.TypeName)
			if !ok || types.IsInterface(tn.Type()) || isGeneric(tn.Type()) {
				continue
			}
			for _, t := range []types.Type{tn.Type(), types.NewPointer(tn.Type())} {
				if types.Implements(t, it) {
					AddImpl(impls, t, in.Type())
				}
			}
		}
	}
}

func isGeneric(t types.Type) bool {
	n, ok := t.(*types.Named)
	return ok && n.TypeParams().Len() > 0
}

// AddImpls adds to impls the methods that must keep the marks of the methods in impls,
// because of a conversion in fns.
func AddImpls(impls map[*types.Func][]*types.Func, fns []*ssa.Function) {
	type pair struct{ t, i types.Type }
	seen := map[pair]bool{}
	var visit func(f *ssa.Function)
	visit = func(f *ssa.Function) {
		for _, b := range f.Blocks {
			for _, instr := range b.Instrs {
				var x, v ssa.Value
				switch i := instr.(type) {
				case *ssa.MakeInterface:
					x, v = i.X, i
				case *ssa.ChangeInterface:
					x, v = i.X, i
				default:
					continue
				}
				if p := (pair{x.Type(), v.Type()}); !seen[p] {
					seen[p] = true
					AddImpl(impls, p.t, p.i)
				}
			}
		}
		for _, g := range f.AnonFuncs {
			visit(g)
		}
	}
	for _, f := range fns {
		visit(f)
	}
	if len(fns) > 0 && fns[0].Pkg != nil {
		visit(fns[0].Pkg.Func("init"))
	}
}

// AddImpl adds to impls the methods of t that implement methods of the interface iface.
func AddImpl(impls map[*types.Func][]*types.Func, t, iface types.Type) {
	it, ok := iface.Underlying().(*types.Interface)
	if !ok {
		return
	}
	var mset *types.MethodSet
	for m := range it.Methods() {
		old, ok := impls[m.Origin()]
		if !ok {
			continue
		}
		if mset == nil {
			mset = types.NewMethodSet(t)
		}
		sel := mset.Lookup(m.Pkg(), m.Name())
		if sel == nil {
			continue
		}
		fn := sel.Obj().(*types.Func).Origin()
		if fn != m.Origin() && !slices.Contains(old, fn) {
			impls[m.Origin()] = append(old, fn)
		}
	}
}

// checkSection checks that the declarations in the assumption files match the package.
func checkSection(pass *analysis.Pass, files *marks.Files, section *marks.Decls, src *passSource) {
	report := func(d *marks.Decl, format string, args ...any) {
		src.errs = append(src.errs, fmt.Errorf("%s: %s", files.Fset.Position(d.Pos), fmt.Sprintf(format, args...)))
	}
	for key, d := range section.Funcs {
		o := src.own.Funcs[key]
		if o == nil {
			report(d, "%s has no function or method %s", pass.Pkg.Path(), key)
		} else if have, want := types.ExprString(d.Type), types.ExprString(o.Type); have != want {
			report(d, "%s is declared as %s, but the file has %s", key, want, have)
		}
	}
	for key, d := range section.Types {
		if src.own.Types[key] == nil {
			report(d, "%s has no type %s", pass.Pkg.Path(), key)
		}
	}
	for key, d := range section.Fields {
		if src.own.Fields[key] == nil {
			report(d, "%s has no field %s", pass.Pkg.Path(), key)
		}
	}
	// Resolve every directive, to find names that are wrong.
	for ident, obj := range pass.TypesInfo.Defs {
		_ = ident
		if f, ok := obj.(*types.Func); ok {
			src.Func(f)
		}
	}
}

func exportFact(pass *analysis.Pass, src *passSource, inferred *Inferred) {
	fact := &pkgFact{Funcs: map[string]*marks.Func{}, Types: map[string]*marks.Type{}, Fields: map[string]bool{}}
	section := src.files.Pkgs[pass.Pkg.Path()]
	add := func(f *types.Func) {
		key := marks.FuncKey(f)
		if section != nil && section.Funcs[key] != nil || key == "" {
			return
		}
		m := inferred.Func(f)
		if !m.Empty() && (ast.IsExported(f.Name()) || slices.ContainsFunc(m.Params, func(p marks.Param) bool { return len(p.If) > 0 })) {
			fact.Funcs[key] = m
		}
	}
	for _, obj := range pass.TypesInfo.Defs {
		if f, ok := obj.(*types.Func); ok {
			add(f)
		}
	}
	for key, d := range src.own.Types {
		if tn, ok := pass.Pkg.Scope().Lookup(key).(*types.TypeName); ok && len(d.Directives) > 0 {
			fact.Types[key] = src.Type(tn)
		}
	}
	for key, d := range src.own.Fields {
		if marks.GlobalField(d.Directives) {
			fact.Fields[key] = true
		}
	}
	if len(fact.Funcs)+len(fact.Types)+len(fact.Fields) > 0 {
		pass.ExportPackageFact(fact)
	}
}

// An assume is an assume directive on a statement.
type assume struct {
	dir      marks.Directive
	pos, end token.Pos // of the statement
}

type assumeList []assume

func (l assumeList) at(pos token.Pos) []marks.Directive {
	var r []marks.Directive
	for _, a := range l {
		if a.pos <= pos && pos < a.end {
			r = append(r, a.dir)
		}
	}
	return r
}

// findAssumes finds the assume directives on statements. Each covers only the statement
// below it (T3.2).
func findAssumes(pass *analysis.Pass) assumeList {
	var r assumeList
	for _, f := range pass.Files {
		byLine := map[int][]marks.Directive{} // by the line of the statement
		for _, g := range f.Comments {
			ds, _ := marks.Parse(false, g)
			for _, d := range ds {
				if d.Assume {
					line := pass.Fset.Position(g.End()).Line + 1
					byLine[line] = append(byLine[line], d)
				}
			}
		}
		if len(byLine) == 0 {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if s, ok := n.(ast.Stmt); ok {
				line := pass.Fset.Position(s.Pos()).Line
				for _, d := range byLine[line] {
					r = append(r, assume{d, s.Pos(), s.End()})
				}
				delete(byLine, line)
			}
			return true
		})
	}
	return r
}
