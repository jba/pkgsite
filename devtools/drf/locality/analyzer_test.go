// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package locality

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"golang.org/x/pkgsite/devtools/drf"
	"golang.org/x/pkgsite/devtools/drf/marks"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestDirectives(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), Analyzer, "a", "d")
}

// TestAssumptionFile checks a package whose marks are in assumption files, one of them
// split between two files.
func TestAssumptionFile(t *testing.T) {
	fsys := fstest.MapFS{
		"c1.txtar": {Data: []byte(`
-- c --
package c

//local p
//assume x.(Getter) ==> (@local x).Get(@local), (global x.Get(_))
func Good(p *int) int

//local p
func Bad(p *int)

//assume local p
func Assumed(p *int)

//assume fmt.Sprint(_, x)
//local y
func AssumedCond(x, y any) string

//assume fmt.Sprint(_)
//local p
func StaleCond(p *int)

//local x
func MissingCond(x any) string

//local x if fmt.Sprint(x)
func CondInFile(x any) string

//local p <==> @ret
//local q
func Result(p, q *int) *int
`)},
		"c2.txtar": {Data: []byte(`
-- c --
package c

type Getter interface {
	//local : @recv p
	Get(p *int) *int
}

type Node interface {
	//local : @recv p
	Get(p *int) *int
	//local p
	//local @recv <==> kid
	//shared @recv
	Kid(p *int) (kid Node, ok bool)
	//local @recv ==> @ret
	//readonly @ret
	Copy() Node
	//local readonly @recv
	Name() string
}

//assume g.(Node) ==> (local g ==> g.Copy()), (readonly g.Copy()), (@shared g).Kid(@local), (local g <==> g.Kid(_).kid), (@local @readonly g).Name()
func Forms(g Getter, p *int)

//assume g.(Node) ==> (@local g).Name()
func Differs(g Getter, p *int)

//assume x.(Plain) ==> (global x.Ptr())
func PlainResult(x any) *int

//assume
func AssumedConvert(t *T) Getter

//assume x.(Getter) ==> (@local x).Get(@local), (global x.Get(_))
func Assert(x any, p *int)

//assume x.(Getter) ==> (@local x).Get(@local), (global x.Get(_))
func Switch(x any, p *int)
`)},
	}
	names, err := fs.Glob(drf.Files, "*.txtar")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		data, err := drf.Files.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fsys[name] = &fstest.MapFile{Data: data}
	}
	defer func(f func() (*marks.Files, error)) { readFiles = f }(readFiles)
	readFiles = func() (*marks.Files, error) { return marks.ReadFiles(fsys) }
	analysistest.Run(t, analysistest.TestData(), Analyzer, "c")
}

// TestNeeds checks what -needs reports.
func TestNeeds(t *testing.T) {
	defer func() { listNeeds = false }()
	listNeeds = true
	analysistest.Run(t, analysistest.TestData(), Analyzer, "needs")
}
