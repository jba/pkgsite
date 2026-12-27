// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package locality checks the drf directives about locality: a value that is marked
// local must not escape from the function that has it. The rules are in "Modes in Go"
// (https://claude.ai/artifact/1634ALJ8ohZJ6A25ttr6wT), under L1 to L12.
//
// The analyzer looks at one local value at a time. It works out which registers and which
// memory can refer to the value in the SSA form of the function, without regard to the
// order of the instructions, and then reports the places where the value gets out: a
// return, a store in memory that the function didn't allocate, a send on a channel, a go
// statement, or a call that doesn't promise to keep the value local.
//
// The design is in "Analyzer rules over x/tools SSA instructions"
// (https://claude.ai/artifact/Rd5kstVD2jWvW7E3LBZkog). The analyzer differs from it in
// these ways:
//
//   - It assumes that goroutines don't finish before the function returns, so a local
//     value can't be used in a go statement.
//   - Sending a local value is always an error, even if the function made the channel.
//   - "local p <==> @ret" and "local p ==> @ret" both mean that p can be passed a local
//     value, and that the result is then local. With ==> the result must also be new: its
//     memory was made during the call, and nothing else refers to it. The checker looks for
//     that in the function's body. A caller can store a local value directly in a new
//     result, if the result is a pointer, slice, map or channel, but not in what it loads
//     from the result.
//   - If a result has several arrows, it is local if one of the parameters is. It is new
//     only if all of them are ==>.
//   - If a value isn't local, converting it to an interface doesn't require its methods to
//     keep the receiver local. The marks on their other parameters are still checked.
//   - The result of fmt.Errorf keeps only the arguments that are errors, and only if the
//     format may have a %w. The others may be local.
//   - A type such as error can be global by default. Then only an explicit local replaces the
//     default.
//   - In a package that is in an assumption file, the result of a type assertion to an
//     interface is trusted to have methods that keep the interface's marks. In a package
//     with directives it isn't.
//   - An assume directive with no names, above a function in an assumption file, means that
//     nothing in the function's body is checked.
//   - A conditional mark, such as "local x if fmt.Println(x)", covers whatever follows from
//     it by putting the conditions of a function in place of a call of the function. It
//     speaks of the value that the parameter has at entry, so it doesn't cover a call after
//     something may have changed the memory that x refers to.
//   - The conditions are checked for locality only. That a clause covers the readonly part
//     of "local readonly x if ..." isn't checked.
//   - Converting a value to an interface is checked against the conditions of its methods
//     only if the value is local.
//   - If an unexported function without marks stores one parameter in another, the callers
//     in its package see that. There is no directive for it, so other packages can't.
package locality
