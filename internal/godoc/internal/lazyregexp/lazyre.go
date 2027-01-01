// Copyright 2018 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package lazyregexp is a thin wrapper over regexp, allowing the use of global
// regexp variables without forcing them to be compiled at init.
package lazyregexp

import (
	"os"
	"regexp"
	"strings"
	"sync"
)

// Regexp is a wrapper around regexp.Regexp, where the underlying regexp will be
// compiled the first time it is needed.
type Regexp struct {
	//ox:guard once
	str  string
	once sync.Once
	//ox:guard once
	//ox:global immutable @value
	rx *regexp.Regexp
}

//ox:local contended r
//ox:immutable @ret
func (r *Regexp) re() *regexp.Regexp {
	r.once.Do(r.build)
	return r.rx
}

// build writes guarded fields, so it can run only inside r.once.Do.
//
//ox:local contended r
//ox:guard r.once
func (r *Regexp) build() {
	r.rx = regexp.MustCompile(r.str)
	r.str = ""
}

//ox:local contended r
//ox:local readonly s
//ox:assert mode(s) == mode(@ret)
func (r *Regexp) FindSubmatch(s []byte) [][]byte {
	return r.re().FindSubmatch(s)
}

//ox:local contended r
//ox:unique @ret
func (r *Regexp) FindStringSubmatch(s string) []string {
	return r.re().FindStringSubmatch(s)
}

//ox:local contended r
//ox:unique @ret
func (r *Regexp) FindStringSubmatchIndex(s string) []int {
	return r.re().FindStringSubmatchIndex(s)
}

//ox:local contended r
func (r *Regexp) ReplaceAllString(src, repl string) string {
	return r.re().ReplaceAllString(src, repl)
}

//ox:local contended r
func (r *Regexp) FindString(s string) string {
	return r.re().FindString(s)
}

//ox:local contended r
//ox:unique @ret
func (r *Regexp) FindAllString(s string, n int) []string {
	return r.re().FindAllString(s, n)
}

//ox:local contended r
func (r *Regexp) MatchString(s string) bool {
	return r.re().MatchString(s)
}

//ox:local contended r
//ox:immutable @ret
func (r *Regexp) SubexpNames() []string {
	return r.re().SubexpNames()
}

//ox:immutable
var inTest = len(os.Args) > 0 && strings.HasSuffix(strings.TrimSuffix(os.Args[0], ".exe"), ".test")

// New creates a new lazy regexp, delaying the compiling work until it is first
// needed. If the code is being run as part of tests, the regexp compiling will
// happen immediately.
//
//ox:unique @ret
func New(str string) *Regexp {
	lr := &Regexp{str: str}
	if inTest {
		// In tests, always compile the regexps early.
		lr.re()
	}
	return lr
}
