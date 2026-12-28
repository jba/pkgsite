// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"cmp"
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

// A function that calls a method of an interface relies on the marks of that method. If a
// parameter r of WriteTo is local, and the body has the call w.Write(r.b), then the method
// Write must keep its argument local. Nothing in WriteTo shows that. It is checked where a
// value is converted to the type of w.
//
// This file finds the marks that a function relies on in this way, to show them to a
// reader. It writes them like assume directives:
//
//	//drf:assume w.Write(@local)
//	//drf:assume (@local w).Write(_)
//	//drf:assume local n <==> n.Parent()
//
// The first two say that the argument is local, or the receiver. An argument that doesn't
// matter is _. The third says that n is local except that the result may refer to it. With
// ==> the result is also new. If a method has several results, they are x.M().err, or
// x.M().@ret1 if they have no names.
//
// A call of a function whose type has a name and marks, such as http.HandlerFunc, counts
// too.
//
// To find out what a function relies on, we take away one mark of one method at a time and
// check the function again.

// A callSite is a call of an interface method, or a use of one as a value.
type callSite any // *ssa.CallCommon or *ssa.MakeClosure

// adjusted returns the marks to use at a call site, given the marks of the method.
func (c *Checker) adjusted(site callSite, m *marks.Func) *marks.Func {
	if c.adjust != nil && m != nil {
		return c.adjust(site, m)
	}
	return m
}

// A target is a method or function that a function calls, as it is written in the code.
// The calls of w.Write in a function are one target.
type target struct {
	text   string // such as w.Write
	recv   string // such as w, or empty for a function
	name   string // such as Write
	fn     *types.Func
	sig    *types.Signature
	sites  []callSite
	marks  *marks.Func
	method bool // whether marks have a receiver
}

// needs returns the marks of other methods that the marks m of f rely on, as the text of
// assume directives, without the drf prefix. Texts holds the calls in the source, from
// callTexts.
func (c *Checker) needs(f *ssa.Function, m *marks.Func, texts map[token.Pos]ast.Expr) []string {
	targets := c.targets(f, texts)
	if len(targets) == 0 {
		return nil
	}
	defer func() { c.adjust = nil }()
	check := func() map[string]bool {
		fails := map[string]bool{}
		for _, fl := range c.CheckFunc(f, m) {
			fails[fmt.Sprint(fl.Pos, fl.Result, fl.Msg, len(fl.Conds))] = true
		}
		return fails
	}
	c.adjust = nil
	base := check()
	var lines []string
	for _, t := range targets {
		// needed reports whether f relies on the marks that change removes.
		needed := func(change func(*marks.Func)) bool {
			c.adjust = func(site callSite, m *marks.Func) *marks.Func {
				if !slices.Contains(t.sites, site) {
					return m
				}
				m = m.Clone()
				change(m)
				return m
			}
			for k := range check() {
				if !base[k] {
					return true
				}
			}
			return false
		}
		for _, l := range c.targetNeeds(t, needed) {
			if !slices.Contains(lines, l) {
				lines = append(lines, l)
			}
		}
	}
	return lines
}

// targetNeeds returns the text for the marks of t that are needed.
func (c *Checker) targetNeeds(t *target, needed func(func(*marks.Func)) bool) []string {
	m := &marks.Func{Params: make([]marks.Param, len(t.marks.Params)), Results: make([]marks.Result, len(t.marks.Results))}
	for i, p := range t.marks.Params {
		if !p.Local || !needed(func(m *marks.Func) { m.Params[i].Local, m.Params[i].If = false, nil }) {
			continue
		}
		m.Params[i].Local = true
		for j, r := range t.marks.Results {
			if !slices.Contains(r.From, i) {
				continue
			}
			m.AddFrom(j, i)
			if !isNew(r) || !needed(func(m *marks.Func) { m.Results[j].Old = slices.Clone(m.Results[j].From) }) {
				m.AddOld(j, i)
			}
		}
	}
	var lines []string
	call, relations := c.callText(t, m, nil)
	if call != "" {
		lines = append(lines, "assume "+call)
	}
	for _, r := range relations {
		lines = append(lines, "assume "+r)
	}
	return lines
}

// A modesOf gives the modes of a method that aren't about locality, by the index of the
// parameter or the result.
type modesOf struct {
	params, results map[int][]string
}

// callText returns the marks m of a method or function in the form of a call, such as
// (@local w).Write(@local), and in the form of relations about its results, such as
// local n <==> n.Parent(). The call is empty if it would have no marks. If other isn't nil,
// the relations also have the other modes, and list each result that is global because
// nothing says otherwise, as in global x.Get().
func (c *Checker) callText(t *target, m *marks.Func, other *modesOf) (call string, relations []string) {
	all := other != nil
	if !all {
		other = new(modesOf)
	}
	off := 0
	if t.method {
		off = 1
	}
	recv := t.recv
	args := slices.Repeat([]string{"_"}, len(m.Params)-off)
	result := func(args []string, j int) string {
		s := t.text + "(" + strings.Join(args, ", ") + ")"
		if len(m.Results) > 1 {
			s += "." + marks.ResultName(t.sig, j)
		}
		return s
	}
	for i, p := range m.Params {
		related := false
		for j, r := range m.Results {
			// Results that are always global, such as errors, can't refer to p.
			if !p.Local || !slices.Contains(r.From, i) || c.kind(t.sig.Results().At(j).Type()) != reference {
				continue
			}
			related = true
			arrow := "==>"
			if slices.Contains(r.Old, i) {
				arrow = "<==>"
			}
			who := t.recv
			as := slices.Repeat([]string{"_"}, len(args))
			if i >= off {
				who = "@arg" + fmt.Sprint(i-off)
				if len(args) == 1 {
					who = "@arg"
				}
				as[i-off] = who
			}
			relations = append(relations, fmt.Sprintf("local %s %s %s", who, arrow, result(as, j)))
		}
		modes := other.params[i]
		if p.Local && !related {
			modes = slices.Concat([]string{"local"}, modes)
		}
		if len(modes) == 0 {
			continue
		}
		s := "@" + strings.Join(modes, " @")
		if i < off {
			recv = "(" + s + " " + recv + ")"
		} else {
			args[i-off] = s
		}
		call = "yes"
	}
	if call != "" {
		text := t.text
		if t.method {
			text = recv + "." + t.name
		}
		call = text + "(" + strings.Join(args, ", ") + ")"
	}
	for j, r := range m.Results {
		modes := other.results[j]
		if all && !r.Local && len(r.From) == 0 && !slices.Contains(modes, "global") && c.kind(t.sig.Results().At(j).Type()) == reference {
			modes = slices.Concat([]string{"global"}, modes)
		}
		if len(modes) > 0 {
			relations = append(relations, strings.Join(modes, " ")+" "+result(slices.Repeat([]string{"_"}, len(args)), j))
		}
	}
	return call, relations
}

// targets returns the targets in f and the function literals in it, in the order of the
// code.
func (c *Checker) targets(f *ssa.Function, texts map[token.Pos]ast.Expr) []*target {
	type key struct {
		text string
		fn   *types.Func
	}
	byKey := map[key]*target{}
	first := map[*target]token.Pos{}
	add := func(site callSite, pos token.Pos, fn *types.Func, sig *types.Signature, m *marks.Func) {
		e := texts[pos]
		if e == nil || !slices.ContainsFunc(m.Params, func(p marks.Param) bool { return p.Local }) {
			return
		}
		k := key{types.ExprString(e), fn}
		t := byKey[k]
		if t == nil {
			t = &target{text: k.text, fn: fn, sig: sig, marks: m, method: fn != nil}
			if s, ok := e.(*ast.SelectorExpr); ok {
				t.recv, t.name = types.ExprString(s.X), s.Sel.Name
			}
			byKey[k] = t
			first[t] = pos
		}
		first[t] = min(first[t], pos)
		t.sites = append(t.sites, site)
	}
	var visit func(f *ssa.Function)
	visit = func(f *ssa.Function) {
		for _, b := range f.Blocks {
			for _, instr := range b.Instrs {
				switch i := instr.(type) {
				case ssa.CallInstruction:
					call := i.Common()
					if call.IsInvoke() {
						if m := c.invokeMarks(call, nil); m != nil {
							add(call, call.Pos(), call.Method, call.Method.Signature(), m)
						}
					} else if m := c.namedMarks(call.Value); m != nil {
						add(call, call.Pos(), nil, call.Signature(), m)
					}
				case *ssa.MakeClosure:
					// A method value such as w.Write.
					if fn := c.interfaceMethod(i); fn != nil {
						if m := c.src.Func(fn); m != nil {
							add(i, i.Pos(), fn, fn.Signature(), m)
						}
					}
				}
			}
		}
		for _, g := range f.AnonFuncs {
			visit(g)
		}
	}
	visit(f)
	var ts []*target
	for _, t := range byKey {
		ts = append(ts, t)
	}
	slices.SortFunc(ts, func(a, b *target) int {
		return cmp.Or(cmp.Compare(first[a], first[b]), strings.Compare(a.text, b.text))
	})
	return ts
}

// interfaceMethod returns the method if mc is a method value of an interface.
func (c *Checker) interfaceMethod(mc *ssa.MakeClosure) *types.Func {
	f := mc.Fn.(*ssa.Function)
	if f.Parent() != nil {
		return nil
	}
	fn := c.declared(f)
	if fn == nil || fn.Signature().Recv() == nil || !types.IsInterface(fn.Signature().Recv().Type()) {
		return nil
	}
	return fn
}

// namedMarks returns the marks that v has because its type has a name.
func (c *Checker) namedMarks(v ssa.Value) *marks.Func {
	if m := c.typeMarks(v.Type()); m != nil {
		return m
	}
	return c.typeMarks(strip(v).Type())
}

// callTexts returns the function of each call in files, by the position that the call has
// in SSA form, and each selector, by the position of a method value.
func callTexts(files []*ast.File) map[token.Pos]ast.Expr {
	texts := map[token.Pos]ast.Expr{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				texts[n.Lparen] = ast.Unparen(n.Fun)
			case *ast.SelectorExpr:
				texts[n.Sel.Pos()] = n
			}
			return true
		})
	}
	return texts
}

// NeedsCategory is the category of the diagnostics that the flag -needs asks for.
const NeedsCategory = "needs"

// reportNeeds reports what the marks of each function rely on. It looks only at functions
// that have marks in a directive or in an assumption file.
func reportNeeds(pass *analysis.Pass, c *Checker, inferred *Inferred, fns []*ssa.Function, src *passSource) {
	texts := callTexts(pass.Files)
	c.trustUsed = nil
	for _, f := range fns {
		fn := c.declared(f)
		if fn == nil || len(f.Blocks) == 0 {
			continue
		}
		claim := src.Func(fn)
		if claim == nil || !slices.ContainsFunc(claim.Params, func(p marks.Param) bool { return p.Local && !p.Assumed }) {
			continue
		}
		for _, l := range c.needs(f, inferred.Func(fn), texts) {
			pass.Report(analysis.Diagnostic{Pos: f.Pos(), Category: NeedsCategory, Message: l})
		}
	}
}
