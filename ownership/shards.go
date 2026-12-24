package ownership

import (
	"context"
	"errors"
	"hash/maphash"

	"github.com/apsis-io/velocity/traits"
)

// Shards holds N independent owned cells for parallel single-shard worker
// execution with multi-cell spans.
//
// Single-shard View and Mutate touch only the target shard's cell lock (zero
// global lock, zero goroutine spawn) and wait cleanly under ctx when the shard
// is busy or fenced by a pending span. Multi-cell Span* operations accept
// SpanOption values (WithNeed, WithMark, WithBackfill).
type Shards[T any] struct {
	_ noCopy

	seed  maphash.Seed
	cells []*Owner[T]
}

// NewShards creates a Shards collection with one owned cell per value and no
// Drop or Clone configured.
func NewShards[T any](values ...T) *Shards[T] {
	cells := make([]*Owner[T], len(values))
	for i, v := range values {
		cells[i] = Own(v)
	}

	return &Shards[T]{
		seed:  maphash.MakeSeed(),
		cells: cells,
	}
}

// NewShardsWith creates a Shards collection applying opts to each shard cell.
// If option validation fails, no cells are returned.
func NewShardsWith[T any](values []T, opts ...Option[T]) (*Shards[T], error) {
	if len(opts) == 0 {
		return NewShards(values...), nil
	}

	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, err
	}

	cells := make([]*Owner[T], len(values))
	for i, v := range values {
		c := newCell(v, modeUnique, 0, cfg.drop, cfg.clone)
		armNet(c)
		cells[i] = &Owner[T]{c: c}
	}

	return &Shards[T]{
		seed:  maphash.MakeSeed(),
		cells: cells,
	}, nil
}

// Len reports the number of shard cells.
func (s *Shards[T]) Len() int {
	if s == nil {
		return 0
	}

	return len(s.cells)
}

// Index maps key to a shard index in [0, Len()) using a per-Shards hash seed.
// It returns -1 when s is nil or empty.
func (s *Shards[T]) Index[K comparable](key K) int {
	if s == nil || len(s.cells) == 0 {
		return -1
	}

	return int(maphash.Comparable(s.seed, key) % uint64(len(s.cells)))
}

// Cell returns the underlying Owner handle for shard idx, enabling non-waiting
// View/Mutate, State, Seal, or cross-Shards Span composition.
func (s *Shards[T]) Cell(idx int) (*Owner[T], error) {
	if s == nil {
		return nil, &ReleasedError{Operation: OpSpan}
	}

	if idx < 0 || idx >= len(s.cells) {
		return nil, &SpanError{Operation: OpSpan, Cause: ErrInvalidRange}
	}

	return s.cells[idx], nil
}

// View runs fn against shard idx under a read borrow, waiting under ctx if the
// shard is busy or fenced by a pending write span.
func (s *Shards[T]) View[R any](ctx context.Context, idx int, fn func(T) (R, error)) (R, error) {
	o, err := s.Cell(idx)
	if err != nil {
		return zero[R](), err
	}

	return waitView(ctx, o.c, &o.h, modeUnique, fn)
}

// WithRead is View for callbacks that report only an error.
func (s *Shards[T]) WithRead(ctx context.Context, idx int, fn func(T) error) error {
	_, err := s.View(ctx, idx, errOnly(fn))
	return err
}

// Ready returns the monotonic stage bitmask currently marked ready on shard
// idx.
func (s *Shards[T]) Ready(idx int) (uint64, error) {
	o, err := s.Cell(idx)
	if err != nil {
		return 0, err
	}

	return o.Ready(), nil
}

// MarkReady ORs bits into shard idx's readiness mask, immediately waking any
// staged spans whose prerequisites on that cell are now satisfied.
func (s *Shards[T]) MarkReady(idx int, bits uint64) error {
	o, err := s.Cell(idx)
	if err != nil {
		return err
	}

	return o.MarkReady(bits)
}

// Mutate runs fn with exclusive mutable access to shard idx, waiting under ctx
// if the shard is busy or fenced by a pending span.
func (s *Shards[T]) Mutate[R any](ctx context.Context, idx int, fn func(*T) (R, error)) (R, error) {
	o, err := s.Cell(idx)
	if err != nil {
		return zero[R](), err
	}

	return waitMutate(ctx, o.c, &o.h, modeUnique, fn)
}

// WithWrite is Mutate for callbacks that report only an error.
func (s *Shards[T]) WithWrite(ctx context.Context, idx int, fn func(*T) error) error {
	_, err := s.Mutate(ctx, idx, errOnly(fn))
	return err
}

// MutateAndMark is Mutate that atomically ORs mark into shard idx's readiness
// mask when fn returns a nil error.
func (s *Shards[T]) MutateAndMark[R any](ctx context.Context, idx int, mark uint64, fn func(*T) (R, error)) (R, error) {
	o, err := s.Cell(idx)
	if err != nil {
		return zero[R](), err
	}

	return waitMutateAndMark(ctx, o.c, &o.h, modeUnique, mark, fn)
}

// WithWriteAndMark is MutateAndMark for callbacks that report only an error.
func (s *Shards[T]) WithWriteAndMark(ctx context.Context, idx int, mark uint64, fn func(*T) error) error {
	_, err := s.MutateAndMark(ctx, idx, mark, errOnly(fn))
	return err
}

func (s *Shards[T]) fillOwners(indices []int, buf *[smallSpanCap]*Owner[T]) ([]*Owner[T], error) {
	if s == nil {
		return nil, &ReleasedError{Operation: OpSpan}
	}

	var owners []*Owner[T]
	if len(indices) <= smallSpanCap {
		owners = buf[:len(indices)]
	} else {
		owners = make([]*Owner[T], len(indices))
	}

	for i, idx := range indices {
		if idx < 0 || idx >= len(s.cells) {
			return nil, &SpanError{Operation: OpSpan, Cause: ErrInvalidRange}
		}

		owners[i] = s.cells[idx]
	}

	return owners, nil
}

func (s *Shards[T]) rangeOwners(lo, hi int) ([]*Owner[T], error) {
	if s == nil {
		return nil, &ReleasedError{Operation: OpSpan}
	}

	if lo < 0 || hi < lo || hi > len(s.cells) {
		return nil, &SpanError{Operation: OpSpan, Cause: ErrInvalidRange}
	}

	return s.cells[lo:hi], nil
}

// SpanMut acquires exclusive mutable access to all shards in indices
// simultaneously. Pointers are handed to fn in the order of indices.
func (s *Shards[T]) SpanMut[R any](ctx context.Context, indices []int, fn func([]*T) (R, error), opts ...SpanOption) (R, error) {
	var buf [smallSpanCap]*Owner[T]

	owners, err := s.fillOwners(indices, &buf)
	if err != nil {
		return zero[R](), err
	}

	return SpanMut(ctx, owners, fn, opts...)
}

// WithSpanWrite is SpanMut for callbacks that report only an error.
func (s *Shards[T]) WithSpanWrite(ctx context.Context, indices []int, fn func([]*T) error, opts ...SpanOption) error {
	var buf [smallSpanCap]*Owner[T]

	owners, err := s.fillOwners(indices, &buf)
	if err != nil {
		return err
	}

	return WithSpanWrite(ctx, owners, fn, opts...)
}

// SpanMutAsync schedules SpanMut on its own goroutine and returns a Future.
func (s *Shards[T]) SpanMutAsync[R any](ctx context.Context, indices []int, fn func([]*T) (R, error), opts ...SpanOption) *traits.Future[R] {
	var buf [smallSpanCap]*Owner[T]

	owners, err := s.fillOwners(indices, &buf)
	if err != nil {
		f := traits.NewFuture[R]()
		f.Complete(zero[R](), err)

		return f
	}

	return SpanMutAsync(ctx, owners, fn, opts...)
}

// SpanView acquires shared read access to all shards in indices
// simultaneously.
func (s *Shards[T]) SpanView[R any](ctx context.Context, indices []int, fn func([]T) (R, error), opts ...SpanOption) (R, error) {
	var buf [smallSpanCap]*Owner[T]

	owners, err := s.fillOwners(indices, &buf)
	if err != nil {
		return zero[R](), err
	}

	return SpanView(ctx, owners, fn, opts...)
}

// WithSpanRead is SpanView for callbacks that report only an error.
func (s *Shards[T]) WithSpanRead(ctx context.Context, indices []int, fn func([]T) error, opts ...SpanOption) error {
	var buf [smallSpanCap]*Owner[T]

	owners, err := s.fillOwners(indices, &buf)
	if err != nil {
		return err
	}

	return WithSpanRead(ctx, owners, fn, opts...)
}

// SpanViewAsync schedules SpanView on its own goroutine and returns a Future.
func (s *Shards[T]) SpanViewAsync[R any](ctx context.Context, indices []int, fn func([]T) (R, error), opts ...SpanOption) *traits.Future[R] {
	var buf [smallSpanCap]*Owner[T]

	owners, err := s.fillOwners(indices, &buf)
	if err != nil {
		f := traits.NewFuture[R]()
		f.Complete(zero[R](), err)

		return f
	}

	return SpanViewAsync(ctx, owners, fn, opts...)
}

// SpanRangeMut acquires exclusive mutable access to the contiguous shard range
// [lo, hi) simultaneously.
func (s *Shards[T]) SpanRangeMut[R any](ctx context.Context, lo, hi int, fn func([]*T) (R, error), opts ...SpanOption) (R, error) {
	owners, err := s.rangeOwners(lo, hi)
	if err != nil {
		return zero[R](), err
	}

	return SpanMut(ctx, owners, fn, opts...)
}

// SpanRangeView acquires shared read access to the contiguous shard range
// [lo, hi) simultaneously.
func (s *Shards[T]) SpanRangeView[R any](ctx context.Context, lo, hi int, fn func([]T) (R, error), opts ...SpanOption) (R, error) {
	owners, err := s.rangeOwners(lo, hi)
	if err != nil {
		return zero[R](), err
	}

	return SpanView(ctx, owners, fn, opts...)
}

// SpanAllMut acquires exclusive mutable access to every shard simultaneously.
func (s *Shards[T]) SpanAllMut[R any](ctx context.Context, fn func([]*T) (R, error), opts ...SpanOption) (R, error) {
	if s == nil {
		return zero[R](), &ReleasedError{Operation: OpSpan}
	}

	return SpanMut(ctx, s.cells, fn, opts...)
}

// SpanAllView acquires shared read access to every shard simultaneously.
func (s *Shards[T]) SpanAllView[R any](ctx context.Context, fn func([]T) (R, error), opts ...SpanOption) (R, error) {
	if s == nil {
		return zero[R](), &ReleasedError{Operation: OpSpan}
	}

	return SpanView(ctx, s.cells, fn, opts...)
}

// OwnSpanMut acquires exclusive mutable ownership of indices and returns the
// span itself as a first-class *Owner[[]*T]. Drop is opt-in.
//
//velocity:acquires
func (s *Shards[T]) OwnSpanMut(ctx context.Context, indices []int, opts ...SpanOption) (*Owner[[]*T], error) {
	var buf [smallSpanCap]*Owner[T]

	owners, err := s.fillOwners(indices, &buf)
	if err != nil {
		return nil, err
	}

	return OwnSpanMut(ctx, owners, opts...)
}

// OwnSpanView acquires shared read ownership of indices and returns the span
// itself as a first-class *Owner[[]T]. Drop is opt-in.
//
//velocity:acquires
func (s *Shards[T]) OwnSpanView(ctx context.Context, indices []int, opts ...SpanOption) (*Owner[[]T], error) {
	var buf [smallSpanCap]*Owner[T]

	owners, err := s.fillOwners(indices, &buf)
	if err != nil {
		return nil, err
	}

	return OwnSpanView(ctx, owners, opts...)
}

// Release releases every shard cell, continuing past failures and joining all
// errors. It is idempotent for cells already released.
func (s *Shards[T]) Release() error {
	if s == nil {
		return nil
	}

	var errs []error

	for _, o := range s.cells {
		if err := o.Release(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// Close is an exact alias of Release.
func (s *Shards[T]) Close() error { return s.Release() }
