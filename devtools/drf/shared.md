# The rule for `//drf:shared`

This is the exact meaning of the `//drf:shared` directive. No tool enforces it
yet.

The [Modes in Go](https://claude.ai/artifact/1634ALJ8ohZJ6A25ttr6wT) doc now covers
all the modes, and it wins where the two differ. In particular, a shared value may
be sent on a channel or used in a `go` statement, but it is contended on the other
side. Whether a function literal may capture a shared value is one of the questions
in [database.md](database.md).

## Notation

| Directive | Names |
| --- | --- |
| `//drf:shared p` | a parameter, receiver or named result of the function |
| `//drf:shared f.p` | parameter or result `p` of the function-typed parameter `f` |
| `//drf:shared *p` | the value that the pointer `p` points to |

With `*p`, the function may replace the value, but may not modify what the old
value refers to. For example, `errors.As` is marked
`//drf:frozen *target`: it sets `*target` to part of a frozen error.

A directive can list several modes before the name, at most one from each axis:
`//drf:local shared db`. A directive on a struct field or package-level variable
has no name, so every word is a mode: `//drf:global contended`.

One directive can also name several things that have the same modes. Then a colon
separates the modes from the names: `//drf:readonly : columns values`.

If a function doesn't change an argument at all, mark it `readonly` instead of
`shared`. Readonly also rules out changing protected data. The function may lock a
mutex to read what it protects, if it unlocks exactly the mutexes that it locked, even
when it panics.

Readonly is only a permission. It doesn't imply `local` or `shared`: the function may
keep the argument, and other code may still change it. If the function doesn't keep the
argument either, mark it `local readonly`. Then callers can also pass a shared value.

## Meaning

If `x` is shared, then while you hold it:

- no other goroutine writes the plain memory reachable from `x`, and
- you don't write it either.

"Plain" excludes atomics and data inside a `Guarded[T]`.

## What a function may do with a shared value

If `x` is shared:

1. **No writes.** The function may not write to plain memory reached through `x`.
2. **It spreads.** Anything obtained from `x` is shared too: a field, element,
   slice or pointer, or the result of a type assertion. A new object that holds
   `x` is also shared. Errors are the exception, because they are always frozen.
3. **It can go only to:**
   - a local variable, which becomes shared
   - a parameter marked `shared`
   - a result or `*p` marked `shared`
4. **Anything else is an error.** That includes storing `x` in an unmarked field,
   global, map or slice, sending it on a channel, using it in a `go` statement,
   and passing it to an unmarked function.

Two details:

- Copying a struct gives the function its own fields, which it may write. What
  the copied pointers, slices and maps refer to is still shared. `serveErrorPage`
  relies on this when it copies an `ErrorPage`.
- A value that holds no reference to mutable memory, such as a number, a string or
  a struct of them, is unrestricted.

## Built-in rules

Directives can't describe `append` exactly, so a checker must know about it.
`fmt.Errorf` only reads its arguments and keeps only the ones formatted with `%w`.
Those are errors, so they are frozen, and so is the error it returns.

**`append(s, vs...)`** can write to `s`, return `s`, and hold what it is given:

- `s` may not be shared, because `append` writes to the array of `s` when there is
  spare capacity. The exception is `append(s[:len(s):len(s)], vs...)`, which leaves
  no spare capacity. Its result is shared, because `append` returns `s` itself if
  there is nothing to add.
- `append` only reads `vs`. The result holds the elements of `s` and `vs`, so it is
  shared if any of them is a shared or frozen reference. Elements that hold no
  reference to mutable memory are just copied, so `append([]int(nil), s...)` turns
  a shared `[]int` into a writable copy.

## Where a shared value can come from

| Source | Allowed? |
| --- | --- |
| a frozen value | always |
| another shared value | always |
| a writable value | if no other goroutine can reach it |
| a contended value | never |

The holder of a writable value can go on writing to it after sharing it. A shared
value never leaves its goroutine, so those writes are not a race.

## Consequences

- `shared` doesn't need `local` as well. Rule 4 already stops a function from
  keeping `x` or giving it to another goroutine. Add `local` to forbid returning
  it too.
- `shared` rules out races, not every aliasing bug. The value can still change if
  its owner writes to it later in the same goroutine.
- A function that stores its argument, or uses it in a goroutine, needs
  `//drf:frozen p` instead. For now that includes code that uses an `errgroup`
  and waits for it before returning.
- "No other goroutine can reach it" is an assumption when a writable value comes
  from code without annotations. A checker should list those places.

Functions outside this repo can't be annotated. What we assume about them is in
[assumptions.txtar](assumptions.txtar).
