// Package c has no directives. Its marks are in the test. // want package:"4 marks"
package c // want `the assumption about g.\(Node\) in Differs doesn.t match` `Good has no assertion x.\(Getter\) that needs an assumption` `StaleCond doesn't need the assumption assume fmt.Sprint\(_\)`

import "fmt"

type T struct{ p *int }

var last *int

func Good(p *int) int { return deref(p) }

func deref(p *int) int { return *p }

func Bad(p *int) {
	last = p // want `p is marked local in the assumption file, but it is stored in the global variable last`
}

func Unsaid(p *int) { last = p }

func Assumed(p *int) { last = p }

func Result(p, q *int) *int { // want `result 0 of Result can refer to q, but the assumption file doesn't say so`
	if *p > 0 {
		return p
	}
	return q
}

type Getter interface {
	Get(p *int) *int
}

func (t *T) Get(p *int) *int { t.p = p; return p }

func Convert(t *T) Getter {
	return t // want `Get doesn't keep the marks of .*Get: its parameter p isn't local`
}

func AssumedConvert(t *T) Getter { return t }

func use(g Getter, p *int) { g.Get(p) }

func Assert(x any, p *int) {
	if g, ok := x.(Getter); ok {
		use(g, p)
	}
	use(x.(Getter), p) // the same assertion

	_, ok := x.(Getter) // the value isn't used
	_ = ok
}

func Switch(x any, p *int) {
	switch x := x.(type) {
	case Getter:
		use(x, p)
	case *T, interface{ Get(p *int) *int }:
	}
}

func Missing(x any, p *int) {
	use(x.(Getter), p) // want `the assumption file must have //assume x.\(Getter\) ==> \(@local x\).Get\(@local\), \(global x.Get\(_\)\) above Missing`
}

func MissingCase(x any, p *int) {
	switch y := x.(type) {
	case Getter: // want `the assumption file must have //assume x.\(Getter\) ==> \(@local x\).Get\(@local\), \(global x.Get\(_\)\) above MissingCase`
		use(y, p)
	}
}

func AssumedCond(x, y any) string { return fmt.Sprint(y) }

func StaleCond(p *int) {}

func MissingCond(x any) string { // want `the mark on x in the assumption file needs "if fmt.Sprint\(x\)"`
	return fmt.Sprint(x)
}

func CondInFile(x any) string { return fmt.Sprint(x) }

type Node interface {
	Get(p *int) *int
	Kid(p *int) (kid Node, ok bool)
	Copy() Node
	Name() string
}

func useNode(n Node, p *int) { n.Get(p) }

// Get isn't in the assumption, because Getter has it with the same marks.
func Forms(g Getter, p *int) { useNode(g.(Node), p) }

func Differs(g Getter, p *int) { useNode(g.(Node), p) } // want `the assumption file must have //assume g.\(Node\) ==> .* above Differs`

// Plain has no marks, so this trusts only that the results of its methods are global.
type Plain interface {
	Ptr() *int
	Int() int
	Err() error
}

func PlainResult(x any) *int { return x.(Plain).Ptr() }

func PlainMissing(x any) *int { return x.(Plain).Ptr() } // want `the assumption file must have //assume x.\(Plain\) ==> \(global x.Ptr\(\)\) above PlainMissing`

// Nothing is assumed about an interface whose results are never local.
func NoMemory(x any) int { return x.(interface{ Int() int }).Int() }

type OtherPlain interface {
	Ptr() *int
	Int() int
}

// Plain has the methods already.
func SameResult(x Plain) *int { return x.(OtherPlain).Ptr() }
