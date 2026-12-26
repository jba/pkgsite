// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package drf holds the assumption files, which give the modes of declarations in
// packages that we can't add directives to.
//
// The files are embedded, so they are fixed when a tool that uses them is built. That
// matters for go vet: it caches results by the build ID of the tool, and doesn't know
// about other files that the tool reads.
package drf

import "embed"

// Files holds every assumption file. Each one is a txtar archive with a section for
// each import path.
//
//go:embed *.txtar
var Files embed.FS
