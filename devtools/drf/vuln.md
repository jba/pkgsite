# What we learned from annotating `internal/vuln`

The rules are those of the [Modes in Go](https://claude.ai/artifact/1634ALJ8ohZJ6A25ttr6wT)
doc. The directives were checked by hand and with a rough throwaway checker for
contention and locality.

## How the marks work here

`Client` caches what it reads from the vulnerability database. Many requests then
use the same cached value at once, without holding the lock. So the values must
never be written: they are frozen, and so are the results of `ByPackage`, `ByID`,
`Entries` and `ByPackagePrefix`. A `Client` is frozen too, except for the fields that
its mutex protects.

## Bugs

All three were confirmed with tests, which aren't in this commit. Nothing is fixed.

- **`osv.AffectsSemver` writes to cached values.** It calls `containsSemver`, which
  sorts the events of a range in place. The parameter has to be shared, because
  `isAffected` and `FixedVersion` pass it part of a cached entry, and the call to
  `sort.SliceStable` breaks that mark. With unsorted events, the race detector
  reports a race between two calls to `ByPackage`. Sorting a sorted slice writes
  nothing, so it can't happen with the real data: all 4,999 entries in vulndb
  v0.0.0-20261216215906 are sorted, and vulndb's validation requires it. The fix is
  to sort a copy.
- **`ByID` hides every error.** A comment says that it can fail only if there is no such
  entry, but a timeout or a canceled context also makes it return `nil, nil`. Then
  `ByPackage` says that a vulnerable package has no vulnerabilities. This may also be
  how nil entries reach the vuln/list page, as a comment in `Entries` wonders.
- **`get` can cache an old value.** It unlocks while it fetches. If another request
  sees in the meantime that the database has changed and clears the cache, `get`
  then stores the old value in the new cache. It stays there until the database
  changes again.

The marks found the first one, though our earlier race survey had it too. The other
two came from reading the code closely in order to mark it. No mode would catch them.

## What the rules reject although it is safe

- **Building a slice of frozen values.** `modulesFilter` and `byIDsFilter` append frozen
  pointers to a new slice. After the first `append`, the slice holds a frozen value,
  so C12 makes the slice itself shared, and the next `append` may not write to it.
  `newInMemorySource` has the same problem with a map. This is a very common way to
  write Go. Marking slice and map elements would solve it, but F5 says that there
  is nowhere to put the directive.
- **Goroutines that write different elements of a slice.** `byIDs` does this, using an
  `errgroup`. It needs two `//drf:assume` directives: one for the writes, and one to
  freeze the slice after `Wait`. The doc has both problems on its to-do list.

## What the rules leave open

- **A frozen map with protected entries.** `Client.cache` is marked `frozen`, which is
  meant to say that the values in the map are frozen, while the mutex protects the
  map's own entries. That follows if protection (C2) wins over the field's mark (F1),
  but the doc doesn't say so. It is the only way to state the most important fact
  in this package.
- **A mark on a named result.** `//drf:frozen t` on `get` means that the value it returns
  is frozen. But for a variable, the same directive means that it can never be
  assigned (C8), and `get` does assign `t`.
- **Which fields a mutex protects.** `Client.mu` protects three of the five fields.
  Only a comment says so.

## Noise

- There are 81 directives. 17 are `contended ctx`. Errors are marked shared 24 times,
  most of them in a directive with other names.
- **`time.Time` isn't pure**, because it holds a pointer to a `Location`. Copying the
  time from a shared entry into a new struct would make the new struct shared. So
  every `time.Time` field that is copied this way is marked `global frozen`: three in
  this package and two in `osv.Entry`.
- **Goroutines make `frozen` spread.** `byIDs` uses the client in goroutines, so its
  receiver must be frozen, not just shared. So must the receiver of every method
  that calls it.

## Assumed

- The facts about outside functions are in `assumptions.txtar`. The one that matters
  most is that `json.Unmarshal` returns only new memory, so a value can be frozen
  after it is decoded.
- The mutex is held wherever the fields it protects are used. `get` was checked by hand.
- `modifiedStaleDur` is frozen, although a test assigns it.

## Not checked

Only the functions of `internal/osv` that this package calls are marked. Callers in
`internal/frontend` and `internal/api` aren't. A quick look at how they use the
entries found no writes, apart from the calls to `FixedVersion`.

## After error was marked frozen

`error` is now a frozen type ([database.md](database.md#frozen-errors)), but this
package still marks its errors shared. An explicit mark wins over the type's, so six
methods break the rules: each lends an error marked shared to `derrors.Wrap`, which
now expects a frozen one. They are `ByPackage`, `ByID`, `ByAlias`, `Entries` and
`ByPackagePrefix` of `Client`, and `get` of `httpSource`. Removing the shared marks on
errors fixes all of them, and nothing else in the package breaks the new mark.
