package b

var last *int

//drf:local p
func Good(p *int) {}

func Bad(p *int) { last = p }

type Iface interface {
	//drf:local : @recv p
	M(p *int)
}

type t struct{}

//drf:local : x p
func (x *t) M(p *int) {}

func New() Iface { return &t{} }
