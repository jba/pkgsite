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
//	//assume src.(WriterTo)
//	func copyBuffer(dst Writer, src Reader, buf []byte) (written int64, err error)
//
// It names the assertion by its text, and not by its line, so that the file needs a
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

// trusts reports whether ta gives its operand a method that has marks, and the result is
// used.
func (c *Checker) trusts(ta *ssa.TypeAssert) bool {
	to, ok := ta.AssertedType.Underlying().(*types.Interface)
	if !ok || isTypeParam(ta.AssertedType) {
		return false
	}
	from := map[*types.Func]bool{}
	if i, ok := ta.X.Type().Underlying().(*types.Interface); ok {
		for m := range i.Methods() {
			from[m.Origin()] = true // its marks have been checked already (T8)
		}
	}
	marked := false
	for m := range to.Methods() {
		marked = marked || !from[m.Origin()] && !c.src.Func(m.Origin()).Empty()
	}
	return marked && used(ta)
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

// AssertTexts returns the text of each type assertion in files, by the position that it
// has in SSA form.
func AssertTexts(files []*ast.File) map[token.Pos]string {
	texts := map[token.Pos]string{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.TypeAssertExpr:
				if n.Type != nil {
					texts[n.Lparen] = types.ExprString(n)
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
						texts[s.Case] = types.ExprString(&ast.TypeAssertExpr{X: x, Type: s.List[0]})
					}
				}
			}
			return true
		})
	}
	return texts
}

// checkAsserts compares the type assertions that the checker trusts with the assumptions
// in the file.
func checkAsserts(pass *analysis.Pass, c *Checker, fns []*ssa.Function, files *marks.Files, section *marks.Decls, src *passSource) []Failure {
	texts := AssertTexts(pass.Files)
	var fails []Failure
	found := map[string]bool{} // key of the function, a space, and the assertion
	for _, f := range fns {
		fn := c.declared(f)
		if fn == nil {
			continue
		}
		key := marks.FuncKey(fn)
		for _, ta := range c.Trusted(f) {
			text := texts[ta.Pos()]
			found[key+" "+text] = true
			d := section.Funcs[key]
			if d == nil || !slices.ContainsFunc(d.Directives, func(d marks.Directive) bool { return d.Asserted == text }) {
				fails = append(fails, Failure{Pos: ta.Pos(), Full: true, Result: -1, Msg: fmt.Sprintf(
					"%s trusts the marks of %s, so the assumption file must have //assume %s above %s", text, typeString(ta.AssertedType), text, key)})
			}
		}
	}
	for key, d := range section.Funcs {
		for _, dir := range d.Directives {
			if dir.Asserted != "" && !found[key+" "+dir.Asserted] {
				src.errs = append(src.errs, fmt.Errorf("%s: %s has no assertion %s that needs an assumption",
					files.Fset.Position(dir.Pos), key, strings.TrimSpace(dir.Asserted)))
			}
		}
	}
	return fails
}
