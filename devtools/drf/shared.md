# The rule for `//drf:shared`

This is the exact meaning of the `//drf:shared` directive. No tool enforces it
yet.

## Notation

| Directive | Names |
| --- | --- |
| `//drf:shared p` | a parameter, receiver or named result of the function |
| `//drf:shared f.p` | parameter or result `p` of the function-typed parameter `f` |
| `//drf:shared *p` | the value that the pointer `p` points to |

With `*p`, the function may replace the value, but may not modify what the old
value refers to. For example, `derrors.Wrap` is marked `//drf:shared *errp`: it
sets `*errp` to a new error and leaves the old one as it was.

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
   `x`, such as an error that wraps it, is also shared.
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

## Known exceptions

Two places in this repo break rule 4. Neither is a race, but the rule has no way
to say so.

- **`DB.RunQueryIncrementally`.** Its `params` are shared, and it captures them in
  a function literal that it passes to `Transact`, whose parameter is not marked.
  This is safe because `Transact` calls the function before it returns and doesn't
  keep it.
- **`DB.Exec` and `DB.Query`.** The error that `fmt.Errorf` or `derrors.Wrap`
  makes is marked shared, because it may hold a shared error. So by the rule these
  functions return a shared error through an unmarked result, even though nothing
  shared went into it. Marking the results doesn't settle it: the function that
  `logQuery` returns also takes the error, and there is no notation for a
  parameter of a returned function.
