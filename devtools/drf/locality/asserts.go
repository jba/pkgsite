// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ssa"
)

// When code asserts that the dynamic type of a value implements an interface, nothing
// has checked that the type's methods keep the marks of the interface (T4). In a package
// that is in an assumption file, the checker trusts the marks, and each such assertion
// must be in the file, as in
//
//	//assume src.(WriterTo) ==> (@local src).WriteTo(@local)
//	func copyBuffer(dst Writer, src Reader, buf []byte) (written int64, err error)
//
// This says that if src is a WriterTo, then its method keeps these marks. They are the
// marks of the methods of WriterTo that the static type of src doesn't have, in the form
// that needs.go describes. Relations and marks on results are in parentheses:
//
//	//assume w.(ResponseWriter) ==> (@local w).Write(@local), (local w <==> w.Header())
//	//assume v.(Valuer) ==> (@local @readonly v).Value(), (readonly v.Value().@ret0)
//
// A result that the interface says nothing about is global, but the type found by the
// assertion could have a method whose result is local. So that is an assumption too, even if
// the interface has no marks:
//
//	//assume x.(getter) ==> (global x.Get())
//
// The marks repeat what the interface says, so the checker reports them if they differ.
//
// The directive names the assertion by its text, and not by its line, so that the file needs a
// change only if the assertion itself changes. A case in a type switch counts as an
// assertion: "case error" in "switch v := v.(type)" is v.(error). If a function has the
// same assertion twice, one directive covers both.

// Trusted returns the type assertions in f, a declared function, that need an assumption.
// A condition can make an assumption unnecessary.
func (c *Checker) Trusted(f *ssa.Function) []*ssa.TypeAssert {
	var m *marks.Func
	if fn := c.declared(f); fn != nil {
		m = c.src.Func(fn)
	}
	return slices.DeleteFunc(c.trusted(f), func(ta *ssa.TypeAssert) bool { return c.metInFunc(f, m, ta) })
}

func (c *Checker) trusted(f *ssa.Function) []*ssa.TypeAssert {
	var r []*ssa.TypeAssert
	for _, b := range f.Blocks {
		for _, instr := range b.Instrs {
			if ta, ok := instr.(*ssa.TypeAssert); ok && c.trusts(ta) {
				r = append(r, ta)
			}
		}
	}
	for _, g := range f.AnonFuncs {
		r = append(r, c.trusted(g)...)
	}
	return r
}

// trusts reports whether ta gives its operand a method about which the checker assumes
// something, and the result is used.
func (c *Checker) trusts(ta *ssa.TypeAssert) bool {
	if !types.IsInterface(ta.AssertedType) || isTypeParam(ta.AssertedType) {
		return false
	}
	none := func(*types.Func) []marks.Directive { return nil }
	return c.promise(ta, "x", c.src.Func, none) != "" && used(ta)
}

// used reports whether the value that ta gives is used for more than a comparison.
func used(ta *ssa.TypeAssert) bool {
	uses := func(v ssa.Value) bool {
		return slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool {
			switch r.(type) {
			case *ssa.BinOp, *ssa.DebugRef:
				return false
			}
			return true
		})
	}
	if !ta.CommaOk {
		return uses(ta)
	}
	return slices.ContainsFunc(*ta.Referrers(), func(r ssa.Instruction) bool {
		e, ok := r.(*ssa.Extract)
		return ok && e.Index == 0 && uses(e)
	})
}

// passedOn reports whether the value that ta gives is used for more than calling its
// methods. Then other code relies on the marks of the interface.
func passedOn(ta *ssa.TypeAssert) bool {
	return otherUse(ta, func(*ssa.CallCommon) bool { return true })
}

// onlyCalled reports whether the value that ta gives is used only to call methods that
// keep their receiver local, and whose results can't refer to it.
func (c *Checker) onlyCalled(ta *ssa.TypeAssert) bool {
	return !otherUse(ta, func(call *ssa.CallCommon) bool {
		m := c.invokeMarks(call, nil)
		return m != nil && m.Params[0].Local &&
			!slices.ContainsFunc(m.Results, func(r marks.Result) bool { return r.Local || slices.Contains(r.From, 0) })
	})
}

// otherUse reports whether the value that ta gives is used for more than comparisons, other
// assertions and method calls for which ok is true.
func otherUse(ta *ssa.TypeAssert, okCall func(*ssa.CallCommon) bool) bool {
	seen := map[ssa.Value]bool{}
	var passed func(v ssa.Value) bool
	passed = func(v ssa.Value) bool {
		if seen[v] {
			return false
		}
		seen[v] = true
		return slices.ContainsFunc(*v.Referrers(), func(r ssa.Instruction) bool {
			switch r := r.(type) {
			case *ssa.BinOp, *ssa.DebugRef, *ssa.TypeAssert:
				return false
			case *ssa.Extract:
				return r.Index == 0 && passed(r)
			case *ssa.Phi:
				return passed(r)
			case ssa.CallInstruction:
				if _, ok := r.(*ssa.Go); ok {
					return true
				}
				c := r.Common()
				return !c.IsInvoke() || slices.Contains(c.Args, v) || !okCall(c)
			}
			return true
		})
	}
	return passed(ta)
}

// checkPassedOn reports the type assertions in f, a function in a package with directives,
// whose result goes to code that relies on the marks of the interface.
func (c *Checker) checkPassedOn(f *ssa.Function) []Failure {
	var fails []Failure
	for _, ta := range c.Trusted(f) {
		if passedOn(ta) && len(c.AssumeAt(ta.Pos())) == 0 {
			fails = append(fails, Failure{Pos: ta.Pos(), Full: true, Result: -1, Msg: fmt.Sprintf(
				"nothing shows that the methods of this %s keep its marks, so it needs an assume", typeString(ta.AssertedType))})
		}
	}
	return fails
}

// AssertExprs returns the syntax of each type assertion in files, by the position that it
// has in SSA form.
func AssertExprs(files []*ast.File) map[token.Pos]*ast.TypeAssertExpr {
	exprs := map[token.Pos]*ast.TypeAssertExpr{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.TypeAssertExpr:
				if n.Type != nil {
					exprs[n.Lparen] = n
				}
			case *ast.TypeSwitchStmt:
				var x ast.Expr
				switch a := n.Assign.(type) {
				case *ast.ExprStmt:
					x = a.X
				case *ast.AssignStmt:
					x = a.Rhs[0]
				}
				x = ast.Unparen(x).(*ast.TypeAssertExpr).X
				for _, s := range n.Body.List {
					if s := s.(*ast.CaseClause); len(s.List) == 1 {
						exprs[s.Case] = &ast.TypeAssertExpr{X: x, Type: s.List[0]}
					}
				}
			}
			return true
		})
	}
	return exprs
}

// Promise returns the marks that ta trusts, as they are written in an assume directive after
// the arrow. The source of ta is e. MethodMarks and directives return what the source or an
// assumption file says about a method of an interface.
func (c *Checker) Promise(ta *ssa.TypeAssert, e *ast.TypeAssertExpr, methodMarks func(*types.Func) *marks.Func, directives func(*types.Func) []marks.Directive) string {
	recv := types.ExprString(ast.Unparen(e.X))
	switch ast.Unparen(e.X).(type) {
	case *ast.StarExpr, *ast.UnaryExpr, *ast.BinaryExpr:
		recv = "(" + recv + ")"
	}
	return c.promise(ta, recv, methodMarks, directives)
}

// methodItems returns the marks of the method m, called on recv, for an assume directive.
func (c *Checker) methodItems(m *types.Func, recv string, fm *marks.Func, ds []marks.Directive) []string {
	if fm == nil {
		fm = marks.NewFunc(m.Signature())
	}
	t := &target{text: recv + "." + m.Name(), recv: recv, name: m.Name(), sig: m.Signature(), method: true}
	call, relations := c.callText(t, fm, otherModes(m, ds))
	var items []string
	if call != "" {
		items = append(items, call)
	}
	for _, r := range relations {
		items = append(items, "("+r+")")
	}
	return items
}

// alreadyChecked reports whether the static type of x has the method m, or one with the same
// name and the same marks for locality. Then the marks of m have been checked already (T8).
func (c *Checker) alreadyChecked(x types.Type, m *types.Func) bool {
	i, ok := x.Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for o := range i.Methods() {
		if o.Id() == m.Id() {
			o = o.Origin()
			return o == m || slices.Equal(c.methodItems(o, "x", c.src.Func(o), nil), c.methodItems(m, "x", c.src.Func(m), nil))
		}
	}
	return false
}

func (c *Checker) promise(ta *ssa.TypeAssert, recv string, methodMarks func(*types.Func) *marks.Func, directives func(*types.Func) []marks.Directive) string {
	itemsOf := func(m *types.Func) []string { return c.methodItems(m, recv, methodMarks(m), directives(m)) }
	from := map[string]*types.Func{} // by ID
	if i, ok := ta.X.Type().Underlying().(*types.Interface); ok {
		for m := range i.Methods() {
			from[m.Id()] = m.Origin()
		}
	}
	var items []string
	for m := range ta.AssertedType.Underlying().(*types.Interface).Methods() {
		m = m.Origin()
		old := from[m.Id()]
		if old == m {
			continue // its marks have been checked already (T8)
		}
		is := itemsOf(m)
		// The static type can have the method from another interface with the same marks.
		if old == nil || !slices.Equal(is, itemsOf(old)) {
			items = append(items, is...)
		}
	}
	return strings.Join(items, ", ")
}

// otherModes returns the modes that the directives of a method give, except for the locality
// of a parameter. A parameter without local is global.
func otherModes(f *types.Func, ds []marks.Directive) *modesOf {
	r := &modesOf{map[int][]string{}, map[int][]string{}}
	add := func(m map[int][]string, i int, mode string) {
		if !slices.Contains(m[i], mode) {
			m[i] = append(m[i], mode)
		}
	}
	for _, d := range ds {
		if d.Assume || len(d.Conds) > 0 {
			continue
		}
		for _, name := range d.Names {
			param, result, ok := marks.FindName(f.Signature(), name)
			if !ok {
				continue
			}
			for _, mode := range d.Modes {
				if result >= 0 {
					add(r.results, result, mode)
				} else if mode != "local" && mode != "global" {
					add(r.params, param, mode)
				}
			}
		}
	}
	return r
}

// checkAsserts compares the type assertions that the checker trusts with the assumptions
// in the file.
func checkAsserts(pass *analysis.Pass, c *Checker, fns []*ssa.Function, files *marks.Files, section *marks.Decls, src *passSource) []Failure {
	exprs := AssertExprs(pass.Files)
	var fails []Failure
	type assertion struct{ key, text string } // key is that of the function
	found := map[assertion][]string{}         // the promises
	for _, f := range fns {
		fn := c.declared(f)
		if fn == nil {
			continue
		}
		key := marks.FuncKey(fn)
		for _, ta := range c.Trusted(f) {
			text := types.ExprString(exprs[ta.Pos()])
			promise := c.Promise(ta, exprs[ta.Pos()], src.promised(c), src.directives)
			found[assertion{key, text}] = append(found[assertion{key, text}], promise)
			d := section.Funcs[key]
			if d == nil || !slices.ContainsFunc(d.Directives, func(d marks.Directive) bool { return d.Asserted == text && d.Promise == promise }) {
				fails = append(fails, Failure{Pos: ta.Pos(), Full: true, Result: -1, Msg: fmt.Sprintf(
					"%s trusts the marks of %s, so the assumption file must have //assume %s above %s", text, typeString(ta.AssertedType), AssumeText(text, promise), key)})
			}
		}
	}
	for key, d := range section.Funcs {
		for _, dir := range d.Directives {
			if dir.Asserted == "" {
				continue
			}
			promises := found[assertion{key, dir.Asserted}]
			if len(promises) == 0 {
				src.errs = append(src.errs, fmt.Errorf("%s: %s has no assertion %s that needs an assumption",
					files.Fset.Position(dir.Pos), key, dir.Asserted))
			} else if !slices.Contains(promises, dir.Promise) {
				src.errs = append(src.errs, fmt.Errorf("%s: the assumption about %s in %s doesn't match the marks of the interface",
					files.Fset.Position(dir.Pos), dir.Asserted, key))
			}
		}
	}
	return fails
}

// AssumeText returns the text of an assume directive about a type assertion, after the word
// assume.
func AssumeText(assertion, promise string) string {
	if promise == "" {
		return assertion
	}
	return assertion + " ==> " + promise
}

// checkPromises checks the directives about type assertions in f, a function in a package
// with directives.
func (c *Checker) checkPromises(f *ssa.Function, exprs map[token.Pos]*ast.TypeAssertExpr, src *passSource) {
	for _, ta := range c.Trusted(f) {
		e := exprs[ta.Pos()]
		if e == nil {
			continue
		}
		text := types.ExprString(e)
		for _, dir := range c.AssumeAt(ta.Pos()) {
			if dir.Asserted != text {
				continue
			}
			if promise := c.Promise(ta, e, src.promised(c), src.directives); dir.Promise != promise {
				src.errs = append(src.errs, &marks.Error{Pos: dir.Pos, Msg: fmt.Sprintf(
					"this must be //drf:assume %s, from the marks of %s", AssumeText(text, promise), typeString(ta.AssertedType))})
			}
		}
	}
}

// promised returns a function that finds what the source or the assumption files say about
// the methods of interfaces.
func (s *passSource) promised(c *Checker) func(*types.Func) *marks.Func {
	return func(f *types.Func) *marks.Func {
		if m := s.Func(f); m != nil {
			return m
		}
		return c.src.Func(f)
	}
}

func (s *passSource) directives(f *types.Func) []marks.Directive {
	if d, _ := s.names.Decl(marks.PkgPath(f), marks.FuncKey(f)); d != nil {
		return d.Directives
	}
	return nil
}
