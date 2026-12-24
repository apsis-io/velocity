package nexty

import (
	"context"
	"sync/atomic"
)

// WaitGroup waits for a collection of goroutines to finish.
// The zero value of a WaitGroup is ready to use. A WaitGroup must not be
// copied after first use.
//
// In addition to Add, Done, Go, and Wait matching sync.WaitGroup, WaitGroup
// provides WaitContext so callers can bound their wait by a context.Context.
type WaitGroup struct {
	_ noCopy

	// High 32 bits: task counter. Low bit (wgWaiting): at least one Wait is parked.
	state atomic.Uint64
	queue atomic.Pointer[waitQueue]
}

const (
	wgWaiting uint64 = 1
	wgUnit    uint64 = 1 << 32
)

// Add adds delta, which may be negative, to the WaitGroup counter.
// If the counter becomes zero, all goroutines blocked on Wait are released.
// If the counter goes negative, Add panics.
func (wg *WaitGroup) Add(delta int) {
	if delta == 0 {
		return
	}

	d := uint64(int64(delta) << 32)
	s := wg.state.Add(d)

	v := int32(s >> 32)
	if v < 0 {
		panic("nexty: negative WaitGroup counter")
	}

	if v > 0 || s&wgWaiting == 0 {
		return
	}

	wg.releaseWaiters()
}

// Done decrements the WaitGroup counter by one.
func (wg *WaitGroup) Done() {
	wg.Add(-1)
}

// Go calls f in a new goroutine and adds that task to the WaitGroup.
// When f returns, the task is removed from the WaitGroup.
func (wg *WaitGroup) Go(f func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()

		f()
	}()
}

// Wait blocks until the WaitGroup counter is zero.
func (wg *WaitGroup) Wait() {
	if wg.state.Load()>>32 == 0 {
		return
	}

	_ = wg.waitSlow(context.Background())
}

// WaitContext blocks until the WaitGroup counter is zero or ctx is done. A nil
// ctx returns ErrNilContext.
func (wg *WaitGroup) WaitContext(ctx context.Context) error {
	if ctx == nil {
		return ErrNilContext
	}

	if wg.state.Load()>>32 == 0 {
		return nil
	}

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	return wg.waitSlow(ctx)
}

func (wg *WaitGroup) getQueue() *waitQueue {
	q := wg.queue.Load()
	if q == nil {
		q = new(waitQueue)
		if !wg.queue.CompareAndSwap(nil, q) {
			q = wg.queue.Load()
		}
	}

	return q
}

//go:noinline
func (wg *WaitGroup) waitSlow(ctx context.Context) error {
	q := wg.getQueue()
	q.mu.Lock()
	for {
		s := wg.state.Load()
		if s>>32 == 0 {
			q.mu.Unlock()
			return nil
		}

		if ctx.Err() != nil {
			q.mu.Unlock()
			return context.Cause(ctx)
		}

		if s&wgWaiting != 0 || wg.state.CompareAndSwap(s, s|wgWaiting) {
			break
		}
	}

	w := q.take()
	q.pushBack(w)

	c := w.arm(0, ctx)
	for !w.granted && !w.canceled {
		w.cond.Wait()
	}

	w.disarm(c)
	granted := w.granted
	q.keep(w)
	q.mu.Unlock()

	if granted || wg.state.Load()>>32 == 0 {
		return nil
	}

	return context.Cause(ctx)
}

//go:noinline
func (wg *WaitGroup) releaseWaiters() {
	q := wg.getQueue()
	q.mu.Lock()
	for {
		s := wg.state.Load()
		if s>>32 != 0 || s&wgWaiting == 0 {
			q.mu.Unlock()
			return
		}

		if wg.state.CompareAndSwap(s, 0) {
			q.grantAll()
			q.mu.Unlock()

			return
		}
	}
}
