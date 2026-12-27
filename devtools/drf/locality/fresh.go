// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"go/token"
	"go/types"
	"maps"
	"slices"

	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/ssa"
)

// This file decides between the two arrows (T19):
//
//	//local x ==> @ret
//	//local x <==> @ret
//
// The first says that the result is new: its own memory was made during the call, and
// nothing else refers to that. It can hold x. The second allows any result, including x, a
// part of x, or something global.
//
// A struct or an array is a copy, so it is new unless all of it is a copy of a part of x.
// An interface is as new as the value in it.

// pointerLike reports whether a value of type t is a reference to memory that a caller can
// store in. If a result of such a type is new, then the caller can store a local value in
// it. That isn't so for an interface: the value in it might be a struct that refers to
// other memory.
func pointerLike(t types.Type) bool {
	if isTypeParam(t) {
		return isReference(t) // such as S ~[]E
	}
	switch t := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan:
		return true
	case *types.Basic:
		return t.Kind() == types.UnsafePointer
	}
	return false
}

func isAggregate(t types.Type) bool {
	if isTypeParam(t) {
		return false
	}
	switch t.Underlying().(type) {
	case *types.Struct, *types.Array:
		return true
	}
	return false
}

// isNew reports whether the marks say that the result is new.
func isNew(r marks.Result) bool {
	return !r.Local && len(r.Old) == 0 && (r.Unique || r.New || len(r.From) > 0)
}

// canPointInto reports whether a value of type t can refer to an object that has the type
// obj, or to a part of it. It is true if we can't tell.
func canPointInto(t, obj types.Type) bool {
	p, ok := t.Underlying().(*types.Pointer)
	if !ok || obj == nil || isTypeParam(t) {
		return true
	}
	var contains func(obj types.Type) bool
	contains = func(obj types.Type) bool {
		if types.Identical(obj, p.Elem()) || isTypeParam(obj) {
			return true
		}
		switch u := obj.Underlying().(type) {
		case *types.Struct:
			for f := range u.Fields() {
				if contains(f.Type()) {
					return true
				}
			}
		case *types.Array:
			return contains(u.Elem())
		}
		return false
	}
	return contains(obj)
}

// An origin finds out where a result comes from.
type origin struct {
	a *flow
	// bad holds the objects that other code can refer to when the function returns.
	bad objset
	// partsOf returns the parameters that a result of a function may be a part of.
	partsOf func(*types.Func, int, marks.Result) []int
	seen    map[ssa.Value]bool

	old  bool // the value might not be new
	part bool // the value might be the local value that a follows, or a part of it
}

// visit looks at v, one of the values that the result may be.
func (o *origin) visit(v ssa.Value) {
	if o.seen[v] {
		return
	}
	o.seen[v] = true
	if o.a.c.kind(v.Type()) == pure {
		return
	}
	switch x := v.(type) {
	case *ssa.Const:
		return // nil, or the zero value
	case *ssa.Phi:
		for _, e := range x.Edges {
			o.visit(e)
		}
		return
	case *ssa.ChangeType:
		o.visit(x.X)
		return
	case *ssa.ChangeInterface:
		o.visit(x.X)
		return
	case *ssa.MakeInterface:
		o.visit(x.X)
		return
	}
	s := o.a.value(v)
	if pointerLike(v.Type()) {
		if x := asserted(v); x != nil {
			// The pointer in a new interface value is new.
			q := &origin{a: o.a, bad: o.bad, partsOf: o.partsOf, seen: maps.Clone(o.seen)}
			if q.visit(x); !q.old {
				return
			}
		}
		o.objects(s)
		return
	}
	switch x := v.(type) {
	case *ssa.MakeClosure:
		o.objects(s)
	case *ssa.TypeAssert:
		o.visit(x.X)
	case *ssa.Call:
		o.call(x, 0)
	case *ssa.Extract:
		switch t := x.Tuple.(type) {
		case *ssa.Call:
			o.call(t, x.Index)
		case *ssa.TypeAssert:
			o.visit(t.X)
		default:
			o.other(s)
		}
	case *ssa.UnOp:
		if al, ok := x.X.(*ssa.Alloc); ok && x.Op == token.MUL {
			vals, all := stores(al)
			if all || isAggregate(v.Type()) {
				for _, val := range vals {
					o.visit(val)
				}
				return
			}
		}
		o.other(s)
	default:
		o.other(s)
	}
}

// asserted returns the operand of the type assertion that v is the result of, or nil.
func asserted(v ssa.Value) ssa.Value {
	if x, ok := v.(*ssa.Extract); ok {
		v = x.Tuple
	}
	if ta, ok := v.(*ssa.TypeAssert); ok {
		return ta.X
	}
	return nil
}

func (o *origin) other(s objset) {
	o.old = true
	if s.has(root) || s.has(deep) {
		o.part = true
	}
}

// objects looks at a value that refers directly to the objects in s.
func (o *origin) objects(s objset) {
	for i := range s.all {
		if i < firstSite || o.a.objects[i].param > 0 || o.bad.has(i) {
			o.old = true
		}
	}
	if s.has(root) || s.has(deep) {
		o.part = true
	}
}

// call looks at result j of a call.
func (o *origin) call(c *ssa.Call, j int) {
	a := o.a
	if b, ok := c.Call.Value.(*ssa.Builtin); ok && !c.Call.IsInvoke() {
		if b.Name() == "ssa:wrapnilchk" {
			o.visit(c.Call.Args[0])
			return
		}
		o.other(a.value(c))
		return
	}
	args := c.Call.Args
	if c.Call.IsInvoke() {
		args = slices.Concat([]ssa.Value{c.Call.Value}, args)
	}
	for _, f := range a.callees(&c.Call) {
		if f.lit != nil {
			for _, b := range f.lit.Blocks {
				if ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok {
					o.visit(ret.Results[j])
				}
			}
			continue
		}
		var res marks.Result
		if f.marks != nil && j < len(f.marks.Results) {
			res = f.marks.Results[j]
		}
		parts := o.partsOf(f.fn, j, res)
		if isNew(res) && len(parts) == 0 {
			if i, ok := a.sites[callResult{c, j}]; ok && o.bad.has(i) {
				o.old = true
			}
			continue
		}
		o.old = true
		var sets []objset
		if f.bound {
			sets = append(sets, f.recv)
		}
		for _, arg := range args {
			sets = append(sets, a.value(arg))
		}
		for i, s := range sets {
			if res.Local || slices.Contains(parts, i) {
				if r := a.reach(s); r.has(root) || r.has(deep) {
					o.part = true
				}
			}
		}
	}
}

// stores returns the values that are stored in the variable al as a whole. It returns false
// if something else might also set the variable.
func stores(al *ssa.Alloc) (vals []ssa.Value, all bool) {
	all = true
	var visit func(addr ssa.Value)
	visit = func(addr ssa.Value) {
		for _, ref := range *addr.Referrers() {
			switch ref := ref.(type) {
			case *ssa.Store:
				if ref.Addr == addr {
					vals = append(vals, ref.Val)
				} else {
					all = false
				}
			case *ssa.UnOp, *ssa.DebugRef:
			case *ssa.MakeClosure:
				for i, b := range ref.Bindings {
					if b != addr {
						continue
					}
					if f := ref.Fn.(*ssa.Function); f.Parent() != nil {
						visit(f.FreeVars[i])
					} else {
						all = false
					}
				}
			default:
				all = false
			}
		}
	}
	visit(al)
	return vals, all
}

// returns calls f for each return statement of the function.
func returns(fn *ssa.Function, f func(*ssa.Return)) {
	for _, b := range fn.Blocks {
		if r, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok {
			f(r)
		}
	}
}

// notNew returns, for each result of f, whether it might not be new. It is false for the
// results that need says not to look at, and for structs, for which only parts matters.
func (c *Checker) notNew(f *ssa.Function, need func(j int) bool) []bool {
	n := f.Signature.Results().Len()
	r := make([]bool, n)
	var js []int
	allowed := make([]bool, n)
	for j := range n {
		allowed[j] = true
		if need(j) && !isAggregate(f.Signature.Results().At(j).Type()) {
			js = append(js, j)
		}
	}
	if len(js) == 0 {
		return r
	}
	// Follow no value in particular.
	a := c.analyze(f, source{}, allowed, nil)
	escaped := a.reach(a.escaped)
	returns(f, func(ret *ssa.Return) {
		for _, j := range js {
			bad := slices.Clone(escaped)
			for k, v := range ret.Results {
				if k != j {
					bad.union(a.reach(a.value(v)))
				}
			}
			o := &origin{a: a, bad: bad, seen: map[ssa.Value]bool{}, partsOf: writtenParts}
			o.visit(ret.Results[j])
			if o.old {
				r[j] = true
			}
		}
	})
	return r
}

func writtenParts(_ *types.Func, _ int, r marks.Result) []int { return r.Old }

// mayBePart reports whether result j of the scope may be the local value or a part of it.
func (a *flow) mayBePart(j int, partsOf func(*types.Func, int, marks.Result) []int) bool {
	o := &origin{a: a, seen: map[ssa.Value]bool{}, partsOf: partsOf}
	returns(a.scope, func(ret *ssa.Return) { o.visit(ret.Results[j]) })
	return o.part
}

// oldParams returns the parameters in from that need <==>, given the ones that the result
// may be a part of, and whether it might not be new.
func oldParams(from, parts []int, notNew bool) []int {
	r := slices.DeleteFunc(slices.Clone(from), func(p int) bool { return !slices.Contains(parts, p) })
	if len(r) == 0 && notNew {
		// The result may be something that isn't new and that has nothing to do with the
		// parameters. That can only be written as <==>.
		return slices.Clone(from)
	}
	return r
}

// checkArrows checks the results of f that m marks with ==>.
func (c *Checker) checkArrows(f *ssa.Function, m *marks.Func) []Failure {
	if m == nil {
		return nil
	}
	claims := func(j, i int) bool {
		r := m.Results[j]
		return slices.Contains(r.From, i) && !slices.Contains(r.Old, i) && !r.Local && !m.Params[i].Assumed
	}
	need := func(j int) bool {
		return slices.ContainsFunc(m.Results[j].From, func(i int) bool { return claims(j, i) })
	}
	notNew := c.notNew(f, need)
	var fails []Failure
	for j, r := range m.Results {
		if !need(j) {
			continue
		}
		var parts []int
		for _, i := range r.From {
			if a := c.checkParam(f, i, m); a != nil && a.mayBePart(j, writtenParts) {
				parts = append(parts, i)
			}
		}
		for _, i := range oldParams(r.From, parts, notNew[j]) {
			if claims(j, i) {
				fails = append(fails, arrowFailure(f, i, j, slices.Contains(parts, i)))
			}
		}
	}
	return fails
}

func arrowFailure(f *ssa.Function, i, j int, part bool) Failure {
	name, ret := f.Params[i].Name(), "@ret"
	if f.Signature.Results().Len() > 1 {
		ret += string(rune('0' + j))
	}
	why := "might not be new"
	if part {
		why = "might be " + name + " or a part of it"
	}
	return Failure{Pos: f.Pos(), Full: true, Result: -1, Msg: "the result " + why + ", so the mark must be " + name + " <==> " + ret}
}
