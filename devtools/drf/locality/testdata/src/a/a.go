// want package:"10 marks"
// Package a has the examples in the section on locality in "Modes in Go".
package a

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"iter"

	"b"
)

type Node struct {
	val  int
	name string
	next *Node
	kids []*Node
	err  error
}

type Box struct{ n *Node }

var (
	last      *Node
	lastName  string
	count     int
	g         *Node
	globalBox *Box
	saved     func() int
	ch        = make(chan *Node)
)

//drf:local n
func visit(n *Node) {}

func keep(n *Node) { last = n }

// L3 to L6.
//
//drf:local p
func f(p *Node) *Node {
	kid := p.kids[0]
	visit(kid)
	count = p.val
	lastName = p.name

	keep(kid)     // want `local value is passed to a.keep, whose parameter n isn't local`
	last = p      // want `local value is stored in the global variable last`
	go visit(p)   // want `local value is used in a go statement`
	ch <- p       // want `local value is sent on a channel`
	return p.next // want `local value is returned`
}

//drf:local p
func panics(p *Node) {
	panic(p) // want `local value is used as the value of a panic`
}

// The address of a pure value isn't pure (L6.3), and neither is a slice (L6.4).
//
//drf:local p
func addr(p *Node) *int {
	return &p.val // want `returned`
}

//drf:local s
func slice(s []int) []int {
	if len(s) == 0 {
		return append([]int(nil), s...)
	}
	return s[1:] // want `returned`
}

// L5.4 and L5.6.
//
//drf:local x
func assertion(x any) {
	last = x.(*Node)             // want `stored in the global variable last`
	last = []*Node{x.(*Node)}[0] // want `stored in the global variable last`
}

// L8.

type Guarded[T any] struct{ v T }

//drf:local g
//drf:local : f f.p
func (g *Guarded[T]) With(f func(p *T)) { f(&g.v) }

//drf:local p
func closures(p *Node, g *Guarded[Node]) {
	get := func() int { return p.val }
	_ = get()
	defer func() { visit(p) }()
	g.With(func(q *Node) { q.val = p.val })
	m := p.method
	m()

	saved = get                                // want `stored in the global variable saved`
	go g.With(func(q *Node) { q.val = p.val }) // want `used in a go statement`
	g.With(func(q *Node) { p = q })            // want `q, a parameter of a function literal that is passed to With, is stored in`
	g.With(keep)                               // want `keep is passed to With, but its parameter n isn't local`
	g.With(visit)
}

//drf:local n
func (n *Node) method() {}

// The body of a range-over-func loop (L8.2).
//
//drf:local p
//drf:local good.yield
func loops(p *Node, good, bad func(yield func(int) bool)) {
	for x := range good {
		p.val += x
	}
	for x := range bad { // want `passed to a function whose parameter isn't marked local`
		p.val += x
	}
}

//drf:local p
func named(p *Node, seq iter.Seq[int]) {
	for x := range seq {
		p.val += x
	}
}

func badIter() iter.Seq[int] {
	return func(yield func(int) bool) {
		go yield(1)
	}
}

// checked has a directive, so its conversions are checked.
//
//drf:unique @ret
func checked() iter.Seq[int] {
	return func(yield func(int) bool) {
		go yield(1) // want `yield, a parameter of a function literal that is converted to iter.Seq\[int\], is used in a go statement`
	}
}

// L9.

type Visitor interface {
	//drf:local : @recv @arg
	Visit(*Node)
}

type goodVisitor struct{ n int }

//drf:local : v n
func (v *goodVisitor) Visit(n *Node) { v.n += n.val }

type badVisitor struct{ last *Node }

func (v *badVisitor) Visit(n *Node) { v.last = n }

//drf:local p
func walk(p *Node, v Visitor) {
	v.Visit(p)
	var w Visitor = &goodVisitor{}
	w = &badVisitor{} // want `Visit doesn't keep the marks of .*Visit: its parameter n isn't local`
	w.Visit(p)
}

type keptVisitor struct{ n int }

var kept *keptVisitor

//drf:local n
func (v *keptVisitor) Visit(n *Node) { kept = v }

// Visit keeps its receiver. That is an error only for a local value.
//
//drf:local v
func convert(v *keptVisitor) {
	var w Visitor = &keptVisitor{}
	w.Visit(nil)
	w = v
	w.Visit(nil) // want `local value is converted to a.Visitor, but .*keptVisitor\).Visit doesn't keep the marks of the interface's method: its receiver isn't local`
}

// L10.
//
//drf:local : p q
func writes(p, q *Node) {
	p.val = 1
	p.next = &Node{}
	p.next = p.next.next
	p.next = q.next // want `stored in the field next`

	box := &Box{}
	alias := box
	box.n = p
	g = alias.n // want `stored in the global variable g`

	other := globalBox
	other.n = p                                 // want `stored in the field n`
	q.next = p                                  // want `stored in the field next`
	p.kids[0], p.kids[1] = p.kids[1], p.kids[0] // want `stored in a slice or array` `stored in a slice or array`
}

// L12.

//drf:local : p @ret
func identityLocal(p *Node) *Node { return p }

//drf:local p
func localResult(p *Node) *Node {
	r := identityLocal(p)
	r.next = &Node{}
	last = identityLocal(&Node{}) // want `the local result of a call is stored in the global variable last`
	return r                      // want `local value is returned` `the local result of a call is returned`
}

// T18 and T19.

//drf:assert mode(p) == mode(@ret)
//drf:local p
func identity(p *Node) *Node { return p }

//drf:local p
//drf:local p <==> @ret
func newBox(p *Node) *Box { return &Box{p} }

//drf:local q
func identities(q *Node) {
	last = identity(&Node{})
	last = identity(q) // want `stored in the global variable last`
	globalBox = newBox(&Node{})
	globalBox = newBox(q) // want `stored in the global variable globalBox`
}

type Tree struct {
	parent *Tree
	kids   []*Tree
	node   *Node
	last   *Tree
}

//drf:local t ==> @ret
func child(t *Tree) *Tree { return &Tree{parent: t} }

//drf:local t ==> @ret
func grandchild(t *Tree) *Tree {
	c := child(child(t))
	if t.node == nil {
		return nil
	}
	return c
}

//drf:local t ==> @ret
func parent(t *Tree) *Tree { // want `the result might be t or a part of it, so the mark must be t <==> @ret`
	if t.parent == nil {
		return &Tree{}
	}
	return t.parent
}

//drf:local t <==> @ret
func addChild(t *Tree) *Tree {
	c := &Tree{}
	t.kids = append(t.kids, c)
	return c
}

//drf:local t ==> @ret
func addChildWrong(t *Tree) *Tree { // want `the result might not be new, so the mark must be t <==> @ret`
	c := &Tree{}
	t.kids = append(t.kids, c)
	return c
}

//drf:local t ==> @ret0
//drf:local t ==> @ret1
func twice(t *Tree) (*Tree, *Tree) { // want `the mark must be t <==> @ret0` `the mark must be t <==> @ret1`
	c := child(t)
	return c, c
}

//drf:local t <==> @ret
//drf:local n ==> @ret
func either(t *Tree, n *Node) *Tree {
	if t.node == nil {
		return t
	}
	return &Tree{node: n}
}

//drf:local t <==> @ret
//drf:local n ==> @ret
func eitherNode(t *Tree, n *Node) *Node { // want `the result might be n or a part of it, so the mark must be n <==> @ret`
	if t.node == nil {
		return n
	}
	return t.node
}

type Pair struct{ a, b *Node }

//drf:local n ==> @ret
func pair(n *Node) Pair { return Pair{a: n} }

//drf:local p ==> @ret
func samePair(p Pair) Pair { return p } // want `the mark must be p <==> @ret`

//drf:local @ret <== t // want `write the parameter before the result, as in the declaration`
func badOrder(t *Tree) *Tree { return child(t) }

var globalTree *Tree

// A caller can store a local value in a new object, even if the object holds a global.
//
//drf:local n
func callers(n *Node, t, u *Tree) {
	c := child(t)
	c.node = n
	c.kids = []*Tree{{node: n}}
	c.kids = append(c.kids, &Tree{node: n}) // want `appended to a slice that outlives the function`
	c.parent.node = n                       // want `stored in the field node of an object that outlives the function`

	d := child(u)
	d.node = n
	globalTree = d // want `stored in the global variable globalTree`

	e := either(t, nil)
	e.node = n // want `stored in the field node of an object that outlives the function`
}

type Parent interface {
	//drf:local @recv ==> @ret
	Child() *Tree
	//drf:local @recv <==> @ret
	Other() *Tree
}

//drf:local t <==> @ret
func (t *Tree) Child() *Tree { return t }

//drf:local t ==> @ret
func (t *Tree) Other() *Tree { return child(t) }

//drf:local x
func asParent(x *Node, t *Tree) Parent {
	return t // want `Child doesn't keep the marks of .*Child: its result 0 might not be new`
}

// Returning a closure that returns the parameter would let it escape.
//
//drf:local p
//drf:local p <==> @ret
func getter(p *Node) func() *Node {
	return func() *Node { return p } // want `returned from a function literal that other code can call`
}

// F1 and F2.

type DB struct {
	//drf:global contended
	node *Node
	own  *Node
}

//drf:local d
func (d *DB) fields(x *Node) {
	last = d.node
	last = d.own // want `stored in the global variable last`
	d.node = x
	d.node = d.own // want `stored in a field marked global`
}

// Marks from another package.
//
//drf:local p
func imported(p *int) {
	b.Good(p)
	b.Bad(p) // want `passed to b.Bad, whose parameter p isn't local`
	var i b.Iface = b.New()
	i.M(p)
}

// T3 and T4.

func useVisit(f VisitFunc) {}

//drf:local @arg
type VisitFunc func(*Node)

//drf:local p
func asserts(x any, p *Node) {
	f := x.(VisitFunc)
	f(p)

	g := x.(func(*Node))
	g(&Node{})
	g(p) // want `passed to a function whose parameter isn't marked local`

	//drf:assume local h.@arg // only visitors are registered
	h := x.(func(*Node))
	h(p)

	v := x.(Visitor)
	v.Visit(p) // want `passed to a.Visitor.Visit`

	//drf:assume w
	w := x.(Visitor)
	w.Visit(p)

	visitWith(x.(Visitor), p) // want `nothing shows that the methods of this a.Visitor keep its marks`

	//drf:assume x.(Visitor) ==> (@local x).Visit(@local)
	visitWith(x.(Visitor), p)

	//drf:assume x.(Visitor) // want `this must be //drf:assume x.\(Visitor\) ==> \(@local x\).Visit\(@local\), from the marks of a.Visitor`
	visitWith(x.(Visitor), p)

	useVisit(keep) // want `keep is converted to a.VisitFunc, but its parameter n isn't local`
}

//drf:local nope // want `no parameter or result named nope`
func badName(p *int) {}

//drf:lokal p // want `unknown mode "lokal"`
func badMode(p *int) {}

// A function without directives isn't checked (L7).
func unchecked(p *Node, x any) *Node {
	keep(p)
	_ = Visitor(&badVisitor{})
	return p
}

// Errors.
//
//drf:local p
func (p *Node) Err() error {
	if p.val == 0 {
		return errors.New("zero")
	}
	return p.err // ok: an error is global by default
}

type table struct{ names map[string][]string }

//drf:local s
func look(s []string) {}

// look can't store the table in a slice of strings.
//
//drf:local t
func (t *table) add(k string) {
	t.names[k] = []string{k}
	look(t.names[k])
	change(t)
}

//drf:local t
func change(t *table) {}

type nodes struct{ m map[string][]*Node }

//drf:local s
func link(s []*Node) {}

// link could store a part of ns in the new slice.
//
//drf:local ns
func (ns *nodes) add(k string) {
	ns.m[k] = []*Node{{}} // want `stored in a map`
	link(ns.m[k])
}

// Errors are global by default. Errorf keeps only the errors formatted with %w.
//
//drf:local : p err
func errorf(p *Node, err error) error {
	switch p.val {
	case 0:
		return fmt.Errorf("bad node: %v", p)
	case 1:
		return fmt.Errorf("bad node %v: %w", p, errors.New("one"))
	case 2:
		return fmt.Errorf("bad node: %w", nodeError{p}) // want `local value is passed to fmt.Errorf`
	}
	return fmt.Errorf("bad node: %w", err) // want `local value is passed to fmt.Errorf`
}

// An explicit mark replaces the default.
//
//drf:local err
func returnErr(err error, b bool) error {
	e := err
	if b {
		e = errors.New("b")
	}
	return e // want `local value is returned`
}

// Readonly doesn't imply local.
//
//drf:readonly p
func returnReadonly(p *int) *int { return p }

type point struct {
	_ [0]func() // makes the type incomparable, but holds nothing
	x int
}

var origin point

//drf:local p
func setOrigin(p *point) { origin = *p }

var text []byte

// Only bytes are copied, whatever B is.
//
//drf:local b
func addText[B ~[]byte | ~string](b B) { text = append(text, b...) }

type nodeError struct{ n *Node }

func (nodeError) Error() string { return "bad node" }

//drf:local p
func visitWith(v Visitor, p *Node) { v.Visit(p) }

// Calling Error on a local value is fine, but the value can't be used as an error.
//
//drf:local x
func errorText(x any) string {
	if _, ok := x.(error); !ok {
		return ""
	}
	//drf:assume x.(error) ==> (@local @readonly @shared x).Error()
	return x.(error).Error()
}

//drf:local x
func toError(x any) error {
	return x.(error) // want `local value is converted to error` `nothing shows that the methods of this error`
}

// The result of tar.NewReader is local if its argument is. The mark is
// "local r ==> @ret", in stdlib.txtar.

var savedReader *tar.Reader

// Without a mark, r is global.
func twoReaders(r io.Reader) {
	_ = tar.NewReader(r)
	savedReader = tar.NewReader(r) // ok: the result is global, because r is
}

// This is the same, but the directive makes the checker look at the function.
//
//drf:global r
func twoReadersGlobal(r io.Reader) {
	_ = tar.NewReader(r)
	savedReader = tar.NewReader(r) // ok
}

//drf:local r
func twoReadersLocal(r io.Reader) {
	_ = tar.NewReader(r)           // ok: the result is dropped
	savedReader = tar.NewReader(r) // want `local value is stored in the global variable savedReader`
}

// Nothing shows that the result of a method that comes from an assertion is global.

type nodeGetter interface{ Get() *Node }

var got *Node

//drf:local p
func saveGot(x any, p *int) {
	g := x.(nodeGetter)
	got = g.Get() // want `the local result of a call is stored in the global variable got`

	//drf:assume h.(nodeGetter) ==> (global h.Get())
	got = h.(nodeGetter).Get()

	//drf:assume h.(nodeGetter) // want `this must be //drf:assume h.\(nodeGetter\) ==> \(global h.Get\(\)\), from the marks of a.nodeGetter`
	got = h.(nodeGetter).Get()
}

var h any

//drf:local p
func saveKnown(g nodeGetter, p *int) { got = g.Get() }
