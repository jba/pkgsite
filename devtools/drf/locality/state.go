// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"go/token"
	"go/types"
	"math/bits"
	"slices"

	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/ssa"
)

// An objset is a set of abstract objects, as a bit vector.
type objset []uint64

func (s objset) has(o int) bool { return o/64 < len(s) && s[o/64]&(1<<(o%64)) != 0 }

// add adds o and reports whether s changed.
func (s *objset) add(o int) bool {
	for o/64 >= len(*s) {
		*s = append(*s, 0)
	}
	old := (*s)[o/64]
	(*s)[o/64] |= 1 << (o % 64)
	return old != (*s)[o/64]
}

// union adds the elements of t and reports whether s changed.
func (s *objset) union(t objset) bool {
	for len(*s) < len(t) {
		*s = append(*s, 0)
	}
	changed := false
	for i, w := range t {
		if w&^(*s)[i] != 0 {
			(*s)[i] |= w
			changed = true
		}
	}
	return changed
}

func (s objset) intersects(t objset) bool {
	for i := range min(len(s), len(t)) {
		if s[i]&t[i] != 0 {
			return true
		}
	}
	return false
}

func (s objset) empty() bool {
	for _, w := range s {
		if w != 0 {
			return false
		}
	}
	return true
}

func (s objset) all(yield func(int) bool) {
	for i, w := range s {
		for w != 0 {
			b := bits.TrailingZeros64(w)
			w &^= 1 << b
			if !yield(i*64 + b) {
				return
			}
		}
	}
}

func setOf(os ...int) objset {
	var s objset
	for _, o := range os {
		s.add(o)
	}
	return s
}

// The abstract objects that every analysis has. The others stand for the objects made by
// one instruction, or for a function used as a value.
const (
	root = iota // what the local value refers to directly
	deep        // everything else that can be reached from it
	ext         // memory that the function didn't create and that isn't part of the local value
	firstSite
)

var (
	extSet  = setOf(ext)
	deepSet = setOf(deep)
)

// An object describes an abstract object that isn't one of the first three.
type object struct {
	// fn is the code of a closure or function.
	fn *ssa.Function
	// param is set if the object stands for the memory that a parameter of the scope, other
	// than the local value, refers to directly. It is the index of the parameter plus one.
	// Such an object is like ext, but it lets us say where a value is stored.
	param int
	// typ is the type of the object that a new result points to, if it is a pointer.
	typ types.Type
	// closure is set if the object is a closure.
	closure *ssa.MakeClosure
	// fixed is set if pointers can't be stored in the object, because of its type.
	fixed bool
}

// A source is where a local value comes from. An analysis follows one local value.
type source struct {
	param  *ssa.Parameter
	call   ssa.CallInstruction // or one of the results of a call
	result int
}

// typ returns the type of the local value.
func (s source) typ() types.Type {
	switch {
	case s.param != nil:
		return s.param.Type()
	case s.call != nil:
		return s.call.Common().Signature().Results().At(s.result).Type()
	}
	return nil
}

// A flow is the state for one local value in one function, the scope. The value must
// not escape from the scope.
//
// Each rule only adds to the state. The state is one for the whole function rather than
// one for each point in it, because a value that has escaped stays that way.
type flow struct {
	c     *Checker
	scope *ssa.Function
	src   source
	// allowed says whether the local value may be returned as each result of the scope.
	allowed []bool

	objects []object
	sites   map[any]int // from ssa.Instruction or *ssa.Function to an index in objects

	pt      map[ssa.Value]*objset
	tuples  map[ssa.Value][]objset // for calls and instructions with several results
	hp      []objset               // what the pointers in each object refer to
	escaped objset                 // X in the design: handed to code or memory that we don't control
	lent    objset                 // passed to local parameters
	visible objset                 // deep, ext and the memory of other parameters
	exposed objset                 // objects that code outside the scope can use during the call

	changed bool
	final   bool // the state is complete, so do the checks
	// taint holds the objects that are part of the local value or that lead to it.
	taint objset

	failures []Failure

	// conds holds the conditions on the local value, and trusted those that an assume says
	// are met. usedTrust has the indexes of the ones in trusted that were needed.
	conds, trusted []marks.Cond
	usedTrust      map[int]bool
	changes        []change // see findChanges
	changesDone    bool
	metCache       map[*ssa.TypeAssert]bool
}

// A Failure is a way that a local value can escape.
type Failure struct {
	Pos token.Pos
	Msg string
	// Full means that Msg is a whole sentence, not one that begins with "local value is".
	Full bool
	// Result is the index of the result through which the value escapes, or -1.
	Result int
	// Callee is the function that the value is passed to, if that's how it escapes.
	Callee *types.Func
	Param  int
	// Into lists the parameters that the value is stored in, if that is the only way it
	// escapes here.
	Into []int
	// Conds is set if the value is passed to a parameter with conditions that aren't known
	// to be met. It holds the conditions on the value that would make this right.
	Conds []marks.Cond
}

// value returns what the pointers in v may refer to.
func (a *flow) value(v ssa.Value) objset {
	switch v := v.(type) {
	case *ssa.Const, *ssa.Builtin:
		return nil
	case *ssa.Global:
		return extSet
	case *ssa.Function:
		return setOf(a.object(v, object{fn: v}))
	case *ssa.Parameter:
		if v.Parent() == a.scope {
			if v == a.src.param {
				if isReference(v.Type()) {
					return setOf(root)
				}
				return deepSet
			}
			if a.scope.Parent() == nil && a.c.kind(v.Type()) == reference {
				o := a.object(v, object{param: slices.Index(a.scope.Params, v) + 1})
				a.visible.add(o)
				a.hp[o].add(ext)
				return setOf(o)
			}
			return a.c.external(v.Type())
		}
	case *ssa.FreeVar:
		if v.Parent() == a.scope {
			return extSet
		}
	}
	if s := a.pt[v]; s != nil {
		return *s
	}
	return nil
}

// external returns what an unknown value of type t may refer to.
func (c *Checker) external(t types.Type) objset {
	if c.kind(t) == pure {
		return nil
	}
	return extSet
}

// isReference reports whether a value of type t refers to one object directly.
func isReference(t types.Type) bool {
	if tp, ok := types.Unalias(t).(*types.TypeParam); ok {
		// It could be a struct, unless its constraint is something like ~[]E.
		i := tp.Constraint().Underlying().(*types.Interface)
		if i.NumEmbeddeds() != 1 {
			return false
		}
		switch e := i.EmbeddedType(0).(type) {
		case *types.Union:
			for term := range e.Terms() {
				if types.IsInterface(term.Type()) || !isReference(term.Type()) {
					return false
				}
			}
			return true
		default:
			return !types.IsInterface(e) && isReference(e)
		}
	}
	switch t := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
		return true
	case *types.Basic:
		return t.Kind() == types.UnsafePointer || t.Kind() == types.Uintptr
	}
	return false
}

func isTypeParam(t types.Type) bool {
	_, ok := types.Unalias(t).(*types.TypeParam)
	return ok
}

// object returns the object for key, making it if necessary.
func (a *flow) object(key any, o object) int {
	if i, ok := a.sites[key]; ok {
		return i
	}
	i := len(a.objects)
	a.objects = append(a.objects, o)
	a.hp = append(a.hp, nil)
	a.sites[key] = i
	a.changed = true
	return i
}

// site returns the object that instr makes.
func (a *flow) site(instr ssa.Instruction) int {
	v, ok := instr.(ssa.Value)
	return a.object(instr, object{fixed: ok && !a.c.holds(v.Type())})
}

// set adds s to what v may refer to, considering the type of v.
func (a *flow) set(v ssa.Value, s objset) {
	switch a.c.kind(v.Type()) {
	case pure:
		return
	case global:
		s = a.global(s)
	}
	a.setRaw(v, s)
}

// global returns what a value of a type that is global by default may refer to, if it was
// computed from s. The local value isn't part of it, unless the local value itself has
// such a type and is marked local (T17).
func (a *flow) global(s objset) objset {
	t := a.src.typ()
	if t == nil || a.c.kind(t) != global {
		return extSet
	}
	r := slices.Clone(s)
	r.add(ext)
	return r
}

// setRaw is like set, but it ignores the type of v. It is for a uintptr made from a
// pointer.
func (a *flow) setRaw(v ssa.Value, s objset) {
	if s.empty() {
		return
	}
	p := a.pt[v]
	if p == nil {
		p = new(objset)
		a.pt[v] = p
	}
	if p.union(s) {
		a.changed = true
	}
}

// setTuple is like set, for component i of a tuple.
func (a *flow) setTuple(v ssa.Value, i int, s objset) {
	tup := v.Type().(*types.Tuple)
	switch a.c.kind(tup.At(i).Type()) {
	case pure:
		return
	case global:
		s = a.global(s)
	}
	ts := a.tuples[v]
	if ts == nil {
		ts = make([]objset, tup.Len())
		a.tuples[v] = ts
	}
	if ts[i].union(s) {
		a.changed = true
	}
}

// load returns what the pointers stored in the objects of s may refer to.
func (a *flow) load(s objset) objset {
	var r objset
	for o := range s.all {
		r.union(a.hp[o])
	}
	return r
}

// reach returns the objects that can be reached from s, including s.
func (a *flow) reach(s objset) objset { return a.reachable(s, true) }

// reachable is like reach. If closures is false, it doesn't include what can be reached
// only by calling a closure. Go has no other way to get at a captured variable.
func (a *flow) reachable(s objset, closures bool) objset {
	var r objset
	r.union(s)
	work := []int{}
	for o := range s.all {
		work = append(work, o)
	}
	for len(work) > 0 {
		o := work[len(work)-1]
		work = work[:len(work)-1]
		if !closures && a.objects[o].closure != nil {
			continue
		}
		for p := range a.hp[o].all {
			if r.add(p) {
				work = append(work, p)
			}
		}
	}
	return r
}

// tainted reports whether s refers to the local value or to something that leads to it.
func (a *flow) tainted(s objset) bool { return s.intersects(a.taint) }

// sink records that s escapes. It is an error if the local value can be reached from s.
func (a *flow) sink(s objset, f Failure) {
	if a.escaped.union(s) {
		a.changed = true
	}
	if a.final && a.tainted(s) {
		a.fail(f)
	}
}

// rawStore records that a value that refers to t is stored in the objects of s.
func (a *flow) rawStore(s, t objset) {
	for o := range s.all {
		if a.objects[o].fixed {
			continue
		}
		p := &a.hp[o]
		if o == ext || a.objects[o].param > 0 {
			// Whatever is stored there can be used by other code. A load from there still
			// gives only what was there, so that one error doesn't lead to others.
			p = &a.escaped
		}
		if p.union(t) {
			a.changed = true
		}
	}
}

// store is like rawStore, but also checks that a part of the local value isn't stored
// where other code can see it.
//
// An object that was made here can also be seen by other code, if it escapes. We don't
// need to look for that. If the object leads to the local value, then the place where it
// escapes is an error.
func (a *flow) store(s, t objset, pos token.Pos, what string) {
	a.rawStore(s, t)
	if a.final && s.intersects(a.visible) && a.tainted(t) {
		f := Failure{Pos: pos, Msg: what, Result: -1}
		if !s.has(deep) && !s.has(ext) {
			for o := range s.all {
				if p := a.objects[o].param; p > 0 {
					f.Into = append(f.Into, p-1)
				}
			}
		}
		a.fail(f)
	}
}

// lend records that s is passed to a local parameter. The callee can store unrelated
// values anywhere in it, and parts of it in the objects that the argument refers to
// directly (L10.3).
func (a *flow) lend(s objset) {
	if a.lent.union(s) {
		a.changed = true
	}
	r := a.reachable(s, false)
	for o := range r.all {
		// Unrelated values might as well be in the memory of a parameter already.
		if a.objects[o].param == 0 && a.objects[o].closure == nil && !a.objects[o].fixed && a.hp[o].union(extSet) {
			a.changed = true
		}
	}
	for o := range s.all {
		if a.objects[o].closure == nil {
			a.rawStore(setOf(o), r)
		}
	}
}

func (a *flow) fail(f Failure) {
	for _, g := range a.failures {
		if g.Pos == f.Pos && g.Msg == f.Msg {
			return
		}
	}
	a.failures = append(a.failures, f)
}

// Kinds of types, as far as locality is concerned.
type kind int

const (
	pure      kind = iota // copying a value copies everything (L6)
	global                // everything that a value refers to is global
	reference             // a value can refer to something local
)

// kind returns the kind of t.
//
// A uintptr is pure, but the rules follow one that was made from a pointer; see the rule
// for Convert.
func (c *Checker) kind(t types.Type) kind {
	if k, ok := c.kinds[t]; ok {
		return k
	}
	c.kinds[t] = reference // for a recursive type
	k := c.kind1(t)
	c.kinds[t] = k
	return k
}

// Refers reports whether a value of type t can refer to memory that a mark for locality
// is about. It is false for a type whose values are always global.
func (c *Checker) Refers(t types.Type) bool { return c.kind(t) == reference }

func (c *Checker) kind1(t types.Type) kind {
	t = types.Unalias(t)
	var owner *types.TypeName
	if n, ok := t.(*types.Named); ok {
		owner = n.Origin().Obj()
		if m := c.src.Type(owner); m != nil && m.Global {
			return global
		}
	}
	if tp, ok := t.(*types.TypeParam); ok {
		return constraintKind(tp.Constraint().Underlying().(*types.Interface), c.kind, 0)
	}
	switch t := t.Underlying().(type) {
	case *types.Basic:
		if t.Kind() == types.UnsafePointer {
			return reference
		}
		return pure
	case *types.Array:
		if t.Len() == 0 {
			return pure // such as [0]func(), which makes a struct incomparable
		}
		return c.kind(t.Elem())
	case *types.Struct:
		k := pure
		for f := range t.Fields() {
			fk := c.kind(f.Type())
			if fk == reference && owner != nil && c.src.GlobalField(owner, f.Name()) {
				fk = global
			}
			k = max(k, fk)
		}
		return k
	}
	return reference
}

// holds reports whether a pointer that matters can be stored in what a value of type t
// refers to. It is false for a []string, for example.
func (c *Checker) holds(t types.Type) bool {
	switch t := t.Underlying().(type) {
	case *types.Pointer:
		return c.kind(t.Elem()) == reference
	case *types.Slice:
		return c.kind(t.Elem()) == reference
	case *types.Map:
		return c.kind(t.Key()) == reference || c.kind(t.Elem()) == reference
	}
	return true
}

// elemKind returns the kind of the elements of t, a slice or a string.
func (c *Checker) elemKind(t types.Type) kind {
	if tp, ok := types.Unalias(t).(*types.TypeParam); ok {
		return constraintKind(tp.Constraint().Underlying().(*types.Interface), c.elemKind, 0)
	}
	switch t := t.Underlying().(type) {
	case *types.Basic:
		return pure
	case *types.Slice:
		return c.kind(t.Elem())
	}
	return reference
}

// constraintKind returns pure if kindOf is pure for all types that satisfy the constraint t.
func constraintKind(t *types.Interface, kindOf func(types.Type) kind, depth int) kind {
	if depth > 10 {
		return reference
	}
	for e := range t.EmbeddedTypes() {
		k := reference
		switch e := e.(type) {
		case *types.Union:
			k = pure
			for term := range e.Terms() {
				tk := reference
				if i, ok := term.Type().Underlying().(*types.Interface); ok {
					tk = constraintKind(i, kindOf, depth+1)
				} else {
					tk = kindOf(term.Type())
				}
				k = max(k, tk)
			}
		default:
			if i, ok := e.Underlying().(*types.Interface); ok {
				k = constraintKind(i, kindOf, depth+1)
			} else {
				k = kindOf(e)
			}
		}
		if k == pure {
			return pure
		}
	}
	return reference
}

// A Source supplies the marks of declarations.
type Source interface {
	// Func returns the marks of a function or an interface method, or nil.
	Func(*types.Func) *marks.Func
	// Type returns the marks of a type, or nil.
	Type(*types.TypeName) *marks.Type
	// GlobalField reports whether a field of a struct type is marked global.
	GlobalField(owner *types.TypeName, field string) bool
	// Lookup is like Func, but finds the function by the path of its package and its key,
	// as in [marks.Decls]. It might not be loaded, so sig is a signature that has the same
	// parameters and results. It can be nil if they don't matter.
	Lookup(pkg, key string, sig *types.Signature) *marks.Func
	// Conds returns the conditions on a parameter of a function.
	Conds(pkg, key string, param int) []marks.Cond
	// Shape returns the shape of a function.
	Shape(pkg, key string) (marks.Shape, bool)
}
