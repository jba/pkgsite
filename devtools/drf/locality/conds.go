// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/ssa"
)

// This file checks conditional marks (T21), such as
//
//	//local a if (*pp).printArg(_, a.@elem)
//
// When a local value is passed to a parameter with conditions, each part of the value that
// a condition is about must meet it. The checker follows the conditions of the function to
// those of the functions that they name, until it gets to a type assertion. There it looks
// up the marks on the methods of the part's type.
//
// If the type of a part isn't known, because the part is in an interface, then the
// conditions of the function that has the value must say that the part is fine, or an
// assume must. They speak of the value at the start of the function. So they don't help
// after something might have been stored in the value.
//
// A function and a type that are being looked at already can be skipped, even if the
// function calls itself. For a value to escape, there must be a call that lets it escape,
// after a finite number of other calls, and the body of each function is checked.

// A part is a value that a condition is about, or a part of one.
type part struct {
	// typ is the type of the part, or nil if it isn't known. For a reflect.Value it is the
	// type of what the reflect.Value holds.
	typ     types.Type
	reflect bool
	ro      int // whether package reflect lets other code call its methods
	v       ssa.Value
	elems   []part // for a new slice of arguments, its elements
	packed  bool   // elems is set
	// path leads to the part from the local parameter, if known is true.
	path  []string
	known bool
	// found means that package reflect found the part, as it finds the parts for a
	// condition. If the path isn't known, the part could otherwise come from an unexported
	// field, which conditions about reflection leave out.
	found bool
}

// These are the flags that package reflect has for unexported fields.
const (
	roNone   = iota
	roEmbed  // an unexported embedded field, whose own exported fields can be used
	roSticky // another unexported field, or what it holds
)

// step returns the parts that s leads to from p.
func (a *flow) step(p part, s string) []part {
	q := part{path: marks.Join(p.path, []string{s}), known: p.known, found: p.found && s != marks.StepReflect}
	one := func(t types.Type) []part {
		q.typ = t
		return []part{q}
	}
	if p.packed && s == marks.StepElem {
		return p.elems
	}
	t := p.typ
	if t != nil && (types.IsInterface(t) || isTypeParam(t)) && s != marks.StepReflect && s != marks.StepIface {
		t = nil
	}
	var u types.Type
	if t != nil {
		u = t.Underlying()
	}
	elem := func(t types.Type) types.Type {
		if p, ok := t.Underlying().(*types.Pointer); ok {
			return p.Elem()
		}
		return t
	}
	switch s {
	case marks.StepUnknown:
		q.known = false
		return one(nil)
	case marks.StepReflect:
		q.reflect = true
		q.v = p.v
		return one(t)
	case marks.StepPack:
		q.elems, q.packed = []part{p}, true
		return []part{q}
	case marks.StepIface:
		if p.ro != roNone {
			return nil // it panics
		}
		if !p.reflect {
			return one(nil)
		}
		return one(t)
	}
	if slices.Contains(marks.ReflectSteps, s) {
		q.reflect = true
		q.ro = p.ro
		if !p.reflect || t == nil {
			return one(nil)
		}
		// The type is known, so write the path without package reflect.
		plain := func(s string) []string {
			path := p.path
			if n := len(path); n > 0 && path[n-1] == marks.StepReflect {
				path = path[:n-1]
			}
			return marks.Join(path, []string{s, marks.StepReflect})
		}
		switch s {
		case marks.StepRElem:
			if u, ok := u.(*types.Pointer); ok {
				q.path = plain(marks.StepDeref)
				return one(u.Elem())
			}
		case marks.StepRField:
			st, ok := u.(*types.Struct)
			if !ok {
				return nil
			}
			var r []part
			for f := range st.Fields() {
				if a.c.globalFieldOf(t, f.Name()) {
					continue
				}
				q := q
				q.typ = f.Type()
				q.path = plain("." + f.Name())
				if q.ro == roEmbed {
					q.ro = roNone
				}
				if !f.Exported() {
					q.ro = max(q.ro, roSticky)
					if f.Embedded() && p.ro != roSticky {
						q.ro = roEmbed
					}
				}
				r = append(r, q)
			}
			return r
		case marks.StepRIndex:
			q.path = plain(marks.StepElem)
			switch u := u.(type) {
			case *types.Slice:
				return one(u.Elem())
			case *types.Array:
				return one(u.Elem())
			}
		case marks.StepRKeys, marks.StepRMap:
			if u, ok := u.(*types.Map); ok {
				if s == marks.StepRKeys {
					q.path = plain(marks.StepKey)
					return one(u.Key())
				}
				q.path = plain(marks.StepValue)
				return one(u.Elem())
			}
		}
		return nil
	}
	if strings.HasPrefix(s, ".(") {
		// We don't know the type, only its name.
		text := s[2 : len(s)-1]
		q.reflect = text == "reflect.Value"
		if t != nil && !q.reflect {
			return one(t)
		}
		if t != nil && typeString(t) != text {
			return nil
		}
		return one(nil)
	}
	if t == nil {
		return one(nil)
	}
	switch s {
	case marks.StepDeref:
		return one(elem(t))
	case marks.StepElem:
		switch u := elem(t).Underlying().(type) {
		case *types.Slice:
			return one(u.Elem())
		case *types.Array:
			return one(u.Elem())
		case *types.Map:
			return one(u.Elem())
		}
	case marks.StepKey, marks.StepValue:
		if u, ok := u.(*types.Map); ok {
			if s == marks.StepKey {
				return one(u.Key())
			}
			return one(u.Elem())
		}
	default:
		name := s[1:]
		st, ok := elem(t).Underlying().(*types.Struct)
		if !ok {
			return one(nil)
		}
		if a.c.globalFieldOf(elem(t), name) {
			return nil
		}
		for f := range st.Fields() {
			if f.Name() == name {
				return one(f.Type())
			}
		}
	}
	return one(nil)
}

// walk returns the parts that path leads to from p.
func (a *flow) walk(p part, path []string) []part {
	ps := []part{p}
	for _, s := range path {
		var next []part
		for _, p := range ps {
			next = append(next, a.step(p, s)...)
		}
		ps = next
	}
	return ps
}

// parts returns what v can be. It looks for the type of a value in an interface, and for
// the path from the local parameter.
func (a *flow) parts(v ssa.Value) []part { return a.parts1(v, map[ssa.Value]bool{}) }

func (a *flow) parts1(v ssa.Value, seen map[ssa.Value]bool) []part {
	r := a.parts2(v, seen)
	if isReflectValue(v.Type()) {
		for i, p := range r {
			if !p.known && !p.reflect {
				r[i] = part{reflect: true, v: v, found: isReflectValue(a.src.typ())}
			}
		}
	}
	return r
}

func (a *flow) parts2(v ssa.Value, seen map[ssa.Value]bool) []part {
	unknown := []part{{typ: v.Type(), v: v}}
	if isReflectValue(v.Type()) {
		unknown = []part{{reflect: true, v: v, found: isReflectValue(a.src.typ())}}
	}
	if seen[v] {
		return unknown
	}
	seen[v] = true
	defer delete(seen, v)

	next := func(x ssa.Value, s string) []part {
		var r []part
		for _, p := range a.parts1(x, seen) {
			r = append(r, a.step(p, s)...)
		}
		for i := range r {
			r[i].v = v
			if !r[i].reflect && !types.IsInterface(v.Type()) {
				r[i].typ = v.Type()
			}
		}
		return r
	}
	base := func(x ssa.Value) []part { return a.parts1(x, seen) }
	switch x := v.(type) {
	case *ssa.Const:
		return nil
	case *ssa.Parameter:
		if x == a.src.param {
			unknown[0].known = true
		}
	case *ssa.MakeInterface:
		return base(x.X)
	case *ssa.ChangeInterface:
		return base(x.X)
	case *ssa.ChangeType:
		// The conditions of the scope are about the methods of the old type.
		r := base(x.X)
		for i := range r {
			r[i].typ, r[i].known = x.Type(), false
		}
		return r
	case *ssa.Phi:
		var r []part
		for _, e := range x.Edges {
			r = append(r, base(e)...)
		}
		return r
	case *ssa.FreeVar:
		if b := binding(x); b != nil {
			return base(b)
		}
	case *ssa.Extract:
		switch t := x.Tuple.(type) {
		case *ssa.TypeAssert:
			if x.Index == 0 {
				return a.asserted(t, base)
			}
		case *ssa.Lookup:
			if x.Index == 0 {
				return next(t.X, marks.StepValue)
			}
		case *ssa.Next:
			if rg, ok := t.Iter.(*ssa.Range); ok {
				if x.Index == 1 {
					return next(rg.X, marks.StepKey)
				}
				return next(rg.X, marks.StepValue)
			}
		}
	case *ssa.TypeAssert:
		return a.asserted(x, base)
	case *ssa.Field:
		return next(x.X, "."+fieldName(x.X.Type(), x.Field))
	case *ssa.Index:
		return next(x.X, marks.StepElem)
	case *ssa.Lookup:
		return next(x.X, marks.StepValue)
	case *ssa.Slice:
		if elems, ok := varargs(x); ok {
			p := part{typ: x.Type(), v: v, packed: true}
			for _, e := range elems {
				if a.tainted(a.value(e)) {
					p.elems = append(p.elems, base(e)...)
				}
			}
			return []part{p}
		}
		if _, ok := x.X.Type().Underlying().(*types.Slice); ok {
			return base(x.X)
		}
	case *ssa.UnOp:
		if x.Op != token.MUL {
			break
		}
		if y := strip(x); y != x {
			return base(y)
		}
		return a.loaded(x.X, next)
	case *ssa.Call:
		f := x.Call.StaticCallee()
		if f == nil || f.Pkg == nil || f.Pkg.Pkg.Path() != "reflect" {
			break
		}
		if f.Name() == "ValueOf" && f.Signature.Recv() == nil {
			return next(x.Call.Args[0], marks.StepReflect)
		}
		if r := f.Signature.Recv(); r != nil && isReflectValue(r.Type()) {
			for _, s := range append(marks.ReflectSteps, marks.StepIface) {
				if name, _, _ := strings.Cut(s, "("); name == f.Name() && s != marks.StepRKeys {
					return next(x.Call.Args[0], s)
				}
			}
		}
	}
	return unknown
}

// loaded returns the parts for a load from addr.
func (a *flow) loaded(addr ssa.Value, next func(ssa.Value, string) []part) []part {
	// at returns what addr is the address of, as a path from a value.
	var at func(addr ssa.Value) (ssa.Value, []string)
	at = func(addr ssa.Value) (ssa.Value, []string) {
		switch x := addr.(type) {
		case *ssa.FieldAddr:
			v, path := at(x.X)
			if len(path) > 0 && path[0] == marks.StepDeref && len(path) == 1 {
				path = nil // a field through a pointer
			}
			return v, append(path, "."+fieldName(x.X.Type().Underlying().(*types.Pointer).Elem(), x.Field))
		case *ssa.IndexAddr:
			if _, ok := x.X.Type().Underlying().(*types.Slice); ok {
				return x.X, []string{marks.StepElem}
			}
			v, path := at(x.X)
			if len(path) == 1 && path[0] == marks.StepDeref {
				path = nil
			}
			return v, append(path, marks.StepElem)
		case *ssa.Alloc:
			if val := onlyStore(x); val != nil {
				return val, nil
			}
		}
		return addr, []string{marks.StepDeref}
	}
	v, path := at(addr)
	if len(path) == 0 {
		return next(v, marks.StepUnknown)
	}
	r := next(v, path[0])
	for _, s := range path[1:] {
		var more []part
		for _, p := range r {
			p.typ = nil // it is the type of the load
			more = append(more, a.step(p, s)...)
		}
		r = more
	}
	load := addr.Type().Underlying().(*types.Pointer).Elem()
	for i := range r {
		if !r[i].reflect && (r[i].typ == nil || !types.IsInterface(load)) {
			r[i].typ = load
		}
	}
	return r
}

func (a *flow) asserted(x *ssa.TypeAssert, base func(ssa.Value) []part) []part {
	r := base(x.X)
	if types.IsInterface(x.AssertedType) {
		for i := range r {
			if r[i].typ == nil {
				r[i].typ = x.AssertedType
			}
		}
		return r
	}
	var out []part
	for _, p := range r {
		for _, q := range a.step(p, ".("+typeString(x.AssertedType)+")") {
			if !q.reflect {
				q.typ = x.AssertedType
			}
			q.v = p.v
			out = append(out, q)
		}
	}
	return out
}

func isReflectValue(t types.Type) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Name() == "Value" && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "reflect"
}

// varargs returns the values in the slice that the compiler makes for a variadic call.
func varargs(s *ssa.Slice) ([]ssa.Value, bool) {
	al, ok := s.X.(*ssa.Alloc)
	if !ok || al.Comment != "varargs" {
		return nil, false
	}
	var vals []ssa.Value
	for _, r := range *al.Referrers() {
		if ia, ok := r.(*ssa.IndexAddr); ok {
			for _, r := range *ia.Referrers() {
				if st, ok := r.(*ssa.Store); ok {
					vals = append(vals, st.Val)
				}
			}
		}
	}
	return vals, true
}

// globalFieldOf reports whether a field of the struct type t is marked global.
func (c *Checker) globalFieldOf(t types.Type, field string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && c.src.GlobalField(n.Origin().Obj(), field)
}

// A problem is a reason that a condition isn't met.
type problem struct {
	msg string
	typ types.Type // if msg is empty, the type of a part that could hold anything
}

// A condCheck looks for the problems with one use of a value.
type condCheck struct {
	a      *flow
	usable bool // the conditions of the scope can be used here
	seen   map[condKey]bool
	stack  map[condKey]bool
	steps  int
	found  []problem
}

type condKey struct {
	target string
	typ    types.Type
	ro     int
	path   string // "?" if it isn't known
}

// check looks at the condition c on p, a part that c.Path has been applied to.
func (k *condCheck) check(c marks.Cond, p part) {
	a := k.a
	if len(k.found) > 0 {
		return
	}
	// Nothing local can be in it (T21).
	if p.typ != nil && !p.packed {
		if kd := a.c.kind(p.typ); kd == pure || kd == global && a.c.kind(a.src.typ()) != global {
			return
		}
	}
	if p.packed {
		// Skip the arguments that the mark names.
		q := p
		q.elems = nil
		for _, e := range p.elems {
			if !k.covered(c, e, marks.Join(e.path, []string{marks.StepPack})) {
				q.elems = append(q.elems, e)
			}
		}
		if len(q.elems) == 0 {
			return
		}
		p = q
	} else if k.covered(c, p, p.path) {
		return
	}

	if c.Key == "" {
		k.assertion(c, p)
		return
	}
	base := condKey{c.Target(), p.typ, p.ro, ""}
	key := base
	key.path = strings.Join(p.path, " ")
	if p.known && !p.packed && k.seen[key] {
		return
	}
	// A type inside itself would make the paths longer and longer.
	k.steps++
	if k.stack[base] || k.steps > 5000 {
		p.known = false
	}
	if !p.known {
		key.path = "?"
	}
	if !p.packed {
		if k.seen[key] {
			return
		}
		k.seen[key] = true
		if !k.stack[base] {
			k.stack[base] = true
			defer delete(k.stack, base)
		}
	}
	for _, c2 := range a.c.src.Conds(c.Pkg, c.Key, c.Param) {
		for _, q := range a.walk(p, c2.Path) {
			k.check(c2, q)
		}
	}
}

// assertion checks that the methods of p's type keep the marks of an interface, if it has
// them.
func (k *condCheck) assertion(c marks.Cond, p part) {
	a := k.a
	if p.typ == nil || types.IsInterface(p.typ) || isTypeParam(p.typ) {
		if p.typ != nil && !isTypeParam(p.typ) {
			// The conversion to this type has been checked (T8).
			have := p.typ.Underlying().(*types.Interface)
			if !slices.ContainsFunc(c.Meths, func(name string) bool {
				return !slices.ContainsFunc(slices.Collect(have.Methods()), func(m *types.Func) bool { return m.Name() == name })
			}) {
				return
			}
		}
		k.found = append(k.found, problem{typ: p.typ})
		return
	}
	mset := types.NewMethodSet(p.typ)
	find := func(name string) *types.Selection {
		for sel := range mset.Methods() {
			if sel.Obj().Name() == name {
				return sel
			}
		}
		return nil
	}
	for _, name := range c.Meths {
		if find(name) == nil {
			return // it doesn't implement the interface
		}
	}
	for _, name := range c.Meths {
		sel := find(name)
		fn := sel.Obj().(*types.Func).Origin()
		want := a.c.src.Lookup(c.Pkg, c.Iface+"."+name, fn.Signature())
		if want == nil {
			want = marks.NewFunc(fn.Signature())
			want.Params[0].Local = true
		}
		have := a.c.src.Func(fn)
		for _, mm := range a.c.mismatches(have, want, fn.Signature()) {
			if mm.cond && mm.param == 0 {
				continue
			}
			k.found = append(k.found, problem{msg: fmt.Sprintf("%s, but %s", methodName(fn), mm.msg)})
			return
		}
		if have == nil || len(have.Params[0].If) == 0 || a.c.kind(fn.Signature().Recv().Type()) == pure {
			continue
		}
		q := p
		q.typ = fn.Signature().Recv().Type()
		if len(sel.Index()) > 1 {
			q.known = false // the method is from an embedded field
		}
		if n, ok := deref(q.typ).(*types.Named); ok && n.TypeParams().Len() > 0 {
			q.typ = p.typ
		}
		k.check(marks.Cond{Pkg: marks.PkgPath(fn), Key: marks.FuncKey(fn), Param: 0}, q)
	}
}

func deref(t types.Type) types.Type {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	return types.Unalias(t)
}

func methodName(fn *types.Func) string {
	return "the method " + types.TypeString(fn.Signature().Recv().Type(), func(p *types.Package) string { return p.Name() }) + "." + fn.Name()
}

// covered reports whether the conditions of the scope, or an assume, include c for the part
// p, whose path is path.
func (k *condCheck) covered(c marks.Cond, p part, path []string) bool {
	a, known := k.a, p.known
	own, trusted := a.conds, a.trusted
	for i, t := range trusted {
		if t.Target() == c.Target() && (slices.Contains(t.Path, marks.StepUnknown) || known && slices.Equal(t.Path, path)) {
			a.usedTrust[i] = true
			return true
		}
	}
	if !k.usable && !(c.Key == "" && known && len(path) == 0) {
		return false
	}
	if len(own) == 0 {
		return false
	}
	if known {
		return a.c.closure(own, path)[condID(c, path)]
	}
	if !p.found {
		return false
	}
	// It could be any part of the parameter. That's fine if the conditions include a
	// function that looks at every part.
	for id := range a.c.closure(own, nil) {
		if id.c.Key == "" || !a.c.total(id.c.cond()) {
			continue
		}
		all := a.c.closure([]marks.Cond{id.c.cond()}, nil)
		for _, p := range [][]string{nil, {marks.StepIface}, {marks.StepReflect}} {
			if all[condID(c, p)] {
				return true
			}
		}
	}
	return false
}

// total reports whether the conditions of the function in c apply to its argument and to
// everything that package reflect can find in it.
func (c *Checker) total(cond marks.Cond) bool {
	self := cond
	self.Path = nil
	for id := range c.closure([]marks.Cond{self}, nil) {
		if id.path != "" && id.path != marks.StepReflect {
			continue
		}
		// This function has to come back for each of the parts.
		if !slices.ContainsFunc(marks.ReflectSteps, func(s string) bool {
			var path []string
			if id.path != "" {
				path = []string{id.path}
			}
			path = append(path, s)
			return !c.closure([]marks.Cond{self}, path)[condID(id.c.cond(), path)]
		}) {
			return true
		}
	}
	return false
}

// A condIdent identifies a condition in a set.
type condIdent struct {
	c    condTarget
	path string
}

type condTarget struct {
	Pkg, Key string
	Param    int
	Iface    string
}

func (t condTarget) cond() marks.Cond {
	return marks.Cond{Pkg: t.Pkg, Key: t.Key, Param: t.Param, Iface: t.Iface}
}

func condID(c marks.Cond, path []string) condIdent {
	return condIdent{condTarget{c.Pkg, c.Key, c.Param, c.Iface}, strings.Join(path, " ")}
}

// closure returns the conditions that follow from cs, by replacing functions with their own
// conditions. It leaves out those that can't lead to one about the part at the path to.
func (c *Checker) closure(cs []marks.Cond, to []string) map[condIdent]bool {
	r := map[condIdent]bool{}
	var work []marks.Cond
	add := func(c marks.Cond, path []string) {
		p := path
		if n := len(p); n > 0 {
			switch p[n-1] {
			case marks.StepPack, marks.StepReflect, marks.StepIface:
				p = p[:n-1] // the next step might undo it
			}
		}
		if len(p) > len(to) || !slices.Equal(p, to[:len(p)]) {
			return
		}
		if id := condID(c, path); !r[id] {
			r[id] = true
			c.Path = path
			work = append(work, c)
		}
	}
	for _, c := range cs {
		add(c, c.Path)
	}
	for len(work) > 0 {
		x := work[len(work)-1]
		work = work[:len(work)-1]
		if x.Key != "" {
			for _, y := range c.src.Conds(x.Pkg, x.Key, x.Param) {
				add(y, marks.Join(x.Path, y.Path))
			}
		}
	}
	return r
}

// condsCover reports whether the conditions have follow from the conditions want.
func (c *Checker) condsCover(want, have []marks.Cond) bool {
	return !slices.ContainsFunc(have, func(h marks.Cond) bool {
		return !c.closure(want, h.Path)[condID(h, h.Path)]
	})
}

// met reports whether the conditions on the local value cover ta, which asserts a part of
// it to an interface.
func (a *flow) met(ta *ssa.TypeAssert) bool {
	if !slices.ContainsFunc(a.conds, func(c marks.Cond) bool { return c.Key != "" || c.Iface != "" }) {
		return false
	}
	r, ok := a.metCache[ta]
	if !ok {
		c := assertCond(ta, a.scope)
		ps := a.parts(ta.X)
		r = len(ps) > 0 && !slices.ContainsFunc(ps, func(p part) bool {
			return !p.known || !a.c.closure(a.conds, p.path)[condID(c, p.path)]
		})
		if a.metCache == nil {
			a.metCache = map[*ssa.TypeAssert]bool{}
		}
		a.metCache[ta] = r
	}
	return r
}

// assertCond returns the condition that ta, in scope, needs.
func assertCond(ta *ssa.TypeAssert, scope *ssa.Function) marks.Cond {
	if n, ok := types.Unalias(ta.AssertedType).(*types.Named); ok {
		return marks.Cond{Pkg: marks.PkgPath(n.Obj()), Iface: n.Obj().Name()}
	}
	c := marks.Cond{Iface: typeString(ta.AssertedType)}
	if scope.Pkg != nil {
		c.Pkg = scope.Pkg.Pkg.Path()
	}
	return c
}

// metInFunc reports whether the conditions in m, the marks of f, are all that ta relies on.
// Conditions are checked only for local values. So they are enough if only the receivers
// of the interface's methods have marks.
func (c *Checker) metInFunc(f *ssa.Function, m *marks.Func, ta *ssa.TypeAssert) bool {
	if m == nil {
		return false
	}
	for im := range ta.AssertedType.Underlying().(*types.Interface).Methods() {
		w := c.src.Func(im.Origin()).Clone()
		if w == nil {
			continue
		}
		w.Params[0] = marks.Param{}
		if !w.Empty() {
			return false
		}
	}
	for i, p := range m.Params {
		if slices.ContainsFunc(p.If, func(c marks.Cond) bool { return c.Key == "" }) {
			if a := c.checkParam(f, i, m); a != nil && a.met(ta) {
				return true
			}
		}
	}
	return false
}

// checkConds checks that v, which is used by instr, meets the condition c. It returns a
// problem, if there is one, and the conditions that would settle it.
func (a *flow) checkConds(instr ssa.Instruction, c marks.Cond, v ssa.Value) (*problem, []marks.Cond) {
	run := func(p part) *problem {
		k := &condCheck{a: a, usable: !a.mayChange(instr), seen: map[condKey]bool{}, stack: map[condKey]bool{}}
		k.check(c, p)
		if len(k.found) > 0 {
			return &k.found[0]
		}
		return nil
	}
	var first *problem
	var need []marks.Cond
	add := func(p part, pack bool) {
		n := c
		n.Path = []string{marks.StepUnknown}
		if p.known && !a.mayChange(instr) {
			n.Path = p.path
			if pack {
				n.Path = marks.Join(p.path, []string{marks.StepPack})
			}
		}
		if !slices.ContainsFunc(need, func(m marks.Cond) bool { return m.ID() == n.ID() }) {
			need = append(need, n)
		}
	}
	for _, p := range a.parts(v) {
		list := []part{p}
		if p.packed {
			list = nil
			for _, e := range p.elems {
				q := p
				q.elems = []part{e}
				list = append(list, q)
			}
		}
		for _, q := range list {
			pr := run(q)
			if pr == nil {
				continue
			}
			if first == nil || pr.msg != "" {
				first = pr
			}
			if q.packed {
				add(q.elems[0], true)
			} else {
				add(q, false)
			}
		}
	}
	if first != nil && first.msg != "" {
		need = nil
	}
	return first, need
}

// failConds reports a problem that checkConds found.
func (a *flow) failConds(instr ssa.Instruction, f Failure, c marks.Cond, v ssa.Value) {
	p, need := a.checkConds(instr, c, v)
	if p == nil {
		return
	}
	f.Pos = position(instr)
	f.Result = -1
	if p.msg != "" {
		f.Msg += ", which can call " + p.msg
	} else {
		what := "whatever is in it"
		if p.typ != nil {
			what = "whatever is in a value of type " + typeString(p.typ)
		}
		f.Msg += ", which can call the methods of " + what
		f.Conds = need
		if a.src.param != nil && a.scope.Parent() == nil && !slices.ContainsFunc(need, func(c marks.Cond) bool { return slices.Contains(c.Path, marks.StepUnknown) }) {
			f.Msg += fmt.Sprintf(", so the mark on %s needs \"if %s\"", a.src.param.Name(), a.c.formatConds(need, a.src.param.Name(), a.scope))
		} else {
			f.Msg += ", so it needs an assume"
		}
	}
	a.fail(f)
}

func (c *Checker) formatConds(cs []marks.Cond, param string, f *ssa.Function) string {
	pkg := ""
	if f.Pkg != nil {
		pkg = f.Pkg.Pkg.Path()
	}
	return marks.FormatConds(cs, param, pkg, func(p string) string { return p[strings.LastIndex(p, "/")+1:] }, c.src.Shape)
}

// A change is an instruction that might store something in the local value.
type change struct {
	instr ssa.Instruction
	// real means that the thing could be a value in an interface that has something local.
	// Other changes matter only for readonly.
	real bool
}

// wrote records that instr might change the objects of s.
func (a *flow) wrote(instr ssa.Instruction, s objset, real bool) {
	if a.final && (s.has(root) || s.has(deep)) {
		a.changes = append(a.changes, change{instr, real})
	}
}

// mayChange reports whether the local value might have changed before instr runs.
func (a *flow) mayChange(instr ssa.Instruction) bool {
	if a.changes == nil && !a.changesDone {
		a.findChanges()
	}
	return instr != nil && slices.ContainsFunc(a.changes, func(c change) bool {
		return c.real && comesBefore(c.instr, instr)
	})
}

// findChanges finds the changes to the local value. It is called when the state is
// complete.
func (a *flow) findChanges() {
	a.changesDone = true
	var visit func(f *ssa.Function)
	visit = func(f *ssa.Function) {
		for _, b := range f.Blocks {
			for _, instr := range b.Instrs {
				switch i := instr.(type) {
				case *ssa.Store:
					a.wrote(i, a.value(i.Addr), a.tainted(a.value(i.Val)) && a.c.holdsIface(i.Val.Type()))
				case *ssa.MapUpdate:
					v := slices.Clone(a.value(i.Key))
					v.union(a.value(i.Value))
					a.wrote(i, a.value(i.Map), a.tainted(v) && (a.c.holdsIface(i.Key.Type()) || a.c.holdsIface(i.Value.Type())))
				case ssa.CallInstruction:
					a.callChanges(i)
				}
			}
		}
		for _, g := range f.AnonFuncs {
			visit(g)
		}
	}
	visit(a.scope)
}

func (a *flow) callChanges(i ssa.CallInstruction) {
	c := i.Common()
	if b, ok := c.Value.(*ssa.Builtin); ok && !c.IsInvoke() {
		switch b.Name() {
		case "append", "copy":
			a.wrote(i, a.value(c.Args[0]), len(c.Args) > 1 && a.tainted(a.value(c.Args[1])) && a.c.holdsIface(c.Args[1].Type()))
		case "delete", "clear":
			a.wrote(i, a.value(c.Args[0]), false)
		}
		return
	}
	args := c.Args
	if c.IsInvoke() {
		args = slices.Concat([]ssa.Value{c.Value}, c.Args)
	}
	for _, f := range a.callees(c) {
		if f.lit != nil {
			continue // its body is part of the scope
		}
		vals := args
		if f.bound {
			vals = slices.Concat([]ssa.Value{f.recvVal}, args)
		}
		for j, v := range vals {
			if f.marks != nil && j < len(f.marks.Params) && f.marks.Params[j].ReadOnly {
				continue
			}
			if a.c.holds(v.Type()) || a.c.elemKind(v.Type()) == pure && !types.IsInterface(v.Type()) {
				a.wrote(i, a.value(v), a.c.holdsIface(v.Type()))
			}
		}
	}
}

// holdsIface reports whether an interface value can be reached from a value of type t, or t
// is an interface.
func (c *Checker) holdsIface(t types.Type) bool {
	seen := map[types.Type]bool{}
	var visit func(t types.Type) bool
	visit = func(t types.Type) bool {
		if seen[t] {
			return false
		}
		seen[t] = true
		if c.kind(t) != reference {
			return false
		}
		if isTypeParam(t) || isReflectValue(t) {
			return true
		}
		switch t := t.Underlying().(type) {
		case *types.Interface, *types.Signature:
			return true
		case *types.Basic:
			return t.Kind() == types.UnsafePointer
		case *types.Pointer:
			return visit(t.Elem())
		case *types.Slice:
			return visit(t.Elem())
		case *types.Array:
			return visit(t.Elem())
		case *types.Chan:
			return false // only global values can be sent
		case *types.Map:
			return visit(t.Key()) || visit(t.Elem())
		case *types.Struct:
			for f := range t.Fields() {
				if visit(f.Type()) {
					return true
				}
			}
		}
		return false
	}
	return visit(t)
}

// comesBefore reports whether x can run before y, in one call of the function.
func comesBefore(x, y ssa.Instruction) bool {
	if x.Parent() != y.Parent() {
		return true
	}
	from, to := x.Block(), y.Block()
	if from == to && slices.Index(from.Instrs, x) < slices.Index(to.Instrs, y) {
		return true
	}
	seen := map[*ssa.BasicBlock]bool{}
	work := slices.Clone(from.Succs)
	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]
		if b == to {
			return true
		}
		if !seen[b] {
			seen[b] = true
			work = append(work, b.Succs...)
		}
	}
	return false
}
