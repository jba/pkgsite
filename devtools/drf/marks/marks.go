// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package marks reads drf directives, from Go source and from assumption files.
//
// The directives are defined in the document "Modes in Go"
// (https://claude.ai/artifact/1634ALJ8ohZJ6A25ttr6wT). Rule numbers in comments, such
// as L12, refer to it. This package knows the syntax of every directive, but it keeps
// only what a checker for locality needs.
package marks

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strconv"
	"strings"
)

// A Func holds the marks of a function or of a method of an interface.
//
// There is one Param for each parameter. If the function has a receiver, it is the
// first one, as in the arguments of a call in SSA form.
type Func struct {
	Params  []Param
	Results []Result
}

// A Param holds the marks of a parameter.
type Param struct {
	Local bool // the function doesn't let the parameter escape
	// Explicit means that a directive says local, and not just that a result has the
	// locality of the parameter. Only an explicit mark replaces the default mode of a type (T17).
	Explicit bool
	// Assumed means that Local comes from an assume directive, so it isn't checked.
	Assumed bool
	// Global means that the parameter is marked global, so a tool shouldn't work out
	// that it is local.
	Global bool
	// Into lists the parameters that the function may store this one in, directly in the
	// memory that they refer to. If it isn't
	// empty, the parameter isn't local, but it doesn't escape in any other way. There is
	// no directive for that. The checker works it out, and uses it only within a package.
	Into []int `json:"-"`
	Func *Func // for a parameter of function type, the marks of its parameters and results
	// If holds the conditions on Local (T21). All of them must hold.
	If []Cond `json:",omitempty"`
	// Trusted holds conditions that an assume directive says are met.
	Trusted []Cond `json:"-"`
	// ReadOnly means that the parameter is marked readonly or immutable. That isn't checked.
	ReadOnly bool
}

// A Result holds the marks of a result.
type Result struct {
	Local    bool // the result is local (L12)
	Explicit bool // a directive says local, as for Param
	// From lists the parameters that the result has the locality of (T18, T19).
	From []int
	// Old lists those in From that have <==> rather than ==>. If there are none, the result
	// is new: nothing else refers to its memory. Otherwise it might be a part of one of
	// these parameters, or something else that isn't new.
	Old []int
	// New means that the result is new, even if it doesn't refer to a parameter. There is
	// no directive for that. Like Param.Into, the checker works it out, and uses it only
	// within a package.
	New bool `json:"-"`
	// Unique means that nothing else refers to the result (U5).
	Unique bool
	Func   *Func // for a result of function type
}

// NewFunc returns a Func with no marks for sig.
func NewFunc(sig *types.Signature) *Func {
	n := sig.Params().Len()
	if sig.Recv() != nil {
		n++
	}
	return &Func{Params: make([]Param, n), Results: make([]Result, sig.Results().Len())}
}

// Clone returns a deep copy of f.
func (f *Func) Clone() *Func {
	if f == nil {
		return nil
	}
	g := &Func{Params: slices.Clone(f.Params), Results: slices.Clone(f.Results)}
	for i := range g.Params {
		g.Params[i].Func = g.Params[i].Func.Clone()
		g.Params[i].Into = slices.Clone(g.Params[i].Into)
		g.Params[i].If = slices.Clone(g.Params[i].If)
		g.Params[i].Trusted = slices.Clone(g.Params[i].Trusted)
	}
	for i := range g.Results {
		g.Results[i].Func = g.Results[i].Func.Clone()
		g.Results[i].From = slices.Clone(g.Results[i].From)
		g.Results[i].Old = slices.Clone(g.Results[i].Old)
	}
	return g
}

// AddFrom records that result r has the locality of parameter p.
func (f *Func) AddFrom(r, p int) {
	if !slices.Contains(f.Results[r].From, p) {
		f.Results[r].From = append(f.Results[r].From, p)
		slices.Sort(f.Results[r].From)
	}
}

// AddOld records that result r might not be new, as [Func.AddFrom] does for its locality.
func (f *Func) AddOld(r, p int) {
	f.AddFrom(r, p)
	if !slices.Contains(f.Results[r].Old, p) {
		f.Results[r].Old = append(f.Results[r].Old, p)
		slices.Sort(f.Results[r].Old)
	}
}

// Empty reports whether f has no marks.
func (f *Func) Empty() bool {
	if f == nil {
		return true
	}
	for _, p := range f.Params {
		if p.Local || !p.Func.Empty() {
			return false
		}
	}
	for _, r := range f.Results {
		if r.Local || r.Unique || len(r.From) > 0 || !r.Func.Empty() {
			return false
		}
	}
	return true
}

// A Type holds the marks of a type declaration.
type Type struct {
	Global bool  // values of the type are global (T12)
	Func   *Func // for a function type, the marks of its parameters and results (T1)
}

// A Directive is a parsed directive.
type Directive struct {
	Pos    token.Pos
	Text   string
	Assume bool     // an assume directive
	Modes  []string // empty for an assert, or for an assume without modes
	Names  []string // empty if the directive is about the declaration as a whole
	// Equal holds the two names in an assert about locality or about all modes, or on
	// either side of an arrow.
	Equal [2]string
	// Arrow is "<==>", "==>" or "<==", if the directive has one.
	Arrow string
	// Asserted is the type assertion in "assume x.(T) ==> (@local x).M()", formatted by
	// [types.ExprString]. The directive says that if x has the type T, then its methods
	// keep the marks after the arrow.
	Asserted string
	// Promise is the text after the arrow in such a directive. It can be empty.
	Promise string
	// Conds holds the conditions after "if", or the one in an assume directive that has
	// a function call.
	Conds []ast.Expr
}

// axes maps each mode to its axis.
var axes = map[string]string{
	"local": "locality", "global": "locality",
	"unique": "uniqueness", "aliased": "uniqueness",
	"once": "affinity", "many": "affinity",
	"uncontended": "contention", "shared": "contention", "contended": "contention", "frozen": "contention",
	"readonly": "visibility", "immutable": "visibility", "writable": "visibility",
}

// verbs are the words other than modes that can begin a directive.
var verbs = map[string]bool{"assert": true, "assume": true, "default": true, "guard": true}

// Parse returns the directives in the comment groups. If bare is true, the directives may
// leave out the drf: prefix, as they do in assumption files.
func Parse(bare bool, groups ...*ast.CommentGroup) ([]Directive, []error) {
	var ds []Directive
	var errs []error
	for _, g := range groups {
		if g == nil {
			continue
		}
		for _, c := range g.List {
			text, ok := directiveText(c.Text, bare)
			if !ok {
				continue
			}
			d, err := parseDirective(text)
			if err != nil {
				errs = append(errs, &Error{c.Pos(), fmt.Sprintf("bad directive %s: %v", c.Text, err)})
				continue
			}
			d.Pos = c.Pos()
			d.Text = text
			ds = append(ds, d)
		}
	}
	return ds, errs
}

// An Error is a problem with a directive.
type Error struct {
	Pos token.Pos
	Msg string
}

func (e *Error) Error() string { return e.Msg }

func directiveText(comment string, bare bool) (string, bool) {
	text, ok := strings.CutPrefix(comment, "//drf:")
	if !ok && bare {
		text, ok = strings.CutPrefix(comment, "//")
		// Other directives, such as //go:noescape, have a colon in the first word.
		first, _, _ := strings.Cut(text, " ")
		ok = ok && first != "" && first[0] != '\t' && !strings.Contains(first, ":")
	}
	if !ok {
		return "", false
	}
	text, _, _ = strings.Cut(text, " //")
	return strings.TrimSpace(text), true
}

func parseDirective(text string) (d Directive, err error) {
	verb, rest, _ := strings.Cut(text, " ")
	switch verb {
	case "guard":
		return d, nil
	case "assert":
		a, b, ok := strings.Cut(rest, "==")
		if !ok {
			return d, fmt.Errorf("assert needs ==")
		}
		axis1, x, err1 := parseModeOf(a)
		axis2, y, err2 := parseModeOf(b)
		if err1 != nil {
			return d, err1
		}
		if err2 != nil {
			return d, err2
		}
		if axis1 != axis2 {
			return d, fmt.Errorf("can't compare %s to %s", axis1, axis2)
		}
		if axis1 == "mode" || axis1 == "locality" {
			d.Equal = [2]string{x, y}
		}
		return d, nil
	case "assume":
		d.Assume = true
		assertion, promise, arrow := strings.Cut(rest, "==>")
		if x, err := parser.ParseExpr(assertion); err == nil {
			if ta, ok := x.(*ast.TypeAssertExpr); ok && ta.Type != nil {
				d.Asserted = types.ExprString(ta)
				d.Promise = strings.Join(strings.Fields(promise), " ")
				if arrow && d.Promise == "" {
					return d, fmt.Errorf("no marks after ==>")
				}
				return d, nil
			}
		}
		if strings.Contains(rest, "(") {
			d.Conds, err = parseConds(rest)
			return d, err
		}
		text = rest
	case "default":
		text = rest
	}
	if strings.HasSuffix(strings.TrimSpace(text), " if") {
		return d, fmt.Errorf("no condition after if")
	}
	text, conds, ok := strings.Cut(text, " if ")
	if ok {
		if d.Assume || verb == "default" {
			return d, fmt.Errorf("%s can't have a condition", verb)
		}
		if d.Conds, err = parseConds(conds); err != nil {
			return d, err
		}
	}
	if strings.Contains(text, "<->") {
		return d, fmt.Errorf("write <==> or ==> instead of <->")
	}
	if a, arrow, b, ok := cutArrow(text); ok {
		if len(d.Conds) > 0 {
			return d, fmt.Errorf("%s can't have a condition", arrow)
		}
		fs := strings.Fields(a)
		y := strings.TrimSpace(b)
		if len(fs) != 2 || y == "" || strings.Contains(y, " ") {
			return d, fmt.Errorf("want one mode and two names")
		}
		switch axes[fs[0]] {
		case "":
			return d, fmt.Errorf("unknown mode %q", fs[0])
		case "locality":
			d.Equal = [2]string{fs[1], y}
			d.Arrow = arrow
			return d, nil
		}
		return d, fmt.Errorf("%s can be used only for locality", arrow)
	}
	modes, names, colon := strings.Cut(" "+text+" ", " : ")
	fields := strings.Fields(modes)
	if colon {
		d.Names = strings.Fields(names)
		if len(d.Names) == 0 {
			return d, fmt.Errorf("no names after the colon")
		}
	} else if n := len(fields); n > 0 && axes[fields[n-1]] == "" {
		d.Names = fields[n-1:]
		fields = fields[:n-1]
	}
	if len(fields) == 0 && !d.Assume {
		return d, fmt.Errorf("no modes")
	}
	seen := map[string]bool{}
	for _, m := range fields {
		axis := axes[m]
		if axis == "" {
			return d, fmt.Errorf("unknown mode %q", m)
		}
		if seen[axis] {
			return d, fmt.Errorf("two modes for %s", axis)
		}
		seen[axis] = true
	}
	d.Modes = fields
	if len(d.Conds) > 0 && (!d.local() || len(d.Names) == 0) {
		return d, fmt.Errorf("a condition needs the mode local")
	}
	if len(d.Conds) > 0 && slices.ContainsFunc(d.Names, func(n string) bool { return strings.HasPrefix(n, "@ret") }) {
		return d, fmt.Errorf("a result can't have a condition")
	}
	return d, nil
}

// cutArrow splits text around the first arrow.
func cutArrow(text string) (before, arrow, after string, ok bool) {
	for _, arrow := range []string{"<==>", "==>", "<=="} {
		if a, b, ok := strings.Cut(text, arrow); ok {
			return a, arrow, b, true
		}
	}
	return text, "", "", false
}

// parseModeOf parses "mode(p)" or "locality(p)".
func parseModeOf(s string) (axis, name string, err error) {
	s = strings.TrimSpace(s)
	axis, rest, ok := strings.Cut(s, "(")
	name, ok2 := strings.CutSuffix(rest, ")")
	if !ok || !ok2 || name == "" {
		return "", "", fmt.Errorf("want mode(name), have %q", s)
	}
	switch axis {
	case "mode", "locality", "uniqueness", "affinity", "contention", "visibility":
		return axis, name, nil
	}
	return "", "", fmt.Errorf("unknown axis %q", axis)
}

func (d *Directive) has(mode string) bool { return slices.Contains(d.Modes, mode) }

// local reports whether d makes a parameter or result local.
func (d *Directive) local() bool { return d.has("local") }

// ResolveFunc applies directives to a function with the given signature.
// It returns nil if there are no directives.
func ResolveFunc(sig *types.Signature, ds []Directive) (*Func, []error) {
	if len(ds) == 0 {
		return nil, nil
	}
	f := NewFunc(sig)
	var errs []error
	for _, d := range ds {
		bad := func(format string, args ...any) {
			errs = append(errs, &Error{d.Pos, "drf:" + d.Text + ": " + fmt.Sprintf(format, args...)})
		}
		if d.Equal[0] != "" {
			a, erra := find(sig, f, d.Equal[0])
			b, errb := find(sig, f, d.Equal[1])
			switch {
			case erra != nil:
				bad("%v", erra)
			case errb != nil:
				bad("%v", errb)
			case a.ignore || b.ignore:
			case d.Arrow != "" && a.result != nil && b.param != nil && a.owner == b.owner:
				bad("write the parameter before the result, as in the declaration")
			case d.Arrow == "<==" && a.param != nil && b.result != nil:
				bad("the locality of a parameter doesn't follow from a result; write ==> or <==>")
			case a.result != nil && b.param != nil && a.owner == b.owner:
				a.owner.AddOld(a.index, b.index)
				b.param.Local = true // the argument can have any mode (T18)
			case b.result != nil && a.param != nil && a.owner == b.owner:
				if d.Arrow == "==>" {
					a.owner.AddFrom(b.index, a.index)
				} else {
					a.owner.AddOld(b.index, a.index)
				}
				a.param.Local = true
			default:
				bad("want a parameter and a result of the same function")
			}
			continue
		}
		for _, name := range d.Names {
			r, err := find(sig, f, name)
			if err != nil {
				bad("%v", err)
				continue
			}
			switch {
			case r.ignore:
			case r.param != nil:
				if d.local() {
					r.param.Local = true
				}
				if d.has("local") {
					r.param.Explicit = true
				}
				if d.has("readonly") || d.has("immutable") {
					r.param.ReadOnly = true
				}
				if len(d.Conds) > 0 && r.owner != f {
					bad("only a parameter of the function can have a condition")
				}
				if d.has("global") {
					r.param.Global = true
				}
				if d.Assume && (d.local() || len(d.Modes) == 0) {
					r.param.Assumed = true
				}
			case r.result != nil && len(d.Conds) > 0:
				bad("a result can't have a condition")
			case r.result != nil:
				if d.local() {
					r.result.Local = true
				}
				if d.has("local") {
					r.result.Explicit = true
				}
				if d.has("unique") {
					r.result.Unique = true
				}
			}
		}
	}
	return f, errs
}

// A ref is what a name in a directive refers to.
type ref struct {
	owner  *Func // the function that the parameter or result belongs to
	index  int
	param  *Param
	result *Result
	ignore bool // the name says nothing about locality
}

func find(sig *types.Signature, f *Func, name string) (ref, error) {
	if strings.HasPrefix(name, "*") {
		// What *p refers to is only as local as p is (V8.2).
		_, err := find(sig, f, name[1:])
		return ref{ignore: true}, err
	}
	first, rest, dotted := strings.Cut(name, ".")
	r, t, err := find1(sig, f, first)
	if err != nil || !dotted {
		return r, err
	}
	if rest == "@value" || rest == "@elem" {
		return ref{ignore: true}, nil
	}
	inner, ok := t.Underlying().(*types.Signature)
	if !ok {
		return ref{}, fmt.Errorf("%s is not a function", first)
	}
	pf := new(*Func)
	if r.param != nil {
		pf = &r.param.Func
	} else {
		pf = &r.result.Func
	}
	if *pf == nil {
		*pf = NewFunc(inner)
	}
	return find(inner, *pf, rest)
}

// ResultName returns the name for result i in directives: the one that the declaration gives
// it, or else @ret or, if there are several results, @ret0 and so on.
func ResultName(sig *types.Signature, i int) string {
	if name := sig.Results().At(i).Name(); name != "" && name != "_" {
		return name
	}
	if sig.Results().Len() == 1 {
		return "@ret"
	}
	return fmt.Sprintf("@ret%d", i)
}

// FindName returns the index of the parameter, counting the receiver, or of the result that
// a name in a directive stands for. The other index is -1. It reports false for names with
// a dot, and for names that the function doesn't have.
func FindName(sig *types.Signature, name string) (param, result int, ok bool) {
	r, _, err := find1(sig, NewFunc(sig), name)
	switch {
	case err != nil:
		return -1, -1, false
	case r.result != nil:
		return -1, r.index, true
	}
	return r.index, -1, true
}

func find1(sig *types.Signature, f *Func, name string) (ref, types.Type, error) {
	recv := 0
	if sig.Recv() != nil {
		recv = 1
		if name == "@recv" || name == sig.Recv().Name() && name != "_" && name != "" {
			return ref{owner: f, param: &f.Params[0]}, sig.Recv().Type(), nil
		}
	}
	param := func(i int) (ref, types.Type, error) {
		return ref{owner: f, index: i + recv, param: &f.Params[i+recv]}, sig.Params().At(i).Type(), nil
	}
	result := func(i int) (ref, types.Type, error) {
		return ref{owner: f, index: i, result: &f.Results[i]}, sig.Results().At(i).Type(), nil
	}
	number := func(prefix string, n int) (int, bool) {
		s, ok := strings.CutPrefix(name, prefix)
		if !ok {
			return 0, false
		}
		if s == "" {
			return 0, n == 1
		}
		i, err := strconv.Atoi(s)
		return i, err == nil && 0 <= i && i < n
	}
	if i, ok := number("@arg", sig.Params().Len()); ok {
		return param(i)
	}
	if i, ok := number("@ret", sig.Results().Len()); ok {
		return result(i)
	}
	if name != "_" && name != "" {
		for i := range sig.Params().Len() {
			if sig.Params().At(i).Name() == name {
				return param(i)
			}
		}
		for i := range sig.Results().Len() {
			if sig.Results().At(i).Name() == name {
				return result(i)
			}
		}
	}
	return ref{}, nil, fmt.Errorf("no parameter or result named %s", name)
}

// ResolveType applies directives to a type declaration.
func ResolveType(t types.Type, ds []Directive) (*Type, []error) {
	if len(ds) == 0 {
		return nil, nil
	}
	m := &Type{}
	var named []Directive
	for _, d := range ds {
		if len(d.Names) > 0 || d.Equal[0] != "" {
			named = append(named, d)
		} else if d.has("global") {
			m.Global = true
		}
	}
	if len(named) == 0 {
		return m, nil
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return m, []error{&Error{named[0].Pos, "drf:" + named[0].Text + ": a directive with a name needs a function type"}}
	}
	f, errs := ResolveFunc(sig, named)
	m.Func = f
	return m, errs
}

// GlobalField reports whether the directives mark a field global (F1).
func GlobalField(ds []Directive) bool {
	for _, d := range ds {
		if len(d.Names) == 0 && d.has("global") {
			return true
		}
	}
	return false
}
