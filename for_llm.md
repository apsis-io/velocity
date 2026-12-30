# velocity — LLM & Coding Agent Reference

Concise, exact API and invariant reference for `github.com/apsis-io/velocity` (Go 1.27+, generic methods). Prefer this over guessing method signatures or semantics.

## 1. Module Layout & Dependencies

| Module / Package | Import Path | External Deps | Latest Tag |
|---|---|---|---|
| Root module | `github.com/apsis-io/velocity` | `xsync/v4`, `x/sys` (Linux `fdpath`) | `v0.27.0` |
| `fdpath` | `.../velocity/fdpath` | `ownership`, `x/sys/unix` (Linux; `mountinfo`/`RelPath` pure stdlib) | root |
| `ownership` | `.../velocity/ownership` | `nexty`, `traits` | root |
| `async` | `.../velocity/async` | `nexty`, `ownership`, `traits` | root |
| `pool` | `.../velocity/pool` | `nexty`, `ownership`, `traits` | root |
| `dedupe` | `.../velocity/dedupe` | `nexty`, `ownership`, `traits`, `xsync/v4` | root |
| `resilience` | `.../velocity/resilience` | `nexty`, `traits` | root |
| `nexty` | `.../velocity/nexty` | stdlib only | root |
| `focus` | `.../velocity/focus` | `xsync/v4` | root |
| `xray` | `.../velocity/xray` | stdlib only | root |
| `mem` | `.../velocity/mem` | stdlib only | root |
| `traits` | `.../velocity/traits` | stdlib only | root |
| `opcodes` / `opruntime` | `.../velocity/opcodes`, `.../opruntime` | stdlib only | root |
| `analysis` (`velocityvet`) | `github.com/apsis-io/velocity/analysis` | `x/tools` (separate `go.mod`) | `analysis/v0.27.0` |
| `failsafeown` | `github.com/apsis-io/velocity/failsafeown` | `failsafe-go`, `velocity` | `failsafeown/v0.27.0` |
| `teleos` | `.../velocity/teleos` | stdlib only (`converge` uses root pkgs) | root |
| `examples` | `.../velocity/examples` | root pkgs (`teleos`, etc.) | root |

## 2. Hard Invariants (Do Not Violate)

1. **Never pass `nil` `context.Context`** — APIs reject it with `ErrNilContext`.
2. **Release every `//velocity:acquires` handle on every path** — `velocityvet` (`lostrelease`) statically fails on leaked `*ReadBorrow`, `*WriteBorrow`, `*Lease`, `*SpanLease`, `*OwnSpan*`, `*pool.Checkout`, `*async.Permit`, `*fdpath.Dir`, `*fdpath.DirFd`, and `fdpath`-opened `*os.File`. `velocityvet` (`spanend`) also statically fails on an `xray` span started with `Tracer.Start` that some return path never ends — drop the span entirely (`_, _`) to fire-and-forget, or reach `End()` (or hand the span to something else) on every path; `SetError`/`AddAttrs`/`Context` don't count as ending it.
3. **Never treat `ownership` borrows as locks**:
   - `Owner.View` / `Mutate` / `Borrow` / `BorrowMut` **never wait**; conflicting access returns `ErrConflict` immediately. (The same method names on `Shards`/`ShardMap` take `ctx` and wait — see §4.)
   - If callers must wait: use `async.Mutex` / `async.RWMutex` / `nexty.Mutex`, or `Owner.MutateAsync` / `ViewAsync` / `Span*` for queued borrows.
4. **`ownership` does not recover panics or poison state**: scoped borrows (`View`, `Mutate`, `Span*`) release their borrow on unwind (and skip `WithMark` bits on abnormal exit), but let panics propagate and leave `*T` as-is if `Mutate` panicked mid-write. `async` recovers panics into `*traits.Panic` **returned as the Future's error**, with `Goexit` as `traits.ErrCallbackExit`; `dedupe` recovers panics but **re-panics `*traits.Panic` in the caller's goroutine** (only `Hooks.OnComplete` sees it as an error) and reports `Goexit` as `traits.ErrCallbackExit`.
5. **Drain pending async borrows before ending an `Owner`**: `MutateAsync`/`ViewAsync` increment `State.Pending`; `Release`, `Move`, `Detach`, `IntoShared`, `Freeze`, and `Map` return `ErrConflict` while `Pending > 0`. Either `Await` first or call `Seal()` to reject queued submissions with `ErrSealed`.
6. **`Frozen[T]` is shallow**: freezing `[]byte`, `map`, or `*Struct` does not seal interior storage. For read-only byte buffers, wrap `mem.RO` in `ownership.Frozen[mem.RO]`.
7. **`mem.RO` aliasing rule**:
   - Never mutate a `[]byte` while any `mem.RO` built via `mem.B(b)` is being read.
   - `RO` never exposes an aliasing `string`; call `StringCopy()` or `BytesCopy()` to retain data past the backing buffer's lifetime.
   - Do not use a `mem.B`-backed `RO` as a Go `map` key if the backing slice can mutate; use `StringCopy()` or hash with `RO.Hash(seed)`.
8. **`async.Runner` is stateless** (`Limited(n)` is per-operation, not a shared worker pool): each batch call (`Map`, `ForEach`, `Gather`, `Race`, `Broadcast`, `ErrGroup`) gets its own concurrency bound `n`, so nested calls on the same Runner never deadlock. `Runner.Spawn` starts one goroutine per call, not bounded by `Limit` (it inherits Hooks and panic/`Goexit` recovery); to bound multiple ad-hoc submissions in a loop, use `r.ErrGroup(ctx)` or `async.Semaphore`.
9. **`resilience` bounds**: `MaxAttempts: 0` requires a `ctx` deadline; otherwise returns `ErrInvalidPolicy` wrapping `ErrNoBound`. All give-ups wrap `ErrGaveUp` via `*RetryError`.
10. **`failsafeown` hedges**: identify arms via `e.IsHedge()`, **never** `e.Hedges() > 0`. Always configure `CancelIf(func(_ *ownership.Owner[T], err error) bool { return err == nil })` so a fast-failing arm does not cancel a slower succeeding arm.
11. **`OwnSpan*` cannot `Detach()`**: `Detach()` returns `ErrSpanDetach`; release the owner to release underlying cell borrows.
12. **`focus` holds plain values only** (comparable keys): overwriting via `Set`/`Swap`/`GetOrSet` or deleting via `Delete` discards the old value silently — parking a `Drop`/`Close`-bearing resource there leaks it. Take resources out with `Take`/`Swap` or the value `Mutate` hands back, and release **after** the call returns (the bucket lock spans `fn`). For lifecycle-bearing values, use `ownership.ShardMap` instead.

---

## 3. Package Selection Matrix

| Problem | Reach for |
|---|---|
| Single-run `Close`/cleanup on transfer across goroutines | `ownership.New`, `NewCloser`, `Own` |
| Multi-step init rollback on partial failure | `ownership.NewScope` + `Own`/`OwnCloser`/`OnRelease` + `Disarm` |
| Read-only published value (enforced by type) | `ownership.NewFrozen` / `Owner.Freeze` (pair `Frozen[mem.RO]` for bytes) |
| Reference-counted shared mutable/readable value | `ownership.NewShared` / `Owner.IntoShared` |
| Coordinated multi-cell locking / staged pipeline | `ownership.Shards`, `ShardMap`, `NewSpan`, `OwnSpan*` |
| Concurrent comparable-keyed table of **plain values** / TTL + LRU cache (no lifecycle) | `focus.Focus[K, V]`, `focus.Memory[K, V]` — **not** for Drop-bearing resources (Invariant 12) |
| Lightweight spans + Prometheus-style metrics (no deps, no global state) | `xray.Tracer`, `xray.Registry`, `xray.RingSink` |
| Bounded reusable pool (conns, buffers) | `pool.New` + `pool.Use` / `Get` |
| Directory-fd pinned filesystem ops, validated `RelPath`/`Segment`, `openat2`, mount guards | `fdpath.OpenDirFd` / `OpenDirFdOwned`, `fdpath.Open` / `OpenOwned`, `ParseRelPath` |
| Hysteresis + dwell two-state transition damper | `teleos/brake` (`Policy`, `State[D]`, `Advance`) |
| Periodic level-reconcile for ephemeral edge-armed state | `teleos/rearm` (`Reconciler[K]`, `Reconcile`, `Run`) |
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
- Scoped (0 allocs, non-blocking, no `ctx` — never wait): `View[R](fn func(T) (R, error)) (R, error)`, `WithRead(fn func(T) error) error`, `Mutate[R](fn func(*T) (R, error)) (R, error)`, `WithWrite(fn func(*T) error) error`, `MutateAndMark[R](mark uint64, fn func(*T) (R, error)) (R, error)`, `WithWriteAndMark(mark uint64, fn func(*T) error) error`.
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
- Single-cell ops on `Shards[T]`/`ShardMap[K, T]` — **`ctx` comes first and they wait under `ctx`** when the cell is busy or fenced by a pending span (`Shards` takes `idx int` where `ShardMap` takes `key K`):
  - `View[R](ctx, key, fn func(T) (R, error)) (R, error)`, `WithRead(ctx, key, fn func(T) error) error`
  - `Mutate[R](ctx, key, fn func(*T) (R, error)) (R, error)`, `WithWrite(ctx, key, fn func(*T) error) error`
  - `MutateAndMark[R](ctx, key, mark uint64, fn func(*T) (R, error)) (R, error)`, `WithWriteAndMark(ctx, key, mark uint64, fn func(*T) error) error`
  - Plus `Cell`, `Lookup`/`Delete` (`ShardMap`), `Ready`, `MarkReady`, `Release`, `Close`.
- Multi-cell span ops on `Shards`/`ShardMap` (and top-level `SpanMut`/`SpanView`/`WithSpanWrite`/`WithSpanRead`/`SpanMutAsync`/`SpanViewAsync` over `[]*Owner[T]`):
  - `SpanMut[R](ctx, keysOrIndices, fn func([]*T) (R, error), opts ...SpanOption) (R, error)` — `fn` sees the cells in the order the keys/indices were passed; `SpanView[R](ctx, keysOrIndices, fn func([]T) (R, error), opts ...SpanOption)`; `WithSpanWrite(ctx, keysOrIndices, fn func([]*T) error, opts ...SpanOption) error`; `WithSpanRead(ctx, keysOrIndices, fn func([]T) error, opts ...SpanOption) error`; `SpanMutAsync`/`SpanViewAsync` share these shapes and return `*traits.Future[R]`.
  - `Shards` also has `SpanRangeMut`/`SpanRangeView` and `SpanAllMut`/`SpanAllView` and `Index[K](key)`.
  - `SpanOption`: `WithNeed(bits uint64)` (wait without holding borrows until all cells have `bits`), `WithMark(bits uint64)` (OR `bits` on commit), `WithBackfill(maxSkips int)` (FIFO fairness cap avoiding convoys), `WithTimeout(d time.Duration)` (lazy acquisition bound shared across Phase 1 & Phase 2; 0 timer allocs when uncontended; `d <= 0` for non-blocking try returning `context.DeadlineExceeded`).
- Heterogeneous spans:
  - `s := ownership.NewSpan(opts...)`
  - `w := ownership.SpanWriteOwner(s, o, cellOpts...)` / `SpanWriteShared(s, sh, cellOpts...)`; `r := ownership.SpanReadOwner(s, o, cellOpts...)` / `SpanReadShared` / `SpanReadFrozen` — per-target `cellOpts` are stage bits only (`WithNeed`/`WithMark`); `WithBackfill`/`WithTimeout` are span-level and a mark on a read slot is a `ConfigError`.
  - Enrollment is refused while an episode is live (between `Acquire` and release): a mid-`Run` `SpanWriteOwner(s, o)` returns an inert slot whose `Update` reports `ErrReleased` — it cannot reach the cell without a borrow.
  - Execute via `s.Run(ctx, fn)`, `s.RunAsync(ctx, fn)`, or `lease, err := s.Acquire(ctx)` (`lease.Commit()` / `lease.Release()`, manual release retries on `ErrConflict` while in-flight `Update`s finish). `Run`/`RunAsync`/`OwnSpan`'s release drain in-flight callbacks instead of failing: a Future or owner handed out before any borrow exists holds `Pending` on every cell (Invariant 5), so `Release`/`Move` conflict until it resolves — abort a stuck one with `Seal` or the `ctx`, not `Release`.
- Owned spans (first-class `*Owner`, opt-in `WithDrop`):
  - `OwnSpan[U](ctx, s, build func() (U, error), opts ...Option[U]) (*Owner[U], error)`
  - `OwnSpanMut[T](ctx, owners, opts...) (*Owner[[]*T], error)` (and method on `Shards`/`ShardMap`)
  - `OwnSpanView[T](ctx, owners, opts...) (*Owner[[]T], error)` (and method on `Shards`/`ShardMap`)

**Sentinels**: `ErrConflict`, `ErrMoved`, `ErrReleased`, `ErrNoClone`, `ErrInvalidConfig`, `ErrProjection`, `ErrDuplicateOption`, `ErrNilOption`, `ErrScopeClosed`, `ErrSealed`, `ErrDuplicateCell`, `ErrInvalidRange`, `ErrSpanDetach`.

---

### `async`

- `r, err := async.New(async.Limited(n), async.WithHooks(hooks))` (or `async.Must(async.New(...))`; `async.Unlimited`).
- `r.Map[T, R](ctx, items []T, fn func(context.Context, T) (R, error)) ([]R, error)` — inspect per-item errors with `async.Failures(err) []*ItemError`.
- `r.ForEach[T](ctx, items []T, fn func(context.Context, T) error) error` / `r.ForEachFuncs(ctx, fns ...func(context.Context) error) error`
- `Task[T]` is `struct{ Label string; Run func(context.Context) (T, error) }` (or `async.Named[T](label, run)`):
  - `r.Gather[T](ctx, tasks ...Task[T]) ([]Outcome[T], error)` / `r.GatherFuncs[T](ctx, fns ...func(context.Context) (T, error))`
  - `r.Race[T](ctx, tasks ...Task[T]) (Outcome[T], error)` / `r.RaceFuncs[T](ctx, fns ...func(context.Context) (T, error))`
  - `r.FirstSuccess[T](ctx, tasks ...Task[T]) (Outcome[T], error)` / `r.FirstSuccessFuncs[T](ctx, fns ...func(context.Context) (T, error))`
- `r.Broadcast[T, R](ctx, input *ownership.Owner[T], workers ...func(context.Context, T) (R, error)) ([]Outcome[R], error)`
- `r.Spawn[T](ctx, fn func(context.Context) (T, error)) *traits.Future[T]` — one goroutine per call, not bounded by `Limit` (Invariant 8).
- `eg, egCtx := r.ErrGroup(ctx)` — `Go(fn func(context.Context) error)`, `GoContext(ctx, fn) bool`, `GoCtx(ctx, fn) bool`, `TryGo(fn) bool` (the bool forms report whether the task was admitted; a rejected fn never runs), `Wait() error` (first err), `WaitContext(ctx) error`, `Errors() error` (all joined).
- `var g async.Group` — `Go(func()) error`, `Wait()`, `Close(ctx) error`.
- `async.Start(fn).Then(fn2).Run(ctx)` — typed `Pipeline`.
- `q := async.NewQueue[T](cap)` — `Push`, `TryPush`, `PushAsync`, `Pop`, `TryPop`, `PopAsync`, `Close`, `Closed`, `Len`.
- `var of async.OnceFuture[T]` — `Resolve(fn)`, `Await(ctx, fn)`.
- Locks (return `*Permit` with `Release()`, tracked by `velocityvet`):
  - `async.Mutex` (zero-value valid, inline `nexty.Mutex`; or `async.NewMutex()`): `Lock(ctx)`, `LockTimeout(ctx, d)`, `TryLock()`
  - `async.RWMutex` (zero-value valid — `var rw async.RWMutex` works, like `async.Mutex`; or `async.NewRWMutex()`): `Lock(ctx)`, `RLock(ctx)`, `TryLock()`, `TryRLock()` — writer-priority
  - `async.NewSemaphore(n)` (`Acquire(ctx)`, `AcquireTimeout(ctx, d)`, `TryAcquire()`)

**Sentinels**: `ErrInvalidTask`, `ErrInvalidLimit`, `ErrNilTask`, `ErrNilOwner`, `ErrNoTasks`, `ErrNilContext`, `ErrNilPipeline`, `ErrClosed`, `ErrNilReceiver`, `ErrNilOption`, `ErrWorkerExit`, `ErrQueueClosed`.

---

### `pool`

- `p, err := pool.New(pool.Config[T]{New func(context.Context) (T, error), Close func(T) error, Max int, Hooks})` (or `pool.Must(pool.New(cfg))`) — `Config` has no `Reset`/`Validate` fields; a resource that comes back broken is replaced by `c.Discard()`.
- `pool.Use[T, R](ctx, p, fn) (R, error)` / `p.Use[R](ctx, fn) (R, error)` / `p.With(ctx, fn) error`.
- `c, err := p.Get(ctx)` (`//velocity:acquires`) → `c.Value()`, `c.Release()`, `c.Discard()`, `c.Move()`, `c.Close()`.
- `p.Stats()` (`Stats.ReuseRate() float64`), `p.Close()`.
- **Sentinels**: `ErrInvalidConfig`, `ErrNilContext`, `ErrInvalidMax`, `ErrClosed`.

---

### `dedupe`

- Zero value `var g dedupe.Group[K, V]` works; or `dedupe.New[K, V](opts...)` (`Must`, `NewSingleflight`).
- Options: `WithBaseContext`, `WithHooks`, `WithResultDrop`, `WithResultClone`, `WithMutexBackend`, `WithSharded(n)`, `WithXsyncBackend()`.
- `Do(ctx, key K, fn func(context.Context) (V, error)) (V, error)`
- `DoBatch(ctx, keys []K, fn func(context.Context, []K) (map[K]V, error)) map[K]traits.Result[V]`
- `DoBorrowed[I](ctx, key K, input *ownership.Owner[I], fn func(context.Context, I) (V, error)) (V, error)` — `[I]` is the input owner's value type, borrowed read-only for the call; `DoBorrowedMut[I](ctx, key K, input *ownership.Owner[I], fn func(context.Context, *I) (V, error))` takes the write borrow.
- `DoShared(ctx, key K, fn func(context.Context) (V, error)) (*ownership.Shared[V], error)` (required when `WithResultDrop` is configured; calling `Do` returns `ErrOwnedResult`)
- `Forget(key) bool`, `Cancel(key) bool`.
- **Sentinels**: `ErrMissingResult`, `ErrInvalidConfig`, `ErrNilContext`, `ErrNilFunction`, `ErrNilOwner`, `ErrNilOption`, `ErrDuplicateOption`, `ErrUnsupportedBackend`, `ErrOwnedResult`.

---

### `focus`

Concurrent table of **plain values** keyed by any comparable type, over `xsync.Map` (see Invariant 12 for the lifecycle rule).

- `focus.New[K, V]()`, `focus.NewWithCap[K, V](sizeHint int)` — presized table.
- `Get(key K) (V, bool)`, `Set(key K, v V)`, `Delete(key K)`, `Take(key K) (V, bool)`, `Swap(key K, v V) (prev V, loaded bool)`, `GetOrSet(key K, v V) (actual V, loaded bool)`.
- `Update(key K, fn func(cur V, ok bool) V) V` — unconditional store (no identity short-circuit; in-place appends are never dropped).
- `Mutate(key K, fn func(cur V, ok bool) (V, bool)) (actual V, ok bool)` — `fn` returns `(newValue, keep)`; `keep=false` deletes. Returns the value now in the map, or **the removed previous value** when `fn` deleted one (`ok=false`) — release Drop-bearing resources from that value *after* `Mutate` returns, never inside `fn`.
- `Range(fn func(key K, v V))` / `All() iter.Seq2[K, V]` (break/return stop it) / `Clear()` / `Len() int`.
- `focus.Memory[K, V]`: same shape plus optional TTL and optional bounded LRU — `NewMemory[K, V](ttl, opts...)`, `NewMemoryWithCap[K, V](ttl, sizeHint)`, `WithLRU(maxEntries)`, `WithSizeHint(sizeHint)`, `Set` / `SetWithTTL`, `SetOnEvict(func(key, v))` (runs outside lock on LRU eviction and lazy expiry), `SetClock(func() time.Time)` for tests. Without `WithLRU` it uses lock-free `xsync.Map`; with `WithLRU` it maintains an O(1) LRU list under `nexty.Mutex`. Expired entries are deleted on `Get` and skipped by `Range`/`All` (lazy expiry, no sweeper).

### `xray`

Zero-dependency observability: W3C trace-context spans and Prometheus-style metrics. No globals; a disabled `Tracer` is a nil `*Span` no-op.

- `t := xray.NewTracer(opts ...TracerOption)` — `WithSink(Sink)`, `WithEnabled(bool)`, `WithObserver(fn(name string, d time.Duration, err error))`.
- `ctx, sp := t.Start(ctx, name, attrs ...Attr) (context.Context, *Span)` — inherits parent `TraceID`/`Flags` from ctx (an unsampled upstream stays unsampled; fresh roots default sampled); **nil ctx panics in every mode**. `*Span` is nil-safe: `Context()`, `SetError(err)`, `AddAttrs(attrs ...Attr)`, `End()` (idempotent; mutation ignored after it). Analyzer-checked: `velocityvet` (`spanend`) fails any return path that never reaches `End()` — `defer sp.End()` directly after `Start` is the safe shape, and `_, _ = t.Start(...)` is the accepted fire-and-forget.
- `Attr` constructors: `xray.String`, `Int`, `Int64`, `Bool`, `Duration`.
- Propagation: `SpanContext{TraceID, SpanID, Flags}` (`IsValid`, `IsSampled`, `TraceParent() string` — `""` when invalid), `ParseTraceParent(string) (SpanContext, bool)` (strict lowercase W3C hex), `InjectTraceParent(http.Header, sc)`, `ExtractTraceParent(h)`, `ContextWithSpanContext`, `SpanFromContext`.
- IDs: `xray.NewTraceID() TraceID`, `NewSpanID() SpanID` — alloc-free; `TraceID`/`SpanID` marshal to JSON as W3C hex strings (`MarshalText`/`UnmarshalText`); `SpanRecord.ParentSpanID` is `omitzero`, so root spans omit it.
- Sinks: `Sink`/`SinkFunc`, `xray.NewRingSink(capacity)` (`Record`, `Recent(limit)`, `Len`, `Dropped`); `SpanRecord` is immutable — spans release it fully at `End`.
- Metrics: `r := xray.NewRegistry(WithNamespace(ns))` — `Counter`, `CounterVec`, `Gauge`, `GaugeFunc`, `Histogram(name, help, buckets)`, `HistogramVec`, `RegisterCollector(name, Collector)`, `Snapshot()`, `WritePrometheus(w)`, `Handler()`, `JSONHandler()`. Pair spans with histograms via `WithObserver`.

### `resilience`

- `Retry[T](ctx, Policy{MaxAttempts, Backoff, Retryable, Clock}, fn) (T, error)`
- `RetryUntil[T](ctx, UntilPolicy{MaxAttempts, Backoff, Clock}, probe func(context.Context) (T, bool, error)) (T, error)`
- `ExponentialBackoff(base, max time.Duration, jitter float64) (Backoff, error)`
- `NewBreaker(BreakerPolicy{Trip, OpenFor, Interval, MaxProbes, SuccessesToClose, Failure, Clock, Hooks}) (*Breaker, error)` — `Do[T](ctx, fn)`, `Allow()`, `State()`, `Counts()`, `Reset()`. Trips: `ConsecutiveFailures(n)`, `FailureRatio(ratio, minReq)`. Errors the `Failure` classifier excludes are **neutral**: the probe slot frees, no counts move, HalfOpen stays — a canceled probe never closes onto a dead backend.
- `Hedge[T](ctx, HedgePolicy[T]{MaxAttempts, Delay, Budget, Retryable, Discard, Clock, Hooks}, fn func(context.Context, int) (T, error)) (T, error)`
  - `NewHedgeBudget(ratio float64, burst int)`, `NewLatencyDelay(quantile float64, window, minSamples int, warmup time.Duration)`.
- `NewManualClock(start)` for deterministic tests.
- **Sentinels**: `ErrInvalidPolicy`, `ErrInvalidBackoff`, `ErrInvalidBreaker`, `ErrInvalidBudget`, `ErrNilFunction`, `ErrNilClock`, `ErrNilTrip`, `ErrNoBound`, `ErrOpen`, `ErrGaveUp`.

---

### `nexty`

- `Mutex` (inline, zero-value valid, do not copy after use) & `NewTryMutex()` (handle-backed, copyable): `Lock`, `Unlock`, `TryLock`, `LockContext(ctx)`, `LockTimeout(ctx, d)` (0 allocs uncontended; arms both `ctx` and `d` lazily when contended; returns `context.Cause(ctx)` or `context.DeadlineExceeded`).
- `RWMutex` (inline, zero-value valid, cache-line-padded, do not copy after use): `RLock`, `RUnlock`, `TryRLock`, `RLockContext(ctx)`, `RLockTimeout(ctx, d)`, `Lock`, `Unlock`, `TryLock`, `LockContext(ctx)`, `LockTimeout(ctx, d)` (single-`Add` read fast path, 0 allocs uncontended, writer-starvation prevention).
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

### `fdpath`

Directory-fd pinned ops without symlink traversal or mount-boundary escapes. Linux syscall files carry `//go:build linux`; `Segment`/`RelPath` and `mountinfo` parsing compile on all platforms. Internal cleanup uses `ownership.Scope` + `errors.Join` (never discards close errors). Handle-returning constructors carry `//velocity:acquires`.

- **Validated paths (all OSes)**: `Segment` (`ParseSegment`, `String`, `IsZero`), `RelPath` (`ParseRelPath`, `MustRelPath`, `Join`, `JoinSegments`, `Parent`, `Segments`, `Len`, `IsRoot`, `String`). Rejects leading `/` (`ErrAbsolutePath`), any `..` segment even if balanced (`ErrTraversal`), invalid segments (`ErrInvalidSegment`), NUL bytes (`ErrNulByte`), and root passed to file ops (`ErrEmptyPath`).
- **Capability `DirFd` (Linux)**: `OpenDirFd(path, opts...)` / `OpenDirFdOwned(path, opts...)` / `WrapDirFd(d)` / `Unwrap()`. Options: `WithCreate(mode)`, `WithNoFollow()` (default), `WithFollowSymlinks()` (top-level only; rejected by `Subdir`/`SubdirOwned` with `ErrSymlinkFollowDisallowed`). `O_DIRECTORY | O_CLOEXEC` always enforced on dir opens; `O_CLOEXEC | O_NOFOLLOW` on `OpenFile`. `OpenFlags`: `OpenNoFollow`, `OpenCreate`, `OpenTrunc`, `OpenAppend`, `OpenWriteOnly`, `OpenReadWrite`, `OpenExclusive`. Methods take `RelPath`: `Subdir`, `SubdirOwned`, `OpenFile`, `OpenFileOwned`, `ReadFile`, `WriteFile`, `MkdirAll`, `Rename`, `RemoveFile`, `RemoveDir`, `RemoveAll`, `ReadDir`, `Sync`, `Close`.
- **`Dir` & ownership wrappers (Linux)**: `Open`, `OpenOrCreate`, `OpenOwned`, `OpenOrCreateOwned`, `(*Dir).OpenDirOwned`, `(*Dir).OpenFileOwned`, `RemoveAll`, `OpenFile`, `ReadFile`, `WriteFile`, `TruncateWrite`, `AppendFile`, `Rename`, `RemoveFile`, `RemoveDir`, `Symlink`, `Readlink`, `Link`, `ReadDir`, `Lchown`, `Chmod`, `Mknod`, `Lutimes`, `Lsetxattr`, `Sync`, `MkdirAll`, `Clean`, `Close`.
- **`openat2` bounded readers (Linux)**: `ReadInRootBounded(rootDir, relPath, maxBytes)` (`RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS`, pre-5.6 fallback), `ReadRegularFileBounded(path, maxBytes)`, `ReadRegularFileTail(path, maxTailBytes)` (`O_PATH` → `fstat(S_IFREG)` → `/proc/self/fd/<n>` reopen). Sentinels: `ErrNotRegularFile`, `ErrFileTooLarge`.
- **Mount safety & `mountinfo`**: `IsMountpoint(path) (bool, error)` and `RemoveAll` compare `STATX_MNT_ID` (catching same-device bind mounts); sentinels `ErrMountBoundary`, `ErrNoMountID`. `SubmountsUnder(dir, skipPrefixes...) ([]string, error)`, `ParseMountInfoSubmounts(r, dir, skipPrefixes...) ([]string, error)`, `UnescapeMountField(s) string` (deepest-first, returning open/scan/close errors).

---

### `traits`, `opcodes`, `opruntime`, `failsafeown`, `teleos`

- **`traits`**: `Drop[T]`, `Clone[T]`, `ComposeDrops`, `ComposeClones`, `Result[R]{Value, Err}`, `NewFuture[R]()` (`Resolve`, `Try`, `Await(ctx)`), `*Panic{Value, Stack}`, `ErrCallbackExit`, `*ConfigError`.
- **`opcodes` / `opruntime`**: `Instruction{Op, ...}`, `NewTable[Ctx, In, Out]()` (`Register`, `RegisterAtom`), `BindAtom`, `CallAtom`, `Run`.
- **`failsafeown`**: `Get[T](ctx, exec, fn, hooks)`, `GetWithExecution[T](ctx, exec, fn, hooks)` — releases every `*ownership.Owner[T]` discarded by the `failsafe-go` policy chain.
- **`teleos`**: `New(Config{Plan []Stage[S, E], MaxEffects, MaxPasses, MaxStalls, Same, EffectKey})` — each `Stage{Name, Check func(S) (bool, []E)}` — → `Engine.Step(obs) Report[S, E]` (`Frontier`/`Want`/`Stage`, terminal `Converged`/`Stalled`/`Oscillating`/`Exhausted` until `Reset`; hold passes wanting no effects don't enter the oscillation window). Combinators `Rule`, `Align`, `Plan`, `Concurrent`, `Chain`, `Diverge`, `Converge`, `DAG`. Runtime: `teleos/converge.New(...)` (Resets after `Converged` — the daemon watch shape). Tests: `teleos/entropy.Run` / `Recover`. Companions: `teleos/brake` (`Policy{Hysteresis, DwellTicks}`, `State[D]`, `Advance[D comparable](p, st, raw, none) (D, State[D])` — explicit `none`) and `teleos/rearm` (`Reconciler[K comparable]{Name, Desired, Arm, OnArmed, OnError}`, `Reconcile(ctx) (int, error)`, `Run(ctx, interval)`).

---

## 5. Canonical Multi-Package Recipes

### Pooled buffer → parallel `mem.RW.Chunks` → `Frozen[mem.RO]` (with `Scope` unwind)

`fillChunk` is `func(context.Context, mem.RW) error` — each call writes one disjoint chunk view of `raw`. This shape passes `velocityvet`: the `scope.OwnCloser(checkout)` call is the visible hand-off, and the `WithDrop` closure discharges the checkout at final `Release`.

```go
scope := ownership.NewScope()
defer func() { _ = scope.Close() }()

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

chunks := slices.Collect(mem.NewRW(raw).Chunks(chunkSize))

if err := runner.ForEach(ctx, chunks, fillChunk); err != nil {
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

`genTerrain` is `func(*Chunk) error`; `placeBuilding` is `func([]*Chunk) error` (cells in `footprint` order).

```go
world, err := ownership.NewShardMap[ChunkPos, Chunk](
    ownership.WithShardFactory(newChunk),
    ownership.WithDemandHook[ChunkPos, Chunk](func(p ChunkPos, need uint64) {
        prioritize(p, need)
    }),
)
if err != nil {
    return err
}
defer func() { _ = world.Close() }()

if err := world.WithWriteAndMark(ctx, pos, StageTerrain, genTerrain); err != nil {
    return err
}

if err := world.WithSpanWrite(ctx, footprint, placeBuilding,
    ownership.WithNeed(StageTerrain),
    ownership.WithMark(StageBuildings),
    ownership.WithBackfill(3),
); err != nil {
    return err
}
```

---

## 6. Developing in This Repo

- **Style**: `gofmt` + `golangci-lint` (`wsl_v5` whitespace rules configured in `.golangci.yml`). Always run `just wsl` (or `golangci-lint run --fix ./...`) before committing.
- **Full check**: `just check` runs `fmt`, `vet` (`GOTOOLCHAIN=go1.27.1` for `staticcheck`), `wsl`, `lint` (`velocityvet`), `test`, `analysis`, `race`, `debug` (`-tags=velocitydebug -race`), and `examples`.
- **Extra `nexty` CI checks**: `go test -tags=nexty_spin -race -shuffle=on ./nexty/...` and `GOARCH=386 go test -shuffle=on ./nexty/...`.
- **Submodule release order**: all released modules share the same version `vX.Y.Z`. `just step vX.Y.Z ["summary"]` does the whole sequence and pushes: tag & push root `vX.Y.Z` first (nested bumps resolve it via `GOPROXY=direct`), then bump the nested `go.mod`s that require velocity (`failsafeown`, `benchmarks` — `analysis` doesn't require velocity and is only tagged), verify build + tests, land one bump commit, and tag `analysis/vX.Y.Z`, `failsafeown/vX.Y.Z`. The §5 recipes are pinned by `for_llm_test.go` and the `recipes` package — a release cannot ship a recipe that does not compile, fails `velocityvet`, or drifted from the markdown.
