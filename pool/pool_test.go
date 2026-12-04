package pool_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/pool"
	"github.com/apsis-io/velocity/traits"
)

// conn is a resource with an identity, so tests can tell reuse from
// construction and see which ones were closed.
type conn struct{ id int }

type factory struct {
	mu       sync.Mutex
	made     int
	closed   []int
	newErr   error
	closeErr error
}

func (f *factory) config(max int) pool.Config[*conn] {
	return pool.Config[*conn]{
		New: func(context.Context) (*conn, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			if f.newErr != nil {
				return nil, f.newErr
			}

			f.made++

			return &conn{id: f.made}, nil
		},
		Close: func(c *conn) error {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.closed = append(f.closed, c.id)

			return f.closeErr
		},
		Max: max,
	}
}

func (f *factory) counts() (made int, closed []int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.made, slices.Clone(f.closed)
}

func newPool(t *testing.T, cfg pool.Config[*conn]) *pool.Pool[*conn] {
	t.Helper()

	p, err := pool.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func TestNewValidation(t *testing.T) {
	tests := []struct {
		name string
		cfg  pool.Config[int]
		want error
	}{
		{"nil New", pool.Config[int]{Max: 1}, ownership.ErrNilOption},
		{"zero Max", pool.Config[int]{New: func(context.Context) (int, error) { return 0, nil }}, pool.ErrInvalidMax},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := pool.New(tt.cfg)

			var ce *pool.ConfigError
			if !errors.Is(err, tt.want) || !errors.Is(err, pool.ErrInvalidConfig) || !errors.As(err, &ce) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}

			// The sentinel is shared, not merely aliased by name: a caller
			// matching traits.ErrInvalidConfig across velocity's packages gets
			// one answer. pool used to define its own value, so this was false
			// here and true everywhere else, which is the worst shape for a
			// check written once.
			if !errors.Is(err, traits.ErrInvalidConfig) {
				t.Fatalf("error = %v, does not match the shared ErrInvalidConfig", err)
			}

			// And the named thing is named: a caller that wants to tell the two
			// refusals apart reads it off the error rather than matching text.
			if ce.Option == "" {
				t.Fatalf("error = %v, names no option", err)
			}
		})
	}
}

func TestGetReusesMostRecentlyReturned(t *testing.T) {
	var f factory

	p := newPool(t, f.config(4))
	defer p.Close()

	ctx := context.Background()

	first, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	second, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if got := p.Stats(); got != (pool.Stats{InUse: 2, Max: 4, Created: 2, PassesServed: 2}) {
		t.Fatalf("stats = %+v", got)
	}
	// Return first then second: second is on top and is reused next.
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}

	if err := second.Release(); err != nil {
		t.Fatal(err)
	}

	if got := p.Stats(); got != (pool.Stats{Idle: 2, Max: 4, Created: 2, PassesServed: 2}) {
		t.Fatalf("stats = %+v", got)
	}

	third, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Release()

	value, err := third.Value()
	if err != nil || value.id != 2 {
		t.Fatalf("reused = (%+v, %v), want conn 2", value, err)
	}

	if made, _ := f.counts(); made != 2 {
		t.Fatalf("made = %d, want 2", made)
	}
}

func TestCheckoutIsALease(t *testing.T) {
	var f factory

	p := newPool(t, f.config(1))
	defer p.Close()

	c, err := p.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Release(); err != nil {
		t.Fatal(err)
	}
	// Use after return is caught, and a second return is a no-op.
	if _, err := c.Value(); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("Value after Release = %v", err)
	}

	if err := c.Release(); err != nil {
		t.Fatalf("second Release = %v", err)
	}

	if got := p.Stats(); got != (pool.Stats{Idle: 1, Max: 1, Created: 1, PassesServed: 1}) {
		t.Fatalf("double return changed stats: %+v", got)
	}
	// Discard after Release does not close a resource now owned by the pool.
	if err := c.Discard(); err != nil {
		t.Fatal(err)
	}

	if _, closed := f.counts(); len(closed) != 0 {
		t.Fatalf("closed = %v after late Discard", closed)
	}
}

func TestDiscardClosesAndFreesCapacity(t *testing.T) {
	var f factory

	p := newPool(t, f.config(1))
	defer p.Close()

	ctx := context.Background()

	c, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Discard(); err != nil {
		t.Fatal(err)
	}

	if _, closed := f.counts(); !slices.Equal(closed, []int{1}) {
		t.Fatalf("closed = %v, want [1]", closed)
	}

	if got := p.Stats(); got != (pool.Stats{Max: 1, Created: 1, PassesServed: 1, Retired: 1, FailedPasses: 1}) {
		t.Fatalf("stats after discard = %+v", got)
	}
	// The capacity is free again and a fresh resource is made.
	next, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Release()

	if value, _ := next.Value(); value.id != 2 {
		t.Fatalf("after discard got conn %d, want a new one", value.id)
	}
}

func TestMoveKeepsDiscard(t *testing.T) {
	var f factory

	p := newPool(t, f.config(1))
	defer p.Close()

	c, err := p.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	moved, err := c.Move()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Value(); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("original after Move = %v", err)
	}

	if err := moved.Discard(); err != nil {
		t.Fatal(err)
	}

	if _, closed := f.counts(); !slices.Equal(closed, []int{1}) {
		t.Fatalf("closed = %v, want [1]", closed)
	}
}

func TestGetWaitsForCapacityAndHonoursContext(t *testing.T) {
	var f factory

	p := newPool(t, f.config(1))
	defer p.Close()

	ctx := context.Background()

	held, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	timeout, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()

	if _, err := p.Get(timeout); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Get at capacity = %v, want deadline", err)
	}

	// A waiter is admitted by the release, and gets the returned resource.
	got := make(chan *pool.Checkout[*conn], 1)

	go func() {
		c, err := p.Get(ctx)
		if err != nil {
			t.Error(err)
		}

		got <- c
	}()

	time.Sleep(5 * time.Millisecond)

	if err := held.Release(); err != nil {
		t.Fatal(err)
	}

	c := <-got
	defer c.Release()

	if value, _ := c.Value(); value.id != 1 {
		t.Fatalf("waiter got conn %d, want the released conn 1", value.id)
	}

	if made, _ := f.counts(); made != 1 {
		t.Fatalf("made = %d, want 1", made)
	}
}

func TestMaxBoundsResourcesUnderContention(t *testing.T) {
	const max = 4

	var f factory

	p := newPool(t, f.config(max))
	defer p.Close()

	ctx := context.Background()

	var (
		inUse, peak atomic.Int32
		wg          sync.WaitGroup
	)
	for range 64 {
		wg.Go(func() {
			c, err := p.Get(ctx)
			if err != nil {
				t.Error(err)
				return
			}

			n := inUse.Add(1)

			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}

			time.Sleep(200 * time.Microsecond)
			inUse.Add(-1)

			if n%7 == 0 {
				_ = c.Discard()
			} else {
				_ = c.Release()
			}
		})
	}

	wg.Wait()

	if peak.Load() > max {
		t.Fatalf("peak in use = %d, want <= %d", peak.Load(), max)
	}

	stats := p.Stats()
	if stats.InUse != 0 || stats.Idle > max {
		t.Fatalf("stats = %+v", stats)
	}

	made, closed := f.counts()
	if made-len(closed) != stats.Idle {
		t.Fatalf("made %d, closed %d, idle %d: resources leaked or double-counted", made, len(closed), stats.Idle)
	}
}

func TestNewErrorReturnsCapacity(t *testing.T) {
	var f factory

	f.newErr = errors.New("dial failed")

	p := newPool(t, f.config(1))
	defer p.Close()

	ctx := context.Background()

	if _, err := p.Get(ctx); !errors.Is(err, f.newErr) {
		t.Fatalf("Get = %v", err)
	}
	// Had the permit leaked, this Get would block on a Max of one.
	f.mu.Lock()
	f.newErr = nil
	f.mu.Unlock()

	timeout, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	c, err := p.Get(timeout)
	if err != nil {
		t.Fatalf("Get after failed New = %v", err)
	}

	_ = c.Release()
}

func TestCloseDestroysIdleAndOutstandingOnReturn(t *testing.T) {
	var f factory

	p := newPool(t, f.config(2))
	ctx := context.Background()

	held, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	idle, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}

	_ = idle.Release()

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	if _, closed := f.counts(); !slices.Equal(closed, []int{2}) {
		t.Fatalf("closed at Close = %v, want the idle conn 2", closed)
	}

	if _, err := p.Get(ctx); !errors.Is(err, pool.ErrClosed) {
		t.Fatalf("Get after Close = %v", err)
	}
	// The outstanding checkout is still usable and is destroyed on return.
	if _, err := held.Value(); err != nil {
		t.Fatalf("held after Close = %v", err)
	}

	if err := held.Release(); err != nil {
		t.Fatal(err)
	}

	if _, closed := f.counts(); !slices.Equal(closed, []int{2, 1}) {
		t.Fatalf("closed after return = %v, want [2 1]", closed)
	}

	if got := p.Stats(); got != (pool.Stats{Max: 2, Created: 2, PassesServed: 2, Retired: 2}) {
		t.Fatalf("stats after teardown = %+v", got)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
}

func TestCloseJoinsErrorsAndReleaseReportsThem(t *testing.T) {
	var f factory

	f.closeErr = errors.New("close failed")
	p := newPool(t, f.config(2))
	ctx := context.Background()

	a, _ := p.Get(ctx)
	b, _ := p.Get(ctx)
	_ = a.Release()

	if err := p.Close(); !errors.Is(err, f.closeErr) {
		t.Fatalf("Close = %v", err)
	}

	if err := b.Release(); !errors.Is(err, f.closeErr) {
		t.Fatalf("Release after Close = %v", err)
	}

	if err := b.Release(); !errors.Is(err, f.closeErr) {
		t.Fatalf("repeat Release = %v, want the first error", err)
	}
}

func TestHooksReportWaitCreationAndDiscard(t *testing.T) {
	var f factory

	cfg := f.config(1)

	var mu sync.Mutex

	type acquire struct {
		waited  time.Duration
		created bool
		err     error
	}

	var (
		acquires []acquire
		releases []bool
	)

	cfg.Hooks = pool.Hooks{
		OnAcquire: func(waited time.Duration, created bool, err error) {
			mu.Lock()

			acquires = append(acquires, acquire{waited, created, err})
			mu.Unlock()
		},
		OnRelease: func(discarded bool, _ error) {
			mu.Lock()

			releases = append(releases, discarded)
			mu.Unlock()
		},
	}

	p := newPool(t, cfg)
	defer p.Close()

	ctx := context.Background()

	first, _ := p.Get(ctx)
	waiterDone := make(chan struct{})

	go func() {
		c, _ := p.Get(ctx)
		_ = c.Discard()

		close(waiterDone)
	}()

	time.Sleep(20 * time.Millisecond)

	_ = first.Release()

	<-waiterDone

	mu.Lock()
	defer mu.Unlock()

	if len(acquires) != 2 || !acquires[0].created || acquires[1].created {
		t.Fatalf("acquires = %+v", acquires)
	}

	if acquires[1].waited < 15*time.Millisecond {
		t.Fatalf("waiter reported %v, want the ~20ms it queued", acquires[1].waited)
	}

	// The order is not assertable: put returns the permit before it runs the
	// OnRelease hook, so the woken waiter can discard before this
	// goroutine's hook has run. What the sequence owes is one return and one
	// discard, in either order.
	if len(releases) != 2 || !slices.Contains(releases, false) || !slices.Contains(releases, true) {
		t.Fatalf("releases = %v, want one return and one discard", releases)
	}
}

// A Checkout is an io.Closer through its Lease, so a Scope can unwind it
// with everything else acquired during a construction.
func TestCheckoutInScope(t *testing.T) {
	var f factory

	p := newPool(t, f.config(1))
	defer p.Close()

	scope := ownership.NewScope()

	c, err := p.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if err := scope.OwnCloser(c); err != nil {
		t.Fatal(err)
	}

	if err := scope.Close(); err != nil {
		t.Fatal(err)
	}

	if got := p.Stats(); got != (pool.Stats{Idle: 1, Max: 1, Created: 1, PassesServed: 1}) {
		t.Fatalf("stats after scope unwind = %+v", got)
	}
}

// TestStatsLifecycle pins the counters across a scenario that touches every
// one: two resources constructed, three checkouts served, one discarded and
// one retired at Close — and the reuse rate those numbers imply.
func TestStatsLifecycle(t *testing.T) {
	p, err := pool.New(pool.Config[string]{
		New: func(context.Context) (string, error) { return "r", nil },
		Max: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	a, _ := p.Get(context.Background())
	b, _ := p.Get(context.Background())

	if err := a.Discard(); err != nil { // failed pass: the caller found it unusable
		t.Fatal(err)
	}

	if err := b.Release(); err != nil {
		t.Fatal(err)
	}

	c, _ := p.Get(context.Background())
	_ = c

	stats := p.Stats()
	if stats.Created != 2 || stats.PassesServed != 3 || stats.Retired != 1 || stats.FailedPasses != 1 {
		t.Fatalf("stats = %+v, want 2 created / 3 served / 1 retired / 1 failed", stats)
	}

	if got := stats.ReuseRate(); got != 1.0/3.0 {
		t.Fatalf("ReuseRate = %v, want 1/3 — one of three checkouts was a miss", got)
	}

	// Release hands the resource back to idle; Close then retires it, which
	// is the second destroy the pool performs in this scenario.
	if err := c.Release(); err != nil {
		t.Fatal(err)
	}

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	stats = p.Stats()
	if stats.Retired != 2 {
		t.Fatalf("retired after Close = %d, want 2: the discarded one and the idle one Close tore down", stats.Retired)
	}
}

// TestStatsReuseRateNearZeroOnChurn: a workload whose callers discard
// everything shows a near-zero reuse rate — the number that tells the
// operator the pool is not earning its keep, which is the reason Stats
// exists rather than the hooks alone.
func TestStatsReuseRateNearZeroOnChurn(t *testing.T) {
	p, err := pool.New(pool.Config[string]{
		New:   func(context.Context) (string, error) { return "fresh", nil },
		Max:   4,
		Close: func(string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	for range 4 {
		c, cerr := p.Get(context.Background())
		if cerr != nil {
			t.Fatal(cerr)
		}

		if err := c.Discard(); err != nil {
			t.Fatal(err)
		}
	}

	stats := p.Stats()

	if got := stats.ReuseRate(); got != 0 {
		t.Fatalf("ReuseRate = %v under full churn, want 0", got)
	}

	if stats.FailedPasses != 4 {
		t.Fatalf("failed passes = %d, want 4", stats.FailedPasses)
	}
}

func TestPoolWithAndUse(t *testing.T) {
	var f factory

	p := newPool(t, f.config(1))
	defer p.Close()

	ctx := context.Background()

	id, err := p.Use(ctx, func(_ context.Context, v *conn) (int, error) {
		return v.id, nil
	})
	if err != nil || id != 1 {
		t.Fatalf("p.Use = (%d, %v), want (1, nil)", id, err)
	}

	id, err = pool.Use(ctx, p, func(_ context.Context, v *conn) (int, error) {
		return v.id, nil
	})
	if err != nil || id != 1 {
		t.Fatalf("pool.Use = (%d, %v), want (1, nil)", id, err)
	}

	// Subsequent With reuses conn 1 and releases it when fn returns.
	if err := p.With(ctx, func(_ context.Context, v *conn) error {
		if v.id != 1 {
			t.Fatalf("With got conn %d, want 1", v.id)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if stats := p.Stats(); stats.PassesServed != 3 || stats.Created != 1 || stats.Idle != 1 || stats.InUse != 0 {
		t.Fatalf("stats after Use + With = %+v", stats)
	}

	var nilCtx context.Context
	if _, err := p.Get(nilCtx); !errors.Is(err, pool.ErrNilContext) {
		t.Fatalf("Get(nil) = %v, want ErrNilContext", err)
	}

	if err := p.With(ctx, nil); !errors.Is(err, ownership.ErrProjection) {
		t.Fatalf("With(nil) = %v, want ErrProjection", err)
	}

	var nilPool *pool.Pool[*conn]
	if _, err := pool.Use(ctx, nilPool, func(context.Context, *conn) (int, error) { return 0, nil }); !errors.Is(err, ownership.ErrReleased) {
		t.Fatalf("Use(nilPool) = %v, want ErrReleased", err)
	}
}

func TestCloseDuringNewCountsCreatedAndRetired(t *testing.T) {
	inNew := make(chan struct{})
	releaseNew := make(chan struct{})

	p, err := pool.New(pool.Config[string]{
		New: func(context.Context) (string, error) {
			close(inNew)
			<-releaseNew

			return "r", nil
		},
		Max:   1,
		Close: func(string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	getErr := make(chan error, 1)

	go func() {
		c, gerr := p.Get(context.Background())
		if gerr == nil {
			_ = c.Release()
		}

		getErr <- gerr
	}()

	<-inNew

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	close(releaseNew)

	if err := <-getErr; !errors.Is(err, pool.ErrClosed) {
		t.Fatalf("Get = %v, want ErrClosed", err)
	}

	stats := p.Stats()
	if stats.Created != 1 || stats.Retired != 1 {
		t.Fatalf("stats = %+v, want Created=1 and Retired=1 after Close-during-New", stats)
	}
}
