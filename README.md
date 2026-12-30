# velocity

[![CI](https://github.com/apsis-io/velocity/actions/workflows/ci.yml/badge.svg)](https://github.com/apsis-io/velocity/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/apsis-io/velocity.svg)](https://pkg.go.dev/github.com/apsis-io/velocity)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

Go 1.27 concurrency and memory foundations: deterministic ownership and
multi-cell spans, bounded fan-out, pooling, singleflight coalescing,
retry/breaker/hedge policies, low-level timed synchronization, zero-copy
byte views, and directory-fd capabilities — built on Go 1.27 generic methods,
with a `go vet` analyzer that catches leaked handles before the code runs.

```sh
go get github.com/apsis-io/velocity@v0.27.0
```

**Status: v0.** Requires Go 1.27+. The root module has two external
dependencies (`github.com/puzpuzpuz/xsync/v4` and `golang.org/x/sys` for
Linux `fdpath`); `mem`, `nexty`, `traits`, `opcodes`, and `opruntime` import
only the Go standard library. Design
rationale and history live in [`docs/decisions.md`](docs/decisions.md). For an
AI/agent-oriented API reference, see [`for_llm.md`](for_llm.md).

## Which package

| you need | use |
|---|---|
| deterministic single-run cleanup, borrow checks, `Scope`, `Lease`, `Frozen` | [`ownership`](#ownership) |
| partitioned state & deadlock-free multi-cell ownership (`Shards`, `ShardMap`, `Span`) | [`ownership` (spans & shards)](#shards-shardmap-and-spans) |
| bounded reusable connections, buffers, or handles with `Stats()` | [`pool`](#pool) |
| bounded fan-out, `ErrGroup`, `Map`, `Gather`, `Queue`, cancellable locks | [`async`](#async) |
| request coalescing / singleflight (single, batch, or shared owned results) | [`dedupe`](#dedupe) |
| concurrent comparable-keyed table of plain values / TTL cache | [`focus`](#focus) |
| lightweight spans + Prometheus-style metrics, zero deps, no globals | [`xray`](#xray) |
| retry, polling (`RetryUntil`), circuit breaker, or tail-latency hedging | [`resilience`](#resilience) |
| low-level timed/context locks, named locks, semaphores, `ControlWaitGroup` | [`nexty`](#nexty) |
| zero-copy read-only (`RO`) and capacity-capped mutable (`RW`) byte views | [`mem`](#mem) |
| directory-fd capability handles, validated `RelPath`/`Segment`, `openat2`, mount guards | [`fdpath`](#fdpath) |
| shared `Drop`, `Clone`, `Result`, `Future`, `Panic`, `ConfigError` | [`traits`](#traits) |
| allocation-free struct-frame opcode dispatch | [`opcodes` / `opruntime`](#opcodes--opruntime) |
| static leak checking for borrows, leases, permits, and checkouts | [`analysis` (`velocityvet`)](#static-leak-checking-velocityvet) — separate module |
| `failsafe-go` policies that release discarded `*ownership.Owner[T]` results | [`failsafeown`](#failsafeown) — separate module |
| level-triggered invariant convergence daemon + entropy test harness | [`teleos`](#teleos) |
| worked multi-package scenarios (pipeline, sharded staging, resilient client, reconciler) | [`examples`](examples/) |

### Shared rules

Every package follows the same contract:
- **Nothing waits unbounded**: blocking calls accept a `context.Context` (or explicit timeout in `nexty`).
- **Typed errors wrapping sentinels**: every failure matches `errors.Is` against package sentinels.
- **No hidden metrics or tracers**: instrumentation is a caller-supplied `Hooks` struct; contexts flow directly into callbacks.
- **Zero resident library goroutines** at rest.

---

## ownership

`ownership` makes resource lifetime, single-run cleanup (`Drop`), and transfer
between goroutines explicit. Scoped borrows (`View`, `Mutate`) are
non-blocking assertions: a conflicting access returns `ErrConflict` immediately
rather than waiting, so borrows never deadlock. Use `async.Mutex`/`nexty.Mutex`
for locks, or `MutateAsync` / spans when waiting is intended.

```go
conn := ownership.NewCloser(rawConn) // Drop calls rawConn.Close() once
defer conn.Close()

cfg := ownership.Own(config) // borrow-checked, no Drop
name, err := cfg.View(func(c Config) (string, error) { return c.Name, nil })
err = cfg.WithWrite(func(c *Config) error { c.Retries++; return nil })
```

Any `Drop`-bearing value is backed by a GC drop net as a leak backstop (never a
replacement for `Release`/`Close`; full contract in [`docs/ownership.md`](docs/ownership.md)).

### Core shapes

- **`Scope`**: unwinds multi-step construction in LIFO order on partial failure,
  continuing past individual errors and joining them:
  ```go
  scope := ownership.NewScope()
  defer scope.Close()
  conn, err := dial()
  if err != nil { return nil, err }
  _ = scope.OwnCloser(conn)
  raw, err := dial()
  if err != nil { return nil, err } // scope.Close releases conn
  _ = scope.OwnCloser(raw)
  scope.Disarm() // caller takes ownership
  return &Bundle{conn, raw}, nil
  ```
- **`Lease`**: enforces release-exactly-once and use-after-release for
  value-identified resources (permits, pool checkouts, IP allocations).
- **`Shared` & `Frozen`**: reference-counted handles. `Frozen` exposes no write
  method at all — read-only *by type*. Because `Frozen` is shallow, pair
  `Frozen[mem.RO]` for byte buffers so `ownership` enforces lifetime while
  `mem.RO` prevents readers from mutating bytes inside `View`.
- **`Seal` / `Drained`**: retire a value active readers are still using without
  blocking inside the package:
  ```go
  owner.Seal()
  select {
  case <-owner.Drained():
  case <-ctx.Done():
      return ctx.Err()
  }
  return owner.Release()
  ```
- **`Map` / `Detach`**: `Map` transforms an owned value to another type while
  chaining `Drop` (e.g. flush, then close). `Detach` extracts the value without
  running `Drop`.
- **`MutateAsync` / `ViewAsync` / `WithWriteAsync` / `WithReadAsync`**: queue a
  borrow on its own goroutine and return `*traits.Future[R]`. Pending
  submissions are tracked separately from active borrows, so `Release` and
  transfers refuse with `ErrConflict` until awaited (or `Seal`ed).

### Shards, ShardMap, and Spans

`Shards[T]` (indexed `0..N-1`), `ShardMap[K comparable, T]` (keyed), and
`Span` (heterogeneous cells) coordinate simultaneous ownership of multiple cells
deadlock-free, with composable `uint64` readiness gates (`WithNeed`, `WithMark`),
convoy avoidance (`WithBackfill`), and lazy per-span timeouts (`WithTimeout`,
zero timer allocation when uncontended; `WithTimeout(0)` for a non-blocking try):

```go
world, _ := ownership.NewShardMap[ChunkPos, Chunk](
    ownership.WithShardFactory(func(p ChunkPos) Chunk { return Chunk{Pos: p} }),
    ownership.WithDemandHook[ChunkPos, Chunk](func(p ChunkPos, need uint64) {
        terrainQueue.Prioritize(p) // prioritize chunks blocking a waiting span
    }),
)
defer world.Close()

// Terrain worker marks StageTerrain atomically on release:
_ = world.WithWriteAndMark(ctx, pos, StageTerrain, generateTerrain)

// Multi-chunk building span waits without holding any borrow until every chunk
// in its footprint has StageTerrain, then acquires ASAP and marks StageBuildings:
err := world.WithSpanWrite(ctx, footprint, placeBuilding,
    ownership.WithNeed(StageTerrain),
    ownership.WithMark(StageBuildings),
    ownership.WithBackfill(3),
)
```

Promote any acquired span into a first-class `*Owner` with `OwnSpan`,
`OwnSpanMut`, or `OwnSpanView` (supports `Move`, `IntoShared`, `Freeze`,
`Seal`/`Drained`, `Map`, `Scope`, nested spans, opt-in `WithDrop`, and static
`lostrelease` checking; `Detach` returns `ErrSpanDetach`).

Full model: [`docs/ownership.md`](docs/ownership.md) · Cheatsheet: [`docs/ownership-cheatsheet.md`](docs/ownership-cheatsheet.md).

### Static leak checking (`velocityvet`)

The separate [`analysis`](analysis/) module ships two `go vet` analyzers.
**`lostrelease`** (modeled on `lostcancel`) flags any discarded or un-released
handle returned by `Borrow`, `BorrowMut`, `NewLease`, `pool.Get`,
`async.Mutex.Lock`, `Semaphore.Acquire`, `Span.Acquire`, `OwnSpan*`,
`dedupe.DoShared`, etc.:

```sh
go install github.com/apsis-io/velocity/analysis/cmd/velocityvet@v0.27.0
go vet -vettool=velocityvet ./...
```

Any library can opt in by adding a `//velocity:acquires` directive comment on
handle-returning functions; the analyzer propagates it through package facts,
so the directive reaches callers in other packages of the same vet run (the
declaring package must itself be vetted at least once for its fact to exist in
the build cache). **`spanend`** flags an `xray` span started with
`Tracer.Start` that some return path never ends — `defer sp.End()` directly
after `Start` is the safe shape, and dropping the span entirely (`_, _ =`)
is the accepted fire-and-forget. Under `-tags=velocitydebug`, leaked
production borrows are also logged via `slog` and released so tests keep
progressing.

---

## pool

Bounded reusable resource pool. `Checkout[T]` embeds an `ownership.Lease[T]`
(catching use-after-release and double return, and implementing `io.Closer` for
`ownership.Scope`), and `Stats()` reports reuse rate.

```go
clients, err := pool.New(pool.Config[*Client]{
    New:   dial,
    Close: func(c *Client) error { return c.Close() },
    Max:   8,
})
defer clients.Close()

// Scoped callback:
resp, err := pool.Use(ctx, clients, func(ctx context.Context, c *Client) (*Response, error) {
    return c.Do(ctx, req)
})

// Or explicit checkout:
checkout, err := clients.Get(ctx)
if err != nil { return err }
defer checkout.Release() // or checkout.Discard() if broken
client, err := checkout.Value()
```

---

## async

`Runner` declares a concurrency policy once (`async.Limited(n)` or
`async.Unlimited` — no implicit unbounded default) with optional `Hooks`, and
runs structured operations under it:

```go
run := async.Must(async.New(async.Limited(8), async.WithHooks(hooks)))

outcomes, err := run.Gather(ctx, async.Named("a", fetchA), async.Named("b", fetchB))
outcomes, err = run.GatherFuncs(ctx, fetchA, fetchB)
first, err := run.FirstSuccess(ctx, tasks...)   // or Race for first completion
results, err := run.Map(ctx, items, process)    // fixed pool of Limit workers, ordered []R
err = run.ForEach(ctx, items, visit)            // or ForEachFuncs(ctx, fn1, fn2)
f := run.Spawn(ctx, fetch)                      // *traits.Future[T], droppable; one goroutine per call (not Limit-bounded)
res, err := f.Await(ctx)
```

Also included in `async`:
- **`ErrGroup`** (`run.ErrGroup(ctx)`): `x/sync/errgroup` replacement with
  per-task `ctx`, shared `Runner` limit, panic recovery into `*traits.Panic`,
  cancellation-aware `GoContext`/`WaitContext`, `Errors()` for all failures, and
  `Hooks`.
- **`Group`**: panic-recovering goroutine group (`Go`, `Wait`, `Close`).
- **`Broadcast`**: fans one `*ownership.Owner[T]` out to workers under
  concurrent read borrows.
- **`Pipeline`**: typed stage chaining via generic `Then[R]`.
- **`Queue[T]`**: bounded context-aware + async-future (`PushAsync`/`PopAsync`) queue.
- **`OnceFuture[T]`**: lazy single-init resolving a `*traits.Future[T]`.
- **`Semaphore`, `Mutex`, `RWMutex`**: context-cancellable locks returning a
  `lostrelease`-tracked `*Permit`:
  ```go
  held, err := mu.Lock(ctx)
  if err != nil { return err }
  defer held.Release()
  ```

---

## dedupe

`Group[K comparable, V any]` (aliased as `Singleflight`) coalesces concurrent
calls per key. Zero value is ready to use; choose sharded or `xsync` backends
via `WithSharded(n)` / `WithXsyncBackend()`.

```go
var g dedupe.Group[string, Report]
report, err := g.Do(ctx, "report-42", func(ctx context.Context) (Report, error) {
    return fetchReport(ctx, 42)
})
```

- `DoBatch` coalesces across a slice of keys in one batch call.
- `DoBorrowed` / `DoBorrowedMut` loan an `*ownership.Owner[I]` to the round;
  the borrow belongs to the leader alone (taken after joining), so concurrent
  calls sharing one Owner deduplicate instead of conflicting.
- `DoShared` (with `WithResultDrop`) returns a counted `*ownership.Shared[V]`
  to every caller; `Drop` runs once after the last release.
- A round's context derives from `WithBaseContext` (not the leader's request
  context) and stays registered until `fn` returns, preventing stacking if `fn`
  ignores cancellation.

---

## focus

Concurrent table of **plain values** keyed by any comparable type (ints ride
`xsync`'s detected-int hash path), over `xsync.Map`, with a TTL sibling
(`Memory` — lazy expiry, no sweeper goroutine). For values with a `Drop` or
`Close`, use `ownership.ShardMap` instead: overwriting or deleting here
discards the old value silently.

```go
tab := focus.NewWithCap[string, *Route](1024) // presized; focus.New also works
tab.Set("/a", route)

if old, removed := tab.Mutate("/a", func(cur *Route, ok bool) (*Route, bool) {
    return nil, ok // expire this entry
}); removed && old != nil {
    old.Release() // the removed value comes back, outside the bucket lock
}

for k, v := range tab.All() { // iter.Seq2 — break and return stop it
    _ = k
    _ = v
}
```

---

## xray

Zero-dependency observability: W3C trace-context spans and Prometheus-style
metrics. No globals — a disabled `Tracer` returns a nil `*Span` that absorbs
every call.

```go
tracer := xray.NewTracer(xray.WithSink(xray.NewRingSink(256)))

ctx, sp := tracer.Start(ctx, "fetch", xray.String("peer", name))
defer sp.End() // idempotent; SetError/AddAttrs are ignored after it

hdr := http.Header{}
xray.InjectTraceParent(hdr, sp.Context()) // W3C traceparent for downstream calls
```

Spans are analyzer-checked: `velocityvet`'s `spanend` fails a path that never
reaches `End`. A valid parent's sampled flag is inherited, so an upstream
`-00` stays unsampled downstream; a nil `ctx` panics in every tracer mode.
Pair spans with histograms via `WithObserver`, and export through
`Registry.WritePrometheus` / `Handler()` / `JSONHandler()`.

---

## resilience

Three focused policies plus deterministic testing (`ManualClock`):
- **`Retry`** & **`RetryUntil`**: bounded by `MaxAttempts` and/or `ctx`
  deadline (`MaxAttempts: 0` uses the context as the bound; bounding neither is
  `ErrInvalidPolicy` wrapping `ErrNoBound`). Every give-up is a `*RetryError`
  matching `ErrGaveUp`.
- **`Breaker`**: circuit breaker (`ConsecutiveFailures`, `FailureRatio`),
  rejecting with `ErrOpen` while tripped. Errors the `Failure` classifier
  excludes are neutral: no counts move, no state changes — a canceled probe
  never closes a HalfOpen breaker onto a dead backend.
- **`Hedge`**: tail-latency hedging with `LatencyDelay` (quantile-tracked),
  `HedgeBudget` (caps extra load), and `Discard` (disposes losing results).

```go
backoff, _ := resilience.ExponentialBackoff(100*time.Millisecond, 5*time.Second, 0.2)
val, err := resilience.Retry(ctx, resilience.Policy{MaxAttempts: 5, Backoff: backoff}, fetch)

breaker, _ := resilience.NewBreaker(resilience.BreakerPolicy{
    Trip:    resilience.FailureRatio(0.5, 20),
    OpenFor: 30 * time.Second,
})
val, err = breaker.Do(ctx, fetch)
```

### failsafeown

For broader policy composition (fallback, rate limiting, bulkhead, adaptive
concurrency) via [failsafe-go](https://github.com/failsafe-go/failsafe-go), the
separate [`failsafeown`](failsafeown/) module runs `failsafe.Executor` over
`*ownership.Owner[T]` and automatically releases every discarded attempt:

```go
exec := failsafe.With(
    fallback.NewWithResult(spare),
    hedgepolicy.NewWithDelay[*ownership.Owner[*Conn]](50*time.Millisecond),
)
conn, err := failsafeown.Get(ctx, exec, dial, failsafeown.Hooks[*Conn]{})
```

Use `GetWithExecution` (and `e.IsHedge()`, with `CancelIf` on `err == nil`)
when hedge arms are not interchangeable (e.g. peer vs origin).

---

## nexty

Low-level, stdlib-only synchronization primitives (zero channels in the
implementation; atomic fast paths + condition variables):

- **`Mutex`**, **`RWMutex`**, & **`TryMutex`**: inline (`Mutex`, cache-line-padded
  `RWMutex`) or handle-backed (`TryMutex`) locks with `Lock`, `Unlock`,
  `TryLock`, `LockContext(ctx)`, and `LockTimeout(ctx, d)` (`RWMutex` adds
  `RLock`, `RUnlock`, `TryRLock`, `RLockContext`, `RLockTimeout` with a single-`Add`
  read fast path and writer-starvation prevention; zero timer allocation on the
  uncontended fast path; respects both parent `ctx` and `d` when contended).
- **`NamedMutex`**: per-key locks with bounded idle-lock retention.
- **`OnceMutex`** & **`NamedOnceMutex`**: single-winner critical section where
  waiters block until unlock and receive `false`.
- **`Semaphore`**: context-aware and lazy-timeout counting semaphore (`AcquireContext`, `AcquireTimeout`).
- **`ControlWaitGroup`**: bounded concurrent worker pool with `Do`, `DoContext`,
  `Wait`, `WaitContext`, and `Abort`.
- **`WaitGroup`**, **`Once`**, **`SyncFlag`**, and typed atomic wrappers.

Full reference: [`nexty/README.md`](nexty/README.md).

---

## mem

Stdlib-only, zero-copy byte views inspired by `go4.org/mem` and modernized for
Go 1.27 (`iter.Seq`, `hash/maphash`, `encoding.TextAppender`).

- **`RO`** (16 bytes): wraps either `[]byte` (`mem.B(buf)`) or `string`
  (`mem.S(str)`) with zero copies and zero allocations. Write one parser or
  matcher for both inputs without duplicating `strings.*`/`bytes.*` or exposing
  mutable memory. Provides `Cut`, `Trim*`, `Contains*`, `Equal*`, `Index*`,
  `SplitSeq`, `Lines`, `FieldsSeq`, `Runes`, `ParseInt`/`ParseUint`/`ParseFloat`/`ParseBool`
  (isolating error strings from backing buffers), `Hash`, `Reader`, and explicit
  `StringCopy()` / `BytesCopy()`.
- **`RW`**: mutable `[]byte` whose capacity is permanently capped to its length
  (3-index slicing), so `SplitAt` and `Chunks` produce provably disjoint slices
  that parallel workers can mutate without `append` bleeding across boundaries.

### Composing `pool` + `async` + `mem` + `ownership`

```go
scope := ownership.NewScope()
defer scope.Close()

checkout, err := bufPool.Get(ctx)
if err != nil {
    return nil, err
}
if err := scope.OwnCloser(checkout); err != nil {
    _ = checkout.Release()
    return nil, err
}

raw, err := checkout.Value()
if err != nil {
    return nil, err
}

// Split into capacity-capped disjoint chunks and populate in parallel:
chunks := slices.Collect(mem.NewRW(raw).Chunks(4))
if err := run.ForEach(ctx, chunks, func(_ context.Context, chunk mem.RW) error {
    return fillChunk(chunk) // each call writes one disjoint view of raw
}); err != nil {
    return nil, err
}

// Publish read-only: ownership guards lifetime (returns checkout on last Release),
// mem.RO guards byte immutability inside View.
published, err := ownership.NewFrozen(
    mem.B(raw),
    ownership.WithDrop(func(mem.RO) error { return checkout.Release() }),
)
if err != nil {
    return nil, err
}

scope.Disarm()
return published, nil
```

---

## fdpath

Directory-fd pinned filesystem operations with no symlink traversal or
mount-boundary escapes. Linux syscall files are gated with `//go:build linux`;
`RelPath`/`Segment` and `mountinfo` parsing compile on all platforms. All
resource cleanup inside `fdpath` runs through `ownership.Scope` (joining close
errors instead of discarding them), and handle-returning constructors carry
`//velocity:acquires` for `velocityvet`'s `lostrelease` check.

- **Validated relative paths (`Segment`, `RelPath`)**: immutable, cross-platform
  types built via `ParseSegment` / `ParseRelPath` / `MustRelPath` / `Join` /
  `JoinSegments` (`Parent`, `Segments`, `Len`, `IsRoot`, `String`). Rejects
  leading `/` (`ErrAbsolutePath`), any `..` traversal even when balanced
  (`ErrTraversal`), invalid segments (`ErrInvalidSegment`), and NUL bytes
  (`ErrNulByte`).
- **Capability-typed `DirFd`**: every path-taking method accepts `RelPath`
  rather than raw strings, configured with typed `OpenFlags` and `OpenOption`
  (`WithCreate`, `WithNoFollow`, `WithFollowSymlinks`). `O_DIRECTORY | O_CLOEXEC`
  are always enforced on directory opens (`O_CLOEXEC` on file opens), and
  `O_NOFOLLOW` is the default everywhere (`WithFollowSymlinks` applies only to
  top-level `OpenDirFd` and is rejected by `Subdir`/`SubdirOwned` with
  `ErrSymlinkFollowDisallowed`).
- **`Dir` & ownership wrappers**: `Open`, `OpenOrCreate`, `RemoveAll`,
  `OpenFile`, `ReadFile`, `WriteFile`, `TruncateWrite`, `AppendFile`, `Rename`,
  `RemoveFile`, `RemoveDir`, `Symlink`, `Readlink`, `Link`, `ReadDir`, `Lchown`,
  `Chmod`, `Mknod`, `Lutimes`, `Lsetxattr`, `Sync`, `MkdirAll`, and `Clean`,
  plus `*ownership.Owner` constructors (`OpenOwned`, `OpenOrCreateOwned`,
  `OpenDirOwned`, `OpenFileOwned`, `OpenDirFdOwned`, `SubdirOwned`) for
  single-run `Close`, `Scope.Own`, `Move`/`IntoShared`, and `Seal`/`Drained`.
- **`openat2` bounded readers**: `ReadInRootBounded`
  (`RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS`, pre-5.6 `O_NOFOLLOW` fallback),
  `ReadRegularFileBounded`, and `ReadRegularFileTail` (`O_PATH` → `fstat`
  `S_IFREG` → `/proc/self/fd/<n>` reopen, rejecting FIFOs/devices/symlinks with
  `ErrNotRegularFile` and oversized files with `ErrFileTooLarge`).
- **Mount safety & `mountinfo`**: `RemoveAll` and `IsMountpoint` compare
  `STATX_MNT_ID` (catching same-device bind mounts that `st_dev` misses), failing
  closed with `ErrMountBoundary` or `ErrNoMountID`. `SubmountsUnder`,
  `ParseMountInfoSubmounts`, and `UnescapeMountField` enumerate submounts
  deepest-first and return open/scan/close errors.

```go
root, err := fdpath.OpenDirFdOwned("/var/lib/app", fdpath.WithCreate(0o755))
if err != nil {
    return err
}
defer root.Release()

rel, err := fdpath.ParseRelPath("state/config.toml")
if err != nil {
    return err
}

err = root.WithRead(func(d *fdpath.DirFd) error {
    return d.WriteFile(rel, data, 0o644)
})
```

---

## traits

Shared vocabulary across packages:
- `Drop[T]` / `Clone[T]` (+ `ComposeDrops` / `ComposeClones`)
- `Result[R]` (completed outcome) and `Future[R]` (droppable handle with `Try` and `Await(ctx)`)
- `Panic` (recovered panic value + stack as `error`), `ErrCallbackExit` (`runtime.Goexit`), `ConfigError`

---

## opcodes / opruntime

Plain data `opcodes.Instruction` (`Op uint8` + operands) and allocation-free
struct-frame dispatch `opruntime.Table[Ctx, In, Out]` / `BindAtom` / `Run`,
used by `teleos/converge` and reusable VM executors without a heap-allocated
register file.

---

## teleos

Level-triggered invariant convergence ([`teleos/`](teleos/)): describe a
daemon's desired resting state as pure functions `func(S) (done bool, want []E)`, compose with `Plan`, `Concurrent`,
`Chain` (automatic reverse teardown), `Diverge`, or `DAG`, and bound failure
modes (effect cap, pass budget, stall, A-B-A oscillation) without clocks.

- `teleos` — zero-dependency pure engine.
- `teleos/converge` — wake-driven runtime on `async.Runner`, `dedupe`, and `opruntime`.
- `teleos/entropy` — deterministic seed-reproducible fault-injection harness.
- `teleos/brake` — domain-neutral hysteresis + dwell damper for two-state
  transitions (`Policy`, `State[D]`, `Advance[D comparable]`, explicit `none`
  parameter so callers never assume zero-value means no-op).
- `teleos/rearm` — level-reconcile helper for ephemeral edge-armed in-process
  state (`Reconciler[K comparable]`, `Reconcile`, `Run`), with optional
  `OnArmed` and `OnError(name, consecutiveFailures, err)` hooks.

Full docs: [`teleos/README.md`](teleos/README.md).

---

## Performance & Tracing

Head-to-head benchmarks against `x/sync`, `conc`, `hunch`, and singleflight
libraries live in [`benchmarks/README.md`](benchmarks/README.md). Measured
in-module costs:
- `ownership` scoped `View`/`Mutate`: **0 allocs**, ~43–44 ns; construct + release: ~86 ns, 2 allocs (the second is the drop net's cleanup argument).
- `mem.RO` `Cut`/`Equal`/`ParseInt`/`Hash`: **0 allocs**, ~6–29 ns.
- `teleos` `Engine.Step`: ~13 ns converged, ~45 ns open frontier.
- `focus` parallel set/get: 1 alloc, ~50 ns; `Update` counter: ~144 ns against a 18 ns `atomic` floor.
- `async.Spawn`: ~353 ns per started task with a droppable `*Future`, against ~272 ns for a raw `go` + `WaitGroup`.

Cross-library tables and the reasoning behind every delta: [`benchmarks/README.md`](benchmarks/README.md).

All timing and lifecycle visibility flows through caller-supplied `Hooks` and
caller `context.Context`. Note that `dedupe` rounds derive from
`WithBaseContext` (so joining callers link spans rather than parenting them),
and `ownership`'s drop net runs on a runtime goroutine without a request
context.

## Development

```sh
just check          # fmt, vet, staticcheck, wsl_v5, velocityvet, test, race, velocitydebug, examples
just fuzz           # ownership, span, pool, errgroup, sync fuzzers (30s each)
just bench          # in-module benchmarks
just bench-compare  # cross-library comparison suite
```

`just` is optional; every recipe is a plain `go` command in [`justfile`](justfile).

## License

Copyright 2026 Malformed C. Licensed under the Apache License, Version 2.0
([LICENSE](LICENSE)). See [`NOTICE.md`](NOTICE.md) for attributions and
third-party license details (including `velocity/nexty`, which retains its MIT
license in [`nexty/LICENSE`](nexty/LICENSE)).
