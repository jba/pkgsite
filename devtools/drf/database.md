# What we learned from annotating `internal/database`

The rules are those of the [Modes in Go](https://claude.ai/artifact/1634ALJ8ohZJ6A25ttr6wT)
doc. No tool enforces the directives yet. They were checked by hand and with a
rough throwaway checker for contention and locality. Uniqueness and once were
checked by hand only.

## Marks that extend the notation

Three kinds of directive in this package weren't in the doc when it was annotated.
The doc now covers modes on fields (F1 to F7) and variables of function type, as
used here. A result of function type is still only a proposal.

**Modes on fields.** The three pointers in `DB` are marked `contended`, and `db` and
`tx` are also `global`. A field's mode replaces the one that would come from the
struct, because modes are deep. Without these marks, almost every method of `DB`
breaks the rules:

- Any goroutine may use the `*sql.DB`, so it is contended when `New` stores it. The
  rules don't allow that in an unmarked field.
- `db.tx` in a `local` DB is local, but the `Rows` that `Tx.QueryContext` returns
  refers to the `Tx`, so `Query` would return part of a local value.
- A new object is only as strong as what it holds. So the new DB would be
  contended, and its own methods couldn't read its fields.

OxCaml has the same feature, called modalities.

**Results of function type.** `//drf:readonly *@ret.@arg` on `logQuery` describes the
parameter of the function that `logQuery` returns.

**Variables of function type.** `//drf:contended logf.@arg0` and
`//drf:readonly prepare.@ret1` do the same for local variables.

## Readonly and shared

Parameters and results that aren't modified are marked `readonly`. These stay
`shared`:

- **The receivers of 29 of the 32 `*DB` methods and functions that take a `*DB`.**
  They don't change the `DB`'s own fields, but they use the `*sql.DB`, `*sql.Tx` or
  `*sql.Conn` in it, which changes protected data such as the connection pool.
  `MaxRetries` only reads, but it locks a mutex. `InTransaction`, `IsRetryable` and
  `logTransaction` do neither, so their receivers are readonly.
- **The receiver of `wrapOCDriver.Open`.** Opening a connection can lock a mutex in
  the underlying driver. The one from pgx does.
- **The options of `ocsql.WrapConn`**, in `assumptions.txtar`. They are functions, and
  `WrapConn` calls them. The rules should say whether a readonly function may be
  called, since the call could change variables that the function captured.

`fmt.Errorf` needs its built-in rule extended: its result is readonly if a `%w`
argument is.

The errors that this package returns are readonly, but its callers still call them
shared or don't mark them. `internal/vuln` has the same problem with the errors that
`derrors.Wrap` produces.

## What the rules can't express

**A result whose mode depends on an argument.** `pq.Array(a)` returns a value that
refers to `a`. `BulkUpdate` passes it a readonly slice and only reads the result.
`StructScanner` passes it a pointer, and the result is then written. One directive
can't be right for both. `fmt.Errorf` and `derrors.Wrap` have the same problem.

**A result that is part of a local argument.** `stdlib.Conn.Conn` returns part of
its receiver. So the connection that `sql.Conn.Raw` gives its callback can't be
marked local, although it should be. That leaves a gap: `Raw` is assumed not to keep
its receiver, but nothing stops a callback from keeping the driver connection, which
is part of it. For the same reason, the `*sql.DB` that
`ConnectAndExecute` gives its callback isn't marked local.

**Giving a value away on a channel.** `chanCopySource.Next` receives a `RowItem` and
keeps it. The sender never uses it again, but the rules call it contended, so
`Next` breaks them.

**Goroutines that are waited for.** `pgx.Conn.CopyFrom` uses the connection and the
row source in a goroutine, and waits for it. The row source can be `unique`,
which makes the callback of `WithPGXConn` once. The connection is only borrowed,
so its `local` mark in `assumptions.txtar` breaks the rules.

The doc now has rules for goroutines that finish before their function returns, but
they don't settle this. Two goroutines use the connection at once, which U8 allows
only if both just read it. U8 would let the row source be lent (`local unique`)
rather than given up. But `CopyFrom` doesn't wait in a `defer`, so it might not wait
if it panics, and L11 requires that.

**Building a slice of readonly values.** `BulkUpdate` appends readonly slices to `args`.
[vuln.md](vuln.md) explains why the rules reject that.

## What the rules leave open

- Is a channel a protected variable? `CopyFromChan` returns a new object that holds
  a channel. It can be `unique`, as marked, only if the answer is yes.
- Does a closure take the mode of what it captures, as other new objects do (C12)?
  The annotations assume not. Otherwise a callback that uses a contended `ctx`
  couldn't be passed to `Transact`.
- How is a local variable frozen partway through a function? `structScannerForType`
  builds `fieldInfos` and then only reads it. C13 allows it to be frozen, but no
  directive can say so.

## Noise

Of the 147 directives, 30 are `contended ctx` and 32 are `local shared db` or
`local readonly db`. Errors are marked readonly 58 times, though most share a
directive with other names. Those three facts are about types: contexts, DBs
and errors. They have to be repeated on every function because modes can't be
attached to a type.

## Problems in the code

- **`nullPtr.Scan` keeps memory that belongs to the driver.** `sql.Scanner` says that
  `Scan` must copy a `[]byte` to keep it. `nullPtr.Scan` stores the slice itself, so
  a `*[]byte` field could change when the next row is read. Nothing in pkgsite has
  such a field, and pgx returned fresh slices when tried, so this can't happen
  today. The method is marked `//drf:local value`, as the interface requires, and
  its body breaks that mark.
- **Tests write frozen globals.** `QueryLoggingDisabled` and `maxBulkUpdateArrayLen`
  are frozen as far as the servers are concerned, but tests assign them.

No data race was found in this package.

## Changes to the code

- `transact` creates its DB with all fields set, because `New` now returns a frozen
  DB.
- The function that `logTransaction` returns captures the isolation level instead of
  the DB.

## Not checked

- `reflect`. The bodies of `nullPtr` and `structScannerForType` depend on it, and it
  has no entries in `assumptions.txtar`.
- Callers in other packages. For example, errors from `Exec` and `Query` are now
  shared, so functions in `internal/postgres` that return them need marks too.
