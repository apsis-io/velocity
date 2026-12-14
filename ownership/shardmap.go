package ownership

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/apsis-io/velocity/nexty"
	"github.com/apsis-io/velocity/traits"
	"github.com/puzpuzpuz/xsync/v4"
)

type shardMapConfig[K comparable, T any] struct {
	factory  func(K) T
	cellCfg  config[T]
	hasOpts  bool
	onDemand func(K, uint64)
}

// ShardMapOption configures a ShardMap and is sealed to this package.
type ShardMapOption[K comparable, T any] interface {
	applyShardMap(*shardMapConfig[K, T]) error
}

type shardMapOptionFunc[K comparable, T any] func(*shardMapConfig[K, T]) error

func (f shardMapOptionFunc[K, T]) applyShardMap(cfg *shardMapConfig[K, T]) error {
	return f(cfg)
}

// WithShardFactory initializes each newly created key's cell value. When
// omitted, new cells start with the zero T.
func WithShardFactory[K comparable, T any](fn func(K) T) ShardMapOption[K, T] {
	return shardMapOptionFunc[K, T](func(cfg *shardMapConfig[K, T]) error {
		if fn == nil {
			return &ConfigError{Option: "shard factory", Reason: traits.ErrNilTrait}
		}

		if cfg.factory != nil {
			return &ConfigError{Option: "shard factory", Reason: ErrDuplicateOption}
		}

		cfg.factory = fn

		return nil
	})
}

// WithShardOptions configures the ownership Option values (WithDrop,
// WithClone) applied to every cell created in the ShardMap.
func WithShardOptions[K comparable, T any](opts ...Option[T]) ShardMapOption[K, T] {
	return shardMapOptionFunc[K, T](func(cfg *shardMapConfig[K, T]) error {
		if cfg.hasOpts {
			return &ConfigError{Option: "shard options", Reason: ErrDuplicateOption}
		}

		cellCfg, err := buildConfig(opts)
		if err != nil {
			return err
		}

		cfg.cellCfg = cellCfg
		cfg.hasOpts = true

		return nil
	})
}

// WithDemandHook registers a callback invoked whenever a staged span (using
// WithNeed) blocks in Phase 1 because key has not yet reached the required
// readiness bitmask need.
//
// The hook always runs outside any cell lock, so a caller's worker pool can
// immediately prioritize generating or loading key so the blocked span becomes
// eligible ASAP.
func WithDemandHook[K comparable, T any](fn func(key K, need uint64)) ShardMapOption[K, T] {
	return shardMapOptionFunc[K, T](func(cfg *shardMapConfig[K, T]) error {
		if fn == nil {
			return &ConfigError{Option: "demand hook", Reason: traits.ErrNilTrait}
		}

		if cfg.onDemand != nil {
			return &ConfigError{Option: "demand hook", Reason: ErrDuplicateOption}
		}

		cfg.onDemand = fn

		return nil
	})
}

// ShardMap is a dynamically keyed concurrent collection of owned cells keyed
// by any comparable K (for example spatial chunk coordinates ChunkPos{X, Y}).
//
// Cells are created on demand with lock-free reads via xsync.Map. Single-key
// operations touch only that key's cell lock, and multi-key spans accept
// SpanOption values (WithNeed, WithMark, WithBackfill).
type ShardMap[K comparable, T any] struct {
	_ noCopy

	cells    *xsync.Map[K, *Owner[T]]
	factory  func(K) T
	cellCfg  config[T]
	onDemand func(K, uint64)
	closed   nexty.Bool
}

// NewShardMap constructs a ShardMap with the given options.
func NewShardMap[K comparable, T any](opts ...ShardMapOption[K, T]) (*ShardMap[K, T], error) {
	var cfg shardMapConfig[K, T]

	for i, opt := range opts {
		if opt == nil {
			return nil, &ConfigError{Option: fmt.Sprintf("option %d", i), Reason: ErrNilOption}
		}

		if err := opt.applyShardMap(&cfg); err != nil {
			return nil, err
		}
	}

	return &ShardMap[K, T]{
		cells:    xsync.NewMap[K, *Owner[T]](),
		factory:  cfg.factory,
		cellCfg:  cfg.cellCfg,
		onDemand: cfg.onDemand,
	}, nil
}

// Len reports the approximate number of live keys currently in the map.
func (m *ShardMap[K, T]) Len() int {
	if m == nil {
		return 0
	}

	return m.cells.Size()
}

// Lookup returns the cell for key if it already exists, without creating one.
func (m *ShardMap[K, T]) Lookup(key K) (*Owner[T], bool) {
	if m == nil || m.closed.Load() {
		return nil, false
	}

	return m.cells.Load(key)
}

// Cell returns the cell for key, creating it atomically if absent.
func (m *ShardMap[K, T]) Cell(key K) (*Owner[T], error) {
	if m == nil || m.closed.Load() {
		return nil, &ReleasedError{Operation: OpSpan}
	}

	if o, ok := m.cells.Load(key); ok {
		return o, nil
	}

	o, _ := m.cells.LoadOrCompute(key, func() (*Owner[T], bool) {
		var val T
		if m.factory != nil {
			val = m.factory(key)
		}

		c := newCell(val, modeUnique, 0, m.cellCfg.drop, m.cellCfg.clone)
		armNet(c)

		return &Owner[T]{c: c}, false
	})

	if m.closed.Load() {
		if removed, ok := m.cells.LoadAndDelete(key); ok {
			_ = removed.Release()
		}

		return nil, &ReleasedError{Operation: OpSpan}
	}

	return o, nil
}

// Delete removes key from the map and returns its Owner handle so the caller
// can Seal, drain, or Release it (for example when unloading an out-of-range
// chunk).
//
//velocity:acquires
func (m *ShardMap[K, T]) Delete(key K) (*Owner[T], bool) {
	if m == nil {
		return nil, false
	}

	return m.cells.LoadAndDelete(key)
}

// Ready returns key's current readiness bitmask, or 0 if key is absent.
func (m *ShardMap[K, T]) Ready(key K) uint64 {
	o, ok := m.Lookup(key)
	if !ok {
		return 0
	}

	return o.Ready()
}

// MarkReady ORs bits into key's readiness mask (creating key if absent).
func (m *ShardMap[K, T]) MarkReady(key K, bits uint64) error {
	o, err := m.Cell(key)
	if err != nil {
		return err
	}

	return o.MarkReady(bits)
}

// View runs fn against key under a read borrow, waiting under ctx if busy or
// fenced by a pending write span.
func (m *ShardMap[K, T]) View[R any](ctx context.Context, key K, fn func(T) (R, error)) (R, error) {
	o, err := m.Cell(key)
	if err != nil {
		return zero[R](), err
	}

	return waitView(ctx, o.c, &o.h, modeUnique, fn)
}

// WithRead is View for callbacks that report only an error.
func (m *ShardMap[K, T]) WithRead(ctx context.Context, key K, fn func(T) error) error {
	_, err := m.View(ctx, key, errOnly(fn))
	return err
}

// Mutate runs fn with exclusive mutable access to key, waiting under ctx if
// busy or fenced by a pending span.
func (m *ShardMap[K, T]) Mutate[R any](ctx context.Context, key K, fn func(*T) (R, error)) (R, error) {
	o, err := m.Cell(key)
	if err != nil {
		return zero[R](), err
	}

	return waitMutate(ctx, o.c, &o.h, modeUnique, fn)
}

// WithWrite is Mutate for callbacks that report only an error.
func (m *ShardMap[K, T]) WithWrite(ctx context.Context, key K, fn func(*T) error) error {
	_, err := m.Mutate(ctx, key, errOnly(fn))
	return err
}

// MutateAndMark is Mutate that atomically ORs mark into key's readiness mask
// as the write borrow releases when fn returns a nil error.
func (m *ShardMap[K, T]) MutateAndMark[R any](ctx context.Context, key K, mark uint64, fn func(*T) (R, error)) (R, error) {
	o, err := m.Cell(key)
	if err != nil {
		return zero[R](), err
	}

	return waitMutateAndMark(ctx, o.c, &o.h, modeUnique, mark, fn)
}

// WithWriteAndMark is MutateAndMark for callbacks that report only an error.
func (m *ShardMap[K, T]) WithWriteAndMark(ctx context.Context, key K, mark uint64, fn func(*T) error) error {
	_, err := m.MutateAndMark(ctx, key, mark, errOnly(fn))
	return err
}

func (m *ShardMap[K, T]) fillKeys(keys []K, buf *[smallSpanCap]*Owner[T]) ([]*Owner[T], error) {
	if m == nil || m.closed.Load() {
		return nil, &ReleasedError{Operation: OpSpan}
	}

	var owners []*Owner[T]
	if len(keys) <= smallSpanCap {
		owners = buf[:len(keys)]
	} else {
		owners = make([]*Owner[T], len(keys))
	}

	for i, k := range keys {
		o, err := m.Cell(k)
		if err != nil {
			return nil, err
		}

		owners[i] = o
	}

	return owners, nil
}

func (m *ShardMap[K, T]) demandAdapter(keys []K) func(index int, need uint64) {
	if m == nil || m.onDemand == nil {
		return nil
	}

	hook := m.onDemand
	cloned := slices.Clone(keys)

	return func(index int, need uint64) {
		hook(cloned[index], need)
	}
}

// SpanMut acquires exclusive mutable access to all keys simultaneously. Pass
// WithNeed, WithMark, or WithBackfill via opts.
func (m *ShardMap[K, T]) SpanMut[R any](ctx context.Context, keys []K, fn func([]*T) (R, error), opts ...SpanOption) (R, error) {
	var buf [smallSpanCap]*Owner[T]

	owners, err := m.fillKeys(keys, &buf)
	if err != nil {
		return zero[R](), err
	}

	return spanMut(ctx, owners, m.demandAdapter(keys), fn, opts...)
}

// WithSpanWrite is SpanMut for callbacks that report only an error.
func (m *ShardMap[K, T]) WithSpanWrite(ctx context.Context, keys []K, fn func([]*T) error, opts ...SpanOption) error {
	if fn == nil {
		return &ProjectionError{Operation: OpUpdate}
	}

	var buf [smallSpanCap]*Owner[T]

	owners, err := m.fillKeys(keys, &buf)
	if err != nil {
		return err
	}

	_, err = spanMut(ctx, owners, m.demandAdapter(keys), func(ptrs []*T) (struct{}, error) {
		return struct{}{}, fn(ptrs)
	}, opts...)

	return err
}

// SpanMutAsync schedules SpanMut on its own goroutine and returns a Future.
func (m *ShardMap[K, T]) SpanMutAsync[R any](ctx context.Context, keys []K, fn func([]*T) (R, error), opts ...SpanOption) *traits.Future[R] {
	var buf [smallSpanCap]*Owner[T]

	owners, err := m.fillKeys(keys, &buf)
	if err != nil {
		f := traits.NewFuture[R]()
		f.Complete(zero[R](), err)

		return f
	}

	return spanMutAsync(ctx, owners, m.demandAdapter(keys), fn, opts...)
}

// SpanView acquires shared read access to all keys simultaneously.
func (m *ShardMap[K, T]) SpanView[R any](ctx context.Context, keys []K, fn func([]T) (R, error), opts ...SpanOption) (R, error) {
	var buf [smallSpanCap]*Owner[T]

	owners, err := m.fillKeys(keys, &buf)
	if err != nil {
		return zero[R](), err
	}

	return spanView(ctx, owners, m.demandAdapter(keys), fn, opts...)
}

// WithSpanRead is SpanView for callbacks that report only an error.
func (m *ShardMap[K, T]) WithSpanRead(ctx context.Context, keys []K, fn func([]T) error, opts ...SpanOption) error {
	if fn == nil {
		return &ProjectionError{Operation: OpProject}
	}

	var buf [smallSpanCap]*Owner[T]

	owners, err := m.fillKeys(keys, &buf)
	if err != nil {
		return err
	}

	_, err = spanView(ctx, owners, m.demandAdapter(keys), func(vals []T) (struct{}, error) {
		return struct{}{}, fn(vals)
	}, opts...)

	return err
}

// SpanViewAsync schedules SpanView on its own goroutine and returns a Future.
func (m *ShardMap[K, T]) SpanViewAsync[R any](ctx context.Context, keys []K, fn func([]T) (R, error), opts ...SpanOption) *traits.Future[R] {
	var buf [smallSpanCap]*Owner[T]

	owners, err := m.fillKeys(keys, &buf)
	if err != nil {
		f := traits.NewFuture[R]()
		f.Complete(zero[R](), err)

		return f
	}

	return spanViewAsync(ctx, owners, m.demandAdapter(keys), fn, opts...)
}

// OwnSpanMut acquires exclusive mutable ownership of all keys and returns the
// span itself as a first-class *Owner[[]*T]. Drop is opt-in.
//
//velocity:acquires
func (m *ShardMap[K, T]) OwnSpanMut(ctx context.Context, keys []K, opts ...SpanOption) (*Owner[[]*T], error) {
	var buf [smallSpanCap]*Owner[T]

	owners, err := m.fillKeys(keys, &buf)
	if err != nil {
		return nil, err
	}

	return ownSpanMut(ctx, owners, m.demandAdapter(keys), opts...)
}

// OwnSpanView acquires shared read ownership of all keys and returns the span
// itself as a first-class *Owner[[]T]. Drop is opt-in.
//
//velocity:acquires
func (m *ShardMap[K, T]) OwnSpanView(ctx context.Context, keys []K, opts ...SpanOption) (*Owner[[]T], error) {
	var buf [smallSpanCap]*Owner[T]

	owners, err := m.fillKeys(keys, &buf)
	if err != nil {
		return nil, err
	}

	return ownSpanView(ctx, owners, m.demandAdapter(keys), opts...)
}

// Release marks the ShardMap closed, removes every cell, and releases them
// all, joining any errors. It is idempotent.
func (m *ShardMap[K, T]) Release() error {
	if m == nil {
		return nil
	}

	m.closed.Store(true)

	var errs []error

	for k := range m.cells.All() {
		o, ok := m.cells.LoadAndDelete(k)
		if !ok {
			continue
		}

		if err := o.Release(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// Close is an exact alias of Release.
func (m *ShardMap[K, T]) Close() error { return m.Release() }
