// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"fmt"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/ssa"
)

// A Checker checks functions in SSA form.
type Checker struct {
	src   Source
	kinds map[types.Type]kind
	// litMarks holds the marks of the parameters of function literals, from the types and
	// parameters that the literals are used as (L9.2).
	litMarks map[*ssa.Parameter]*marks.Func
	// Assumed is called for each assumption about the dynamic type of an interface value.
	Assumed func(pos token.Pos, msg string)
	// TrustAsserts says what to do when a value is asserted to an interface type and a
	// method is then called. If it is false, the method has the worst marks (T4, T6). If
	// it is true, the method has the marks in the interface type, as if there were an
	// assume, and the checker calls Assumed.
	TrustAsserts bool
	// AssumeAt returns the assume directives that cover the statement at pos (T3).
	AssumeAt func(pos token.Pos) []marks.Directive
	// pending reports whether the marks of an interface's method aren't known yet. It is
	// set only while Infer works.
	pending func(*types.Func) bool
	// trustUsed is called for each condition in an assume that is needed. It can be nil.
	trustUsed func(*types.Func, marks.Cond)
	// adjust changes the marks of a method at a call. It can be nil. See needs.go.
	adjust func(callSite, *marks.Func) *marks.Func
}

// NewChecker returns a Checker that gets marks from src.
func NewChecker(src Source) *Checker {
	return &Checker{
		src:      src,
		kinds:    map[types.Type]kind{},
		litMarks: map[*ssa.Parameter]*marks.Func{},
	}
}

// analyze follows a local value in scope. If it is a parameter, m holds its marks.
func (c *Checker) analyze(scope *ssa.Function, src source, allowed []bool, m *marks.Param) *flow {
	a := &flow{
		c:       c,
		scope:   scope,
		src:     src,
		allowed: allowed,
		objects: make([]object, firstSite),
		hp:      []objset{setOf(deep), setOf(deep), setOf(ext)},
		visible: setOf(deep, ext),
		sites:   map[any]int{},
		pt:      map[ssa.Value]*objset{},
		tuples:  map[ssa.Value][]objset{},

		usedTrust: map[int]bool{},
	}
	if p := src.param; p != nil && m != nil {
		a.conds, a.trusted = m.If, m.Trusted
		if fn := c.declared(scope); fn != nil {
			// A call of the function itself needs nothing more.
			self := marks.Cond{Pkg: marks.PkgPath(fn), Key: marks.FuncKey(fn), Param: slices.Index(scope.Params, p)}
			a.conds = append(slices.Clone(a.conds), self)
		}
	}
	a.run()
	if c.trustUsed != nil {
		for i := range a.usedTrust {
			c.trustUsed(c.declared(scope), a.trusted[i])
		}
	}
	return a
}

// declared returns the declared function that f is an instance or wrapper of.
func (c *Checker) declared(f *ssa.Function) *types.Func {
	if o := f.Origin(); o != nil {
		f = o
	}
	fn, _ := f.Object().(*types.Func)
	if fn == nil {
		return nil
	}
	return fn.Origin()
}

// globalField reports whether v is a field that is marked global, or its address.
func (c *Checker) globalField(v ssa.Value) bool {
	var t types.Type
	var i int
	switch v := v.(type) {
	case *ssa.FieldAddr:
		t, i = v.X.Type().Underlying().(*types.Pointer).Elem(), v.Field
	case *ssa.Field:
		t, i = v.X.Type(), v.Field
	default:
		return false
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	s, ok := n.Underlying().(*types.Struct)
	return ok && c.src.GlobalField(n.Origin().Obj(), s.Field(i).Name())
}

// typeMarks returns the marks of the function type t, if it has a name and is marked.
func (c *Checker) typeMarks(t types.Type) *marks.Func {
	if n, ok := types.Unalias(t).(*types.Named); ok {
		if m := c.src.Type(n.Origin().Obj()); m != nil {
			return m.Func
		}
	}
	return nil
}

// strip follows v back through instructions that don't change the value.
func strip(v ssa.Value) ssa.Value {
	for range 100 {
		switch x := v.(type) {
		case *ssa.ChangeType:
			v = x.X
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.Extract:
			if ta, ok := x.Tuple.(*ssa.TypeAssert); ok && x.Index == 0 {
				return ta
			}
			return v
		case *ssa.FreeVar:
			b := binding(x)
			if b == nil {
				return v
			}
			v = b
		case *ssa.UnOp:
			// A variable that is captured or whose address is taken, and is set once.
			if x.Op != token.MUL {
				return v
			}
			al, ok := strip(x.X).(*ssa.Alloc)
			if !ok {
				return v
			}
			val := onlyStore(al)
			if val == nil {
				return v
			}
			v = val
		default:
			return v
		}
	}
	return v
}

// binding returns the value that fv is bound to, if there is only one.
func binding(fv *ssa.FreeVar) ssa.Value {
	f := fv.Parent()
	if f.Parent() == nil {
		return nil
	}
	i := slices.Index(f.FreeVars, fv)
	var r ssa.Value
	for _, b := range f.Parent().Blocks {
		for _, instr := range b.Instrs {
			if mc, ok := instr.(*ssa.MakeClosure); ok && mc.Fn == f {
				if r != nil && r != mc.Bindings[i] {
					return nil
				}
				r = mc.Bindings[i]
			}
		}
	}
	return r
}

// onlyStore returns the value stored in al, if al is set once and is otherwise only
// loaded or captured by function literals that don't set it.
func onlyStore(al *ssa.Alloc) ssa.Value {
	var val ssa.Value
	var visit func(addr ssa.Value) bool
	visit = func(addr ssa.Value) bool {
		for _, ref := range *addr.Referrers() {
			switch ref := ref.(type) {
			case *ssa.Store:
				if ref.Addr != addr || val != nil {
					return false
				}
				val = ref.Val
			case *ssa.UnOp, *ssa.DebugRef:
			case *ssa.MakeClosure:
				for i, b := range ref.Bindings {
					if b == addr {
						f := ref.Fn.(*ssa.Function)
						if f.Parent() == nil || !visit(f.FreeVars[i]) {
							return false
						}
					}
				}
			default:
				return false
			}
		}
		return true
	}
	if !visit(al) {
		return nil
	}
	return val
}

// valueMarks returns the marks of a function value, or nil if it has none.
func (c *Checker) valueMarks(v ssa.Value) *marks.Func {
	if m := c.typeMarks(v.Type()); m != nil {
		return m
	}
	x := strip(v)
	if m := c.typeMarks(x.Type()); m != nil {
		return m
	}
	switch x := x.(type) {
	case *ssa.Parameter:
		f := x.Parent()
		if f.Parent() != nil {
			return c.litMarks[x]
		}
		if fn := c.declared(f); fn != nil {
			if m := c.src.Func(fn); m != nil {
				return m.Params[slices.Index(f.Params, x)].Func
			}
		}
	case *ssa.Extract:
		if call, ok := x.Tuple.(*ssa.Call); ok {
			return c.resultMarks(call, x.Index)
		}
	case *ssa.Call:
		return c.resultMarks(x, 0)
	case *ssa.TypeAssert:
		if sig, ok := x.AssertedType.Underlying().(*types.Signature); ok && c.AssumeAt != nil {
			// The name in the directive is the variable, so it isn't in sig.
			var ds []marks.Directive
			for _, d := range c.AssumeAt(x.Pos()) {
				d.Names = slices.Clone(d.Names)
				for i, n := range d.Names {
					for j := range n {
						if n[j] == '.' {
							d.Names[i] = n[j+1:]
							break
						}
					}
				}
				ds = append(ds, d)
			}
			m, _ := marks.ResolveFunc(sig, ds)
			return m
		}
	}
	return nil
}

func (c *Checker) resultMarks(call *ssa.Call, i int) *marks.Func {
	f := call.Call.StaticCallee()
	if f == nil || f.Parent() != nil {
		return nil
	}
	fn := c.declared(f)
	if fn == nil {
		return nil
	}
	m := c.src.Func(fn)
	if m == nil {
		return nil
	}
	return m.Results[i].Func
}

// invokeMarks returns the marks of the interface method that call invokes. If the value was
// asserted to the interface, then met says whether a condition covers the assertion. It can
// be nil.
func (c *Checker) invokeMarks(call *ssa.CallCommon, met func(*ssa.TypeAssert) bool) *marks.Func {
	return c.adjusted(call, c.invokeMarks1(call, met))
}

func (c *Checker) invokeMarks1(call *ssa.CallCommon, met func(*ssa.TypeAssert) bool) *marks.Func {
	m := c.src.Func(call.Method.Origin())
	if m == nil {
		return nil
	}
	ta := assertion(call.Value, 0)
	if ta == nil {
		return m
	}
	// The value came from an assertion to an interface type. Methods that it already had
	// aren't unknown (T8).
	if i, ok := ta.X.Type().Underlying().(*types.Interface); ok {
		for o := range i.Methods() {
			if o.Origin() == call.Method.Origin() {
				return m
			}
		}
	}
	if met != nil && met(ta) {
		return m
	}
	if c.AssumeAt != nil && len(c.AssumeAt(ta.Pos())) > 0 || c.TrustAsserts {
		if c.Assumed != nil {
			c.Assumed(ta.Pos(), fmt.Sprintf("the method %s of the dynamic type keeps the marks of %s", call.Method.Name(), typeString(ta.AssertedType)))
		}
		return m
	}
	w := marks.NewFunc(call.Method.Signature())
	for i := range w.Results {
		w.Results[i].Local = true
	}
	return w
}

// assertion returns an assertion to an interface type that v could come from, or nil.
func assertion(v ssa.Value, depth int) *ssa.TypeAssert {
	if depth > 5 {
		return nil
	}
	switch x := strip(v).(type) {
	case *ssa.TypeAssert:
		if types.IsInterface(x.AssertedType) {
			return x
		}
	case *ssa.Phi:
		for _, e := range x.Edges {
			if ta := assertion(e, depth+1); ta != nil {
				return ta
			}
		}
	}
	return nil
}

// A use is a place where a function value is used as a type or parameter that has marks.
type use struct {
	pos  token.Pos
	val  ssa.Value
	want *marks.Func
	what string
}

// uses returns the function values in scope that must keep the marks of what they are
// used as (L9, T2). It doesn't include the bodies of function literals.
func (c *Checker) uses(scope *ssa.Function) []use {
	var r []use
	add := func(pos token.Pos, v ssa.Value, want *marks.Func, what string) {
		if !want.Empty() {
			r = append(r, use{pos, v, want, what})
		}
	}
	for _, b := range scope.Blocks {
		for _, instr := range b.Instrs {
			if ct, ok := instr.(*ssa.ChangeType); ok {
				add(position(ct), ct.X, c.typeMarks(ct.Type()), "converted to "+typeString(ct.Type()))
			}
			ci, ok := instr.(ssa.CallInstruction)
			if !ok {
				continue
			}
			com := ci.Common()
			var m *marks.Func
			var name string
			if com.IsInvoke() {
				m = c.invokeMarks(com, nil)
				name = com.Method.Name()
			} else if f := com.StaticCallee(); f != nil && f.Parent() == nil {
				if fn := c.declared(f); fn != nil {
					m = c.src.Func(fn)
					name = fn.Name()
				}
			} else if _, ok := com.Value.(*ssa.Builtin); !ok {
				m = c.valueMarks(com.Value)
				name = "a function value"
			}
			if m == nil {
				continue
			}
			off := 0
			if com.IsInvoke() {
				off = 1
			}
			for i, arg := range com.Args {
				if i+off < len(m.Params) {
					add(position(ci), arg, m.Params[i+off].Func, "passed to "+name)
				}
			}
		}
	}
	return r
}

// CheckFunc checks the marks m of the declared function f, including the function
// literals in it.
func (c *Checker) CheckFunc(f *ssa.Function, m *marks.Func) []Failure {
	c.Prepare(f)
	var fails []Failure
	for i := range f.Params {
		if m != nil && m.Params[i].Local && !m.Params[i].Assumed {
			fails = append(fails, c.CheckParam(f, i, m)...)
		}
	}
	fails = append(fails, c.checkArrows(f, m)...)
	return append(fails, c.checkBody(f, m, map[*ssa.Function]bool{})...)
}

// allowedResults returns the results through which a local parameter may be returned.
func allowedResults(m *marks.Func, param int) []bool {
	if m == nil {
		return nil
	}
	r := make([]bool, len(m.Results))
	for i, res := range m.Results {
		r[i] = res.Local || param >= 0 && slices.Contains(res.From, param)
	}
	return r
}

// CheckParam checks that parameter i of f doesn't escape, except as m allows.
func (c *Checker) CheckParam(f *ssa.Function, i int, m *marks.Func) []Failure {
	if a := c.checkParam(f, i, m); a != nil {
		return a.failures
	}
	return nil
}

// checkParam returns the analysis for CheckParam, or nil if there is nothing to check.
func (c *Checker) checkParam(f *ssa.Function, i int, m *marks.Func) *flow {
	p := f.Params[i]
	var pm *marks.Param
	if m != nil {
		pm = &m.Params[i]
	}
	if isUintptr(p.Type()) {
		return c.analyze(f, source{param: p}, nil, pm)
	}
	if k := c.kind(p.Type()); k == pure || k == global && (pm == nil || !pm.Explicit) {
		return nil
	}
	return c.analyze(f, source{param: p}, allowedResults(m, i), pm)
}

// checkBody checks everything in f except its marked parameters: the results of calls that
// are marked local, and the function literals that must keep marks.
func (c *Checker) checkBody(f *ssa.Function, m *marks.Func, done map[*ssa.Function]bool) []Failure {
	if done[f] {
		return nil
	}
	done[f] = true
	var fails []Failure
	for _, u := range c.uses(f) {
		fails = append(fails, c.checkUse(f, u)...)
	}
	for _, b := range f.Blocks {
		for _, instr := range b.Instrs {
			call, ok := instr.(*ssa.Call)
			if !ok {
				continue
			}
			var cm *marks.Func
			if call.Call.IsInvoke() {
				cm = c.invokeMarks(&call.Call, nil)
			} else if sc := call.Call.StaticCallee(); sc != nil && sc.Parent() == nil {
				if fn := c.declared(sc); fn != nil {
					cm = c.src.Func(fn)
				}
			} else if _, ok := call.Call.Value.(*ssa.Builtin); !ok {
				cm = c.valueMarks(call.Call.Value)
			}
			if cm == nil {
				continue
			}
			for j, r := range cm.Results {
				k := c.kind(call.Call.Signature().Results().At(j).Type())
				if r.Local && (k == reference || k == global && r.Explicit) {
					for _, fl := range c.analyze(f, source{call: call, result: j}, allowedResults(m, -1), nil).failures {
						fl.Full = true
						fl.Msg = "the local result of a call is " + fl.Msg
						fails = append(fails, fl)
					}
				}
			}
		}
	}
	for _, g := range f.AnonFuncs {
		fails = append(fails, c.checkBody(g, nil, done)...)
	}
	return fails
}

// checkUse checks that the function value in u keeps the marks that it must have.
func (c *Checker) checkUse(scope *ssa.Function, u use) []Failure {
	switch x := strip(u.val).(type) {
	case *ssa.Const:
		return nil // nil
	case *ssa.MakeClosure:
		fn := x.Fn.(*ssa.Function)
		if fn.Parent() != nil {
			return c.checkLit(fn, u)
		}
		if d := c.declared(fn); d != nil {
			// A method value. Its marks have a receiver, but the type doesn't.
			have := c.src.Func(d)
			if have != nil {
				have = dropRecv(have)
			}
			if msg := c.covers(have, u.want, x.Type().Underlying().(*types.Signature)); msg != "" {
				return []Failure{{Pos: u.pos, Result: -1, Full: true, Msg: fmt.Sprintf("%s is %s, but %s", d.Name(), u.what, msg)}}
			}
			return nil
		}
	case *ssa.Function:
		if x.Parent() != nil {
			return c.checkLit(x, u)
		}
		if d := c.declared(x); d != nil {
			sig := d.Signature()
			if msg := c.covers(c.src.Func(d), u.want, sig); msg != "" {
				return []Failure{{Pos: u.pos, Result: -1, Full: true, Msg: fmt.Sprintf("%s is %s, but %s", d.Name(), u.what, msg)}}
			}
			return nil
		}
	}
	sig := u.val.Type().Underlying().(*types.Signature)
	if msg := c.covers(c.valueMarks(u.val), u.want, sig); msg != "" {
		return []Failure{{Pos: u.pos, Result: -1, Full: true, Msg: fmt.Sprintf("a function value is %s, but %s", u.what, msg)}}
	}
	return nil
}

func dropRecv(m *marks.Func) *marks.Func {
	m = m.Clone()
	m.Params = m.Params[1:]
	for i := range m.Results {
		shift := func(ps []int) []int {
			var r []int
			for _, p := range ps {
				if p > 0 {
					r = append(r, p-1)
				}
			}
			return r
		}
		old := len(m.Results[i].Old) > 0
		m.Results[i].From = shift(m.Results[i].From)
		m.Results[i].Old = shift(m.Results[i].Old)
		if old && len(m.Results[i].Old) == 0 {
			m.Results[i].Old = slices.Clone(m.Results[i].From)
		}
	}
	return m
}

func (c *Checker) checkLit(f *ssa.Function, u use) []Failure {
	var fails []Failure
	for i, p := range f.Params {
		w := u.want.Params[i]
		if w.Local {
			for _, fl := range c.CheckParam(f, i, u.want) {
				fl.Full = true
				fl.Msg = fmt.Sprintf("%s, a parameter of a function literal that is %s, is %s", p.Name(), u.what, fl.Msg)
				fails = append(fails, fl)
			}
		}
	}
	return fails
}

// covers returns "" if a function with the marks have can be used where the marks are want
// (L9), and otherwise the reason that it can't. The signature is that of have.
func (c *Checker) covers(have, want *marks.Func, sig *types.Signature) string {
	for _, m := range c.mismatches(have, want, sig) {
		return m.msg
	}
	return ""
}

// A mismatch is a reason that a function can't be used where it needs other marks.
type mismatch struct {
	msg string
	// param is the index of a parameter that isn't local, or that a result refers to. It is
	// -1 if there is none.
	param int
	// cond means that the parameter is local, but only on a condition.
	cond bool
	// result is the index of a result that refers to a parameter or is local, or -1.
	result int
	old    bool // the result might not be new
}

// mismatches returns all the reasons for covers.
func (c *Checker) mismatches(have, want *marks.Func, sig *types.Signature) []mismatch {
	var r []mismatch
	if have == nil {
		have = &marks.Func{}
	}
	if want == nil {
		want = &marks.Func{}
	}
	var ptypes []types.Type
	if sig.Recv() != nil && max(len(have.Params), len(want.Params)) != sig.Params().Len() {
		ptypes = append(ptypes, sig.Recv().Type())
	}
	for v := range sig.Params().Variables() {
		ptypes = append(ptypes, v.Type())
	}
	paramOf := func(m *marks.Func, i int) marks.Param {
		if i < len(m.Params) {
			return m.Params[i]
		}
		return marks.Param{}
	}
	resultOf := func(m *marks.Func, i int) marks.Result {
		if i < len(m.Results) {
			return m.Results[i]
		}
		return marks.Result{}
	}
	name := func(i int) string {
		if len(ptypes) > sig.Params().Len() {
			if i == 0 {
				return "its receiver"
			}
			i--
		}
		if n := sig.Params().At(i).Name(); n != "" && n != "_" {
			return "its parameter " + n
		}
		return fmt.Sprintf("its parameter @arg%d", i)
	}
	for i, t := range ptypes {
		h, w := paramOf(have, i), paramOf(want, i)
		if w.Local && !h.Local && c.kind(t) == reference {
			r = append(r, mismatch{msg: name(i) + " isn't local", param: i, result: -1})
		}
		if w.Local && h.Local && !c.condsCover(w.If, h.If) && c.kind(t) == reference {
			r = append(r, mismatch{msg: name(i) + " is local only on a condition", param: i, result: -1, cond: true})
		}
		// If the function expects more of a callback than its caller promises, that is
		// an error.
		if !h.Func.Empty() {
			if fs, ok := t.Underlying().(*types.Signature); ok {
				if len(c.mismatches(w.Func, h.Func, fs)) > 0 {
					r = append(r, mismatch{msg: name(i) + " needs a function with more marks", param: i, result: -1})
				}
			}
		}
	}
	for j := range sig.Results().Len() {
		if c.kind(sig.Results().At(j).Type()) != reference {
			continue
		}
		h, w := resultOf(have, j), resultOf(want, j)
		if w.Local {
			continue
		}
		if h.Local {
			r = append(r, mismatch{msg: fmt.Sprintf("its result %d is local", j), param: -1, result: j})
		}
		for _, p := range h.From {
			if paramOf(want, p).Local && !slices.Contains(w.From, p) {
				r = append(r, mismatch{msg: fmt.Sprintf("its result %d is local if %s is", j, name(p)), param: p, result: j})
			}
		}
		if (len(w.From) > 0 || w.New) && isNew(w) && !isNew(h) && !isAggregate(sig.Results().At(j).Type()) {
			r = append(r, mismatch{msg: fmt.Sprintf("its result %d might not be new", j), param: -1, result: j, old: true})
		}
	}
	return r
}

// Prepare finds the marks of the parameters of the function literals in f. It must be
// called before the other methods that check f.
func (c *Checker) Prepare(f *ssa.Function) {
	for _, u := range c.uses(f) {
		var lit *ssa.Function
		switch x := strip(u.val).(type) {
		case *ssa.MakeClosure:
			lit = x.Fn.(*ssa.Function)
		case *ssa.Function:
			lit = x
		}
		if lit == nil || lit.Parent() == nil {
			continue
		}
		for i, p := range lit.Params {
			if w := u.want.Params[i]; !w.Func.Empty() {
				c.litMarks[p] = w.Func
			}
		}
	}
	for _, g := range f.AnonFuncs {
		c.Prepare(g)
	}
}

// A Conversion is a conversion to an interface type of a type that doesn't keep the marks
// of a method.
type Conversion struct {
	Pos    token.Pos
	Type   types.Type
	Method *types.Func // the method of the interface
	Have   *types.Func // the method of the type
	Msg    string
	cond   bool // the receiver is local, but only on a condition
}

// CheckConversions checks the conversions to interface types in f (L9.1).
func (c *Checker) CheckConversions(f *ssa.Function) []Conversion {
	var r []Conversion
	for _, b := range f.Blocks {
		for _, instr := range b.Instrs {
			switch i := instr.(type) {
			case *ssa.MakeInterface:
				r = append(r, c.CheckImplements(position(i), i.X.Type(), i.Type())...)
			case *ssa.ChangeInterface:
				r = append(r, c.CheckImplements(position(i), i.X.Type(), i.Type())...)
			}
		}
	}
	for _, g := range f.AnonFuncs {
		r = append(r, c.CheckConversions(g)...)
	}
	return r
}

// CheckImplements checks that the methods of t keep the marks in the interface type.
// It ignores the marks on the receiver. They matter only if the value is local, so the
// rules for instructions check them.
func (c *Checker) CheckImplements(pos token.Pos, t, iface types.Type) []Conversion {
	return c.implements(pos, t, iface, false)
}

// implements returns the methods of t that don't keep the marks that the interface has
// for the receiver, if recv is true, or the other marks.
func (c *Checker) implements(pos token.Pos, t, iface types.Type, recv bool) []Conversion {
	var r []Conversion
	it, ok := iface.Underlying().(*types.Interface)
	if !ok || it.NumMethods() == 0 {
		return nil
	}
	var mset *types.MethodSet
	for m := range it.Methods() {
		if recv && c.pending != nil && c.pending(m.Origin()) {
			continue
		}
		want := c.src.Func(m.Origin())
		if mset == nil {
			mset = types.NewMethodSet(t)
		}
		sel := mset.Lookup(m.Pkg(), m.Name())
		if sel == nil {
			continue // the type set of a type parameter
		}
		fn := sel.Obj().(*types.Func).Origin()
		if fn == m.Origin() {
			continue
		}
		for _, mm := range c.mismatches(c.src.Func(fn), want, fn.Signature()) {
			if (mm.param == 0) == recv {
				r = append(r, Conversion{pos, t, m.Origin(), fn, mm.msg, mm.cond})
				break
			}
		}
	}
	return r
}
