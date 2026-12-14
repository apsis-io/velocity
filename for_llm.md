# velocity — LLM & Coding Agent Reference

Concise, exact API and invariant reference for `github.com/apsis-io/velocity` (Go 1.27+, generic methods). Prefer this over guessing method signatures or semantics.

## 1. Module Layout & Dependencies

| Module / Package | Import Path | External Deps | Latest Tag |
|---|---|---|---|
| Root module | `github.com/apsis-io/velocity` | `github.com/puzpuzpuz/xsync/v4` only | `v0.19.2` |
| `ownership` | `.../velocity/ownership` | `nexty`, `traits` | root |
| `async` | `.../velocity/async` | `nexty`, `ownership`, `traits` | root |
| `pool` | `.../velocity/pool` | `nexty`, `ownership`, `traits` | root |
| `dedupe` | `.../velocity/dedupe` | `nexty`, `ownership`, `traits`, `xsync/v4` | root |
| `resilience` | `.../velocity/resilience` | `nexty`, `traits` | root |
| `nexty` | `.../velocity/nexty` | stdlib only | root |
| `mem` | `.../velocity/mem` | stdlib only | root |
| `traits` | `.../velocity/traits` | stdlib only | root |
| `opcodes` / `opruntime` | `.../velocity/opcodes`, `.../opruntime` | stdlib only | root |
| `analysis` (`velocityvet`) | `github.com/apsis-io/velocity/analysis` | `x/tools` (separate `go.mod`) | `analysis/v0.19.2` |
| `failsafeown` | `github.com/apsis-io/velocity/failsafeown` | `failsafe-go`, `velocity` | `failsafeown/v0.19.2` |
| `teleos` | `github.com/apsis-io/velocity/teleos` | stdlib only (`converge` uses `velocity`) | `teleos/v0.19.2` |

## 2. Hard Invariants (Do Not Violate)

1. **Never pass `nil` `context.Context`** — APIs reject it with `ErrNilContext`.
2. **Release every `//velocity:acquires` handle on every path** — `velocityvet` (`lostrelease`) statically fails on leaked `*ReadBorrow`, `*WriteBorrow`, `*Lease`, `*SpanLease`, `*OwnSpan*`, `*pool.Checkout`, `*async.Permit`.
3. **Never treat `ownership` borrows as locks**:
   - `View` / `Mutate` / `Borrow` / `BorrowMut` **never wait**; conflicting access returns `ErrConflict` immediately.
   - If callers must wait: use `async.Mutex` / `async.RWMutex` / `nexty.Mutex`, or `Owner.MutateAsync` / `ViewAsync` / `Span*` for queued borrows.
4. **Callbacks in `ownership` must return normally** (do not panic or call `runtime.Goexit`). `async` and `dedupe` recover panics into `*traits.Panic` and detect `Goexit` as `traits.ErrCallbackExit`.
5. **Drain pending async borrows before ending an `Owner`**: `MutateAsync`/`ViewAsync` increment `State.Pending`; `Release`, `Move`, `Detach`, `IntoShared`, `Freeze`, and `Map` return `ErrConflict` while `Pending > 0`. Either `Await` first or call `Seal()` to reject queued submissions with `ErrSealed`.
6. **`Frozen[T]` is shallow**: freezing `[]byte`, `map`, or `*Struct` does not seal interior storage. For read-only byte buffers, wrap `mem.RO` in `ownership.Frozen[mem.RO]`.
7. **`mem.RO` aliasing rule**:
   - Never mutate a `[]byte` while any `mem.RO` built via `mem.B(b)` is being read.
   - `RO` never exposes an aliasing `string`; call `StringCopy()` or `BytesCopy()` to retain data past the backing buffer's lifetime.
   - Do not use a `mem.B`-backed `RO` as a Go `map` key if the backing slice can mutate; use `StringCopy()` or hash with `RO.Hash(seed)`.
8. **`async.Runner` limit is explicit**: pass `async.Limited(n)` (`n > 0`) or `async.Unlimited`. `Runner.Submit` starts one goroutine per call (not bounded by `Limit`).
9. **`resilience` bounds**: `MaxAttempts: 0` requires a `ctx` deadline; otherwise returns `ErrInvalidPolicy` wrapping `ErrNoBound`. All give-ups wrap `ErrGaveUp` via `*RetryError`.
10. **`failsafeown` hedges**: identify arms via `e.IsHedge()`, **never** `e.Hedges() > 0`. Always configure `CancelIf(func(_ *ownership.Owner[T], err error) bool { return err == nil })` so a fast-failing arm does not cancel a slower succeeding arm.
11. **`OwnSpan*` cannot `Detach()`**: `Detach()` returns `ErrSpanDetach`; release the owner to release underlying cell borrows.

---

## 3. Package Selection Matrix

| Problem | Reach for |
|---|---|
| Single-run `Close`/cleanup on transfer across goroutines | `ownership.New`, `NewCloser`, `Own` |
| Multi-step init rollback on partial failure | `ownership.NewScope` + `Own`/`OwnCloser`/`OnRelease` + `Disarm` |
| Read-only published value (enforced by type) | `ownership.NewFrozen` / `Owner.Freeze` (pair `Frozen[mem.RO]` for bytes) |
| Reference-counted shared mutable/readable value | `ownership.NewShared` / `Owner.IntoShared` |
| Coordinated multi-cell locking / staged pipeline | `ownership.Shards`, `ShardMap`, `NewSpan`, `OwnSpan*` |
| Bounded reusable pool (conns, buffers) | `pool.New` + `pool.Use` / `Get` |
| Bounded parallel map/foreach/gather/race | `async.New(async.Limited(n))` (`Map`, `ForEach`, `ForEachFuncs`, `Gather`, `Race`, `FirstSuccess`, `ErrGroup`) |
| Fire-and-forget goroutines with panic safety | `async.Group` (`Go`/`Wait`/`Close`) or `nexty.ControlWaitGroup` |
| Cancellable mutex / rwmutex / semaphore (with `lostrelease`) | `async.Mutex`, `async.RWMutex`, `async.Semaphore` |
| Low-overhead mutex with timeout / context / named keys (no `Permit` alloc) | `nexty.Mutex`, `TryMutex`, `NamedMutex`, `OnceMutex`, `NamedOnceMutex`, `Semaphore` |
| Coalesce concurrent identical calls (singleflight) | `dedupe.Group[K, V]` (`Do`, `DoBatch`, `DoShared`, `WithXsyncBackend`) |
| Retry / poll / circuit breaker / hedge | `resilience.Retry`, `RetryUntil`, `NewBreaker`, `Hedge` |
| `failsafe-go` policies returning owned resources | `failsafeown.Get`, `GetWithExecution` |
| Zero-copy parsing/matching over `string` OR `[]byte` | `mem.RO` (`mem.S`, `mem.B`) |
| Parallel disjoint writes into one byte buffer | `mem.RW` (`NewRW`, `AllocRW`, `SplitAt`, `Chunks`) |
| Declarative reconciliation loop | `teleos.New` + `teleos/converge` + `teleos/entropy` |

---

## 4. Exact API Cheat Sheet

### `ownership`

**Constructors & Options**
- `Own[T](v T) *Owner[T]` — no drop, borrow-checked.
- `NewCloser[T io.Closer](v T) *Owner[T]` — drop calls `v.Close()`.
- `New[T](v T, opts ...Option[T]) (*Owner[T], error)` — `WithDrop(traits.Drop[T])`, `WithClone(traits.Clone[T])`.
- `NewShared[T](v T, opts ...Option[T]) (*Shared[T], error)`
- `NewFrozen[T](v T, opts ...Option[T]) (*Frozen[T], error)`
- `NewScope() *Scope` — `Own`, `OwnCloser`, `OnRelease`, `Disarm()`, `Close()`, `Len()`.
- `NewLease[T](v T, release func(T) error) (*Lease[T], error)` — `Value()`, `Held()`, `Move()`, `MoveInto(dst)`, `Release()`, `Close()`.

**`Owner[T]` Methods**
- Scoped (0 allocs, non-blocking): `View[R](func(T) (R, error)) (R, error)`, `WithRead(func(T) error) error`, `Mutate[R](func(*T) (R, error)) (R, error)`, `WithWrite(func(*T) error) error`, `MutateAndMark[R](mark uint64, ...)`, `WithWriteAndMark(mark uint64, ...)`.
- Queued async: `MutateAsync[R](ctx, fn) *traits.Future[R]`, `ViewAsync[R](ctx, fn) *traits.Future[R]`, `WithWriteAsync(ctx, fn)`, `WithReadAsync(ctx, fn)`.
- Explicit borrows (`//velocity:acquires`): `Borrow() (*ReadBorrow[T], error)`, `BorrowMut() (*WriteBorrow[T], error)`.
- Lifecycle & transitions: `Move()`, `IntoShared()`, `Freeze()`, `Map[U](fn, opts...)`, `Detach() (T, error)`, `Snapshot() (T, error)`, `Seal()`, `Drained() <-chan struct{}`, `Release()`, `Close()`, `State()`, `Ready() uint64`, `MarkReady(bits uint64) error`.

**`Shared[T]` / `Frozen[T]`**
- Both have: `Clone()`, `IntoOwner()` (requires sole unborrowed handle), `View`, `WithRead`, `Borrow`, `Snapshot`, `Seal`, `Drained`, `Release`, `Close`, `State`, `Ready`.
- `Shared[T]` additionally has: `Mutate`, `WithWrite`, `MutateAndMark`, `WithWriteAndMark`, `BorrowMut`, `MarkReady`.

**`Shards[T]`, `ShardMap[K, T]`, `Span`, `OwnSpan*`**
- `NewShards[T](values ...T) *Shards[T]`, `NewShardsWith[T](values []T, opts ...Option[T]) (*Shards[T], error)`
- `NewShardMap[K comparable, T any](opts ...ShardMapOption[K, T]) (*ShardMap[K, T], error)`:
  - `WithShardFactory(func(K) T)`, `WithShardOptions(opts...)`, `WithDemandHook(func(K, uint64))`
- Single-cell ops on `Shards`/`ShardMap`: `Cell`, `Lookup`/`Delete` (`ShardMap`), `View`, `WithRead`, `Mutate`, `WithWrite`, `MutateAndMark`, `WithWriteAndMark`, `Ready`, `MarkReady`, `Release`, `Close`.
- Multi-cell span ops on `Shards`/`ShardMap` (and top-level `SpanMut`/`SpanView`/`WithSpanWrite`/`WithSpanRead`/`SpanMutAsync`/`SpanViewAsync` over `[]*Owner[T]`):
  - `SpanMut[R](ctx, keysOrIndices, fn, opts...)`, `SpanView[R](...)`, `WithSpanWrite`, `WithSpanRead`, `SpanMutAsync`, `SpanViewAsync`.
  - `Shards` also has `SpanRangeMut`/`SpanRangeView` and `SpanAllMut`/`SpanAllView` and `Index[K](key)`.
  - `SpanOption`: `WithNeed(bits uint64)` (wait without holding borrows until all cells have `bits`), `WithMark(bits uint64)` (OR `bits` on commit), `WithBackfill(maxSkips int)` (FIFO fairness cap avoiding convoys), `WithTimeout(d time.Duration)` (lazy acquisition bound shared across Phase 1 & Phase 2; 0 timer allocs when uncontended; `d <= 0` for non-blocking try returning `context.DeadlineExceeded`).
- Heterogeneous spans:
  - `s := ownership.NewSpan(opts...)`
  - `w := ownership.SpanWriteOwner(s, o, cellOpts...)` / `SpanWriteShared(s, sh, cellOpts...)`
  - `r := ownership.SpanReadOwner(s, o, cellOpts...)` / `SpanReadShared` / `SpanReadFrozen`
  - Execute via `s.Run(ctx, fn)`, `s.RunAsync(ctx, fn)`, or `lease, err := s.Acquire(ctx)` (`lease.Commit()` / `lease.Release()`).
- Owned spans (first-class `*Owner`, opt-in `WithDrop`):
  - `OwnSpan[U](ctx, s, build func() (U, error), opts ...Option[U]) (*Owner[U], error)`
  - `OwnSpanMut[T](ctx, owners, opts...) (*Owner[[]*T], error)` (and method on `Shards`/`ShardMap`)
  - `OwnSpanView[T](ctx, owners, opts...) (*Owner[[]T], error)` (and method on `Shards`/`ShardMap`)

**Sentinels**: `ErrConflict`, `ErrMoved`, `ErrReleased`, `ErrNoClone`, `ErrInvalidConfig`, `ErrProjection`, `ErrDuplicateOption`, `ErrNilOption`, `ErrScopeClosed`, `ErrSealed`, `ErrDuplicateCell`, `ErrInvalidRange`, `ErrSpanDetach`.

---

### `async`

- `r, err := async.New(async.Limited(n), async.WithHooks(hooks))` (or `async.Must(...)`; `async.Unlimited`).
- `r.Gather[T](ctx, tasks...) ([]Outcome[T], error)` / `r.GatherFuncs[T](ctx, fns...)`
- `r.Map[T, R](ctx, items, fn) ([]R, error)` — inspect per-item errors with `async.Failures(err) []*ItemError`.
- `r.ForEach[T](ctx, items, fn) error` / `r.ForEachFuncs(ctx, fns...) error`
- `r.FirstSuccess[T]` / `r.FirstSuccessFuncs[T]` / `r.Race[T]` / `r.RaceFuncs[T]`
- `r.Broadcast[T, R](ctx, owner, workers...) ([]Outcome[R], error)`
- `r.Submit[T](ctx, fn) *traits.Future[T]`
- `eg, egCtx := r.ErrGroup(ctx)` — `Go`, `GoContext` (returns `bool` whether admitted), `TryGo`, `Wait` (first err), `WaitContext(ctx)`, `Errors()` (all joined).
- `var g async.Group` — `Go(func()) error`, `Wait()`, `Close(ctx) error`.
- `async.Start(fn).Then(fn2).Run(ctx)` — typed `Pipeline`.
- `q := async.NewQueue[T](cap)` — `Push`, `TryPush`, `PushAsync`, `Pop`, `TryPop`, `PopAsync`, `Close`, `Closed`, `Len`.
- `var of async.OnceFuture[T]` — `Resolve(fn)`, `Await(ctx, fn)`.
- Locks (return `*Permit` with `Release()`, tracked by `velocityvet`):
  - `async.Mutex` (zero-value valid, inline `nexty.Mutex`; or `async.NewMutex()`): `Lock(ctx)`, `LockTimeout(ctx, d)`, `TryLock()`
  - `async.NewRWMutex()` (`Lock(ctx)`, `RLock(ctx)`, `TryLock()`, `TryRLock()`)
  - `async.NewSemaphore(n)` (`Acquire(ctx)`, `AcquireTimeout(ctx, d)`, `TryAcquire()`)

**Sentinels**: `ErrInvalidTask`, `ErrInvalidLimit`, `ErrNilTask`, `ErrNilOwner`, `ErrNoTasks`, `ErrNilContext`, `ErrNilPipeline`, `ErrClosed`, `ErrNilReceiver`, `ErrNilOption`, `ErrWorkerExit`, `ErrQueueClosed`.

---

### `pool`

- `p, err := pool.New(pool.Config[T]{New, Close, Reset, Validate, Max, Hooks})` (or `pool.Must`).
- `pool.Use[T, R](ctx, p, fn) (R, error)` / `p.Use[R](ctx, fn) (R, error)` / `p.With(ctx, fn) error`.
- `c, err := p.Get(ctx)` (`//velocity:acquires`) → `c.Value()`, `c.Release()`, `c.Discard()`, `c.Move()`, `c.Close()`.
- `p.Stats()` (`Stats.ReuseRate() float64`), `p.Close()`.
- **Sentinels**: `ErrInvalidConfig`, `ErrNilContext`, `ErrInvalidMax`, `ErrClosed`.

---

### `dedupe`

- Zero value `var g dedupe.Group[K, V]` works; or `dedupe.New[K, V](opts...)` (`Must`, `NewSingleflight`).
- Options: `WithBaseContext`, `WithHooks`, `WithResultDrop`, `WithResultClone`, `WithMutexBackend`, `WithSharded(n)`, `WithXsyncBackend()`.
- `Do(ctx, key, fn) (V, error)`
- `DoBatch(ctx, keys, fn) map[K]traits.Result[V]`
- `DoBorrowed[I](ctx, key, owner, fn) (V, error)` / `DoBorrowedMut[I](...)`
- `DoShared(ctx, key, fn) (*ownership.Shared[V], error)` (required when `WithResultDrop` is configured; calling `Do` returns `ErrOwnedResult`)
- `Forget(key) bool`, `Cancel(key) bool`.
- **Sentinels**: `ErrMissingResult`, `ErrInvalidConfig`, `ErrNilContext`, `ErrNilFunction`, `ErrNilOwner`, `ErrNilOption`, `ErrDuplicateOption`, `ErrUnsupportedBackend`, `ErrOwnedResult`.

---

### `resilience`

- `Retry[T](ctx, Policy{MaxAttempts, Backoff, Retryable, Clock, Hooks}, fn) (T, error)`
- `RetryUntil[T](ctx, UntilPolicy{MaxAttempts, Backoff, Clock, Hooks}, probe func(context.Context) (T, bool, error)) (T, error)`
- `ExponentialBackoff(base, max time.Duration, jitter float64) (Backoff, error)`
- `NewBreaker(BreakerPolicy{Trip, OpenFor, HalfOpenMax, Failure, Clock, Hooks}) (*Breaker, error)` — `Do[T](ctx, fn)`, `Allow()`, `State()`, `Counts()`, `Reset()`. Trips: `ConsecutiveFailures(n)`, `FailureRatio(ratio, minReq)`.
- `Hedge[T](ctx, HedgePolicy[T]{MaxAttempts, Delay, Budget, Retryable, Discard, Clock, Hooks}, fn func(context.Context, int) (T, error)) (T, error)`
  - `NewHedgeBudget(ratio float64, burst int)`, `NewLatencyDelay(quantile float64, window, minSamples int, warmup time.Duration)`.
- `NewManualClock(start)` for deterministic tests.
- **Sentinels**: `ErrInvalidPolicy`, `ErrInvalidBackoff`, `ErrInvalidBreaker`, `ErrInvalidBudget`, `ErrNilFunction`, `ErrNilClock`, `ErrNilTrip`, `ErrNoBound`, `ErrOpen`, `ErrGaveUp`.

---

### `nexty`

- `Mutex` (inline, zero-value valid, do not copy after use) & `NewTryMutex()` (handle-backed, copyable): `Lock`, `Unlock`, `TryLock`, `LockContext(ctx)`, `LockTimeout(ctx, d)` (0 allocs uncontended; arms both `ctx` and `d` lazily when contended; returns `context.Cause(ctx)` or `context.DeadlineExceeded`).
- `NamedMutex` (zero-value valid): `Lock(name)`, `Unlock(name)`, `TryLock`, `LockContext(ctx, name)`, `LockTimeout(ctx, name, d)`.
- `OnceMutex` / `NamedOnceMutex`: `Lock()` / `LockContext(ctx)` (returns `bool` — true only for winner, error is `context.Cause(ctx)`), `Unlock()`.
- `NewSemaphore(n)`: `Acquire`, `Release`, `TryAcquire`, `AcquireContext(ctx)`, `AcquireTimeout(ctx, d)`, `Value`.
- `NewControlWaitGroup(poolSize)`: `Do`, `DoContext`, `Wait`, `WaitContext`, `Abort`, `Working`, `Waiting` (`ErrAborted`).
- `WaitGroup`: `Add`, `Done`, `Go`, `Wait`, `WaitContext`.
- `Once`: `Do`, `DoContext`, `Done`; helpers `OnceFunc`, `OnceValue`, `OnceValues`.
- `SyncFlag`: `Set`, `Unset`, `IsSet`, `IsUnset`.
- Atomics: aliases `Bool`, `Int32`, `Int64`, `Uint32`, `Uint64`, `Uintptr`, `Pointer[T]`, `Value`, plus `Load*`/`Store*`/`Add*`/`CompareAndSwap*`.

---

### `mem`

- **`RO`** (zero-copy read-only view; 16 bytes):
  - Construct: `mem.S(s string) RO`, `mem.B(b []byte) RO`, `rw.RO() RO`.
  - Inspect/slice: `Len`, `IsEmpty`, `At(i)`, `Slice(from, to)`, `SliceFrom`, `SliceTo`.
  - Compare/hash: `Equal`, `EqualString`, `EqualBytes`, `EqualFold`, `Compare`, `Less`, `Hash(seed maphash.Seed)`.
  - Copy/export: `Copy(dst)`, `Append(dst)`, `BytesCopy()`, `StringCopy()`, `WriteTo(w)`, `AppendText`, `MarshalText`.
  - Search/trim/split: `Contains`, `ContainsByte`, `ContainsAny`, `ContainsFold`, `Count`, `HasPrefix`, `HasPrefixFold`, `HasSuffix`, `HasSuffixFold`, `Index*`, `LastIndex*`, `Cut`, `CutPrefix`, `CutSuffix`, `Trim*`, `AppendFields`, `AppendFieldsFunc`.
  - Iterators (`iter.Seq`): `SplitSeq`, `SplitAfterSeq`, `FieldsSeq`, `FieldsFuncSeq`, `Lines`, `Runes`.
  - UTF-8 & parse (error-isolated): `DecodeRune`, `DecodeLastRune`, `FullRune`, `RuneCount`, `ValidUTF8`, `ParseInt`, `ParseUint`, `ParseFloat`, `ParseBool`.
  - Streaming: `mem.NewReader(r RO) *Reader` (`io.Reader`, `io.ReaderAt`, `io.Seeker`, `io.ByteScanner`, `io.RuneScanner`, `io.WriterTo`, `Reset`).
- **`RW`** (capacity-capped mutable view, `cap == len`):
  - Construct: `mem.NewRW(b []byte) RW`, `mem.AllocRW(n int) RW`.
  - Partition safely: `SplitAt(mid) (left, right RW)`, `Chunks(size) iter.Seq[RW]`, `Slice`, `SliceFrom`, `SliceTo`.
  - Mutate/read: `Len`, `IsEmpty`, `At`, `Set`, `Clear`, `Fill`, `CopyFrom(RO)`, `CopyFromBytes([]byte)`, `CopyTo([]byte)`, `Bytes() []byte`, `RO() RO`.

---

### `traits`, `opcodes`, `opruntime`, `failsafeown`, `teleos`

- **`traits`**: `Drop[T]`, `Clone[T]`, `ComposeDrops`, `ComposeClones`, `Result[R]{Value, Err}`, `NewFuture[R]()` (`Resolve`, `Try`, `Await(ctx)`), `*Panic{Value, Stack}`, `ErrCallbackExit`, `*ConfigError`.
- **`opcodes` / `opruntime`**: `Instruction{Op, ...}`, `NewTable[Ctx, In, Out]()` (`Register`, `RegisterAtom`), `BindAtom`, `CallAtom`, `Run`.
- **`failsafeown`**: `Get[T](ctx, exec, fn, hooks)`, `GetWithExecution[T](ctx, exec, fn, hooks)` — releases every `*ownership.Owner[T]` discarded by the `failsafe-go` policy chain.
- **`teleos`**: `New(Config{Plan, Names, ...})` → `Engine.Step(obs) Report[S, E]`; combinators `Rule`, `Align`, `Plan`, `Concurrent`, `Chain`, `Diverge`, `Converge`, `DAG`. Runtime: `teleos/converge.New(...)`. Tests: `teleos/entropy.Run` / `Recover`.

---

## 5. Canonical Multi-Package Recipes

### Pooled buffer → parallel `mem.RW.Chunks` → `Frozen[mem.RO]` (with `Scope` unwind)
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
    return nil, err // scope.Close releases checkout
}

var chunks []mem.RW
for c := range mem.NewRW(raw).Chunks(chunkSize) {
    chunks = append(chunks, c)
}

if err := runner.ForEach(ctx, jobs, fillChunk); err != nil {
    return nil, err // scope.Close releases checkout
}

frozen, err := ownership.NewFrozen(
    mem.B(raw),
    ownership.WithDrop(func(mem.RO) error { return checkout.Release() }),
)
if err != nil {
    return nil, err // scope.Close releases checkout
}

scope.Disarm() // frozen's Drop now owns checkout

return frozen, nil // callers read via frozen.View; last Release returns buffer to bufPool
```

### Staged `ShardMap` span with demand prioritization
```go
world, err := ownership.NewShardMap[ChunkPos, Chunk](
    ownership.WithShardFactory(newChunk),
    ownership.WithDemandHook[ChunkPos, Chunk](func(p ChunkPos, need uint64) {
        prioritize(p, need)
    }),
)
defer world.Close()

_ = world.WithWriteAndMark(ctx, pos, StageTerrain, genTerrain)
err = world.WithSpanWrite(ctx, footprint, placeBuilding,
    ownership.WithNeed(StageTerrain),
    ownership.WithMark(StageBuildings),
    ownership.WithBackfill(3),
)
```

---

## 6. Developing in This Repo

- **Style**: `gofmt` + `golangci-lint` (`wsl_v5` whitespace rules configured in `.golangci.yml`). Always run `just wsl` (or `golangci-lint run --fix ./...`) before committing.
- **Full check**: `just check` runs `fmt`, `vet` (`GOTOOLCHAIN=go1.27.1` for `staticcheck`), `wsl`, `lint` (`velocityvet`), `test`, `analysis`, `race`, `debug` (`-tags=velocitydebug -race`), and `examples`.
- **Extra `nexty` CI checks**: `go test -tags=nexty_spin -race -shuffle=on ./nexty/...` and `GOARCH=386 go test -shuffle=on ./nexty/...`.
- **Submodule release order**: all released modules share the same version `vX.Y.Z` — tag & push root `vX.Y.Z` first, then bump `teleos` and `failsafeown` via `GOPROXY=direct go get github.com/apsis-io/velocity@vX.Y.Z && go mod tidy`, verify, commit, and tag `analysis/vX.Y.Z`, `teleos/vX.Y.Z`, and `failsafeown/vX.Y.Z`.
