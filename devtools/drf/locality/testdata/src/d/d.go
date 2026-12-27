// want package:"19 marks"
// Package d tests conditional marks (T21).
package d

import (
	"fmt"
	"reflect"
)

var (
	savedT   *T
	savedAny any
)

// T's String saves its receiver.
type T struct{ n int }

func (t *T) String() string { savedT = t; return "" }

// Good's String has the mark that fmt.Stringer has.
type Good struct{ n int }

//drf:local g
func (g *Good) String() string { return "" }

// Plain has no methods that fmt calls.
type Plain struct{ p *int }

//drf:local x if fmt.Println(x)
func any1(x any) { fmt.Println(x) }

//drf:local x
func any2(x any) {
	fmt.Println(x) // want `local value is passed to fmt.Println, .* so the mark on x needs "if fmt.Println\(x\)"`
}

// The condition covers any function that asks for no more.
//
//drf:local x if fmt.Println(x)
func any3(x any) string { return fmt.Sprint(1, x) }

//drf:local x if fmt.Println(x)
func any4(x any) {
	fmt.Println(x)
	savedAny = x // want `local value is stored in the global variable savedAny`
}

//drf:local x
func typeT(x *T) {
	fmt.Println(x) // want `local value is passed to fmt.Println, which can call the method \*d.T.String, but its receiver isn't local`
	any1(x)        // want `local value is passed to d.any1, which can call the method \*d.T.String`
}

//drf:local : g p x
func typesWithoutProblems(g *Good, p *Plain, x []Good, t *T) {
	fmt.Println(g, p, x, t)
	any1(g)
}

type (
	embeds     struct{ *T }
	field      struct{ F *T }
	unexported struct{ f *T }
	value      struct{ M map[string][]*T }
	key        struct{ M map[*T]int }
)

//drf:local : e f u v k
func parts(e embeds, f *field, u unexported, v value, k key) {
	fmt.Println(e) // want `d.T.String`
	fmt.Println(f) // want `d.T.String`
	fmt.Println(u) // fmt can't call methods of unexported fields
	fmt.Println(v) // want `d.T.String`
	fmt.Println(k) // want `d.T.String`
}

// Errorf doesn't keep these, but it prints them.
//
//drf:local x
func errorf(x *T, g *Good) error {
	return fmt.Errorf("%v %v", x, g) // want `passed to fmt.Errorf, which can call the method \*d.T.String`
}

//drf:local v
func reflected(v *T, g *Good) {
	fmt.Println(reflect.ValueOf(v)) // want `passed to fmt.Println, which can call`
}

// Two unknown values of the same type each need a condition.

type S struct{ V any }

type P struct{ A, B S }

//drf:local p if fmt.Println(p.A.V)
func two(p *P) {
	fmt.Println(p.A) // ok
	fmt.Println(p.B) // want `the mark on p needs "if fmt.Println\(p.B\)"`
}

//drf:local p if fmt.Println(p.A.V)
func twoAtOnce(p *P) {
	fmt.Println(p.A, p.B) // want `the mark on p needs "if fmt.Println\(p.B\)"`
}

// A method with a condition.

type Box struct{ V any }

//drf:local b if fmt.Sprint(b.V)
func (b *Box) String() string { return fmt.Sprint(b.V) }

//drf:local b
func printBox(b *Box) {
	fmt.Println(b) // want `the mark on b needs "if fmt.Println\(b\)"`
}

//drf:local b if fmt.Println(b.V)
func printBox2(b *Box) { fmt.Println(b) }

//drf:local b
func toStringer(b *Box) {
	var s fmt.Stringer = b
	_ = s.String() // want `local value is converted to fmt.Stringer, .* so the mark on b needs "if \(\*Box\).String\(b\)"`
}

//drf:local b if (*Box).String(b)
func toStringer2(b *Box) {
	var s fmt.Stringer = b
	_ = s.String()
}

// The box isn't local, so it doesn't matter what String does with it.
func globalStringer(b *Box) fmt.Stringer { return b }

// Recursion without package reflect.

type List struct {
	V    any
	Next *List
}

//drf:local l if fmt.Println(l.V), printList(l.Next)
func printList(l *List) {
	if l != nil {
		fmt.Println(l.V)
		printList(l.Next)
	}
}

//drf:local l if fmt.Println(l.V)
func printList2(l *List) {
	if l != nil {
		fmt.Println(l.V)
		printList2(l.Next) // want `the mark on l needs "if printList2\(l.Next\)"`
	}
}

type IntList struct {
	V    int
	Next *IntList
}

//drf:local l
func printInts(l *IntList) { fmt.Println(l) }

// The condition on x.V is about the value at the start.

type Node struct {
	V    any
	Next *T
}

//drf:local x if fmt.Println(x.V)
func changed(x *Node) {
	fmt.Println(x.V)
	x.V = x.Next
	fmt.Println(x.V) // want `so it needs an assume`
}

//drf:local x if fmt.Println(x.V)
func changedElsewhere(x *Node) {
	change(x)
	fmt.Println(x.V) // want `so it needs an assume`
}

//drf:local x
func change(x *Node) { x.V = x.Next }

//drf:local x if fmt.Println(x.V)
func assumed(x *Node) {
	change(x)
	//drf:assume fmt.Println(_)
	fmt.Println(x.V)
}

// Conditions that are type assertions.

//drf:local x if x.(fmt.Stringer)
func assertion(x any) {
	if s, ok := x.(fmt.Stringer); ok {
		_ = s.String()
	}
}

//drf:local x
func assertion2(x any) {
	if s, ok := x.(fmt.Stringer); ok {
		_ = s.String() // want `passed to fmt.Stringer.String, whose receiver isn't local`
	}
}

//drf:local : t g
func useAssertion(t *T, g *Good, p *Plain) {
	assertion(t) // want `d.T.String, but its receiver isn't local`
	assertion(g)
}

//drf:local s
func stringer(s fmt.Stringer) {
	assertion(s)   // ok: the conversion to Stringer was checked
	fmt.Println(s) // want `whatever is in a value of type fmt.Stringer`
}

// Mistakes in directives.

//drf:local x if fmt.Printn(x) // want `no function Printn in fmt` `no condition is about x`
func mistake1(x any) {}

//drf:local x if any1(x, _) // want `any1 has 1 parameters, but the condition has 2` `no condition is about x`
func mistake2(x any) {}

//drf:local x if fmt.Println(y) // want `no parameter named y` `no condition is about x`
func mistake3(x any) {}

type Logger interface {
	//drf:local x
	Log(x any)

	//drf:local x if fmt.Println(x)
	Print(x any)
}

type printer struct{}

//drf:local x if fmt.Println(x)
func (printer) Log(x any) { fmt.Println(x) }

//drf:local x if fmt.Println(x)
func (printer) Print(x any) { fmt.Println(x) }

var logger Logger = printer{} // want `Log doesn't keep the marks of .*Log: its parameter x is local only on a condition`
