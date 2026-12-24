# Comparison benchmarks

Head-to-head benchmarks against the libraries velocity's `dedupe`, `async`,
and `focus` took their ideas from (or stand in for). This is a separate Go module, so these do **not** run
under the root module's `go test ./...`:

```sh
cd benchmarks
go test ./... -run '^$' -bench . -benchmem -count=5
```

It depends on the parent via a `replace` directive, so it always measures the
working tree, not a published version.

## Read this before the numbers

The arms are not equivalent, and a table alone would be misleading. What each
one actually does:

| | generic | context / cancellable | result |
|---|---|---|---|
| **velocity** `dedupe.Do` | yes | yes | bare value |
| **velocity** `dedupe.DoShared` | yes | yes | `*ownership.Shared[V]` handle, released per caller |
| **janos** `resenje.org/singleflight` | yes | yes | bare value |
| **samber** `go-singleflightx` | yes | **no** | bare value |
| **x/sync** `singleflight` | **no** — boxes through `any` | **no** | bare value |

| | result ordering | concurrency limit | error handling |
|---|---|---|---|
| **velocity** `async.Gather` | source index, `Outcome` with label | `Limited(n)` / `Unlimited` | `errors.Join` of all |
| **hunch** `All` | source index, via post-hoc sort | none | first error |
| **errgroup** | caller writes by index | `SetLimit` (unused here) | first error |

| | first error cancels | limit | panics | all errors |
|---|---|---|---|---|
| **velocity** `async.ErrGroup` | yes, with cause | Runner's, bounds goroutines | recovered as error | `Errors()` |
| **x/sync** `errgroup` | yes, with cause | `SetLimit`, bounds goroutines | re-panic in `Wait` | first only |

| | typed keys | read-modify-write primitive | TTL | result |
|---|---|---|---|---|
| **velocity** `focus.Focus` | any comparable, int-key fast path | `Update` / `Mutate` compute under the bucket lock | `Memory` sibling | bare value, iterator (`All`) |
| **`sync.Map`** | any `any` boxing | none — lock around Load/Store | none | bare value |
| **`RWMutex` + `map`** | any | lock spans read + write | none | bare value |
| **`atomic.Int64`** | single counter only | `Add` | none | int |

The focus arms share one table and run fully parallel; the counter arm is
where the shapes genuinely differ — `Update` computes under one bucket lock,
`sync.Map` must lock around Load/Store, and the atomic arm is the floor a
single-counter workload should compare against. The Spawn arms measure
per-start overhead only: `Spawn` returns an awaitable `*Future` for an
unbounded number of later readers, which a `go` statement and a WaitGroup do
not offer.

| | per-item result | pool | cancellable |
|---|---|---|---|
| **velocity** `async.Map` | bare `R`; `*ItemError` per failure, joined | `Limited(n)` workers | yes, via `ctx` |
| **conc** `iter.Mapper.MapErr` | bare `R`, errors joined | `MaxGoroutines` workers | **no** |
| **errgroup** hand-rolled pool | bare `R`, first error | atomic-counter workers | no |

Fairness rules the benchmarks follow, so the deltas mean something:

- Every arm's callback does **identical** trivial work.
- `DoShared`'s `Release()` is **inside** the measured loop. It is required
  work; omitting it would flatter velocity.
- `b.ReportAllocs()` everywhere — x/sync's `any` boxing and velocity's handle
  allocation both belong in the comparison, not in a footnote.

## Results

Indicative only — measured on one machine, not authoritative.

```
Intel(R) Xeon(R) CPU E5-2690 v4 @ 2.60GHz · linux/amd64 · go1.27.5
hunch v1.1.3 · go-singleflightx v0.3.2 · resenje.org/singleflight v0.4.3 · x/sync v0.22.0 · conc v0.3.0
median of -count=5 · December 2026
```

**Dedupe, uncontended** (sequential, one key)

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| x/sync | 159 | 80 | 1 |
| samber | 162 | 80 | 1 |
| janos | 1017 | 336 | 6 |
| velocity `Do` | 1269 | 552 | 6 |
| velocity `DoShared` | 1581 | 776 | 10 |

**Dedupe, contended** (`RunParallel`, one shared key)

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| x/sync | 271 | 76 | 0 |
| samber | 272 | 76 | 0 |
| janos | 338 | 10 | 0 |
| velocity `Do` | 963 | 435 | 4 |

**Async gather** (8 trivial tasks)

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| errgroup | 3447 | 856 | 35 |
| velocity `Unlimited` | 4024 | 1688 | 22 |
| velocity `Limited(4)` | 5872 | 1800 | 23 |
| hunch | 8065 | 1960 | 34 |

**ErrGroup** (8 functions, first-error semantics)

| | unlimited ns/op | B/op | allocs | limit 4 ns/op | B/op | allocs |
|---|---|---|---|---|---|---|
| x/sync errgroup | 3120 | 560 | 20 | 4603 | 672 | 21 |
| velocity `ErrGroup` | 3610 | 960 | 15 | 5036 | 1072 | 16 |

**Async map** (one function over a collection, 8 workers)

| | 8 items ns/op | 1024 items ns/op | B/op at 1024 | allocs/op |
|---|---|---|---|---|
| errgroup pool | 3218 | 28703 | 8992 | 20 |
| conc `MapErr` | 3164 | 33011 | 8592 | 16 |
| velocity `Map` | 4327 | 43599 | 9875 | 24 |

**dedupe backends**, all three workloads (ns/op, median of 5)

| | uncontended | one shared key | key per goroutine |
|---|---|---|---|
| `WithXsyncBackend` (default) | 1265 | **952** | **547** |
| `WithMutexBackend` | **1171** | 985 | 1246 |
| `WithSharded(8)` | 1249 | 1035 | 555 |

Allocations are flat per backend across all three: mutex and sharded 5 (528 B)
uncontended, xsync 6 (552 B).

**Focus, parallel set/get** (256-key working set, `RunParallel`)

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| velocity `Focus` | 53 | 24 | 1 |
| `RWMutex` + map | 94 | 0 | 0 |
| `sync.Map` | 96 | 72 | 2 |

**Focus, parallel counter** (read-modify-write on one key)

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| `atomic.Int64` | 18 | 0 | 0 |
| `RWMutex` + map | 105 | 0 | 0 |
| velocity `Focus.Update` | 144 | 24 | 1 |

**Spawn** (one fire-and-forget task per parallel iteration)

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| `go` + WaitGroup | 297 | 32 | 2 |
| conc `WaitGroup` | 310 | 48 | 2 |
| velocity `Spawn` | 377 | 255 | 4 |

**Integration — read-through cache with coalescing, retrying refreshes.**
The single-op tables above measure a primitive against a baseline that lacks
its capabilities, which is exactly where velocity looks worst and exactly why
they are not the whole story. This arm composes packages on both sides for
one capability-matched job: callers request keys, misses coalesce per key, a
refresh that hits a deterministic ~half-rate transient failure is retried,
the value is cached, and every other request invalidates its key so both
paths stay hot.

| arm | packages composed |
|---|---|
| **velocity** | `focus` (cache) + `dedupe` (coalescing) + `resilience` (retry policy) |
| **stdlib** | `sync.Map` (cache) + `x/sync/singleflight` (coalescing) + a hand-rolled 3-attempt retry loop |

Both sides get the same key set, the same invalidation pattern, and the same
deterministic failure schedule — nothing is left to chance, so the bench
cannot flake on a run of bad luck.

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| stdlib stack | 294 | 71 | 1 |
| velocity stack | 346 | 317 | 3 |

**The integration gap is ~10% on this run (328 vs 302 ns/op; ~15% on the
previous machine pass), where the single-op gaps run 3x to 7x.** Most of
what velocity pays per primitive disappears when the primitives are composed
into a real job, because the job's cache-hit path — the branch every caller
takes most of the time — costs both stacks nearly the same, and velocity's
extra cost concentrates in the refresh path it coalesces. The remaining
delta is the cancellable round: the goroutine and `context.WithCancel`
behind every coalesced refresh, the same ~240 ns the dedupe table isolates.
Paying ~25-45 ns per request, at three allocations, for coalesced refreshes
that a caller can abandon is the trade this table makes visible; whether it
is worth it is a property of the workload, not of the benchmark.

**Integration, abandonment regime** — same composition, but every caller's
deadline is 1ms against a 5ms backend. This is the regime the throughput
table cannot see, and it inverts the result:

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| velocity `focus` + `dedupe` | **279,894** | 563 | 7 |
| stdlib `sync.Map` + `singleflight` | 2,624,767 | 365 | 6 |

**Read the 9.4x as a relationship, not a speed.** The velocity caller's
latency is `min(backend, deadline)` — hard-capped at the 1ms it asked for.
The singleflight follower's latency is the backend's tail, full stop — on
this 5ms backend that is ~2.6ms average, on a 100ms backend it would be two
orders of magnitude, on a 500ms backend three. The ratio is this bench's
constants; the structural claim is capped-versus-linear, and that survives
any constants.

**And before the inevitable "just use `DoChan` plus a `select` on
`ctx.Done()`": that is exactly the triangle the bounded bench below
measures.** `x/sync/singleflight` passes no context into the callback, so
there are three shapes and each gives up one thing:

- `sf.Do` — no follower machinery, but the follower's latency is the
  backend's tail, unbounded by its deadline.
- `sf.DoChan` + caller `select` — the follower returns at its deadline, but
  the underlying call runs to completion regardless: on a bounded backend
  every abandoned call occupies a slot dead for the full delay.
- threading a short deadline into the fn — the first impatient caller's
  expiry kills the call for every patient follower queued behind it.

`velocity`'s coalesced round is cancellable for real: when every caller has
left, `exec.abandon()` cancels the round and a cooperative callback frees
the backend at the deadline. The bounded table shows what that is worth
when the backend is scarce — 8 slots, like a database pool:

| arm (8-slot backend, 1ms caller deadlines, 5ms backend) | caller ns/op | delivered/op |
|---|---|---|
| velocity cooperative round | ~277k | 0.00 (everyone left; the work cancels) |
| `sf.Do` | ~1,293k | ~1.1 — delivers everything, each caller pays 4.7x |
| `sf.DoChan` + caller `select` | ~280k | ~1.2 — fast give-up, straggler completions only |
| `sf.DoChan` + leader deadline | ~1,100 | 0.005 — "fastest" because nothing works |

Read `delivered/op` together with the caller cost. `sf.Do` is the only
stdlib shape that delivers reliably, and it costs 4.7x per caller for it.
`DoChan` + select returns followers at their deadline but cannot cancel the
work, so under scarcity the delivered stream thins to stragglers. The
leader-deadline shape is fast and delivers nothing: one caller's impatience
is everyone's outage. velocity's zero in this extreme is the semantics
working — every caller left at 1ms, so the round is cancelled, which is
also why a workload with *some* patient callers flips this column to one
while keeping velocity's return times. Choose per workload; the numbers to
choose with are these.

## What the numbers mean

**velocity is the slowest dedupe arm, and most of the gap is not ours.** The
clean controlled comparison is janos vs samber: both generic, both returning
bare values, differing only in context support — 1058 ns vs 171 ns. That ~890 ns
is the cost of *being cancellable at all*. samber and x/sync run the leader's
callback **inline on the caller's goroutine**; velocity and janos must run it on
a separate goroutine so a caller can abandon it, which means a goroutine spawn
and a `context.WithCancel` per call. They are not faster because they are better
written — they are faster because they cannot do this.

`Do` is now ~240 ns over janos at the same six allocations: the round's `call`,
its `done` channel, the `context.WithCancel` that backs `Cancel` and
all-callers-left cancellation, the leader goroutine's closure, and the registry
entry. The ownership handle that used to be built into every round is now
opt-in: `DoShared` costs ~280 ns and four allocations more, and a group
configured with a result `Drop` pays a further ~150 ns for the per-round cell
that runs it once, after the last caller releases. An earlier design built that
cell on every `Do` whether or not anything would ever drop it; the comparison
made the price visible, and no consumer depended on the old shape.

**ownership's scoped paths are allocation-free, after the broadcast channel
was found holding 56% of the package's allocations.** The cell's admission
broadcast — a channel closed and rebuilt on every state move — was
allocated whether or not any goroutine waited on it; profiling the
in-module benchmarks put more of the package's allocations there than
everywhere else combined. The channel is now built lazily by the waiter
and closed once:

| | ns/op | B/op | allocs/op |
|---|---|---|---|
| `View` (scoped read), before | 105 | 112 | 1 |
| `View`, after | 43 | 0 | 0 |
| `Mutate` (scoped write), before | 103 | 112 | 1 |
| `Mutate`, after | 41 | 0 | 0 |
| construct + release, before | 147 | 272 | 2 |
| construct + release, after | 104 | 160 | 1 |

Same host as the tables above. The advanced borrow tier was measured and
left as documented: inlining its lease into the borrow would save a single
allocation on the explicitly opt-in tier while churning lease identity
through the debug cleanup and async's queued mutations.

**what the cell costs under contention is measured, not guessed.** Two
instruments stay in the package: `BenchmarkSharedReadScaling` (parallel
readers against one cell) and `BenchmarkSharedContention` (read/write mixes
where each operation retries until it succeeds — the scoped paths fail fast,
so a bench that alternates blindly measures the error path doing nothing).
They exist because an RWMutex conversion of the cell was built, measured, and
rejected: it taxed every uncontended path 2.1-2.6x (43 to 92 ns/op for a
scoped read), the read stream's serialized constant only dropped ~300 to
~128 ns/op, and iteration counts stayed flat from one worker to sixteen —
the counters' shared cache lines, not the lock, bound aggregate read
throughput. The full record is in docs/decisions.md; the instruments are how
the next candidate gets judged. On the shipped cell — whose mutex has been
`nexty.TryMutex` since the follow-up the RWMutex record points to — the
table reads: pure reads ~42 ns/op solo and ~45 ns/op at four workers (the
barging lock removes the parking cliff a `sync.Mutex` pays under
contention), mixes 127-199 ns/op with 1-2 conflict allocations per
operation as the write share grows, and the read stream's aggregate still
tops out at the solo rate: the accounting, not the lock, is the ceiling.

**pool** got the same treatment through two ownership API additions:
`NewLeaseInto` and `Lease.MoveInto`, the in-place forms, let a Checkout
embed its Lease by value and let the checkout be its own release handler —
a Get+Release is one allocation (96 B) where the closure form was two and
the original three were (104 B), and `Move` no longer allocates on the
handoff path.

**velocity beats hunch on async and loses to errgroup**, both for structural
reasons. hunch boxes every result through `interface{}` and restores source
order by sorting afterwards; velocity is generic and assigns into a pre-sized
slice by reserved index. errgroup wins because it does less — no `Outcome`
structs, no labels, no limit machinery, no error joining — and if you need none
of those, it is the right tool.

`Gather` used to derive a cancellable context it never cancelled (unlike
`Race`/`FirstSuccess`, which do use it to stop siblings) and allocated an error
slice even when nothing failed. Removing both took it from 23 to 19 allocations
and narrowed the gap to errgroup to ~18%.

**`ErrGroup` runs ~16% over errgroup and allocates ~25% less**,
while also recovering panics, passing the context, skipping functions
submitted after failure, and collecting every error. Two things it took to
get there: `sync.WaitGroup.Add` + `go` rather than `WaitGroup.Go`, whose
wrapper closure is an allocation and an indirection per function; and a
plain permit send checked afterwards rather than a `select` against the group
context, which cost ~250 ns per contended permit and bought only an earlier
return for a submitter stuck behind functions that ignore cancellation —
which x/sync does not offer either.

**`Map` trails conc by ~34% at 1024 items, and is cancellable where conc is
not.** All three arms dispatch the same way — a fixed pool pulling indices from
an atomic counter — and all three now write a bare `R` per item. An earlier
`Map` wrote a 48-byte `Outcome` per item so a caller could learn which items
failed, and trailed conc by 1.6x for it; failures are the rare case, so they
now travel out of band as one `*ItemError` per failure in the joined error,
and the success path touches only the result slot. Per-item clock reads for
`Hooks` are skipped when no hook is set.

**That 34% is not all design, and ~8% of it is a bug fix.** `Map` used to
record an item's outcome by writing it after the call, which silently skipped
any item whose function ended through `runtime.Goexit` — so a task that never
ran was reported as a task that returned a zero value, and a worker that stopped
took the items it would have claimed next with it. Recording happens in a
`defer` now, once per item, which measures at about **7.8 ns per item**:
33.3 µs → 42.9 µs at 1024 items on this machine, with `Gather` unchanged as a
control. Before the fix `Map` was within ~8% of conc; it is the defer, and
nothing else, that widened it to today's ~34%. Paying 8 ns an item to stop the package
reporting a success that did not happen is the right side of that trade, and the
number is here so the trade is visible rather than assumed. See the entry in
[`docs/decisions.md`](../docs/decisions.md).

Against `Gather` over the same collection the comparison is not close: `Map` is
~16x faster at 1024 items with constant allocations, because `Gather` spawns
one goroutine per task and `Map` does not. (That ratio was ~20x before the same
defer landed in `Gather`, where it is absorbed by a goroutine spawn and is
invisible at −0.9%. The comparison above is from the root module's
`BenchmarkMapVersusGather`, which is the only one that runs both at 1024.)

**`Limited(4)` costs ~45% over `Unlimited`** for 8 trivial tasks. The permit
channel is not free. With real task bodies that overhead is amortized away, but
bounding concurrency is not a no-op and should be a deliberate choice.

**The backend default is xsync, and the choice is workload-dependent.** xsync is
~2.4x mutex when many goroutines register distinct keys, and ~5% faster on a
single contended key — but it *loses* ~7% uncontended and costs one extra
allocation in every workload. xsync is the default because the payoff is
asymmetric: the win where it wins is much larger than the loss where it loses,
and code reaching for a dedup library usually has concurrency.

`WithMutexBackend` is not deprecated and remains the right choice for
low-concurrency or allocation-sensitive callers. `WithSharded(n)` sits between
the two and only pays off at high cardinality; it has no workload here where it
is the outright best, so prefer one of the other two unless you have measured
your own.

An earlier version of this benchmark measured **only** the key-per-goroutine
case, which is the single workload mutex is worst at. That would have justified
deprecating mutex on evidence that never looked at the case mutex wins. The
three-workload table above exists so that mistake is visible rather than
repeatable.

## Scope

`ownership` and `pool` are not benchmarked against other libraries — there
is nothing comparable to lose against; ownership is the novel piece. Their
benchmarks are in-module (`ownership/benchmark_test.go`,
`pool/benchmark_test.go`) and measure each package against itself; the
optimization history is in "What the numbers mean". `traits` is not either:
a comparison against `enetx/g` and `fogfish/golem` was evaluated and
rejected, with reasoning recorded in
[`../docs/decisions.md`](../docs/decisions.md). And `teleos` is its own
module with its own benchmarks (`teleos/benchmark_test.go`): the engine
`Step` a daemon repeats forever is ~78 ns converged, ~120 ns at an open
frontier, and its test harness (`teleos/entropy`) is pure — a plan test
cannot flake.
