package ownership

import (
	"errors"
	"fmt"

	"github.com/apsis-io/velocity/traits"
)

var (
	ErrConflict = errors.New("ownership conflict")
	ErrMoved    = errors.New("ownership moved")
	ErrReleased = errors.New("ownership released")
	ErrNoClone  = errors.New("clone trait is not configured")
	// ErrInvalidConfig is the shared cause behind a rejected option; see
	// traits.ErrInvalidConfig. Aliased so a caller matching on this package's name
	// gets the same value as one matching on the shared one.
	ErrInvalidConfig   = traits.ErrInvalidConfig
	ErrProjection      = errors.New("invalid ownership projection")
	ErrDuplicateOption = errors.New("duplicate ownership option")
	ErrNilOption       = errors.New("nil ownership option")
	// ErrScopeClosed is returned when a resource is offered to a Scope that is
	// already closed or disarmed. **Nothing is enrolled, so the scope's Close
	// will not release it** — the resource is the caller's from the moment it
	// exists, and discarding this error leaks it.
	//
	// It is stated here rather than only in Scope's docs because this is the
	// one error in the package where ignoring it is a resource leak rather than
	// a lost diagnostic. A consumer migrating a hand-rolled unwind onto Scope
	// wrote `_ = scope.OnRelease(...)` three times, on the reasoning that a
	// fresh scope cannot fail — and one of those three is a lock file
	// descriptor whose release nobody would perform again.
	ErrScopeClosed   = errors.New("ownership scope closed; the resource was NOT enrolled and Close will not release it")
	ErrSealed        = errors.New("ownership sealed")
	ErrDuplicateCell = errors.New("duplicate cell in span")
	ErrInvalidRange  = errors.New("invalid shard index or range")
	ErrSpanDetach    = errors.New("cannot detach an owned span; release it to free underlying cells")
)

type Operation string

const (
	OpBorrow     Operation = "borrow"
	OpBorrowMut  Operation = "borrow mutable"
	OpMove       Operation = "move"
	OpDetach     Operation = "detach"
	OpIntoShared Operation = "into shared"
	OpFreeze     Operation = "freeze"
	OpMap        Operation = "map"
	OpOwn        Operation = "scope own"
	OpSeal       Operation = "seal"
	OpClone      Operation = "clone shared"
	OpIntoOwner  Operation = "into owner"
	OpRelease    Operation = "release"
	OpProject    Operation = "project"
	OpUpdate     Operation = "update"
	OpSnapshot   Operation = "snapshot"
	OpSpan       Operation = "span"
)

// ConflictError describes the state that rejected an operation.
type ConflictError struct {
	Operation Operation
	Readers   int
	Writer    bool
	Shares    int
	Pending   int
}

func (e *ConflictError) Error() string {
	if e.Pending != 0 {
		return fmt.Sprintf("%s: %v (readers=%d writer=%t shares=%d pending=%d)", e.Operation, ErrConflict, e.Readers, e.Writer, e.Shares, e.Pending)
	}

	return fmt.Sprintf("%s: %v (readers=%d writer=%t shares=%d)", e.Operation, ErrConflict, e.Readers, e.Writer, e.Shares)
}

func (e *ConflictError) Unwrap() error { return ErrConflict }

// MovedError identifies an operation on a consumed handle.
type MovedError struct{ Operation Operation }

func (e *MovedError) Error() string { return fmt.Sprintf("%s: %v", e.Operation, ErrMoved) }
func (e *MovedError) Unwrap() error { return ErrMoved }

// ReleasedError identifies an operation on a released handle or cell.
type ReleasedError struct{ Operation Operation }

func (e *ReleasedError) Error() string { return fmt.Sprintf("%s: %v", e.Operation, ErrReleased) }
func (e *ReleasedError) Unwrap() error { return ErrReleased }

// NoCloneError identifies a snapshot without a configured clone trait.
type NoCloneError struct{ Operation Operation }

func (e *NoCloneError) Error() string { return fmt.Sprintf("%s: %v", e.Operation, ErrNoClone) }
func (e *NoCloneError) Unwrap() error { return ErrNoClone }

// ConfigError reports a rejected option. It is the shared type, so a caller
// matching on it does the same thing in every package with named options; the
// name stays here so existing errors.As calls keep compiling.
type ConfigError = traits.ConfigError

// SealedError identifies a borrow refused because the value is being retired.
type SealedError struct{ Operation Operation }

func (e *SealedError) Error() string { return fmt.Sprintf("%s: %v", e.Operation, ErrSealed) }
func (e *SealedError) Unwrap() error { return ErrSealed }

// ScopeError identifies an operation rejected by a Scope.
type ScopeError struct {
	Operation Operation
	Cause     error
}

func (e *ScopeError) Error() string {
	return fmt.Sprintf("%s: %v", e.Operation, e.Cause)
}
func (e *ScopeError) Unwrap() error { return e.Cause }

// ProjectionError identifies an invalid projection or update callback.
type ProjectionError struct{ Operation Operation }

func (e *ProjectionError) Error() string { return fmt.Sprintf("%s: %v", e.Operation, ErrProjection) }
func (e *ProjectionError) Unwrap() error { return ErrProjection }

// SpanError identifies a rejected multi-cell span or shard index operation.
type SpanError struct {
	Operation Operation
	Cause     error
}

func (e *SpanError) Error() string {
	return fmt.Sprintf("%s: %v", e.Operation, e.Cause)
}

func (e *SpanError) Unwrap() error { return e.Cause }
