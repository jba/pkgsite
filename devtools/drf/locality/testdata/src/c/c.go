// Package c has no directives. Its marks are in the test. // want package:"2 marks"
package c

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
