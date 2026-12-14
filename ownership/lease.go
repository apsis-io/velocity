package ownership

import "github.com/apsis-io/velocity/nexty"

// Lease owns a resource that is held and then handed back, where the resource
// is identified by a value rather than represented by one: a network permit, an
// IP-pool allocation, a UID-base assignment, a systemd unit reference.
//
// It is deliberately not borrow-checked. Those values are small, copyable
// identifiers, and excluding concurrent readers from an IP address protects
// nothing; the property that matters is release-exactly-once, and no use after
// it. Value therefore hands back a copy directly, after checking the lease is
// still held, rather than routing through a callback.
//
// Use an Owner instead when T is a resource whose interior must not be aliased
// or mutated concurrently, and where borrow enforcement is the point.
//
// A Lease is safe for concurrent use.
type Lease[T any] struct {
	_ noCopy

	mu       nexty.Mutex
	value    T
	release  func(T) error
	handler  LeaseHandler[T]
	released bool
	relErr   error
}

// LeaseHandler is the handler form of the release callback: a value whose
// ReleaseLease returns the leased value when the lease lets it go. It exists
// for a Lease embedded in a per-operation struct — a pool checkout, a request
// scope — whose release is a method on that very struct: the interface holds
// the pointer without boxing, so the per-operation release closure, which
// would capture the struct and allocate, disappears. Set it with
// NewLeaseIntoHandler; exactly one of release and handler is set.
type LeaseHandler[T any] interface {
	ReleaseLease(value T) error
}

// NewLease holds value until Release hands it back through release. The release
// callback must return normally and should be bounded: it is called while other
// goroutines may be blocked in Value, and is not passed a context. Add
// cancellation only if a specific resource genuinely needs it, and only where
// the semantics are defined.
//
//velocity:acquires
func NewLease[T any](value T, release func(T) error) (*Lease[T], error) {
	if release == nil {
		return nil, &ConfigError{Option: "lease release", Reason: ErrNilOption}
	}

	return &Lease[T]{value: value, release: release}, nil
}

// NewLeaseInto initializes a Lease that a caller has embedded in a larger
// struct — one allocation for the whole of it, instead of one for the Lease
// and one for the wrapper. It is a construction-time initializer: l must be
// a zero Lease, and after use it is released exactly once like any other,
// never re-initialized. Same contract as NewLease, reported as an error
// instead of a nil Lease.
func NewLeaseInto[T any](l *Lease[T], value T, release func(T) error) error {
	if release == nil {
		return &ConfigError{Option: "lease release", Reason: ErrNilOption}
	}

	l.value = value
	l.release = release

	return nil
}

// NewLeaseIntoHandler is NewLeaseInto for a handler: the Lease embedded in a
// struct whose method releases the value, one allocation for the whole of it
// and no release closure. h must not be nil, and the same rules as NewLease
// apply — the method returns normally and is bounded. l must be a zero Lease.
func NewLeaseIntoHandler[T any](l *Lease[T], value T, h LeaseHandler[T]) error {
	if h == nil {
		return &ConfigError{Option: "lease release", Reason: ErrNilOption}
	}

	l.value = value
	l.handler = h

	return nil
}

// Value returns a copy of the leased value while the lease is still held, and
// ErrReleased once it is not. That catches use-after-release, which is the
// mistake this type exists to prevent.
//
// It gives no aliasing protection: if T carries a pointer, slice, or map, the
// copy still refers to the same storage. Use an Owner when that matters.
func (l *Lease[T]) Value() (T, error) {
	if l == nil {
		var zero T
		return zero, &ReleasedError{Operation: OpProject}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.released {
		var zero T
		return zero, &ReleasedError{Operation: OpProject}
	}

	return l.value, nil
}

// Held reports whether the lease still holds its resource.
func (l *Lease[T]) Held() bool {
	if l == nil {
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	return !l.released
}

// Move transfers the lease to a fresh handle and spends this one, for handing a
// resource to another goroutine or struct without leaving a second handle that
// could release it. The original reports ErrReleased afterwards.
func (l *Lease[T]) Move() (*Lease[T], error) {
	if l == nil {
		return nil, &ReleasedError{Operation: OpMove}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.released {
		return nil, &ReleasedError{Operation: OpMove}
	}

	l.released = true

	return &Lease[T]{value: l.value, release: l.release, handler: l.handler}, nil
}

// MoveInto transfers the held resource into dst and spends the receiver —
// the in-place form of Move, for a Lease embedded in a larger struct, where
// Move's fresh allocation would be discarded. dst must be a zero Lease. The
// original reports ErrReleased afterwards.
func (l *Lease[T]) MoveInto(dst *Lease[T]) error {
	if l == nil {
		return &ReleasedError{Operation: OpMove}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.released {
		return &ReleasedError{Operation: OpMove}
	}

	l.released = true

	dst.mu.Lock()
	dst.value = l.value
	dst.release = l.release
	dst.handler = l.handler
	dst.mu.Unlock()

	return nil
}

// Release hands the resource back, at most once. Later calls return the first
// call's error without invoking release again, so a deferred Release stays
// correct alongside an explicit one.
func (l *Lease[T]) Release() error {
	if l == nil {
		return nil
	}

	l.mu.Lock()
	if l.released {
		err := l.relErr
		l.mu.Unlock()

		return err
	}

	l.released = true
	value, release, handler := l.value, l.release, l.handler

	var zero T

	l.value = zero
	l.mu.Unlock()

	var err error
	if handler != nil {
		err = handler.ReleaseLease(value)
	} else {
		err = release(value)
	}

	l.mu.Lock()
	l.relErr = err
	l.mu.Unlock()

	return err
}

// Close is an exact alias of Release.
func (l *Lease[T]) Close() error { return l.Release() }
