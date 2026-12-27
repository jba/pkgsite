// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"errors"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type options struct {
	path  string   // import path of the root directory
	tests bool     // include test files
	skip  []string // directories to leave out, relative to the root
}

// A tree is a directory tree of Go files.
type tree struct {
	opts  options
	fset  *token.FileSet
	pkgs  []*pkg // sorted by import path
	dirs  map[string]*pkg
	files map[string]*file // by the name in fset

	mu     sync.Mutex
	goroot map[string]*pkg // packages outside the tree, by import path; nil if there is none
}

// A pkg is a directory with Go files.
type pkg struct {
	path     string // import path
	rel      string // slash-separated path from the root, or "." for the root itself
	dir      string
	files    []*file // sorted by name
	sections []section
	index    int // in tree.pkgs
}

// A file is a Go file.
type file struct {
	pkg    *pkg
	name   string // base name
	src    []byte
	syntax *ast.File
	index  int // among all the files in the tree

	// build describes a build that the file is part of, if it isn't part of the default one.
	build   string
	checked bool
	links   []link
	marks   []mark
}

// A link goes from an identifier or an import path to a declaration.
type link struct {
	offset int // in bytes, from the start of the file
	// Either pkg is set, for the name of a package or an import path, or file and line are.
	pkg  *pkg
	file *file
	line int
}

// load reads the Go files under root and works out the links between them.
func load(root string, opts options) (*tree, error) {
	t := &tree{
		opts:   opts,
		fset:   token.NewFileSet(),
		dirs:   map[string]*pkg{},
		files:  map[string]*file{},
		goroot: map[string]*pkg{},
	}
	err := filepath.WalkDir(root, func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		// The go command ignores these directories too.
		if name := path.Base(rel); rel != "." && (name == "testdata" || name[0] == '.' || name[0] == '_') || slices.Contains(opts.skip, rel) {
			return filepath.SkipDir
		}
		p := &pkg{path: path.Join(opts.path, rel), rel: rel, dir: dir}
		if opts.path == "" {
			p.path = rel
		}
		if err := p.read(opts.tests); err != nil {
			return err
		}
		if len(p.files) > 0 {
			t.pkgs = append(t.pkgs, p)
			t.dirs[rel] = p
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(t.pkgs) == 0 {
		return nil, errors.New("no Go files in " + root)
	}
	slices.SortFunc(t.pkgs, func(a, b *pkg) int { return strings.Compare(a.path, b.path) })
	var all []*file
	for i, p := range t.pkgs {
		p.index = i
		for _, f := range p.files {
			f.index = len(all)
			all = append(all, f)
			t.files[f.filename()] = f
		}
	}
	parallel(all, t.parse)
	t.resolve(all)
	return t, nil
}

// read reads the Go files in p.dir.
func (p *pkg) read(tests bool) error {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || name[0] == '.' || name[0] == '_' ||
			!tests && strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(p.dir, name))
		if err != nil {
			return err
		}
		p.files = append(p.files, &file{pkg: p, name: name, src: src})
	}
	return nil
}

func (f *file) filename() string { return filepath.Join(f.pkg.dir, f.name) }

func (f *file) isTest() bool { return strings.HasSuffix(f.name, "_test.go") }

// parse parses f. If there is a syntax error, it keeps what it could parse.
func (t *tree) parse(f *file) {
	f.syntax, _ = parser.ParseFile(t.fset, f.filename(), f.src, parser.ParseComments|parser.SkipObjectResolution)
}

// find returns the package that a file in from refers to by importPath, or nil.
func (t *tree) find(from *pkg, importPath string) *pkg {
	if t.dirs[from.rel] == from {
		for dir := from.rel; ; dir = path.Dir(dir) {
			if p := t.dirs[path.Join(dir, "vendor", importPath)]; p != nil {
				return p
			}
			if dir == "." {
				break
			}
		}
		rel := importPath
		if t.opts.path != "" {
			var ok bool
			if importPath == t.opts.path {
				rel, ok = ".", true
			} else {
				rel, ok = strings.CutPrefix(importPath, t.opts.path+"/")
			}
			if !ok {
				return t.findGoroot(importPath)
			}
		}
		return t.dirs[rel]
	}
	if p := t.findGoroot("vendor/" + importPath); p != nil {
		return p
	}
	return t.findGoroot(importPath)
}

// findGoroot returns a package of the standard library that isn't in the tree.
func (t *tree) findGoroot(importPath string) *pkg {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.goroot[importPath]
	if !ok {
		p = &pkg{path: importPath, dir: filepath.Join(build.Default.GOROOT, "src", filepath.FromSlash(importPath))}
		if p.read(false) != nil || len(p.files) == 0 {
			p = nil
		} else {
			for _, f := range p.files {
				t.parse(f)
			}
		}
		t.goroot[importPath] = p
	}
	return p
}

// A config is a way to build packages.
type config struct {
	t    *tree
	name string // what to call the config in the pages; empty for the default
	ctx  build.Context

	mu       sync.Mutex
	imported map[*pkg]*types.Package // nil while the package is being imported
}

func (t *tree) newConfig(name string, ctx build.Context) *config {
	return &config{t: t, name: name, ctx: ctx, imported: map[*pkg]*types.Package{}}
}

// matches reports whether f is part of the build.
func (c *config) matches(f *file) bool {
	ctx := c.ctx
	ctx.OpenFile = func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(f.src)), nil }
	ok, err := ctx.MatchFile(f.pkg.dir, f.name)
	return ok && err == nil
}

// resolve finds the links in files. It type-checks each package for the default build, and
// then checks the files that aren't part of it for builds that they are part of.
func (t *tree) resolve(files []*file) {
	t.newConfig("", build.Default).check(t.pkgs)

	// Group the remaining files by build.
	configs := map[string]*config{}
	pkgs := map[string]map[*pkg]bool{}
	var alone []*file
	for _, f := range files {
		if f.checked {
			continue
		}
		c := t.configFor(f, configs)
		if c == nil {
			alone = append(alone, f)
			continue
		}
		f.build = c.name
		if pkgs[c.name] == nil {
			pkgs[c.name] = map[*pkg]bool{}
		}
		pkgs[c.name][f.pkg] = true
	}
	parallel(slices.Collect(maps.Values(configs)), func(c *config) {
		c.check(slices.Collect(maps.Keys(pkgs[c.name])))
		c.imported = nil // free memory
	})

	// Files that are left are programs to run by name, or are in no build that we know of.
	c := t.newConfig("", build.Default)
	parallel(alone, func(f *file) {
		f.build = "ignore"
		c.checkUnit(f.pkg, []*file{f}, false)
	})
}

// check type-checks pkgs, and records the links in the files that don't have them yet.
func (c *config) check(pkgs []*pkg) {
	parallel(pkgs, func(p *pkg) {
		// A directory can have a package, its external test, and stray files.
		units := map[string][]*file{}
		for _, f := range p.files {
			if f.syntax != nil && f.syntax.Name != nil && c.matches(f) {
				units[f.syntax.Name.Name] = append(units[f.syntax.Name.Name], f)
			}
		}
		for _, fs := range units {
			if slices.ContainsFunc(fs, func(f *file) bool { return !f.checked && f.build == c.name }) {
				c.checkUnit(p, fs, true)
			}
		}
	})
}

// checkUnit type-checks files together, as one package in the directory of p.
func (c *config) checkUnit(p *pkg, files []*file, matching bool) {
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	c.typeCheck(p, files, info, func(ip string) (*types.Package, error) { return c.importFrom(p, ip) })
	byPos := map[*token.File]*file{}
	for _, f := range files {
		if f.checked || matching && f.build != c.name {
			continue
		}
		f.checked = true
		byPos[c.t.fset.File(f.syntax.FileStart)] = f
		for _, spec := range f.syntax.Imports {
			if ip, err := strconv.Unquote(spec.Path.Value); err == nil {
				if q := c.t.find(p, ip); q != nil && c.t.dirs[q.rel] == q {
					f.links = append(f.links, link{offset: c.t.offset(spec.Path.Pos()), pkg: q})
				}
			}
		}
	}
	for id, obj := range info.Uses {
		f := byPos[c.t.fset.File(id.Pos())]
		if f == nil {
			continue // in a file that is already done
		}
		if l, ok := c.t.target(obj); ok {
			l.offset = c.t.offset(id.Pos())
			if l.file != f || l.line != c.t.line(id.Pos()) {
				f.links = append(f.links, l)
			}
		}
	}
	for _, f := range byPos {
		slices.SortFunc(f.links, func(a, b link) int { return a.offset - b.offset })
	}
}

func (t *tree) offset(pos token.Pos) int { return t.fset.PositionFor(pos, false).Offset }
func (t *tree) line(pos token.Pos) int   { return t.fset.PositionFor(pos, false).Line }

// target returns a link to the declaration of obj.
func (t *tree) target(obj types.Object) (link, bool) {
	if pn, ok := obj.(*types.PkgName); ok {
		p := t.byPath(pn.Imported().Path())
		return link{pkg: p}, p != nil
	}
	pos := obj.Pos()
	if !pos.IsValid() {
		pos = t.predeclared(obj)
	}
	if !pos.IsValid() {
		return link{}, false
	}
	position := t.fset.PositionFor(pos, false)
	f := t.files[position.Filename]
	return link{file: f, line: position.Line}, f != nil
}

// byPath returns the package in the tree with the given import path, or nil.
func (t *tree) byPath(importPath string) *pkg {
	i, ok := slices.BinarySearchFunc(t.pkgs, importPath, func(p *pkg, s string) int { return strings.Compare(p.path, s) })
	if !ok {
		return nil
	}
	return t.pkgs[i]
}

// predeclared returns the position of a predeclared object in package builtin or unsafe, if
// the tree has them.
func (t *tree) predeclared(obj types.Object) token.Pos {
	importPath := "builtin"
	if obj.Pkg() == types.Unsafe {
		importPath = "unsafe"
	}
	if t.opts.path != "" {
		return token.NoPos
	}
	p := t.byPath(importPath)
	if p == nil {
		return token.NoPos
	}
	for _, f := range p.files {
		if f.syntax == nil {
			continue
		}
		for _, d := range f.syntax.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Name.Name == obj.Name() && isFunc(obj) {
					return d.Name.Pos()
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						if s.Name.Name == obj.Name() && !isFunc(obj) {
							return s.Name.Pos()
						}
						// The only predeclared method is error.Error.
						if it, ok := s.Type.(*ast.InterfaceType); ok && s.Name.Name == "error" && obj.Name() == "Error" {
							return it.Methods.List[0].Pos()
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.Name == obj.Name() {
								return n.Pos()
							}
						}
					}
				}
			}
		}
	}
	return token.NoPos
}

func isFunc(obj types.Object) bool {
	switch obj.(type) {
	case *types.Builtin, *types.Func:
		return true
	}
	return false
}

// typeCheck type-checks files. It goes on after errors, because names that don't depend on
// the mistakes can still be resolved. If info is nil, it skips the bodies of functions.
func (c *config) typeCheck(p *pkg, files []*file, info *types.Info, imp importerFunc) *types.Package {
	conf := types.Config{
		IgnoreFuncBodies: info == nil,
		FakeImportC:      true,
		Importer:         imp,
		Sizes:            types.SizesFor("gc", c.ctx.GOARCH),
		Error:            func(error) {},
	}
	var syntax []*ast.File
	for _, f := range files {
		if f.syntax != nil {
			syntax = append(syntax, f.syntax)
		}
	}
	tp, _ := conf.Check(p.path, c.t.fset, syntax, info)
	return tp
}

type importerFunc func(string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func (c *config) importFrom(from *pkg, importPath string) (*types.Package, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.importLocked(from, importPath)
}

func (c *config) importLocked(from *pkg, importPath string) (*types.Package, error) {
	if importPath == "unsafe" {
		return types.Unsafe, nil
	}
	p := c.t.find(from, importPath)
	if p == nil {
		return nil, errors.New("package not found")
	}
	if tp, ok := c.imported[p]; ok {
		if tp == nil {
			return nil, errors.New("import cycle")
		}
		return tp, nil
	}
	c.imported[p] = nil
	var files []*file
	for _, f := range p.files {
		if f.syntax != nil && !f.isTest() && c.matches(f) {
			files = append(files, f)
		}
	}
	tp := c.typeCheck(p, files, nil, func(ip string) (*types.Package, error) { return c.importLocked(p, ip) })
	c.imported[p] = tp
	return tp, nil
}

// ports are the ports of Go, the common ones first.
var ports = strings.Fields(`
	linux/amd64 linux/arm64 darwin/arm64 darwin/amd64 windows/amd64 windows/arm64 windows/386
	linux/386 linux/arm linux/loong64 linux/mips linux/mipsle linux/mips64 linux/mips64le
	linux/ppc64 linux/ppc64le linux/riscv64 linux/s390x
	freebsd/amd64 freebsd/386 freebsd/arm freebsd/arm64 freebsd/riscv64
	netbsd/amd64 netbsd/386 netbsd/arm netbsd/arm64
	openbsd/amd64 openbsd/386 openbsd/arm openbsd/arm64 openbsd/ppc64 openbsd/riscv64
	dragonfly/amd64 solaris/amd64 illumos/amd64 aix/ppc64
	android/arm64 android/amd64 android/386 android/arm ios/arm64 ios/amd64
	js/wasm wasip1/wasm plan9/amd64 plan9/386 plan9/arm`)

// configFor returns a build that f is part of, or nil if there is none. It gets the build
// from configs, or adds it.
func (t *tree) configFor(f *file, configs map[string]*config) *config {
	yes, no := fileTags(f)
	if yes["ignore"] {
		return nil
	}
	tagSets := []struct{ add, remove map[string]bool }{{nil, nil}, {yes, no}, {yes, nil}, {nil, no}}
	if len(yes) == 0 && len(no) == 0 {
		tagSets = tagSets[:1]
	}
	for _, tags := range tagSets {
		for _, port := range append([]string{build.Default.GOOS + "/" + build.Default.GOARCH}, ports...) {
			for _, cgo := range []bool{build.Default.CgoEnabled, !build.Default.CgoEnabled} {
				ctx := build.Default
				ctx.GOOS, ctx.GOARCH, _ = strings.Cut(port, "/")
				ctx.CgoEnabled = cgo
				ctx.BuildTags = slices.Clone(ctx.BuildTags)
				name := port
				if cgo != build.Default.CgoEnabled {
					name += map[bool]string{true: " with cgo", false: " without cgo"}[cgo]
				}
				for _, tag := range slices.Sorted(maps.Keys(tags.add)) {
					ctx.BuildTags = append(ctx.BuildTags, tag)
					name += " " + tag
				}
				ctx.ToolTags = slices.DeleteFunc(slices.Clone(ctx.ToolTags), func(tag string) bool {
					if tags.remove[tag] {
						name += " !" + tag
						return true
					}
					return false
				})
				c := configs[name]
				if c == nil {
					c = t.newConfig(name, ctx)
				}
				if c.matches(f) {
					configs[name] = c
					return c
				}
			}
		}
	}
	return nil
}

// fileTags returns the tags in the build constraint of f that don't name a system, and
// that must be set or must not be set.
func fileTags(f *file) (yes, no map[string]bool) {
	yes, no = map[string]bool{}, map[string]bool{}
	if f.syntax == nil {
		return yes, no
	}
	known := map[string]bool{"unix": true, "cgo": true, "gc": true, "gccgo": true}
	for _, p := range ports {
		goos, goarch, _ := strings.Cut(p, "/")
		known[goos], known[goarch] = true, true
	}
	var walk func(x constraint.Expr, neg bool)
	walk = func(x constraint.Expr, neg bool) {
		switch x := x.(type) {
		case *constraint.NotExpr:
			walk(x.X, !neg)
		case *constraint.AndExpr:
			walk(x.X, neg)
			walk(x.Y, neg)
		case *constraint.OrExpr:
			walk(x.X, neg)
			walk(x.Y, neg)
		case *constraint.TagExpr:
			if known[x.Tag] || strings.HasPrefix(x.Tag, "go1.") {
				return
			}
			tag := x.Tag
			if tag == "boringcrypto" {
				tag = "goexperiment.boringcrypto" // as in go/build
			}
			if neg {
				no[tag] = true
			} else {
				yes[tag] = true
			}
		}
	}
	for _, g := range f.syntax.Comments {
		if g.Pos() > f.syntax.Package {
			break
		}
		for _, c := range g.List {
			if constraint.IsGoBuild(c.Text) {
				if x, err := constraint.Parse(c.Text); err == nil {
					walk(x, false)
				}
			}
		}
	}
	return yes, no
}

// parallel calls f on each element of s, in several goroutines, and waits for them.
func parallel[T any](s []T, f func(T)) {
	var wg sync.WaitGroup
	ch := make(chan T)
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for x := range ch {
				f(x)
			}
		})
	}
	for _, x := range s {
		ch <- x
	}
	close(ch)
	wg.Wait()
}
