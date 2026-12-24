package examples

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/apsis-io/velocity/dedupe"
	"github.com/apsis-io/velocity/focus"
	"github.com/apsis-io/velocity/ownership"
	"github.com/apsis-io/velocity/resilience"
	"github.com/apsis-io/velocity/xray"
)

// Scenario: a service client fans out to many hosts, and every caller wants
// the same guarantees at once — one in-flight request per host no matter how
// many callers ask, a body that survives as a shared handle instead of a
// copy per caller, tail latency tamed by hedging with the losing arms
// actually disposed of, and a traceparent on every downstream call.
//
// Packages chained: focus (per-host configuration) + dedupe.DoShared
// (coalescing that returns a counted *ownership.Shared — no body copied per
// caller, released exactly once by every one of them) + resilience.Hedge
// (speculative second attempt; Discard runs for the loser's value) + xray
// (spans and traceparent injection). velocityvet checks the client itself:
// a Fetch result dropped without Release is a lint failure, not a leak.
//
// The simulated backends: "slow.example" answers slowly, so the hedge's
// second arm wins and the first arm's value is disposed; "fast.example"
// answers inside the hedge delay, so no second arm ever starts.

var errDownstream = errors.New("downstream unavailable")

var hedgeLosers atomic.Int64 // how many losing hedge values were disposed

// HedgeLosers reports how many losing hedge values the example's Discard
// has disposed — the observable that a slow host actually exercises the
// hedge instead of just slowing every caller down.
func HedgeLosers() int64 { return hedgeLosers.Load() }

// Client is the scenario's facade. Construct with NewClient; Fetch is safe
// for concurrent use.
type Client struct {
	tracer *xray.Tracer
	config *focus.Focus[string, HostConfig]
	group  dedupe.Group[string, string]
}

// HostConfig is what focus holds per host: the knobs the request path reads.
type HostConfig struct {
	Slow bool // the host answers past the hedge delay
}

// NewClient builds the client with a tracer writing into sink.
func NewClient(sink xray.Sink, hosts map[string]HostConfig) *Client {
	c := &Client{
		tracer: xray.NewTracer(xray.WithSink(sink)),
		config: focus.New[string, HostConfig](),
	}

	for host, cfg := range hosts {
		c.config.Set(host, cfg)
	}

	return c
}

// Fetch returns the host's body as a shared handle: coalesced with any
// in-flight request for the same host, hedged against slow hosts, traced
// end to end. The caller must Release the handle — every caller gets its
// own, and the last one out closes the round.
func (c *Client) Fetch(ctx context.Context, host string) (*ownership.Shared[string], error) {
	ctx, sp := c.tracer.Start(ctx, "fetch", xray.String("host", host))
	defer sp.End()

	// The traceparent travels with the simulated downstream call, the way a
	// real client would put it on the wire.
	hdr := http.Header{}
	xray.InjectTraceParent(hdr, sp.Context())

	if hdr.Get(xray.TraceParentHeader) == "" {
		return nil, errDownstream
	}

	cfg, _ := c.config.Get(host)

	return c.group.DoShared(ctx, host, func(ctx context.Context) (string, error) {
		return resilience.Hedge(ctx, resilience.HedgePolicy[string]{
			MaxAttempts: 2,
			Delay:       func(int) time.Duration { return 2 * time.Millisecond },
			// The losing arm's body is disposed, not dropped on the floor:
			// Discard is where a connection returns to a pool, a buffer goes
			// back, a counter ticks.
			Discard: func(string) error {
				hedgeLosers.Add(1)

				return nil
			},
			Retryable: func(err error) bool { return errors.Is(err, errDownstream) },
		}, func(ctx context.Context, attempt int) (string, error) {
			body := "body of " + host

			if cfg.Slow && attempt == 0 {
				// Slow enough that the hedge's second arm wins. A real arm
				// has often finished its work by the time cancellation
				// lands — the value arrives anyway, and Discard is where
				// it is disposed.
				select {
				case <-time.After(20 * time.Millisecond):
				case <-ctx.Done():
				}
			}

			return body, nil
		})
	})
}
