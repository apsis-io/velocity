package ownership

import (
	"github.com/apsis-io/velocity/nexty"
	"runtime"
)

type borrowKind uint8

const (
	borrowRead borrowKind = iota
	borrowWrite
)

type lease[T any] struct {
	mu nexty.Mutex

	cell     *cell[T]
	issuer   *handle
	id       uint64
	kind     borrowKind
	released bool
	active   int // Project/Update calls in flight through this lease
}

func (l *lease[T]) begin(kind borrowKind, op Operation) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.released || l.kind != kind {
		return &ReleasedError{Operation: op}
	}

	l.active++

	return nil
}

func (l *lease[T]) end() {
	l.mu.Lock()
	l.active--
	l.mu.Unlock()
}

func (l *lease[T]) withWrite[R any](op Operation, fn func(*T) (R, error)) (R, error) {
	l.mu.Lock()
	if l.released || l.kind != borrowWrite {
		l.mu.Unlock()

		return zero[R](), &ReleasedError{Operation: op}
	}

	if l.active != 0 {
		l.mu.Unlock()

		return zero[R](), l.cell.conflict(op)
	}

	l.active++

	l.mu.Unlock()
	defer l.end()

	value := &l.cell.value

	return fn(value)
}

func (l *lease[T]) release(op Operation) (released bool, err error) {
	return l.cell.releaseLease(l, op)
}

// ReadBorrow is an explicitly released shared read borrow. It must not be
// copied after first use.
//
// Only the advanced borrow vocabulary allocates this wrapper, because only an
// advanced borrow can be leaked: scoped View/Mutate hold the lease directly
// and release it by defer. A leaked ReadBorrow blocks its cell until it is
// released; there is no runtime safety net. Under -tags=velocitydebug a
// runtime cleanup detects the leak once the handle is unreachable, logs it,
// and releases the lease so tests keep going. That is a diagnostic, not a
// guarantee, and production builds do not pay for it.
type ReadBorrow[T any] struct {
	_ noCopy

	lease   *lease[T]
	cleanup runtime.Cleanup
}

func newReadBorrow[T any](lease *lease[T]) *ReadBorrow[T] {
	borrow := &ReadBorrow[T]{lease: lease}
	borrow.cleanup = trackLeak(borrow, lease)

	return borrow
}

// Project invokes fn with a shallow copy of T while this borrow remains live.
func (b *ReadBorrow[T]) Project[R any](fn func(T) (R, error)) (R, error) {
	if fn == nil {
		return zero[R](), &ProjectionError{Operation: OpProject}
	}

	if b == nil || b.lease == nil {
		return zero[R](), &ReleasedError{Operation: OpProject}
	}

	if err := b.lease.begin(borrowRead, OpProject); err != nil {
		return zero[R](), err
	}
	defer b.lease.end()

	value := &b.lease.cell.value

	result, err := fn(*value)

	runtime.KeepAlive(b)

	return result, err
}

// WithRead is Project for callbacks that report only an error.
func (b *ReadBorrow[T]) WithRead(fn func(T) error) error {
	_, err := b.Project(errOnly(fn))
	return err
}

// Release ends the borrow. It is idempotent.
func (b *ReadBorrow[T]) Release() error {
	if b == nil || b.lease == nil {
		return nil
	}

	released, err := b.lease.release(OpRelease)
	if released {
		b.cleanup.Stop()
	}

	runtime.KeepAlive(b)

	return err
}

// Close is an exact alias of Release.
func (b *ReadBorrow[T]) Close() error { return b.Release() }

// WriteBorrow is an explicitly released exclusive mutable borrow. It must not
// be copied after first use.
type WriteBorrow[T any] struct {
	_ noCopy

	lease   *lease[T]
	cleanup runtime.Cleanup
}

func newWriteBorrow[T any](lease *lease[T]) *WriteBorrow[T] {
	borrow := &WriteBorrow[T]{lease: lease}
	borrow.cleanup = trackLeak(borrow, lease)

	return borrow
}

// Update invokes fn with exclusive mutable access while this borrow remains
// live. Mutations are not rolled back when fn returns an error.
func (b *WriteBorrow[T]) Update[R any](fn func(*T) (R, error)) (R, error) {
	if fn == nil {
		return zero[R](), &ProjectionError{Operation: OpUpdate}
	}

	if b == nil || b.lease == nil {
		return zero[R](), &ReleasedError{Operation: OpUpdate}
	}

	result, err := b.lease.withWrite(OpUpdate, fn)
	runtime.KeepAlive(b)

	return result, err
}

// WithWrite is Update for callbacks that report only an error.
func (b *WriteBorrow[T]) WithWrite(fn func(*T) error) error {
	_, err := b.Update(errOnly(fn))
	return err
}

// Release ends the borrow. It is idempotent.
func (b *WriteBorrow[T]) Release() error {
	if b == nil || b.lease == nil {
		return nil
	}

	released, err := b.lease.release(OpRelease)
	if released {
		b.cleanup.Stop()
	}

	runtime.KeepAlive(b)

	return err
}

// Close is an exact alias of Release.
func (b *WriteBorrow[T]) Close() error { return b.Release() }
