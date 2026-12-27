// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command drf checks drf directives. So far it checks only locality.
//
// Run it with go vet:
//
//	go build -o /tmp/drf ./devtools/drf/cmd/drf
//	go vet -vettool=/tmp/drf ./...
//
// To check the assumptions about the standard library, use std as the package. To list
// what a result depends on, add the flag -locality.assumptions.
package main

import (
	"golang.org/x/pkgsite/devtools/drf/locality"
	"golang.org/x/tools/go/analysis/unitchecker"
)

func main() { unitchecker.Main(locality.Analyzer) }
