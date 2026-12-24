package ownership

// scopedView runs fn against a shallow copy of the value under a read borrow
// that lasts exactly as long as the call. It backs every View and WithRead.
//
// No lease is allocated: a lease exists to give an advanced borrow an
// identity to release later, and a scoped borrow is released right here.
// The counters and checks are the same ones an advanced borrow uses.
func scopedView[T, R any](c *cell[T], h *handle, mode mode, fn func(T) (R, error)) (R, error) {
	if fn == nil {
		var zero R
		return zero, &ProjectionError{Operation: OpProject}
	}

	if c == nil {
		var zero R
		return zero, &ReleasedError{Operation: OpBorrow}
	}

	c.mu.Lock()
	if err := c.admitReadLocked(h, mode); err != nil {
		c.mu.Unlock()

		var zero R

		return zero, err
	}

	value := c.value

	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.endReadLocked(h)
		c.mu.Unlock()
	}()

	return fn(value)
}

// scopedMutate runs fn with exclusive mutable access under a write borrow that
// lasts exactly as long as the call. It backs every Mutate and WithWrite.
func scopedMutate[T, R any](c *cell[T], h *handle, mode mode, fn func(*T) (R, error)) (R, error) {
	return scopedMutateAndMark(c, h, mode, 0, fn)
}

// scopedMutateAndMark is scopedMutate that atomically ORs mark into the cell's
// readiness mask when fn returns a nil error.
func scopedMutateAndMark[T, R any](c *cell[T], h *handle, mode mode, mark uint64, fn func(*T) (R, error)) (R, error) {
	if fn == nil {
		var zero R
		return zero, &ProjectionError{Operation: OpUpdate}
	}

	if c == nil {
		var zero R
		return zero, &ReleasedError{Operation: OpBorrowMut}
	}

	c.mu.Lock()
	if err := c.admitWriteLocked(h, mode); err != nil {
		c.mu.Unlock()

		var zero R

		return zero, err
	}

	c.mu.Unlock()

	var markOnExit uint64

	defer func() {
		c.mu.Lock()
		c.endWriteMarkLocked(h, markOnExit)
		c.mu.Unlock()
	}()
	// The writer flag excludes every other access until the deferred end,
	// so handing out the address is exclusive for exactly that long.
	res, err := fn(&c.value)
	if err == nil {
		markOnExit = mark
	}

	return res, err
}

// scopedSnapshot clones the value under a read borrow that lasts exactly as
// long as the clone. It backs Snapshot: one admission holds the borrow across
// the clone, so the cell cannot be moved or released out from under it and
// the label on every failure is the one Snapshot's caller asked for. The
// checkHandle with OpSnapshot runs beside the admission so a moved or
// released handle keeps naming Snapshot, while a mode or seal refusal names
// the borrow every scoped access reports.
func scopedSnapshot[T any](c *cell[T], h *handle) (T, error) {
	if c == nil {
		var zero T

		return zero, &ReleasedError{Operation: OpSnapshot}
	}

	c.mu.Lock()
	if err := c.checkHandle(h, OpSnapshot); err != nil {
		c.mu.Unlock()

		var zero T

		return zero, err
	}

	clone := c.clone
	if clone == nil {
		c.mu.Unlock()

		var zero T

		return zero, &NoCloneError{Operation: OpSnapshot}
	}

	value := c.value

	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.endReadLocked(h)
		c.mu.Unlock()
	}()

	return clone(value)
}

// errOnly adapts an error-only callback to the (R, error) shape.
func errOnly[T any](fn func(T) error) func(T) (struct{}, error) {
	if fn == nil {
		return nil
	}

	return func(value T) (struct{}, error) { return struct{}{}, fn(value) }
}
