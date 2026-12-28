// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"cmp"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/ssa"
)

// Inferred holds the marks of functions that Infer works out. It is a Source that uses
// Base for everything else.
type Inferred struct {
	Base  Source
	Marks map[*types.Func]*marks.Func
	// Why holds the reason that a parameter isn't local.
	Why map[*types.Func]map[int]Failure
	// Seed gives marks that Infer keeps: those with an assume, those on results, and those
	// on the parameters of a parameter. It can also give parameters that a result might be
	// a part of, whatever the code says. It can be nil.
	Seed func(*types.Func) *marks.Func
	// Unconditional reports whether the marks of f can't have conditions, because it
	// implements a method of an interface. It can be nil. Assumes gets the conditions that
	// need an assume in such a function, and others that a mark can't express; see NeedsAssume.
	Unconditional func(f *types.Func) bool
	Assumes       map[*types.Func][]marks.Cond
	byKey         map[string]*types.Func
	// hidden says which parameters are readonly, but have a mark that doesn't say so.
	hidden map[*types.Func][]bool
	// used is called for each function whose marks are looked up.
	used func(*types.Func)
	// current is the function that Infer is looking at.
	current *types.Func
}

// NewInferred returns an Inferred with no marks.
func NewInferred(base Source) *Inferred {
	return &Inferred{
		Base:  base,
		Marks: map[*types.Func]*marks.Func{},
		Why:   map[*types.Func]map[int]Failure{},

		Assumes: map[*types.Func][]marks.Cond{},
		byKey:   map[string]*types.Func{},
	}
}

// Func implements [Source].
func (n *Inferred) Func(f *types.Func) *marks.Func {
	if m, ok := n.Marks[f]; ok {
		if n.used != nil {
			n.used(f)
		}
		if n.current != nil && n.current.Pkg() != f.Pkg() {
			hidden := n.hidden[f]
			if slices.ContainsFunc(m.Params, func(p marks.Param) bool { return len(p.Into) > 0 }) || slices.Contains(hidden, true) ||
				n.hidden != nil && slices.ContainsFunc(m.Results, func(r marks.Result) bool { return r.New }) {
				// Other packages know only what the assumption files say.
				m = m.Clone()
				for i := range m.Params {
					m.Params[i].Into = nil
					if i < len(hidden) && hidden[i] {
						m.Params[i].ReadOnly = false
					}
				}
				for j := range m.Results {
					m.Results[j].New = m.Results[j].New && n.hidden == nil
				}
			}
		}
		return m
	}
	return n.Base.Func(f)
}

// Lookup implements [Source].
func (n *Inferred) Lookup(pkg, key string, sig *types.Signature) *marks.Func {
	if f := n.byKey[pkg+" "+key]; f != nil {
		return n.Func(f)
	}
	return n.Base.Lookup(pkg, key, sig)
}

// Conds implements [Source].
func (n *Inferred) Conds(pkg, key string, param int) []marks.Cond {
	if f := n.byKey[pkg+" "+key]; f != nil {
		if m := n.Func(f); m != nil {
			return m.Params[param].If
		}
		return nil
	}
	return n.Base.Conds(pkg, key, param)
}

// Shape implements [Source].
func (n *Inferred) Shape(pkg, key string) (marks.Shape, bool) { return n.Base.Shape(pkg, key) }

// Type implements [Source].
func (n *Inferred) Type(t *types.TypeName) *marks.Type { return n.Base.Type(t) }

// GlobalField implements [Source].
func (n *Inferred) GlobalField(t *types.TypeName, f string) bool { return n.Base.GlobalField(t, f) }

// Infer finds which parameters of the functions fns can be marked local, and which of
// their results have the locality of a parameter. It also does so for the methods of the
// interfaces ifaces, from the types that implement them: impls gives, for each method,
// methods that must keep its marks.
//
// It starts with the assumption that every parameter is local and that no result refers
// to one. Then it removes marks that can't be shown, until the rest support each other.
// So it finds the most marks that the checker accepts, including those of functions that
// call each other.
//
// The marks that Base has for these functions are ignored; see Seed.
func (n *Inferred) Infer(c *Checker, fns []*ssa.Function, impls map[*types.Func][]*types.Func) {
	bodies := map[*types.Func]*ssa.Function{}
	var work []*types.Func
	queued := map[*types.Func]bool{}
	push := func(f *types.Func) {
		if !queued[f] {
			queued[f] = true
			work = append(work, f)
		}
	}
	// notNew holds the results that might not be new. Until the end, all the parameters of
	// such a result are in Old; see arrows.
	notNew := map[*types.Func][]bool{}
	start := func(f *types.Func) bool {
		m := marks.NewFunc(f.Signature())
		if n.Seed != nil {
			if s := n.Seed(f); s != nil {
				m = s.Clone()
			}
		}
		any := !m.Empty()
		for j := range m.Results {
			// For an interface method, only what the assumption file says counts.
			m.Results[j].New = f.Signature().Recv() == nil || !types.IsInterface(f.Signature().Recv().Type())
		}
		off := 0
		if r := f.Signature().Recv(); r != nil {
			off = 1
			if m.Params[0].Global {
				any = true
			} else if c.kind(r.Type()) == reference {
				m.Params[0].Local = true
				any = true
			}
		}
		for i := range f.Signature().Params().Len() {
			if !m.Params[i+off].Global && c.kind(f.Signature().Params().At(i).Type()) == reference {
				m.Params[i+off].Local = true
				any = true
			}
		}
		notNew[f] = make([]bool, len(m.Results))
		for j, r := range m.Results {
			if r.New && len(r.Old) > 0 {
				m.Results[j].New = false
				notNew[f][j] = true
			}
		}
		if any {
			n.Marks[f] = m
			n.byKey[marks.PkgPath(f)+" "+marks.FuncKey(f)] = f
		}
		return any
	}
	for _, f := range fns {
		c.Prepare(f)
		if fn := c.declared(f); fn != nil && fn.Name() != "_" && len(f.Blocks) > 0 && start(fn) {
			bodies[fn] = f
			push(fn)
		}
	}
	order := slices.Clone(work) // the functions with bodies
	pushAll := func() {
		for _, f := range order {
			push(f)
		}
	}
	for _, m := range slices.SortedFunc(maps.Keys(impls), func(a, b *types.Func) int {
		return cmp.Or(strings.Compare(a.FullName(), b.FullName()), cmp.Compare(a.Pos(), b.Pos()))
	}) {
		if start(m) {
			push(m)
		}
	}

	// users[f] holds the functions whose marks depend on those of f.
	users := map[*types.Func][]*types.Func{}
	// The marks of a method that depend on its implementations might change. In the end,
	// they'll be marks that every implementation keeps.
	c.pending = func(m *types.Func) bool {
		_, ok := impls[m]
		return ok && n.Marks[m] != nil && !n.Marks[m].Params[0].Assumed
	}
	defer func() { c.pending = nil }()
	n.used = func(f *types.Func) {
		if n.current == nil || n.current == f {
			return
		}
		if !slices.Contains(users[f], n.current) {
			users[f] = append(users[f], n.current)
		}
	}
	defer func() { n.used, n.current = nil, nil }()

	changed := func(f *types.Func) {
		push(f)
		for _, u := range users[f] {
			push(u)
		}
	}
	// guess holds the parameters that are readonly as far as we know. We only want to know
	// for those with conditions, but they depend on others.
	guess := map[*types.Func][]bool{}
	for f := range bodies {
		m := n.Marks[f]
		guess[f] = make([]bool, len(m.Params))
		for i := range m.Params {
			if p := &m.Params[i]; p.Local && !p.ReadOnly && !p.Assumed {
				p.ReadOnly, guess[f][i] = true, true
			}
		}
	}

	// unknown says whether to add assumptions for parts that a condition can't name. We do
	// that only at the end, because conditions that we find later might cover such a part.
	unknown := false

	// require adds conditions to a mark, or assumptions.
	require := func(f *types.Func, param int, cs []marks.Cond) {
		p := &n.Marks[f].Params[param]
		added := false
		for _, c := range cs {
			same := func(d marks.Cond) bool { return d.ID() == c.ID() }
			if slices.ContainsFunc(p.If, same) || slices.ContainsFunc(p.Trusted, same) {
				continue
			}
			if !unknown && slices.Contains(c.Path, marks.StepUnknown) {
				continue
			}
			added = true
			if slices.Contains(c.Path, marks.StepUnknown) || n.Unconditional != nil && n.Unconditional(f) {
				p.Trusted = append(p.Trusted, c)
				n.Assumes[f] = append(n.Assumes[f], c)
			} else {
				p.If = append(p.If, c)
			}
		}
		if added {
			changed(f)
		}
	}

	setOld := func(f *types.Func, j int) {
		m := n.Marks[f]
		notNew[f][j] = true
		m.Results[j].New = false
		m.Results[j].Old = slices.Clone(m.Results[j].From)
		changed(f)
	}
	mightBeNew := func(f *types.Func, j int) bool {
		r := n.Marks[f].Results[j]
		return !r.Local && !notNew[f][j] && (r.New || len(r.From) > 0)
	}

	lower := func(f *types.Func, param int, why Failure) {
		m := n.Marks[f]
		p := &m.Params[param]
		switch {
		case why.Result >= 0:
			m.AddFrom(why.Result, param)
			if notNew[f][why.Result] {
				m.AddOld(why.Result, param)
			}
		case len(why.Into) > 0:
			p.Local = false
			p.If = nil
			for _, q := range why.Into {
				if !slices.Contains(p.Into, q) {
					p.Into = append(p.Into, q)
				}
			}
			n.why(f, param, why)
		default:
			p.Local = false
			p.Into = nil
			p.If = nil
			for j := range m.Results {
				r := &m.Results[j]
				same := func(p int) bool { return p == param }
				r.From = slices.DeleteFunc(slices.Clone(r.From), same)
				r.Old = slices.DeleteFunc(slices.Clone(r.Old), same)
				if notNew[f][j] {
					r.Old = slices.Clone(r.From)
				}
			}
			n.why(f, param, why)
		}
		changed(f)
	}

	// settle looks at the functions in work until nothing changes.
	settle := func() {
		for len(work) > 0 {
			f := work[0]
			work = work[1:]
			queued[f] = false
			n.current = f
			m := n.Marks[f]
			if body := bodies[f]; body != nil {
				for i := range m.Params {
					if p := m.Params[i]; p.Assumed || !p.Local && len(p.Into) == 0 {
						continue
					}
					a := c.checkParam(body, i, m)
					if a == nil {
						continue
					}
					fails := a.failures
					if g := guess[f]; g != nil && g[i] && m.Params[i].ReadOnly {
						a.mayChange(nil)
						if len(a.changes) > 0 {
							m.Params[i].ReadOnly = false
							changed(f)
						}
					}
					// If the parameter escapes, nothing else matters.
					for _, fl := range fails {
						if fl.Result < 0 && len(fl.Into) == 0 && len(fl.Conds) == 0 {
							fails = []Failure{fl}
							break
						}
					}
					for _, fl := range fails {
						if len(fl.Conds) > 0 {
							require(f, i, fl.Conds)
							continue
						}
						if len(fl.Into) > 0 && !slices.ContainsFunc(fl.Into, func(q int) bool { return !slices.Contains(m.Params[i].Into, q) }) {
							continue // known already
						}
						lower(f, i, fl)
					}
				}
				for j, old := range c.notNew(body, func(j int) bool { return mightBeNew(f, j) }) {
					if old {
						setOld(f, j)
					}
				}
				continue
			}
			for _, impl := range impls[f] {
				for _, mm := range c.mismatches(n.Func(impl), m, impl.Signature()) {
					if mm.old {
						if mightBeNew(f, mm.result) {
							setOld(f, mm.result)
						}
						continue
					}
					if mm.param < 0 || m.Params[mm.param].Assumed && mm.result < 0 {
						continue
					}
					lower(f, mm.param, Failure{Pos: impl.Pos(), Msg: "implemented by " + impl.FullName() + ", but " + mm.msg, Result: mm.result, Callee: impl, Param: mm.param})
				}
			}
		}
	}
	settle()

	// What we found on the way there might have depended on marks that are gone. So work out
	// the conditions again.
	n.hidden = map[*types.Func][]bool{}
	for f, g := range guess {
		h := make([]bool, len(g))
		for i := range g {
			h[i] = g[i] && !SaysReadOnly(n.Marks[f], i)
		}
		n.hidden[f] = h
	}
	for f, m := range n.Marks {
		var seed *marks.Func
		if n.Seed != nil {
			seed = n.Seed(f)
		}
		for i := range m.Params {
			p := &m.Params[i]
			p.If, p.Trusted = nil, nil
			if seed != nil && p.Local {
				p.If, p.Trusted = seed.Params[i].If, seed.Params[i].Trusted
			}
		}
	}
	clear(n.Assumes)
	pushAll()
	settle()
	// Now add the assumptions for parts that a condition can't name.
	unknown = true
	pushAll()
	settle()
	n.used = nil
	n.arrows(c, bodies, order, impls, notNew)
}

// arrows works out which parameters a result that isn't new might be a part of. The others
// can have ==>.
func (n *Inferred) arrows(c *Checker, bodies map[*types.Func]*ssa.Function, order []*types.Func, impls map[*types.Func][]*types.Func, notNew map[*types.Func][]bool) {
	type key struct {
		f *types.Func
		j int
	}
	parts := map[key][]int{}
	changed := true
	partsOf := func(f *types.Func, j int, r marks.Result) []int {
		if bodies[f] != nil {
			return oldParams(r.From, parts[key{f, j}], notNew[f][j])
		}
		// For the method of an interface, parts has more only for structs and arrays.
		return slices.Concat(r.Old, parts[key{f, j}])
	}
	addPart := func(k key, i int) {
		if !slices.Contains(parts[k], i) {
			parts[k] = append(parts[k], i)
			changed = true
		}
	}
	for f, m := range n.Marks {
		if n.Seed == nil || bodies[f] == nil {
			continue
		}
		if s := n.Seed(f); s != nil {
			for j, r := range s.Results {
				for _, i := range r.Old {
					if !m.Params[i].Assumed {
						addPart(key{f, j}, i)
					}
				}
			}
		}
	}
	type todo struct {
		key
		i int
		a *flow
	}
	var work []todo
	for _, f := range order {
		m, body := n.Marks[f], bodies[f]
		n.current = f
		for i, p := range m.Params {
			var a *flow
			for j, r := range m.Results {
				if !slices.Contains(r.From, i) || p.Assumed || r.Local {
					continue
				}
				if t := body.Signature.Results().At(j).Type(); len(r.Old) == 0 && !isAggregate(t) {
					continue
				}
				if a == nil {
					if a = c.checkParam(body, i, m); a == nil {
						break
					}
				}
				work = append(work, todo{key{f, j}, i, a})
			}
		}
	}
	for changed {
		changed = false
		for _, w := range work {
			n.current = w.f
			if !slices.Contains(parts[w.key], w.i) && w.a.mayBePart(w.j, partsOf) {
				addPart(w.key, w.i)
			}
		}
		for f, fs := range impls {
			m := n.Marks[f]
			if m == nil || m.Params[0].Assumed {
				continue
			}
			for j, r := range m.Results {
				if !isAggregate(f.Signature().Results().At(j).Type()) {
					continue
				}
				for _, impl := range fs {
					im := n.Func(impl)
					if im == nil {
						continue
					}
					for _, i := range partsOf(impl, j, im.Results[j]) {
						if slices.Contains(r.From, i) {
							addPart(key{f, j}, i)
						}
					}
				}
			}
		}
	}
	for f := range impls {
		if m := n.Marks[f]; m != nil && bodies[f] == nil {
			for j := range m.Results {
				for _, i := range parts[key{f, j}] {
					m.AddOld(j, i)
				}
			}
		}
	}
	for _, f := range order {
		m := n.Marks[f]
		for j := range m.Results {
			r := &m.Results[j]
			if slices.ContainsFunc(r.From, func(i int) bool { return m.Params[i].Assumed }) {
				continue
			}
			r.Old = oldParams(r.From, parts[key{f, j}], notNew[f][j])
		}
	}
}

func (n *Inferred) why(f *types.Func, param int, why Failure) {
	if n.Why[f] == nil {
		n.Why[f] = map[int]Failure{}
	}
	n.Why[f][param] = why
}

// SeedOf returns the part of m, marks from an assumption file, that Infer should keep. The
// rest is checked by working it out again.
func SeedOf(f *types.Func, m *marks.Func) *marks.Func {
	if m == nil {
		return nil
	}
	m = m.Clone()
	recv := f.Signature().Recv()
	if recv != nil && types.IsInterface(recv.Type()) {
		// There is no body to check, so the marks are promises. Each implementation is
		// checked against them.
		for i := range m.Params {
			if m.Params[i].Local {
				m.Params[i].Assumed = true
			}
		}
		return m
	}
	for i := range m.Params {
		t := types.Type(nil)
		if j := i - (len(m.Params) - f.Signature().Params().Len()); j >= 0 {
			t = f.Signature().Params().At(j).Type()
		}
		// Infer doesn't look at a uintptr that isn't marked.
		if !m.Params[i].Assumed && (t == nil || !isUintptr(t)) {
			m.Params[i].Local = false
		}
	}
	for i := range m.Results {
		computed := func(p int) bool { return !m.Params[p].Assumed }
		m.Results[i].From = slices.DeleteFunc(m.Results[i].From, computed)
		m.Results[i].Old = slices.DeleteFunc(m.Results[i].Old, computed)
	}
	return m
}

// NeedsAssume returns the conditions that need an assume above f. The keys of the result are
// parameters of f.
func (n *Inferred) NeedsAssume(f *types.Func) map[int][]marks.Cond {
	r := map[int][]marks.Cond{}
	for _, c := range n.Assumes[f] {
		for i, p := range n.Marks[f].Params {
			if p.Local && slices.ContainsFunc(p.Trusted, func(t marks.Cond) bool { return t.ID() == c.ID() }) {
				r[i] = append(r[i], c)
			}
		}
	}
	return r
}

// SaysReadOnly reports whether the marks in m, which Infer worked out, say that parameter i
// is readonly. They do so only if it matters for the parameter's conditions. This relies on
// the readonly marks of other functions, which nothing checks.
func SaysReadOnly(m *marks.Func, i int) bool {
	p := m.Params[i]
	return p.Local && p.ReadOnly && len(p.If) > 0 &&
		!slices.ContainsFunc(m.Results, func(r marks.Result) bool { return slices.Contains(r.From, i) })
}
