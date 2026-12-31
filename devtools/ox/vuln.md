# What we learned from annotating `internal/vuln`

The rules are those of the [Modes in Go](https://github.com/jba/oxgo/blob/main/modes-in-go.md)
doc. The directives were checked by hand and with a rough throwaway checker for
contention and locality.

## How the marks work here

`Client` caches what it reads from the vulnerability database. Many requests then
use the same cached value at once, without holding the lock. So the values must
never be written: they are frozen, and so are the results of `ByPackage`, `ByID`,
`Entries` and `ByPackagePrefix`. A `Client` is frozen too, except for the fields that
its mutex protects.

Two directives on `Client.cache` say this. `//ox:guard mu` covers the map, and
`//ox:frozen @elem` covers the values in it. `get` stores only a new value that
nothing else refers to, so it can become frozen, and what `get` takes out of the map
is frozen already.

The functions that return a slice of entries or modules build a new slice. So they mark
only its elements, with `//ox:frozen @ret0.@elem`, and the caller may change the slice.
`modulesFilter` and `byIDsFilter` broke the rules before elements could be marked.

`Client.modified` is guarded and `frozen`. As for any field, `frozen` is about what the
field refers to, which is the time's `Location`. So `get` can still assign to it.

## Bugs

All three were confirmed with tests, which aren't in this commit. The first is fixed.

- **`osv.AffectsSemver` writes to cached values.** It calls `containsSemver`, which
  sorts the events of a range in place. The parameter has to be readonly, because
  `isAffected` and `FixedVersion` pass it part of a cached entry, and the call to
  `sort.SliceStable` breaks that mark. With unsorted events, the race detector
  reports a race between two calls to `ByPackage`. Sorting a sorted slice writes
  nothing, so it can't happen with the real data: all 4,999 entries in vulndb
  v0.0.0-20261216215906 are sorted, and vulndb's validation requires it. Fixed:
  `containsSemver` now sorts a copy.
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

- **Goroutines that write different elements of a slice.** `byIDs` does this, using an
  `errgroup`. It needs an `//ox:assume` directive for the writes. The doc has this
  problem on its to-do list.

## What the rules leave open

- **A mark on a named result.** `//ox:frozen t` on `get` means that the value it returns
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

- There are 66 directives. No error or context needs one, because the types `error` and
  `context.Context` are [marked](database.md#frozen-errors).
- **`time.Time` isn't pure**, because it holds a pointer to a `Location`. Copying the
  time from a shared entry into a new struct would make the new struct shared. So
  every `time.Time` field that is copied this way is marked `global frozen`: two in
  `osv.Entry`, and three in this package, which are also `readonly`.
- **Goroutines make `frozen` spread.** `byIDs` uses the client in goroutines, so its
  receiver must be frozen, not just shared. So must the receiver of every method
  that calls it.

## Readonly and shared

Arguments that a function doesn't change are `local readonly`. No function here
keeps one. Only receivers are still shared, because calling these methods changes
protected data:

- **The `Client` receivers** of `modulesFilter`, `ByID`, `ByAlias`, `IDs` and `vulns`, and
  the client that `get` takes. `get` locks `mu` and changes the cache.
- **The receiver of `httpSource.get`**, which uses an `http.Client`. That changes its
  connection pool. So the receiver of `source.get` is shared in the interface too.
  `localSource` and `inMemorySource` promise more: theirs are readonly.

`newInMemorySource` never changes `entries`, but it copies `Modified` and `Aliases`
from them into new structs:

- `VulnMeta.Aliases` is marked readonly, because a readonly value can be stored only in
  a readonly field (V6).
- `Modified` is marked `global frozen readonly`, and so is `Client.modified`, which is
  set from it. They can't be immutable, because the location in a `time.Time` can be the
  local zone, which package `time` fills in when it is first used, under a `sync.Once`.
- `entries` is `local uncontended readonly`. A parameter that is only `local readonly`
  can be shared (V10), and a field can't hold a shared value.

## Assumed

- The facts about outside functions are in `assumptions.txtar`. The one that matters
  most is that `json.Unmarshal` returns only new memory, so a value can be frozen
  after it is decoded.
- `modifiedStaleDur` never changes in the servers. It isn't marked immutable, because a test
  assigns it.

## Not checked

Only the functions of `internal/osv` that this package calls are marked. Callers in
`internal/frontend` and `internal/api` aren't. A quick look at how they use the
entries found no writes, apart from the calls to `FixedVersion`.
