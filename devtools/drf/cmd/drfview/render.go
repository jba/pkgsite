// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/token"
	"html/template"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing/fstest"
	"unicode/utf8"
)

// The pages are one HTML file, whose script draws the package or file that the fragment of
// the URL names. The data is in these files:
//
//   - index.js lists the packages and files.
//   - packs/N.js hold the contents of the files. Each one has several packages, or a part
//     of a big one, so that there are a few hundred of them at most.
//
// They are scripts and not JSON because a page can't fetch a file: URL.

//go:embed static
var static embed.FS

// packSize is the size at which a pack is full, in bytes. A file that is larger has a pack
// of its own.
const packSize = 1 << 20

// A site holds the files that make up the pages.
type site struct{ fstest.MapFS }

// An indexJS is the data in index.js.
type indexJS struct {
	Title string  `json:"title"`
	Build string  `json:"build"` // the default build, such as linux/amd64
	Pkgs  []pkgJS `json:"pkgs"`
}

type pkgJS struct {
	Path  string   `json:"path"`
	Pack  int      `json:"pack"`  // where the packageJS is
	Files []fileJS `json:"files"` // the files of all packages are numbered in order
}

type fileJS struct {
	Name  string `json:"name"`
	Pack  int    `json:"pack"`
	Marks int    `json:"marks,omitempty"` // number of marked declarations
	Build string `json:"build,omitempty"` // as in file.build
}

// A packJS is the data in a pack.
type packJS struct {
	Pkgs  map[int]packageJS `json:"pkgs"`
	Files map[int]sourceJS  `json:"files"`
}

// A packageJS is what the page of a package shows.
type packageJS struct {
	Decls    []declJS    `json:"decls"`
	Sections [][2]string `json:"sections"` // file name and text
}

// A declJS is a declaration at package level, or a method.
type declJS struct {
	Name string `json:"name"` // T.M for a method
	Kind string `json:"kind"` // func, type, var or const
	File int    `json:"file"`
	Line int    `json:"line"`
}

// A sourceJS is a Go file.
type sourceJS struct {
	Text  string  `json:"text"`
	Marks [][]any `json:"marks"` // line of a declaration, then the lines of text to show above it
	// Inline holds the marks to show inside a line: the offset in UTF-16 code units, and
	// the text. They are in order.
	Inline [][2]any `json:"inline,omitempty"`
	// Targets holds two numbers for each declaration that the file links to: the number of
	// the file and the line. For a package, they are the number of the package and 0.
	Targets []int `json:"targets"`
	// Links holds two numbers for each link: the distance from the start of the link before
	// it, in UTF-16 code units, and the index of the target. They are encoded with vlq.
	Links string `json:"links"`
}

// render makes the pages.
func (t *tree) render(title string) (*site, error) {
	s := &site{fstest.MapFS{}}
	index := indexJS{Title: title, Build: build.Default.GOOS + "/" + build.Default.GOARCH}

	var pack packJS
	npacks, size := 0, 0
	flush := func() error {
		if size == 0 {
			return nil
		}
		err := s.addScript(fmt.Sprintf("packs/%d.js", npacks), fmt.Sprintf("drfPack(%d,", npacks), pack)
		pack, size = packJS{}, 0
		npacks++
		return err
	}
	// room makes sure that n bytes fit in the current pack.
	room := func(n int) error {
		if size > 0 && size+n > packSize {
			if err := flush(); err != nil {
				return err
			}
		}
		if size == 0 {
			pack = packJS{map[int]packageJS{}, map[int]sourceJS{}}
		}
		size += n
		return nil
	}

	for _, p := range t.pkgs {
		pj := packageJS{Decls: []declJS{}, Sections: [][2]string{}}
		n := 100
		for _, sec := range p.sections {
			pj.Sections = append(pj.Sections, [2]string{sec.file, sec.text})
			n += len(sec.text)
		}
		for _, f := range p.files {
			if f.build == "" && !f.isTest() {
				pj.Decls = append(pj.Decls, t.decls(f)...)
			}
		}
		n += 60 * len(pj.Decls)
		if err := room(n); err != nil {
			return nil, err
		}
		pack.Pkgs[p.index] = pj
		entry := pkgJS{Path: p.path, Pack: npacks}
		for _, f := range p.files {
			src := f.render()
			if err := room(len(src.Text) + len(src.Links) + 8*len(src.Targets)); err != nil {
				return nil, err
			}
			pack.Files[f.index] = src
			entry.Files = append(entry.Files, fileJS{Name: f.name, Pack: npacks, Marks: len(f.marks), Build: f.build})
		}
		index.Pkgs = append(index.Pkgs, entry)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := s.addScript("index.js", "drfIndex(", index); err != nil {
		return nil, err
	}

	tmpl, err := template.ParseFS(static, "static/index.html")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, index); err != nil {
		return nil, err
	}
	s.MapFS["index.html"] = &fstest.MapFile{Data: buf.Bytes(), Mode: 0o644}
	for _, name := range []string{"view.js", "style.css"} {
		data, err := static.ReadFile("static/" + name)
		if err != nil {
			return nil, err
		}
		s.MapFS[name] = &fstest.MapFile{Data: data, Mode: 0o644}
	}
	return s, nil
}

// addScript adds a script that calls a function with data.
func (s *site) addScript(name, call string, data any) error {
	var buf bytes.Buffer
	buf.WriteString(call)
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return err
	}
	buf.WriteString(")\n")
	s.MapFS[name] = &fstest.MapFile{Data: buf.Bytes(), Mode: 0o644}
	return nil
}

// write writes the pages to dir. It removes packs left from an earlier run.
func (s *site) write(dir string) error {
	old, err := filepath.Glob(filepath.Join(dir, "packs", "*.js"))
	if err != nil {
		return err
	}
	for _, name := range old {
		if err := os.Remove(name); err != nil {
			return err
		}
	}
	for name := range maps.Keys(s.MapFS) {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, s.MapFS[name].Data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

var _ fs.FS = site{}

// render returns the data to show f.
func (f *file) render() sourceJS {
	out := sourceJS{Text: string(f.src), Marks: [][]any{}, Targets: []int{}}
	var inline []inlineMark
	for _, m := range f.marks {
		entry := []any{m.line}
		for _, s := range m.text {
			entry = append(entry, m.indent+s)
		}
		out.Marks = append(out.Marks, entry)
		inline = append(inline, m.inline...)
	}
	slices.SortStableFunc(inline, func(a, b inlineMark) int { return a.offset - b.offset })
	units, from := 0, 0
	for _, m := range inline {
		units += utf16Len(f.src[from:m.offset])
		from = m.offset
		out.Inline = append(out.Inline, [2]any{units, m.text})
	}
	targets := map[[2]int]int{}
	var links []byte
	prev := 0 // offset of the link before, in bytes
	for _, l := range f.links {
		target := [2]int{0, 0}
		if l.pkg != nil {
			target[0] = l.pkg.index
		} else {
			target = [2]int{l.file.index, l.line}
		}
		i, ok := targets[target]
		if !ok {
			i = len(targets)
			targets[target] = i
			out.Targets = append(out.Targets, target[:]...)
		}
		links = vlq(links, utf16Len(f.src[prev:l.offset]))
		links = vlq(links, i)
		prev = l.offset
	}
	out.Links = string(links)
	return out
}

// utf16Len returns the length of b in UTF-16 code units, which JavaScript counts in.
func utf16Len(b []byte) int {
	n := 0
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		n++
		if r > 0xffff {
			n++
		}
		b = b[size:]
	}
	return n
}

const base64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// vlq appends n, which isn't negative, to b. Each character holds five bits of n, the
// lowest ones first, and a sixth bit that says whether there are more.
func vlq(b []byte, n int) []byte {
	for ; n >= 32; n >>= 5 {
		b = append(b, base64[n&31|32])
	}
	return append(b, base64[n])
}

// decls returns the declarations in f.
func (t *tree) decls(f *file) []declJS {
	if f.syntax == nil {
		return nil
	}
	var ds []declJS
	add := func(kind, name string, pos token.Pos) {
		if name != "_" && name != "init" {
			ds = append(ds, declJS{name, kind, f.index, t.line(pos)})
		}
	}
	for _, d := range f.syntax.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				name = recvName(d.Recv.List[0].Type) + "." + name
			}
			add("func", name, d.Name.Pos())
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					add("type", s.Name.Name, s.Name.Pos())
				case *ast.ValueSpec:
					for _, n := range s.Names {
						add(d.Tok.String(), n.Name, n.Pos())
					}
				}
			}
		}
	}
	return ds
}

// recvName returns the name of the type in a receiver.
func recvName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			return "?"
		}
	}
}
