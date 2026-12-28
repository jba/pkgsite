# What we learned from annotating `internal/database`

The rules are those of the [Modes in Go](https://github.com/jba/oxgo/blob/main/modes-in-go.md)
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

**Variables of function type.** `//ox:contended logf.@arg0` describes the parameter
of the function in a local variable.

**Modes on types.** `error` is marked `frozen` in `assumptions.txtar`, since it is
predeclared. See [Frozen errors](#frozen-errors). `context.Context` is marked
`contended` there. See [Contended contexts](#contended-contexts).

## Readonly and shared

Parameters that are neither modified nor kept are marked `local readonly`. These stay
`shared`:

- **The receivers of 28 of the 32 `*DB` methods and functions that take a `*DB`.**
  They don't change the `DB`'s own fields, but they use the `*sql.DB`, `*sql.Tx` or
  `*sql.Conn` in it, which changes protected data such as the connection pool.
  `InTransaction`, `IsRetryable`, `logTransaction` and `MaxRetries` only read, so their
  receivers are readonly. `MaxRetries` locks a mutex, but it unlocks it again, which
  readonly allows.
- **The receiver of `wrapOCDriver.Open`.** The connection it opens can keep the
  underlying driver. The one from pgx does. So `local` doesn't fit.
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

## Results with the mode of an argument

`//ox:assert mode(p) == mode(@ret)` solved two problems here:

- **`pq.Array(a)` returns a value that refers to `a`.** `BulkUpdate` passes it a
  readonly slice and only reads the result. `StructScanner` passes it a pointer, and
  its caller writes to the result. No single mark was right for both.
- **`stdlib.Conn.Conn` returns part of its receiver.** So the connection that
  `sql.Conn.Raw` gives its callback couldn't be marked local, and nothing stopped a
  callback from keeping it. Now it is local.

`StructScanner` returns a function, and its assert is about that function:
`mode(@ret.@arg) == mode(@ret.@ret)`. The doc doesn't list such names yet.

## Slices of readonly values

`BulkUpdate` puts parts of its readonly parameter `values` in a new slice, `args`. The
rules allow that because elements can be readonly (E3), and because `Exec` marks its own
`args` as `local readonly` (E2). The checker can work out the mode of the elements, so
`args` needs no directive. But `values` has to be `uncontended` as well, because the
elements of a slice can't be shared.

## What the rules can't express

**Arguments kept in a result.** The parameters are `local readonly`, so the function
can't keep them. But pgx keeps the arguments of a query in the `Rows` until the `Rows` is
closed. So the local mark on `args` of `QueryContext` and `QueryRowContext` in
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
`local readonly db`. That is also a fact about a type, but a mark on `DB` can't
replace the first kind, because `local` isn't one of the modes that a type can have.

## Problems in the code

- **`nullPtr.Scan` kept memory that belongs to the driver** (now fixed).
  `sql.Scanner` says that `Scan` must copy a `[]byte` to keep it. `nullPtr.Scan`
  stored the slice itself, so a `*[]byte` field could change when the next row was
  read. That does happen with `lib/pq` and a `json` column. Nothing in pkgsite has
  such a field, and pgx, which the servers use, returned fresh slices when tried.
  The method is marked `//ox:local value`, as the interface requires, and its body
  broke that mark.
- **Tests write immutable globals.** `QueryLoggingDisabled` and `maxBulkUpdateArrayLen`
  are immutable as far as the servers are concerned, but tests assign them.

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
