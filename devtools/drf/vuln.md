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
  sorts the events of a range in place. The parameter has to be readonly, because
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

- **A guarded map with frozen values.** `mu` guards `Client.cache`, but the values in it
  must be frozen, because requests use them after `mu` is unlocked. No directive says
  so. `frozen` on the field would cover the map too, and `get` writes to the map. So
  `get` breaks the rules where it stores a value in the cache, and where it returns
  one as frozen. Every other frozen value from the database rests on that: the
  results of `vulns`, `modulesFilter`, `ByID`, `byIDs`, `byIDsFilter`, `ByPackage`,
  `Entries`, `ByPackagePrefix` and `EntriesForPackage`. A `TODO` marks the field.
- **A mark on a named result.** `//drf:frozen t` on `get` means that the value it returns
  is frozen. But for a variable, the same directive means that it can never be
  assigned (C8), and `get` does assign `t`.

## Guards

`Client.mu` guards `cache`, `modified` and `modifiedFetched`. Only `get` uses them, and
it holds `mu` each time. It was checked by hand.

- **If `c.src.get` panics while `mu` is unlocked, the server crashes.** `get` unlocks
  `mu` around its second call to `c.src.get`. A panic there runs the deferred
  `Unlock` on an unlocked mutex, which is a fatal error that can't be recovered. So
  `get` breaks the rule that a function releases exactly the locks it takes (G8), but
  only on that path. Nothing is known to make `c.src.get` panic.
- **A test reads `modifiedFetched` without the lock.** No other goroutine is using the
  client then, so it isn't a race, but the rules don't allow it.

## Noise

- There are 58 directives. No error or context needs one, because the types `error` and
  `context.Context` are [marked](database.md#frozen-errors).
- **`time.Time` isn't pure**, because it holds a pointer to a `Location`. Copying the
  time from a shared entry into a new struct would make the new struct shared. So
  every `time.Time` field that is copied this way is marked `global frozen`: three in
  this package and two in `osv.Entry`.
- **Goroutines make `frozen` spread.** `byIDs` uses the client in goroutines, so its
  receiver must be frozen, not just shared. So must the receiver of every method
  that calls it.

## Readonly and shared

Arguments that a function doesn't change are readonly. Only receivers are still
shared, because calling these methods changes protected data:

- **The `Client` receivers** of `modulesFilter`, `ByID`, `ByAlias`, `IDs` and `vulns`, and
  the client that `get` takes. `get` locks `mu` and changes the cache.
- **The receiver of `httpSource.get`**, which uses an `http.Client`. That changes its
  connection pool. So the receiver of `source.get` is shared in the interface too.
  `localSource` and `inMemorySource` promise more: theirs are readonly.

Readonly doesn't fit `newInMemorySource` well. It never changes `entries`, but it
copies `Modified` and `Aliases` from them into new structs, and a readonly value can't
be stored in an unmarked field (V6). `Aliases` was already a problem when `entries`
was shared. `Modified` wasn't, because that field is marked `frozen`, but readonly is
a separate axis, and a field can't be marked readonly.

## Assumed

- The facts about outside functions are in `assumptions.txtar`. The one that matters
  most is that `json.Unmarshal` returns only new memory, so a value can be frozen
  after it is decoded.
- `modifiedStaleDur` is frozen, although a test assigns it.

## Not checked

Only the functions of `internal/osv` that this package calls are marked. Callers in
`internal/frontend` and `internal/api` aren't. A quick look at how they use the
entries found no writes, apart from the calls to `FixedVersion`.
