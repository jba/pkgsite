// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"cmp"
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"slices"

	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/ssa"
)

// run applies the rules until the state stops changing, and then does the checks.
func (a *flow) run() {
	var fns []*ssa.Function
	var visit func(f *ssa.Function)
	visit = func(f *ssa.Function) {
		fns = append(fns, f)
		for _, g := range f.AnonFuncs {
			visit(g)
		}
	}
	visit(a.scope)

	step := func() {
		for _, f := range fns {
			for _, b := range f.Blocks {
				for _, instr := range b.Instrs {
					a.instr(instr)
				}
			}
			if f != a.scope {
				a.nestedParams(f)
			}
		}
	}
	for {
		a.changed = false
		// Code outside the scope can call a closure that it can reach, including one
		// stored in the local value itself.
		seen := setOf(root)
		seen.union(a.escaped)
		seen.union(a.lent)
		seen.union(a.visible)
		a.exposed = a.reach(seen)
		step()
		if !a.changed {
			break
		}
	}

	a.taint = setOf(root, deep)
	for changed := true; changed; {
		changed = false
		for o := range a.objects {
			if o != ext && a.objects[o].param == 0 && !a.taint.has(o) && a.hp[o].intersects(a.taint) {
				a.taint.add(o)
				changed = true
			}
		}
	}
	a.final = true
	step()
}

// exposedFunc reports whether code outside the scope can call f, a function literal.
func (a *flow) exposedFunc(f *ssa.Function) bool {
	for i, o := range a.objects {
		if o.fn == f && a.exposed.has(i) {
			return true
		}
	}
	return false
}

// nestedParams handles calls of the function literal f from outside the scope. The
// arguments could be anything.
func (a *flow) nestedParams(f *ssa.Function) {
	if a.exposedFunc(f) {
		for _, p := range f.Params {
			a.set(p, extSet)
		}
	}
}

func (a *flow) instr(instr ssa.Instruction) {
	switch i := instr.(type) {
	// Allocation
	case *ssa.Alloc, *ssa.MakeSlice, *ssa.MakeMap, *ssa.MakeChan:
		a.set(i.(ssa.Value), setOf(a.site(instr)))
	case *ssa.MakeClosure:
		fn := i.Fn.(*ssa.Function)
		o := a.object(i, object{fn: fn, closure: i})
		for j, b := range i.Bindings {
			s := a.value(b)
			a.rawStore(setOf(o), s)
			if fn.Parent() != nil {
				a.set(fn.FreeVars[j], s)
			}
		}
		a.set(i, setOf(o))

	// Reads and addresses
	case *ssa.UnOp:
		switch i.Op {
		case token.MUL:
			if a.c.globalField(i.X) {
				a.set(i, extSet)
			} else {
				a.set(i, a.typed(i.Type(), a.load(a.value(i.X))))
			}
		case token.ARROW:
			// Only a global value can be sent (L3.3, L5).
			if i.CommaOk {
				a.setTuple(i, 0, extSet)
			} else {
				a.set(i, extSet)
			}
		}
	case *ssa.FieldAddr:
		a.set(i, a.value(i.X))
	case *ssa.Field:
		if a.c.globalField(i) {
			a.set(i, extSet)
		} else {
			a.set(i, a.value(i.X))
		}
	case *ssa.IndexAddr:
		a.set(i, a.value(i.X))
	case *ssa.Index:
		a.set(i, a.value(i.X))
	case *ssa.Lookup:
		s := a.load(a.value(i.X))
		if i.CommaOk {
			a.setTuple(i, 0, s)
		} else {
			a.set(i, s)
		}
	case *ssa.Slice:
		a.set(i, a.value(i.X))

	// Changes of a value
	case *ssa.BinOp:
		// Arithmetic on a uintptr made from a pointer keeps track of the pointer.
		if isUintptr(i.Type()) {
			a.setRaw(i, a.value(i.X))
			a.setRaw(i, a.value(i.Y))
		}
	case *ssa.ChangeType:
		a.convert(i, i.X)
	case *ssa.ChangeInterface:
		a.checkRecv(i, i.X)
		a.convert(i, i.X)
	case *ssa.MakeInterface:
		a.checkRecv(i, i.X)
		if a.c.kind(i.Type()) == global {
			a.convert(i, i.X)
		} else {
			a.setRaw(i, a.value(i.X))
		}
	case *ssa.Convert:
		a.conversion(i, i.X)
	case *ssa.MultiConvert:
		a.conversion(i, i.X)
	case *ssa.SliceToArrayPointer:
		a.set(i, a.value(i.X))
	case *ssa.TypeAssert:
		s := a.value(i.X)
		if a.c.kind(i.AssertedType) == global && types.IsInterface(i.AssertedType) && !a.c.onlyCalled(i) {
			// The value might not have been converted to the type before, so it isn't
			// necessarily global (T13). That doesn't matter if the code only calls methods
			// that keep the value local, as in arg.(error).Error().
			a.sink(s, Failure{Pos: position(i), Result: -1, Msg: fmt.Sprintf("converted to %s, which is global", typeString(i.AssertedType))})
		}
		if a.final && a.tainted(s) && a.met(i) && a.mayChange(i) && slices.ContainsFunc(a.parts(i.X), func(p part) bool { return len(p.path) > 0 }) {
			a.fail(Failure{Pos: position(i), Result: -1, Msg: fmt.Sprintf("converted to %s, but it might have changed since the condition on it was checked", typeString(i.AssertedType))})
		}
		if i.CommaOk {
			a.setTuple(i, 0, s)
		} else {
			a.set(i, s)
		}
	case *ssa.Extract:
		if ts := a.tuples[i.Tuple]; ts != nil {
			a.set(i, ts[i.Index])
		}
	case *ssa.Phi:
		for _, e := range i.Edges {
			if isUintptr(i.Type()) {
				a.setRaw(i, a.value(e))
			} else {
				a.set(i, a.value(e))
			}
		}

	// Writes
	case *ssa.Store:
		s := a.value(i.Val)
		if a.c.globalField(i.Addr) {
			a.sink(s, Failure{Pos: position(i), Result: -1, Msg: "stored in a field marked global"})
			break
		}
		if isUintptr(i.Val.Type()) {
			a.sink(s, Failure{Pos: position(i), Result: -1, Msg: "converted to a uintptr that is stored"})
			break
		}
		a.store(a.value(i.Addr), s, position(i), "stored in "+describeAddr(i.Addr))
	case *ssa.MapUpdate:
		s := slices.Clone(a.value(i.Key))
		s.union(a.value(i.Value))
		a.store(a.value(i.Map), s, position(i), "stored in a map that outlives the function")
	case *ssa.Send:
		a.sink(a.value(i.X), Failure{Pos: position(i), Result: -1, Msg: "sent on a channel"})
	case *ssa.Select:
		n := 2
		for _, st := range i.States {
			if st.Dir == types.SendOnly {
				a.sink(a.value(st.Send), Failure{Pos: st.Pos, Result: -1, Msg: "sent on a channel"})
			} else {
				a.setTuple(i, n, extSet)
				n++
			}
		}

	// Iteration
	case *ssa.Range:
		a.setRaw(i, a.value(i.X))
	case *ssa.Next:
		if !i.IsString {
			s := a.load(a.value(i.Iter))
			for j := 1; j <= 2; j++ {
				if t := i.Type().(*types.Tuple).At(j).Type(); t != types.Typ[types.Invalid] {
					a.setTuple(i, j, s)
				}
			}
		}

	// Calls
	case *ssa.Call:
		a.call(i, &i.Call)
	case *ssa.Defer:
		// A deferred call runs before the function returns, so it is like a call.
		a.call(i, &i.Call)
	case *ssa.Go:
		a.goStmt(i)

	// Control
	case *ssa.Return:
		a.ret(i)
	case *ssa.Panic:
		a.sink(a.value(i.X), Failure{Pos: position(i), Result: -1, Msg: "used as the value of a panic"})
	case *ssa.If, *ssa.Jump, *ssa.RunDefers, *ssa.DebugRef:
	default:
		panic(fmt.Sprintf("locality: unknown instruction %T", instr))
	}
}

// checkRecv checks a conversion to an interface type. If the interface says that a method's
// receiver is local, calls of the method through the interface can use a local value. So a
// local value can be converted only if its method keeps the mark. The method may do more
// with a value that isn't local.
func (a *flow) checkRecv(v, x ssa.Value) {
	s := a.value(x)
	if !a.final || !a.tainted(s) {
		return
	}
	pos := position(v.(ssa.Instruction))
	for _, conv := range a.c.implements(pos, x.Type(), v.Type(), true) {
		if conv.cond {
			a.failConds(v.(ssa.Instruction), Failure{Callee: conv.Have, Msg: "converted to " + typeString(v.Type())},
				marks.Cond{Pkg: marks.PkgPath(conv.Have), Key: marks.FuncKey(conv.Have)}, x)
			continue
		}
		a.fail(Failure{Pos: pos, Result: -1, Callee: conv.Have, Param: 0, Msg: fmt.Sprintf(
			"converted to %s, but %s doesn't keep the marks of the interface's method: %s", typeString(v.Type()), conv.Have.FullName(), conv.Msg)})
	}
}

// convert handles a conversion that doesn't change the value.
func (a *flow) convert(v, x ssa.Value) {
	s := a.value(x)
	if a.c.kind(v.Type()) == global && a.c.kind(x.Type()) != global {
		a.sink(s, Failure{Pos: position(v.(ssa.Instruction)), Result: -1, Msg: fmt.Sprintf("converted to %s, which is global", typeString(v.Type()))})
	}
	if isUintptr(v.Type()) {
		a.setRaw(v, s)
		return
	}
	a.set(v, s)
}

// conversion handles Convert and MultiConvert.
func (a *flow) conversion(v, x ssa.Value) {
	s := a.value(x)
	from, to := x.Type().Underlying(), v.Type().Underlying()
	switch {
	case isUintptr(to):
		// We follow the pointer as long as it stays in a register. That covers both
		// arithmetic and the arguments of a system call.
		a.setRaw(v, s)
	case isUintptr(from) && isUnsafePointer(to):
		if s.empty() {
			s = extSet
		}
		a.set(v, s)
	case isUintptr(from):
		a.sink(s, Failure{Pos: position(v.(ssa.Instruction)), Result: -1, Msg: "converted to an integer"})
	case isUnsafePointer(from) || isUnsafePointer(to):
		a.set(v, s)
	case a.c.kind(v.Type()) != pure:
		// Between a string and a slice, which copies. If a type parameter is involved, the
		// result could also be the operand.
		a.set(v, setOf(a.site(v.(ssa.Instruction))))
		if isTypeParam(v.Type()) || isTypeParam(x.Type()) {
			a.set(v, s)
		}
	}
}

func (a *flow) ret(i *ssa.Return) {
	f := i.Parent()
	if f != a.scope {
		// The results reach calls inside the scope through the rule for calls.
		if a.exposedFunc(f) {
			for _, r := range i.Results {
				a.sink(a.value(r), Failure{Pos: position(i), Result: -1, Msg: "returned from a function literal that other code can call"})
			}
		}
		return
	}
	for j, r := range i.Results {
		s := a.value(r)
		if j < len(a.allowed) && a.allowed[j] && !isUintptr(r.Type()) {
			// The caller treats the result as local. But it can call a closure that is
			// returned, and that closure must not return the local value.
			if a.lent.union(s) {
				a.changed = true
			}
			continue
		}
		res := j
		if isUintptr(r.Type()) {
			res = -1
		}
		a.sink(s, Failure{Pos: position(i), Result: res, Msg: "returned"})
	}
}

func (a *flow) goStmt(i *ssa.Go) {
	const msg = "used in a go statement"
	c := &i.Call
	a.sink(a.value(c.Value), Failure{Pos: position(i), Result: -1, Msg: msg})
	for _, arg := range c.Args {
		a.sink(a.value(arg), Failure{Pos: position(i), Result: -1, Msg: msg})
	}
}

// A callee is a function that a call may run.
type callee struct {
	fn    *types.Func   // the declared function, if known
	lit   *ssa.Function // a function literal in the scope
	marks *marks.Func   // nil if there are none
	recv  objset        // for a method value, the receiver
	bound bool          // recv is set, and marks have a receiver that the arguments don't

	recvVal ssa.Value // the value for recv

	// For fmt.Errorf, keepsOnly is set if we know that it keeps only the values in kept.
	kept      []ssa.Value
	keepsOnly bool
}

// call handles a call that finishes before the scope returns.
func (a *flow) call(instr ssa.CallInstruction, c *ssa.CallCommon) {
	if b, ok := c.Value.(*ssa.Builtin); ok && !c.IsInvoke() {
		a.builtin(instr, b, c.Args)
		return
	}
	args := c.Args
	if c.IsInvoke() {
		args = slices.Concat([]ssa.Value{c.Value}, c.Args)
	}
	for _, f := range a.callees(c) {
		a.callOne(instr, f, args)
	}
}

func (a *flow) callees(c *ssa.CallCommon) []callee {
	if c.IsInvoke() {
		return []callee{{fn: c.Method, marks: a.c.invokeMarks(c, a.met)}}
	}
	var r []callee
	unknown := false
	s := a.value(c.Value)
	for o := range s.all {
		if o < firstSite || a.objects[o].param > 0 {
			unknown = true
			continue
		}
		obj := a.objects[o]
		if obj.fn == nil {
			unknown = true
			continue
		}
		if !sameShape(obj, c.Signature()) {
			// The objects are merged from several places. A function of another type can't
			// be the one that is called here.
			continue
		}
		if obj.fn.Parent() != nil {
			if a.inScope(obj.fn) {
				r = append(r, callee{lit: obj.fn})
			} else {
				unknown = true
			}
			continue
		}
		f := a.c.declared(obj.fn)
		e := callee{fn: f}
		if f != nil {
			e.marks = a.c.src.Func(f)
			if f.FullName() == "fmt.Errorf" {
				e.kept, e.keepsOnly = a.errorfKept(c)
			}
		}
		if obj.closure != nil {
			// A method value.
			e.bound = true
			e.recvVal = obj.closure.Bindings[0]
			e.recv = a.value(e.recvVal)
			if a.c.interfaceMethod(obj.closure) != nil {
				e.marks = a.c.adjusted(obj.closure, e.marks)
			}
		}
		r = append(r, e)
	}
	if unknown || len(r) == 0 {
		m := a.c.valueMarks(c.Value)
		if a.c.namedMarks(c.Value) != nil {
			m = a.c.adjusted(c, m)
		}
		r = append(r, callee{marks: m})
	}
	return r
}

// wrapVerb matches %w, also with flags or an argument index.
var wrapVerb = regexp.MustCompile(`%[^a-zA-Z%]*w`)

var errorInterface = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// errorfKept returns the arguments that the result of a call to fmt.Errorf may keep. Those
// are the arguments for %w, and only if they are errors. It returns false if it can't tell
// what the arguments are.
func (a *flow) errorfKept(c *ssa.CallCommon) ([]ssa.Value, bool) {
	if format, ok := c.Args[0].(*ssa.Const); ok && format.Value != nil && !wrapVerb.MatchString(constant.StringVal(format.Value)) {
		return nil, true
	}
	if k, ok := c.Args[1].(*ssa.Const); ok && k.IsNil() {
		return nil, true // no arguments
	}
	// The compiler puts the arguments in a new array.
	slice, ok := c.Args[1].(*ssa.Slice)
	if !ok {
		return nil, false
	}
	array, ok := slice.X.(*ssa.Alloc)
	if !ok || array.Comment != "varargs" {
		return nil, false
	}
	var kept []ssa.Value
	for _, r := range *array.Referrers() {
		elem, ok := r.(*ssa.IndexAddr)
		if !ok {
			continue
		}
		for _, r := range *elem.Referrers() {
			st, ok := r.(*ssa.Store)
			if !ok {
				continue
			}
			if m, ok := st.Val.(*ssa.MakeInterface); ok && !types.Implements(m.X.Type(), errorInterface) {
				continue
			}
			kept = append(kept, st.Val)
		}
	}
	return kept, true
}

// sameShape reports whether the function in obj has as many parameters and results as sig.
func sameShape(obj object, sig *types.Signature) bool {
	count := func(s *types.Signature) int {
		if s.Recv() != nil {
			return s.Params().Len() + 1
		}
		return s.Params().Len()
	}
	return count(obj.fn.Signature) == count(sig) && obj.fn.Signature.Results().Len() == sig.Results().Len()
}

func (a *flow) inScope(f *ssa.Function) bool {
	for ; f != nil; f = f.Parent() {
		if f == a.scope {
			return true
		}
	}
	return false
}

func (a *flow) callOne(instr ssa.CallInstruction, f callee, args []ssa.Value) {
	if f.lit != nil {
		for j, p := range f.lit.Params {
			if isUintptr(p.Type()) {
				a.setRaw(p, a.value(args[j]))
			} else {
				a.set(p, a.value(args[j]))
			}
		}
		for _, b := range f.lit.Blocks {
			if ret, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); ok {
				for j, r := range ret.Results {
					a.setResult(instr, j, a.value(r))
				}
			}
		}
		return
	}

	var sets []objset
	var fixed []bool // whether the function can't store anything in the argument
	vals := args
	if f.bound {
		vals = slices.Concat([]ssa.Value{f.recvVal}, args)
		sets = append(sets, f.recv)
		fixed = append(fixed, false)
	}
	for _, arg := range args {
		sets = append(sets, a.value(arg))
		fixed = append(fixed, !a.c.holds(arg.Type()))
	}
	param := func(i int) marks.Param {
		if f.marks == nil || i >= len(f.marks.Params) {
			return marks.Param{}
		}
		return f.marks.Params[i]
	}
	// lentArgs holds everything that a local result could refer to (L12).
	var lentArgs objset
	for i, s := range sets {
		if s.empty() {
			continue
		}
		if f.keepsOnly && i == 1 {
			// Errorf reads all of its arguments, but keeps only some.
			a.lend(s)
			var kept objset
			for _, v := range f.kept {
				kept.union(a.value(v))
			}
			if a.final && a.tainted(s) && !a.tainted(kept) {
				// It prints them all.
				a.failConds(instr, Failure{Callee: f.fn, Param: i, Msg: "passed to fmt.Errorf"},
					marks.Cond{Pkg: "fmt", Key: "Sprintf", Param: 1}, vals[i])
			}
			s = kept
			if s.empty() {
				continue
			}
		}
		if param(i).Local {
			if !fixed[i] {
				a.lend(s)
			}
			if len(param(i).If) > 0 && f.fn != nil && a.final && a.tainted(s) {
				a.failConds(instr, Failure{Callee: f.fn, Param: i, Msg: "passed to " + calleeName(f.fn)},
					marks.Cond{Pkg: marks.PkgPath(f.fn), Key: marks.FuncKey(f.fn), Param: i}, vals[i])
			}
			lentArgs.union(a.reach(s))
			continue
		}
		if into := param(i).Into; len(into) > 0 && a.scope.Pkg != nil && f.fn != nil && f.fn.Pkg() == a.scope.Pkg.Pkg {
			a.lend(s)
			lentArgs.union(a.reach(s))
			for _, q := range into {
				if q < len(sets) {
					a.store(sets[q], s, position(instr), "passed to "+describeCallee(f, i))
				}
			}
			continue
		}
		a.sink(s, Failure{Pos: position(instr), Result: -1, Callee: f.fn, Param: i, Msg: "passed to " + describeCallee(f, i)})
	}
	sig := instr.Common().Signature()
	for j := range sig.Results().Len() {
		key := callResult{instr, j}
		var res marks.Result
		if f.marks != nil && j < len(f.marks.Results) {
			res = f.marks.Results[j]
		}
		switch {
		case a.src.call == instr && a.src.result == j:
			a.setResult(instr, j, deepSet)
		case isNew(res):
			// Nothing else refers to the result. What is in it could be anything that the
			// function has. It can also refer to itself.
			var typ types.Type
			if p, ok := sig.Results().At(j).Type().Underlying().(*types.Pointer); ok {
				typ = p.Elem()
			}
			o := a.object(key, object{typ: typ})
			in := setOf(o, ext)
			for _, p := range res.From {
				if p < len(sets) {
					in.union(a.reach(sets[p]))
				}
			}
			a.rawStore(setOf(o), in)
			a.setResult(instr, j, setOf(o))
			if len(res.From) == 0 || pointerLike(sig.Results().At(j).Type()) {
				continue
			}
			a.setResult(instr, j, extSet)
		default:
			a.setResult(instr, j, extSet)
		}
		for _, p := range res.From {
			if p < len(sets) {
				a.setResult(instr, j, a.reach(sets[p]))
			}
		}
		if res.Local {
			a.setResult(instr, j, lentArgs)
		}
	}
}

// typed returns the objects in s that a value of type t can refer to. We know the types
// only of new results, which seem to refer to themselves, and of functions.
func (a *flow) typed(t types.Type, s objset) objset {
	var r objset
	for o := range s.all {
		if canPointInto(t, a.objects[o].typ) && (a.objects[o].fn == nil || !isPointer(t)) {
			r.add(o)
		}
	}
	return r
}

func isPointer(t types.Type) bool {
	_, ok := t.Underlying().(*types.Pointer)
	return ok
}

// A callResult is the key of the object for a new result.
type callResult struct {
	instr ssa.CallInstruction
	index int
}

func (a *flow) setResult(instr ssa.CallInstruction, j int, s objset) {
	v := instr.Value()
	if v == nil {
		return // go or defer
	}
	if _, ok := v.Type().(*types.Tuple); ok {
		a.setTuple(v, j, s)
	} else {
		a.set(v, s)
	}
}

func (a *flow) builtin(instr ssa.CallInstruction, b *ssa.Builtin, args []ssa.Value) {
	v := instr.Value()
	set := func(s objset) {
		if v != nil {
			a.set(v, s)
		}
	}
	// elems returns what the elements of a slice or string refer to.
	elems := func(x ssa.Value) objset {
		switch a.c.elemKind(x.Type()) {
		case pure:
			return nil
		case global:
			return extSet
		}
		return a.load(a.value(x))
	}
	switch b.Name() {
	case "append":
		s := slices.Clone(a.value(args[0]))
		if len(args) > 1 {
			o := setOf(a.site(instr))
			a.rawStore(o, elems(args[0]))
			s.union(o)
			a.store(s, elems(args[1]), position(instr), "appended to a slice that outlives the function")
		}
		set(s)
	case "copy":
		a.store(a.value(args[0]), elems(args[1]), position(instr), "copied to a slice that outlives the function")
	case "recover":
		set(extSet)
	case "ssa:wrapnilchk", "Add", "Slice", "SliceData", "String", "StringData":
		set(a.value(args[0]))
	case "min", "max", "len", "cap", "real", "imag", "complex", "delete", "clear", "close",
		"print", "println", "new", "make", "Sizeof", "Alignof", "Offsetof", "ssa:deferstack":
	default:
		panic("locality: unknown builtin " + b.Name())
	}
}

func isUintptr(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.Uintptr
}

func isUnsafePointer(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.UnsafePointer
}

func typeString(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string { return p.Name() })
}

func describeAddr(v ssa.Value) string {
	switch v := v.(type) {
	case *ssa.Global:
		return "the global variable " + v.Name()
	case *ssa.FieldAddr:
		return "the field " + fieldName(v.X.Type(), v.Field) + " of an object that outlives the function"
	case *ssa.IndexAddr:
		return "a slice or array that outlives the function"
	case *ssa.FreeVar:
		return "the variable " + v.Name() + ", which outlives the function"
	}
	return "memory that outlives the function"
}

func fieldName(t types.Type, i int) string {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	if s, ok := t.Underlying().(*types.Struct); ok {
		return s.Field(i).Name()
	}
	return "?"
}

func calleeName(f *types.Func) string {
	name := cmp.Or(marks.FuncKey(f), f.Name())
	if f.Pkg() != nil {
		name = f.Pkg().Name() + "." + name
	}
	return name
}

func describeCallee(f callee, i int) string {
	if f.fn == nil {
		return "a function whose parameter isn't marked local"
	}
	name := calleeName(f.fn)
	if f.fn.Signature().Recv() != nil {
		if i == 0 {
			return name + ", whose receiver isn't local"
		}
		i--
	}
	ps := f.fn.Signature().Params()
	if i < ps.Len() {
		if n := ps.At(i).Name(); n != "" && n != "_" {
			return fmt.Sprintf("%s, whose parameter %s isn't local", name, n)
		}
	}
	return fmt.Sprintf("%s, whose parameter @arg%d isn't local", name, i)
}

// position returns the position of i, or one near it if it has none.
func position(i ssa.Instruction) token.Pos {
	if i.Pos().IsValid() {
		return i.Pos()
	}
	if c, ok := i.(ssa.CallInstruction); ok {
		// The body of a range-over-func loop.
		for _, arg := range c.Common().Args {
			if mc, ok := arg.(*ssa.MakeClosure); ok && mc.Fn.Pos().IsValid() {
				return mc.Fn.Pos()
			}
		}
	}
	instrs := i.Block().Instrs
	n := slices.Index(instrs, i)
	if v, ok := i.(ssa.Value); ok {
		// The value that is converted, if it was made just before.
		for _, op := range i.Operands(nil) {
			if x, ok := (*op).(ssa.Instruction); ok && x.Pos().IsValid() && x.Block() == i.Block() && slices.Index(instrs, x) >= n-5 {
				return x.Pos()
			}
		}
		for _, r := range *v.Referrers() {
			if _, ok := r.(*ssa.Phi); !ok && r.Pos().IsValid() {
				return r.Pos()
			}
		}
	}
	for d := 1; d < len(instrs); d++ {
		for _, j := range []int{n - d, n + d} {
			if 0 <= j && j < len(instrs) {
				if _, ok := instrs[j].(*ssa.Phi); !ok && instrs[j].Pos().IsValid() {
					return instrs[j].Pos()
				}
			}
		}
	}
	return i.Parent().Pos()
}
