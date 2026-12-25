# What we learned from annotating `internal/database`

The rules are those of the [Modes in Go](https://claude.ai/artifact/1634ALJ8ohZJ6A25ttr6wT)
doc. No tool enforces the directives yet. They were checked by hand and with a
rough throwaway checker for contention and locality. Uniqueness and once were
checked by hand only.

## Marks that extend the notation

Three kinds of directive in this package weren't in the doc when it was annotated.
The doc now covers all three: modes on fields (F1 to F7), variables of function type,
and types.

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

**Variables of function type.** `//drf:contended logf.@arg0` describes the parameter
of the function in a local variable.

**Modes on types.** `error` is marked `frozen` in `assumptions.txtar`, since it is
predeclared. See [Frozen errors](#frozen-errors). `context.Context` is marked
`contended` there. See [Contended contexts](#contended-contexts).

## Readonly and shared

Parameters and results that aren't modified are marked `readonly`. These stay
`shared`:

- **The receivers of 29 of the 32 `*DB` methods and functions that take a `*DB`.**
  They don't change the `DB`'s own fields, but they use the `*sql.DB`, `*sql.Tx` or
  `*sql.Conn` in it, which changes protected data such as the connection pool.
  `MaxRetries` only reads, but it locks a mutex. `InTransaction`, `IsRetryable` and
  `logTransaction` do neither, so their receivers are readonly. Readonly implies
  local, so they need no other mark.
- **The receiver of `wrapOCDriver.Open`.** Opening a connection can lock a mutex in
  the underlying driver. The one from pgx does.
- **The options of `ocsql.WrapConn`**, in `assumptions.txtar`. They are functions, and
  `WrapConn` calls them. The rules should say whether a readonly function may be
  called, since the call could change variables that the function captured.

## Frozen errors

Every value of type `error` is frozen, whether it is a parameter, a result, a
variable or a field. So no error in this package has a directive.

A value has to be able to become frozen when it is converted to `error` (C13). That
holds in all the places where this package does so:

- `ConnectAndExecute` and `TryToMigrate` convert a new `MultiErr`. Nothing else
  refers to the slice, and the errors in it are frozen already.
- `derrors.WrapStack` converts the new `StackError` that `NewStackError` returns.

The other errors come from `errors.New`, `fmt.Errorf`, or functions outside the
repo, which `assumptions.txtar` covers. `hasErrorCode` takes a `*pq.Error` and a
`*pgconn.PgError` out of an error, and only reads them.

What changed when the mark was added:

- **`fmt.Errorf` no longer needs a built-in rule.** Its result keeps only its `%w`
  arguments. They are errors, so they are frozen, and so is the result.
- **The error in a `RowItem` survives the channel.** `chanCopySource.Next` receives
  the `RowItem` as contended, but its `Err` field is still frozen. `Values` is not.
- **Frozen promises less than readonly did.** The errors used to be readonly, which
  also forbids changing protected data, such as a cache behind a mutex. We know of
  no error here that has any. `MultiErr.Error` and `StackError.Error` still have readonly
  receivers. The receiver of `StackError.Unwrap` is now shared, because it returns
  part of itself and the result isn't readonly.
- **The assumptions are broader.** Every outside function is assumed not to change
  an error, not just the ones listed. A few libraries do edit an error just before
  returning it.

## Contended contexts

Every value of type `context.Context` is contended, so any goroutine may use one, and
no context needs a directive. The methods of the interface don't need one for their
receivers either. This works because all anyone does with a context is call its
methods or pass it on.

- **pkgsite defines no context types.** Those in the libraries it uses wrap other
  contexts, except for `*testing.T`, whose `Deadline` method only reads.
- **Four structs outside this package store a context**, such as `gcsfs`. The type's
  mark covers those fields.
- **The mark is about the context, not about the values in it.** What `ctx.Value`
  returns is frozen, because `context.WithValue` requires that. The labels and
  the experiments in pkgsite's contexts follow that rule. The `RequestInfo` holds an
  `*http.Request`, which hasn't been checked. The map in
  `internal/middleware/stats` breaks the rule, and that is a data race. `Stats` puts a map in
  the context, and `Elapsed` writes to it without a lock. `DB.GetLatestInfo` in
  `internal/postgres` runs several goroutines that call `Elapsed` with the same
  context. So do symbol searches. The race can only happen on `/detail-stats/` and
  `/search-stats/`, which exist only if `GO_DISCOVERY_SERVE_STATS` is set.

## What the rules can't express

**A result whose mode depends on an argument.** `pq.Array(a)` returns a value that
refers to `a`. `BulkUpdate` passes it a readonly slice and only reads the result.
`StructScanner` passes it a pointer, and the result is then written. `StructScanner`
also returns the result, although readonly makes it local. One directive can't be
right for both.

**A result that is part of a local argument.** `stdlib.Conn.Conn` returns part of
its receiver. So the connection that `sql.Conn.Raw` gives its callback can't be
marked local, although it should be. That leaves a gap: `Raw` is assumed not to keep
its receiver, but nothing stops a callback from keeping the driver connection, which
is part of it. For the same reason, the `*sql.DB` that
`ConnectAndExecute` gives its callback isn't marked local.

**Arguments kept in a result.** A readonly parameter is also local, so the function
can't keep it. But pgx keeps the arguments of a query in the `Rows` until the `Rows` is
closed. So the readonly mark on `args` of `QueryContext` and `QueryRowContext` in
`assumptions.txtar` promises slightly too much. It can't cause a race here, because
nothing reads the arguments again. Marking `args` as `global readonly` would be
accurate, but then every function here that passes its own `args` to a query would
need that mark too, and could no longer accept local values. Marking the `Rows` as a
local result, which borrows `args`, would be closer.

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

Marking two types removed 55 of the 147 directives: 25 for `error` and 30 for
`context.Context`. Of the 92 that are left, 32 are `local shared db` or
`readonly db`. That is also a fact about a type, but a mark on `DB` can't
replace the first kind, because `local` isn't one of the modes that a type can have.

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
- Callers in other packages.
