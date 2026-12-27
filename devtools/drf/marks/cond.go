// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package marks

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/types"
	"slices"
	"strings"
)

// A Cond is a condition on the local mark of a parameter (T21), as in
//
//	//local x if fmt.Println(x), x.(io.WriterTo)
//
// It is about one part of the parameter, which Path leads to. If Key is set, the part must
// meet the conditions that the function has for its parameter. Otherwise the part is
// asserted to an interface: if its dynamic type has the methods of the interface, they
// must keep the marks of the interface.
type Cond struct {
	Pkg   string   // the package of the function or interface
	Key   string   // the function, as in Decls.Funcs
	Param int      // the index of the function's parameter, counting the receiver
	Iface string   `json:",omitempty"` // the name of the interface, or its text if it has none
	Meths []string `json:",omitempty"` // the methods of the interface
	Path  []string `json:",omitempty"`
}

// Steps in the path of a condition. The path can also have ".f" for a field, and ".(T)"
// for a type assertion.
const (
	StepDeref   = "*"
	StepElem    = "@elem"
	StepKey     = "@key"
	StepValue   = "@value"
	StepPack    = "@pack"   // a new slice that has the value as an element
	StepUnknown = "_"       // some part of the value
	StepReflect = "ValueOf" // from a value to a reflect.Value
	StepIface   = "Interface()"
	StepRElem   = "Elem()"
	StepRField  = "Field(_)"
	StepRIndex  = "Index(_)"
	StepRKeys   = "MapKeys().@elem"
	StepRMap    = "MapIndex(_)"
)

// ReflectSteps are the steps from a reflect.Value to its parts.
var ReflectSteps = []string{StepRElem, StepRField, StepRIndex, StepRKeys, StepRMap}

// Target returns a string that identifies what the condition asks for, without the path.
func (c Cond) Target() string {
	if c.Key == "" {
		return c.Pkg + " " + c.Iface
	}
	return fmt.Sprintf("%s %s %d", c.Pkg, c.Key, c.Param)
}

// ID identifies the condition.
func (c Cond) ID() string { return c.Target() + " " + strings.Join(c.Path, " ") }

// Join returns the path that goes along p and then along q, without steps that undo each
// other.
func Join(p, q []string) []string {
	r := slices.Clone(p)
	for _, s := range q {
		if n := len(r); n > 0 {
			switch last := r[n-1]; {
			case last == StepUnknown:
				continue
			case last == StepPack && s == StepElem,
				last == StepReflect && s == StepIface,
				last == StepIface && s == StepReflect:
				r = r[:n-1]
				continue
			case last == StepDeref && (s == StepElem || s[0] == '.' && !strings.HasPrefix(s, ".(")):
				r = r[:n-1] // Go dereferences the pointer by itself
			}
		}
		r = append(r, s)
	}
	return r
}

// parseConds parses the part of a directive after "if".
func parseConds(text string) ([]ast.Expr, error) {
	// Names such as @elem aren't Go.
	e, err := parser.ParseExpr("f(" + strings.ReplaceAll(text, "@", atPrefix) + ")")
	if err != nil {
		return nil, fmt.Errorf("bad condition: %v", err)
	}
	conds := e.(*ast.CallExpr).Args
	if len(conds) == 0 {
		return nil, fmt.Errorf("no conditions after if")
	}
	for _, c := range conds {
		switch c := c.(type) {
		case *ast.CallExpr:
			continue
		case *ast.TypeAssertExpr:
			if c.Type != nil {
				continue
			}
		}
		return nil, fmt.Errorf("a condition must be a call or a type assertion")
	}
	return conds, nil
}

const atPrefix = "drfat_"

// A Shape says what the parameters of a function look like.
type Shape struct {
	Recv     bool
	PtrRecv  bool
	Params   int // not counting the receiver
	Variadic bool
}

// ShapeOf returns the shape of a declaration.
func (d *Decl) ShapeOf(key string) (Shape, bool) {
	ft, ok := d.Type.(*ast.FuncType)
	if !ok {
		return Shape{}, false
	}
	s := Shape{Recv: strings.Contains(key, ".")}
	if d.Func != nil && s.Recv {
		_, s.PtrRecv = d.Func.Recv.List[0].Type.(*ast.StarExpr)
	}
	for _, f := range ft.Params.List {
		s.Params += max(1, len(f.Names))
		_, s.Variadic = f.Type.(*ast.Ellipsis)
	}
	return s, true
}

// SigShape returns the shape of a function with the given signature.
func SigShape(sig *types.Signature) Shape {
	s := Shape{Recv: sig.Recv() != nil, Params: sig.Params().Len(), Variadic: sig.Variadic()}
	if s.Recv {
		_, s.PtrRecv = types.Unalias(sig.Recv().Type()).(*types.Pointer)
	}
	return s
}

// An Env says what the names in a condition mean.
type Env struct {
	Pkg string // the path of the package that has the directive
	// Import returns the path of the package that a name refers to.
	Import func(name string) (string, error)
	// Shape returns the shape of a function.
	Shape func(pkg, key string) (Shape, bool)
	// Methods returns the names of the methods of an interface type.
	Methods func(pkg, name string) []string
}

// ResolveConds returns the conditions that the directives of d, a function, put on its
// parameters. The first result is for marks, and the second for assume directives. In
// both, the keys are indexes of parameters, counting the receiver.
func ResolveConds(d *Decl, key string, env *Env) (conds, assumed map[int][]Cond, errs []error) {
	conds, assumed = map[int][]Cond{}, map[int][]Cond{}
	names := declParams(d, key)
	for _, dir := range d.Directives {
		if len(dir.Conds) == 0 {
			continue
		}
		m := conds
		if dir.Assume {
			m = assumed
		}
		bad := func(err error) { errs = append(errs, &Error{dir.Pos, "drf:" + dir.Text + ": " + err.Error()}) }
		r := &condResolver{env: env, names: names, recvType: declRecvType(d)}
		used := map[int]bool{}
		for _, e := range dir.Conds {
			cs, err := r.cond(e, dir.Assume)
			if err != nil {
				bad(err)
				continue
			}
			for i, c := range cs {
				used[i] = true
				if i >= 0 && !dir.Assume && !slices.ContainsFunc(dir.Names, func(n string) bool { return names[n] == i+1 }) {
					bad(fmt.Errorf("a condition is about a parameter that the directive doesn't name"))
					continue
				}
				m[i] = append(m[i], c...)
			}
		}
		for _, n := range dir.Names {
			if i, ok := names[n]; !dir.Assume && (!ok || !used[i-1]) {
				bad(fmt.Errorf("no condition is about %s", n))
			}
		}
	}
	return conds, assumed, errs
}

// declParams returns the names of the parameters of d. The values are one more than the
// index, counting the receiver.
func declParams(d *Decl, key string) map[string]int {
	m := map[string]int{}
	ft, ok := d.Type.(*ast.FuncType)
	if !ok {
		return m
	}
	i := 1
	if strings.Contains(key, ".") {
		m["@recv"] = 1
		if d.Func != nil && len(d.Func.Recv.List[0].Names) > 0 {
			m[d.Func.Recv.List[0].Names[0].Name] = 1
		}
		i++
	}
	first := i
	for _, f := range ft.Params.List {
		for _, n := range f.Names {
			m[n.Name] = i
			m[fmt.Sprintf("@arg%d", i-first)] = i
			i++
		}
		if len(f.Names) == 0 {
			m[fmt.Sprintf("@arg%d", i-first)] = i
			i++
		}
	}
	if i == first+1 {
		m["@arg"] = first
	}
	delete(m, "_")
	return m
}

// declRecvType returns the type of a parameter or the receiver as an expression, by name.
func declRecvType(d *Decl) func(name string) ast.Expr {
	return func(name string) ast.Expr {
		var lists []*ast.FieldList
		if d.Func != nil && d.Func.Recv != nil {
			lists = append(lists, d.Func.Recv)
		}
		if ft, ok := d.Type.(*ast.FuncType); ok {
			lists = append(lists, ft.Params)
		}
		for _, l := range lists {
			for _, f := range l.List {
				for _, n := range f.Names {
					if n.Name == name {
						return f.Type
					}
				}
			}
		}
		return nil
	}
}

type condResolver struct {
	env      *Env
	names    map[string]int
	recvType func(string) ast.Expr
}

// cond resolves one condition. The result has a list for each parameter that the condition
// is about. In an assume, "_" stands for any part of any parameter, which has the key -1.
func (r *condResolver) cond(e ast.Expr, assume bool) (map[int][]Cond, error) {
	m := map[int][]Cond{}
	if ta, ok := e.(*ast.TypeAssertExpr); ok {
		p, path, err := r.path(ta.X)
		if err != nil {
			return nil, err
		}
		c := Cond{Path: path}
		if err := r.iface(ta.Type, &c); err != nil {
			return nil, err
		}
		m[p] = append(m[p], c)
		return m, nil
	}
	call := e.(*ast.CallExpr)
	pkg, key, recv, err := r.callee(call.Fun)
	if err != nil {
		return nil, err
	}
	shape, ok := r.env.Shape(pkg, key)
	if !ok {
		return nil, fmt.Errorf("no function %s in %s", key, pkg)
	}
	args := call.Args
	if recv != nil {
		args = slices.Insert(slices.Clone(args), 0, recv)
	}
	n := shape.Params
	if shape.Recv {
		n++
	}
	if len(args) != n && !(shape.Variadic && len(args) >= n-1) {
		return nil, fmt.Errorf("%s has %d parameters, but the condition has %d; write _ for one that doesn't matter", key, n, len(args))
	}
	for i, arg := range args {
		if isBlank(arg) {
			if assume {
				q := min(i, n-1)
				m[-1] = append(m[-1], Cond{Pkg: pkg, Key: key, Param: q, Path: []string{StepUnknown}})
			}
			continue
		}
		if recv != nil && i == 0 && !assume {
			if _, ok := recv.(*ast.Ident); ok && len(call.Args) > 0 && slices.ContainsFunc(call.Args, func(a ast.Expr) bool { return !isBlank(a) }) {
				continue // p.f(x) is about x, not about p
			}
		}
		p, path, err := r.path(arg)
		if err != nil {
			return nil, err
		}
		c := Cond{Pkg: pkg, Key: key, Param: i, Path: path}
		if shape.Variadic && i >= n-1 && !call.Ellipsis.IsValid() {
			c.Param = n - 1
			c.Path = Join(path, []string{StepPack})
		}
		m[p] = append(m[p], c)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("the condition isn't about a parameter")
	}
	return m, nil
}

func isBlank(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "_"
}

// callee resolves the function in a condition. If it is a method called on a parameter,
// recv is the parameter.
func (r *condResolver) callee(e ast.Expr) (pkg, key string, recv ast.Expr, err error) {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return r.env.Pkg, e.Name, nil, nil
	case *ast.SelectorExpr:
		x := ast.Unparen(e.X)
		if id, ok := x.(*ast.Ident); ok {
			if name := unmangle(id.Name); r.names[name] != 0 {
				t := r.recvType(name)
				if t == nil {
					return "", "", nil, fmt.Errorf("can't tell what %s.%s is", name, e.Sel.Name)
				}
				pkg, key, err := r.typeName(t)
				return pkg, key + "." + e.Sel.Name, x, err
			}
			if _, ok := r.env.Shape(r.env.Pkg, id.Name+"."+e.Sel.Name); ok {
				return r.env.Pkg, id.Name + "." + e.Sel.Name, nil, nil
			}
			pkg, err := r.env.Import(id.Name)
			return pkg, e.Sel.Name, nil, err
		}
		pkg, key, err := r.typeName(x)
		return pkg, key + "." + e.Sel.Name, nil, err
	}
	return "", "", nil, fmt.Errorf("%s is not a function", types.ExprString(e))
}

// typeName resolves the name of a type, or of a pointer to one.
func (r *condResolver) typeName(e ast.Expr) (pkg, name string, err error) {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			if x.Name == "error" {
				return "builtin", x.Name, nil
			}
			return r.env.Pkg, x.Name, nil
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			if !ok {
				return "", "", fmt.Errorf("%s is not a type", types.ExprString(e))
			}
			pkg, err := r.env.Import(id.Name)
			return pkg, x.Sel.Name, err
		default:
			return "", "", fmt.Errorf("%s is not a type with a name", types.ExprString(e))
		}
	}
}

// iface sets what c says about the interface e.
func (r *condResolver) iface(e ast.Expr, c *Cond) error {
	if it, ok := e.(*ast.InterfaceType); ok {
		c.Pkg = r.env.Pkg
		c.Iface = types.ExprString(it)
		for _, m := range it.Methods.List {
			for _, n := range m.Names {
				c.Meths = append(c.Meths, n.Name)
			}
		}
	} else {
		var err error
		if c.Pkg, c.Iface, err = r.typeName(e); err != nil {
			return err
		}
		c.Meths = r.env.Methods(c.Pkg, c.Iface)
	}
	if len(c.Meths) == 0 {
		return fmt.Errorf("%s has no methods with marks", types.ExprString(e))
	}
	slices.Sort(c.Meths)
	return nil
}

func unmangle(s string) string { return strings.Replace(s, atPrefix, "@", 1) }

// path resolves an expression to a parameter and a path.
func (r *condResolver) path(e ast.Expr) (int, []string, error) {
	step := func(x ast.Expr, steps ...string) (int, []string, error) {
		i, p, err := r.path(x)
		return i, Join(p, steps), err
	}
	bad := func() (int, []string, error) {
		return 0, nil, fmt.Errorf("a condition can't have %s here", unmangle(types.ExprString(e)))
	}
	switch e := e.(type) {
	case *ast.ParenExpr:
		return r.path(e.X)
	case *ast.Ident:
		name := unmangle(e.Name)
		if i := r.names[name]; i > 0 {
			return i - 1, nil, nil
		}
		return 0, nil, fmt.Errorf("no parameter named %s; write _ for an argument that doesn't matter", name)
	case *ast.StarExpr:
		return step(e.X, StepDeref)
	case *ast.SelectorExpr:
		switch name := unmangle(e.Sel.Name); name {
		case StepElem, StepKey, StepValue:
			if c, ok := e.X.(*ast.CallExpr); ok && name == StepElem {
				if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "MapKeys" && len(c.Args) == 0 {
					return step(s.X, StepRKeys)
				}
			}
			return step(e.X, name)
		default:
			return step(e.X, "."+name)
		}
	case *ast.TypeAssertExpr:
		if e.Type == nil {
			return bad()
		}
		return step(e.X, ".("+types.ExprString(e.Type)+")")
	case *ast.CallExpr:
		s, ok := e.Fun.(*ast.SelectorExpr)
		if !ok {
			return bad()
		}
		if id, ok := s.X.(*ast.Ident); ok && id.Name == "reflect" && s.Sel.Name == "ValueOf" && len(e.Args) == 1 {
			return step(e.Args[0], StepReflect)
		}
		var name string
		switch {
		case len(e.Args) == 0:
			name = s.Sel.Name + "()"
		case len(e.Args) == 1 && isBlank(e.Args[0]):
			name = s.Sel.Name + "(_)"
		}
		if name == StepIface || slices.Contains(ReflectSteps, name) {
			return step(s.X, name)
		}
	}
	return bad()
}

// FormatConds returns the text of conditions on a parameter that has the given name. The
// function import returns the name of a package, and shape is as in Env.
func FormatConds(cs []Cond, param, pkg string, imp func(pkg string) string, shape func(pkg, key string) (Shape, bool)) string {
	var texts []string
	for _, c := range cs {
		qual := ""
		if c.Pkg != pkg && c.Pkg != "builtin" {
			qual = imp(c.Pkg) + "."
		}
		path := c.Path
		pack := len(path) > 0 && path[len(path)-1] == StepPack
		if pack {
			path = path[:len(path)-1]
		}
		arg := formatPath(param, path)
		if c.Key == "" {
			if strings.HasPrefix(c.Iface, "interface{") {
				qual = ""
			}
			texts = append(texts, arg+".("+qual+c.Iface+")")
			continue
		}
		s, _ := shape(c.Pkg, c.Key)
		n := s.Params
		name := qual + c.Key
		if s.Recv {
			n++
			typ, method, _ := strings.Cut(c.Key, ".")
			name = qual + typ + "." + method
			if s.PtrRecv {
				name = "(*" + qual + typ + ")." + method
			}
		}
		args := slices.Repeat([]string{"_"}, n)
		args[c.Param] = arg
		if s.Variadic && c.Param == n-1 && !pack && arg != "_" {
			args[c.Param] += "..."
		}
		texts = append(texts, name+"("+strings.Join(args, ", ")+")")
	}
	return strings.Join(texts, ", ")
}

func formatPath(x string, path []string) string {
	for _, s := range path {
		switch {
		case s == StepUnknown:
			return "_"
		case s == StepDeref:
			x = "(*" + x + ")"
		case s == StepReflect:
			x = "reflect.ValueOf(" + x + ")"
		case s[0] == '.':
			x += s
		default:
			x += "." + s
		}
	}
	if strings.HasPrefix(x, "(*") && strings.Count(x, "(") == 1 && strings.HasSuffix(x, ")") {
		x = x[1 : len(x)-1]
	}
	return x
}
