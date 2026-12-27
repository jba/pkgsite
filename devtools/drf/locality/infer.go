// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"go/types"
	"slices"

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
	// on the parameters of a parameter. It can be nil.
	Seed func(*types.Func) *marks.Func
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
	}
}

// Func implements [Source].
func (n *Inferred) Func(f *types.Func) *marks.Func {
	if m, ok := n.Marks[f]; ok {
		if n.used != nil {
			n.used(f)
		}
		if n.current != nil && n.current.Pkg() != f.Pkg() && slices.ContainsFunc(m.Params, func(p marks.Param) bool { return len(p.Into) > 0 }) {
			// Other packages don't know about Into.
			m = m.Clone()
			for i := range m.Params {
				m.Params[i].Into = nil
			}
		}
		return m
	}
	return n.Base.Func(f)
}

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
	start := func(f *types.Func) bool {
		m := marks.NewFunc(f.Signature())
		if n.Seed != nil {
			if s := n.Seed(f); s != nil {
				m = s.Clone()
			}
		}
		any := !m.Empty()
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
		if any {
			n.Marks[f] = m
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
	for m := range impls {
		if start(m) {
			push(m)
		}
	}

	// users[f] holds the functions whose marks depend on those of f.
	users := map[*types.Func]map[*types.Func]bool{}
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
		if users[f] == nil {
			users[f] = map[*types.Func]bool{}
		}
		users[f][n.current] = true
	}
	defer func() { n.used, n.current = nil, nil }()

	lower := func(f *types.Func, param int, why Failure) {
		m := n.Marks[f]
		p := &m.Params[param]
		switch {
		case why.Result >= 0:
			m.AddFrom(why.Result, param)
		case len(why.Into) > 0:
			p.Local = false
			for _, q := range why.Into {
				if !slices.Contains(p.Into, q) {
					p.Into = append(p.Into, q)
				}
			}
			n.why(f, param, why)
		default:
			p.Local = false
			p.Into = nil
			for j := range m.Results {
				var from []int
				for _, p := range m.Results[j].From {
					if p != param {
						from = append(from, p)
					}
				}
				m.Results[j].From = from
			}
			n.why(f, param, why)
		}
		push(f)
		for u := range users[f] {
			push(u)
		}
	}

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
				fails := c.CheckParam(body, i, m)
				// If the parameter escapes, nothing else matters.
				for _, fl := range fails {
					if fl.Result < 0 && len(fl.Into) == 0 {
						fails = []Failure{fl}
						break
					}
				}
				for _, fl := range fails {
					if len(fl.Into) > 0 && !slices.ContainsFunc(fl.Into, func(q int) bool { return !slices.Contains(m.Params[i].Into, q) }) {
						continue // known already
					}
					lower(f, i, fl)
				}
			}
			continue
		}
		for _, impl := range impls[f] {
			for _, mm := range c.mismatches(n.Func(impl), m, impl.Signature()) {
				if mm.param < 0 || m.Params[mm.param].Assumed && mm.result < 0 {
					continue
				}
				lower(f, mm.param, Failure{Pos: impl.Pos(), Msg: "implemented by " + impl.FullName() + ", but " + mm.msg, Result: mm.result, Callee: impl, Param: mm.param})
			}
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
		m.Results[i].From = slices.DeleteFunc(m.Results[i].From, func(p int) bool { return !m.Params[p].Assumed })
	}
	return m
}
