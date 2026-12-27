// Package needs tests the flag -needs. // want package:"19 marks"
package needs

import "io"

type R struct {
	b   []byte
	src io.Reader
	n   Node
}

type Node interface {
	//drf:local @recv
	//drf:local @recv <==> @ret
	Parent() Node
	//drf:local @recv ==> @ret
	Copy() *R
	//drf:local : @recv p q
	Visit(p, q *int)
	//drf:local p ==> @ret1
	Wrap(p *int) (int, *R)
	Unmarked(p *int)
}

// WriteTo passes a part of r to w.Write.
//
//drf:local r
func (r *R) WriteTo(w io.Writer) (int, error) { return w.Write(r.b) } // want `^assume w.Write\(@local\)$`

//drf:local : r w
func Both(r *R, w io.Writer) { // want `^assume \(@local w\).Write\(@local\)$`
	w.Write(r.b)
	w.Write([]byte("x")) // the same target
}

//drf:local r
func Field(r *R, p []byte) { r.src.Read(p) } // want `^assume \(@local r.src\).Read\(_\)$`

//drf:local r
func Literal(r *R, w io.Writer) { // want `^assume w.Write\(@local\)$`
	func() { w.Write(r.b) }()
}

//drf:local r
func Value(r *R, w io.Writer) { // want `^assume w.Write\(@local\)$`
	f := w.Write
	f(r.b)
}

//drf:local r
func Result(r *R, p, q *int) { // want `^assume local r.n <==> r.n.Parent\(\)$` `^assume \(@local r.n.Parent\(\)\).Visit\(_, _\)$`
	r.n.Parent().Visit(p, q)
}

//drf:local q
func Args(n Node, p, q *int) { n.Visit(p, q) } // want `^assume n.Visit\(_, @local\)$`

// The result must be new.
//
//drf:local n ==> @ret
func New(n Node) *R { return n.Copy() } // want `^assume local n ==> n.Copy\(\)$`

//drf:local n <==> @ret
func Old(n Node) *R { return n.Copy() } // want `^assume local n <==> n.Copy\(\)$`

//drf:local p
func Second(n Node, p *int) { n.Wrap(p) } // want `^assume local @arg <==> n.Wrap\(@arg\).@ret1$`

//drf:local r
func Unrelated(r *R, w io.Writer) { w.Write(nil) }

func NoMarks(r *R, w io.Writer) { w.Write(r.b) }

// Calls relies on nothing itself.
//
//drf:local r
func Calls(r *R) { Field(r, nil) }

//drf:assume local r
func Assumed(r *R, w io.Writer) { w.Write(r.b) }

//drf:local p
type Marked func(p *int)

//drf:local p
func Named(p *int, f Marked) { f(p) } // want `^assume f\(@local\)$`
