package nexty

import "context"

// Once is an object that will perform exactly one action.
// A Once must not be copied after first use. Its zero value is ready to use.
//
// Unlike sync.Once, Once is backed by OnceMutex and also supports DoContext
// so waiting callers can bound their wait by a context.Context while a leader
// executes the initialization function.
type Once struct {
	_ noCopy

	om OnceMutex
}

// Do calls the function f if and only if Do or DoContext is being called for
// the first time for this instance of Once.
func (o *Once) Do(f func()) {
	if o.om.state.Load() != onceDone {
		o.doSlow(f)
	}
}

//go:noinline
func (o *Once) doSlow(f func()) {
	if o.om.lockSlow() {
		defer o.om.Unlock()

		f()
	}
}

// DoContext is like Do, but if another goroutine is currently executing f,
// DoContext stops waiting when ctx is done and returns context.Cause(ctx). If
// ctx is already done and Once has not completed, DoContext returns
// context.Cause(ctx) without running f.
func (o *Once) DoContext(ctx context.Context, f func()) error {
	if o.om.state.Load() == onceDone {
		return nil
	}

	leader, err := o.om.LockContext(ctx)
	if err != nil {
		return err
	}

	if leader {
		defer o.om.Unlock()

		f()
	}

	return nil
}

// Done reports whether the action has completed.
func (o *Once) Done() bool {
	return o.om.state.Load() == onceDone
}

// OnceFunc returns a function that invokes f only once. The returned function
// may be called concurrently. If f panics, the returned function will panic
// with the same value on every call.
func OnceFunc(f func()) func() {
	var (
		once  Once
		valid bool
		p     any
	)

	g := func() {
		defer func() {
			p = recover()
			if !valid {
				panic(p)
			}
		}()

		f()
		f = nil
		valid = true
	}

	return func() {
		once.Do(g)

		if !valid {
			panic(p)
		}
	}
}

// OnceValue returns a function that invokes f only once and returns the value
// returned by f. The returned function may be called concurrently.
// If f panics, the returned function will panic with the same value on every call.
func OnceValue[T any](f func() T) func() T {
	var (
		once   Once
		valid  bool
		p      any
		result T
	)

	g := func() {
		defer func() {
			p = recover()
			if !valid {
				panic(p)
			}
		}()

		result = f()
		f = nil
		valid = true
	}

	return func() T {
		once.Do(g)

		if !valid {
			panic(p)
		}

		return result
	}
}

// OnceValues returns a function that invokes f only once and returns the values
// returned by f. The returned function may be called concurrently.
// If f panics, the returned function will panic with the same value on every call.
func OnceValues[T1, T2 any](f func() (T1, T2)) func() (T1, T2) {
	var (
		once  Once
		valid bool
		p     any
		r1    T1
		r2    T2
	)

	g := func() {
		defer func() {
			p = recover()
			if !valid {
				panic(p)
			}
		}()

		r1, r2 = f()
		f = nil
		valid = true
	}

	return func() (T1, T2) {
		once.Do(g)

		if !valid {
			panic(p)
		}

		return r1, r2
	}
}
