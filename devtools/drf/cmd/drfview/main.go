// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command drfview writes web pages that show the Go files of a directory tree with the drf
// marks from assumption files added to them. Every use of a symbol that is declared in the
// tree is a link to its declaration.
//
// The arguments are the directory and the assumption files. The flag -path gives the
// import path of the directory. It is empty for the standard library:
//
//	cd devtools/drf
//	go run ./cmd/drfview -o /tmp/std -title "Marked stdlib" \
//		$(go env GOROOT)/src stdlib.txtar stdlib_internal.txtar
//
// Then open /tmp/std/index.html in a browser. No server is needed, but -http serves
// the pages instead of writing them.
//
// A mark that only gives modes to a name is shown before the name, so with //local p in an
// assumption file, the parameter is shown as @local p. If p has no name in the code, the
// mark is before its type. A mark of a type, a variable or a field is before its name.
//
// The other marks are shown above the declaration as they would be written in the Go code,
// such as //drf:local x if fmt.Println(x). They are the ones that relate two values, have a
// condition, or begin with a verb like assume, and those of things that aren't in the
// declaration, like the receiver of an interface method. A comment that explains a mark is
// there too. These lines have no line numbers. The page of a package shows its section of
// the assumption files unchanged.
//
// Above a function, drfview also shows the marks of interface methods that the function's
// own marks rely on. For example,
//
//	//drf:assume w.Write(@local)
//
// means that the marks are right only if w.Write keeps its argument local. These lines
// aren't in the assumption files. The checker for locality works them out from the calls in
// the function's body; see needs.go in package locality for what they can say. They don't
// include what the functions that it calls rely on. This takes most of the time, and the
// flag -needs=false turns it off. The checker needs every assumption file that has marks for
// the packages or for what they import.
//
// The marks describe the build for GOOS and GOARCH, so files that aren't part of that build
// don't get any. Links in them follow a build that they are part of.
//
// Drfview uses the type checker to find what each name refers to. It gets the packages
// that a file imports from the tree, looking in vendor directories first, or else from
// GOROOT. It ignores other packages, so it can't resolve names that depend on their
// types.
//
// Drfview warns about each marked declaration that isn't in the tree.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("drfview: ")
	var opts options
	out := flag.String("o", "", "write the pages to `dir`")
	addr := flag.String("http", "", "serve the pages at `address`, such as localhost:8080")
	title := flag.String("title", "", "title of the pages (default the import path)")
	skip := flag.String("skip", "", "comma-separated `list` of subdirectories to leave out")
	needs := flag.Bool("needs", true, "show the marks of interface methods that each function relies on")
	flag.StringVar(&opts.path, "path", "", "import path of the directory; empty for the standard library")
	flag.BoolVar(&opts.tests, "tests", false, "include _test.go files")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: drfview (-o dir | -http address) [flags] dir file.txtar...")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() < 1 || (*out == "") == (*addr == "") {
		flag.Usage()
		os.Exit(2)
	}
	if *skip != "" {
		opts.skip = strings.Split(*skip, ",")
	}
	if *title == "" {
		*title = opts.path
		if opts.path == "" {
			*title = "Standard library"
		}
	}

	t, err := load(flag.Arg(0), opts)
	if err != nil {
		log.Fatal(err)
	}
	warnings, err := t.addMarks(flag.Args()[1:])
	if err != nil {
		log.Fatal(err)
	}
	for _, w := range warnings {
		log.Print(w)
	}
	if *needs {
		if err := t.addNeeds(flag.Arg(0), flag.Args()[1:]); err != nil {
			log.Fatal(err)
		}
	}
	site, err := t.render(*title)
	if err != nil {
		log.Fatal(err)
	}
	if *out != "" {
		if err := site.write(*out); err != nil {
			log.Fatal(err)
		}
		return
	}
	log.Printf("serving on http://%s", *addr)
	log.Fatal(http.ListenAndServe(*addr, http.FileServerFS(site)))
}
